package clients

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"io"
	"testing"
	"time"

	"github.com/jimjibone/queue/v2"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/core"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/clientsock"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/limits"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/pairtoken"
	"github.com/jimjibone/woodhouse-core/shared/cert"
	"github.com/jimjibone/woodhouse-core/shared/crypt"
	"github.com/jimjibone/woodhouse-core/shared/sas"
	"github.com/jimjibone/woodhouse-core/shared/stores"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

const testClientID = "example-client"

// fakePairStream is an in-memory AuthService_PairServer.
type fakePairStream struct {
	grpc.ServerStream
	ctx context.Context
	in  chan *clientsapi.PairRequest
	out chan *clientsapi.PairResponse
}

func (s *fakePairStream) Context() context.Context { return s.ctx }

func (s *fakePairStream) Recv() (*clientsapi.PairRequest, error) {
	select {
	case r, ok := <-s.in:
		if !ok {
			return nil, io.EOF
		}
		return r, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func (s *fakePairStream) Send(r *clientsapi.PairResponse) error {
	select {
	case s.out <- r:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

type pairHarness struct {
	srv     *AuthService
	cm      *cert.CertManager
	jwt     *JWTManager
	clients *core.ClientManager
	tokens  *pairtoken.Store
	clock   *time.Time
}

func newPairHarness(t *testing.T) *pairHarness {
	t.Helper()
	store := stores.NewMemStore()
	cm, err := cert.NewCertManager(store)
	if err != nil {
		t.Fatal(err)
	}
	jwt, err := NewJWTManager(store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(jwt.Close)
	clients, err := core.NewClientManager(store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(clients.Close)

	h := &pairHarness{cm: cm, jwt: jwt, clients: clients, clock: new(time.Time)}
	*h.clock = time.Now()
	h.tokens = pairtoken.NewWithClock(func() time.Time { return *h.clock })
	pairLimits := limits.NewIPRate(limits.IPRateConfig{PerMin: 600, Burst: 100})
	h.srv = NewAuthService(cm, jwt, clients, pairLimits, pairLimits)
	h.srv.SetPairTokens(h.tokens)
	return h
}

func socketCtx(clientID string) context.Context {
	return peer.NewContext(context.Background(), &peer.Peer{Addr: clientsock.Addr{ClientID: clientID}})
}

// pairSession is the client side of one Pair stream.
type pairSession struct {
	t          *testing.T
	stream     *fakePairStream
	done       chan error
	clientID   string
	priv       *ecdh.PrivateKey
	pka, pkb   []byte
	na         []byte
	commitment []byte
	key        []byte // token proof key, when a token was used
}

func (h *pairHarness) start(t *testing.T, ctx context.Context) *pairSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	t.Cleanup(cancel)
	st := &fakePairStream{ctx: ctx, in: make(chan *clientsapi.PairRequest, 4), out: make(chan *clientsapi.PairResponse, 16)}
	s := &pairSession{t: t, stream: st, done: make(chan error, 1)}
	go func() { s.done <- h.srv.Pair(st) }()
	return s
}

// recv returns the next response, or nil if Pair has returned.
func (s *pairSession) recv() *clientsapi.PairResponse {
	s.t.Helper()
	select {
	case r := <-s.stream.out:
		return r
	case err := <-s.done:
		s.done <- err
		// Pair may have sent its last messages just before returning; take
		// those first.
		select {
		case r := <-s.stream.out:
			return r
		default:
			return nil
		}
	case <-time.After(10 * time.Second):
		s.t.Fatal("timed out waiting for a response")
		return nil
	}
}

// result waits for Pair to return.
func (s *pairSession) result() error {
	s.t.Helper()
	select {
	case err := <-s.done:
		return err
	case <-time.After(10 * time.Second):
		s.t.Fatal("timed out waiting for Pair to return")
		return nil
	}
}

// exchange sends the first message, reads the KeyExchange and sends the
// nonce, with a token proof if proofToken is set. It returns false if Pair
// ended before the nonce could be sent.
func (s *pairSession) exchange(clientID, proofToken string) bool {
	s.t.Helper()
	s.clientID = clientID
	var err error
	s.priv, err = sas.GenerateKey()
	if err != nil {
		s.t.Fatal(err)
	}
	s.pka = s.priv.PublicKey().Bytes()
	s.stream.in <- &clientsapi.PairRequest{
		ClientId:          clientID,
		ClientName:        "Example",
		ClientDescription: "An example client",
		ClientVersion:     "1.2.3",
		ClientPubkey:      s.pka,
	}
	kx := s.recv()
	if kx == nil {
		return false
	}
	if kx.State != clientsapi.PairResponse_KeyExchange {
		s.t.Fatalf("state = %s, want KeyExchange", kx.State)
	}
	s.pkb, s.commitment = kx.ServerPubkey, kx.Commitment
	serverPub, err := sas.ParsePublicKey(s.pkb)
	if err != nil {
		s.t.Fatal(err)
	}
	s.na, _ = sas.Nonce()
	req := &clientsapi.PairRequest{ClientNonce: s.na}
	if proofToken != "" {
		s.key, err = sas.TokenKey(s.priv, serverPub, proofToken)
		if err != nil {
			s.t.Fatal(err)
		}
		tr := sas.TokenTranscript(s.pka, s.pkb, clientID, s.na)
		req.TokenProof = sas.TokenProof(s.key, sas.RoleClient, tr)
	}
	s.stream.in <- req
	return true
}

// complete reads Reveal, Confirmed and the refresh token, checking the
// commitment and the server proof, and returns the cert and refresh token.
func (s *pairSession) complete() (certPEM []byte, refresh string) {
	s.t.Helper()
	reveal := s.recv()
	if reveal == nil || reveal.State != clientsapi.PairResponse_Reveal {
		s.t.Fatalf("expected Reveal, got %v (pair error: %v)", reveal, s.result())
	}
	if !sas.VerifyCommit(s.commitment, s.pkb, s.pka, s.clientID, reveal.ServerNonce) {
		s.t.Fatal("commitment does not verify")
	}
	serverPub, _ := sas.ParsePublicKey(s.pkb)
	_, sessionKey, err := sas.Derive(s.priv, serverPub, s.pka, s.pkb, s.clientID, s.na, reveal.ServerNonce)
	if err != nil {
		s.t.Fatal(err)
	}

	confirmed := s.recv()
	for confirmed != nil && confirmed.State == clientsapi.PairResponse_Pending {
		confirmed = s.recv()
	}
	if confirmed == nil || confirmed.State != clientsapi.PairResponse_Confirmed {
		s.t.Fatalf("expected Confirmed, got %v", confirmed)
	}
	if s.key != nil {
		tr := sas.TokenTranscript(s.pka, s.pkb, s.clientID, s.na)
		if !sas.VerifyTokenProof(s.key, sas.RoleServer, tr, confirmed.TokenProof) {
			s.t.Fatal("server proof does not verify")
		}
	}
	certPEM, err = crypt.Decrypt(confirmed.Data, sessionKey)
	if err != nil {
		s.t.Fatal(err)
	}
	tokenMsg := s.recv()
	if tokenMsg == nil {
		s.t.Fatal("no refresh token message")
	}
	rt, err := crypt.Decrypt(tokenMsg.Data, sessionKey)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := s.result(); err != nil {
		s.t.Fatalf("Pair returned %v", err)
	}
	return certPEM, string(rt)
}

// listenPairing subscribes to pairing updates and drains the snapshot, which
// ends with an empty update.
func listenPairing(t *testing.T, h *pairHarness) *queue.Sub[core.PairingUpdate] {
	t.Helper()
	sub := h.clients.GetPairingListener()
	select {
	case <-sub.Sub():
	case <-time.After(5 * time.Second):
		t.Fatal("no pairing snapshot")
	}
	return sub
}

// noPairingUpdates fails if the pairing listener saw anything.
func noPairingUpdates(t *testing.T, sub *queue.Sub[core.PairingUpdate]) {
	t.Helper()
	select {
	case u := <-sub.Sub():
		t.Fatalf("pairing update seen by the UI stream: %+v", u)
	default:
	}
}

func TestPairToken_Success(t *testing.T) {
	h := newPairHarness(t)
	updates := listenPairing(t, h)
	defer updates.Close()
	token, _, _ := h.tokens.Issue(testClientID, time.Hour)

	s := h.start(t, socketCtx(testClientID))
	if !s.exchange(testClientID, token) {
		t.Fatalf("Pair ended early: %v", s.result())
	}
	certPEM, refresh := s.complete()

	if !bytes.Equal(certPEM, h.cm.CertPEM()) {
		t.Error("cert differs from the server cert")
	}
	claims, err := h.jwt.VerifyRefreshToken(refresh)
	if err != nil || claims.ClientID != testClientID {
		t.Errorf("refresh token: %v, %+v", err, claims)
	}
	if _, ok := h.tokens.Get(testClientID); ok {
		t.Error("token not spent")
	}
	c := h.clients.FindClient(testClientID)
	if c == nil || !c.Paired || c.Name != "Example" || c.Description != "An example client" {
		t.Errorf("client record = %+v", c)
	}
	noPairingUpdates(t, updates)
}

func TestPairToken_WrongProof(t *testing.T) {
	h := newPairHarness(t)
	updates := listenPairing(t, h)
	defer updates.Close()
	token, _, _ := h.tokens.Issue(testClientID, time.Hour)

	for i := 0; i < pairtoken.MaxFailures; i++ {
		s := h.start(t, socketCtx(testClientID))
		if !s.exchange(testClientID, "whpt_wrong") {
			t.Fatalf("Pair ended early: %v", s.result())
		}
		if err := s.result(); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("attempt %d: %v, want PermissionDenied", i, err)
		}
		if got, ok := h.tokens.Get(testClientID); !ok || got != token {
			t.Fatal("token spent or lost by a failed attempt")
		}
	}

	// Limited now, even with the right token.
	s := h.start(t, socketCtx(testClientID))
	if !s.exchange(testClientID, token) {
		t.Fatalf("Pair ended early: %v", s.result())
	}
	if err := s.result(); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("after limit: %v, want ResourceExhausted", err)
	}
	if c := h.clients.FindClient(testClientID); c != nil {
		t.Errorf("client created: %+v", c)
	}
	noPairingUpdates(t, updates)
}

func TestPairToken_NoSASFallback(t *testing.T) {
	// A client with no token at all, sending a proof, is refused and does not
	// show up in the UI.
	h := newPairHarness(t)
	updates := listenPairing(t, h)
	defer updates.Close()

	s := h.start(t, socketCtx(testClientID))
	if !s.exchange(testClientID, "whpt_made_up") {
		t.Fatalf("Pair ended early: %v", s.result())
	}
	if err := s.result(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("got %v, want PermissionDenied", err)
	}
	noPairingUpdates(t, updates)
}

func TestPairToken_Expired(t *testing.T) {
	h := newPairHarness(t)
	token, _, _ := h.tokens.Issue(testClientID, time.Hour)
	*h.clock = h.clock.Add(time.Hour + time.Second)

	s := h.start(t, socketCtx(testClientID))
	if !s.exchange(testClientID, token) {
		t.Fatalf("Pair ended early: %v", s.result())
	}
	if err := s.result(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("got %v, want PermissionDenied", err)
	}
}

func TestPairToken_WrongSocketClient(t *testing.T) {
	h := newPairHarness(t)
	token, _, _ := h.tokens.Issue(testClientID, time.Hour)

	s := h.start(t, socketCtx("other-client"))
	s.stream.in <- &clientsapi.PairRequest{ClientId: testClientID, ClientPubkey: bytes.Repeat([]byte{1}, 32)}
	if err := s.result(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("got %v, want PermissionDenied", err)
	}
	if got, ok := h.tokens.Get(testClientID); !ok || got != token {
		t.Error("token disturbed")
	}
}

func TestPairToken_AdoptionRevokesOldCredentials(t *testing.T) {
	h := newPairHarness(t)
	if err := h.clients.UpdateClient(&core.Client{ID: testClientID, Name: "Old", Paired: true}); err != nil {
		t.Fatal(err)
	}
	old, err := h.jwt.GenerateTokens(testClientID)
	if err != nil {
		t.Fatal(err)
	}
	token, _, _ := h.tokens.Issue(testClientID, time.Hour)

	s := h.start(t, socketCtx(testClientID))
	if !s.exchange(testClientID, token) {
		t.Fatalf("Pair ended early: %v", s.result())
	}
	_, refresh := s.complete()

	if _, err := h.jwt.VerifyRefreshToken(old.RefreshToken); err == nil {
		t.Error("old refresh token still valid")
	}
	if _, err := h.jwt.VerifyAccessToken(old.AccessToken); err == nil {
		t.Error("old access token still valid")
	}
	if _, err := h.jwt.VerifyRefreshToken(refresh); err != nil {
		t.Errorf("new refresh token: %v", err)
	}
	if c := h.clients.FindClient(testClientID); c == nil || !c.Paired || c.Name != "Old" {
		t.Errorf("record = %+v", c)
	}
}

func TestPairToken_InProgressGuard(t *testing.T) {
	h := newPairHarness(t)
	first := h.start(t, socketCtx(testClientID))
	first.stream.in <- &clientsapi.PairRequest{ClientId: testClientID, ClientPubkey: first.pubkey()}
	if first.recv() == nil {
		t.Fatal("first stream ended")
	}

	second := h.start(t, socketCtx(testClientID))
	second.stream.in <- &clientsapi.PairRequest{ClientId: testClientID, ClientPubkey: second.pubkey()}
	if err := second.result(); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("got %v, want AlreadyExists", err)
	}
}

func (s *pairSession) pubkey() []byte {
	k, err := sas.GenerateKey()
	if err != nil {
		s.t.Fatal(err)
	}
	return k.PublicKey().Bytes()
}

// The SAS path keeps working: the request shows in the UI and the user
// decides.
func TestPairSAS_Confirm(t *testing.T) {
	h := newPairHarness(t)
	updates := listenPairing(t, h)
	defer updates.Close()

	s := h.start(t, ctxWithIP("192.0.2.10"))
	if !s.exchange(testClientID, "") {
		t.Fatalf("Pair ended early: %v", s.result())
	}

	// Wait for the request to appear with its SAS, then confirm it.
	var requestID string
	timeout := time.After(10 * time.Second)
	for requestID == "" {
		select {
		case u := <-updates.Sub():
			if u.Updated != nil && u.Updated.SAS != "" {
				requestID = u.Updated.RequestID
			}
		case <-timeout:
			t.Fatal("no pairing request with a SAS")
		}
	}
	if err := h.clients.ConfirmPairingRequest(requestID); err != nil {
		t.Fatal(err)
	}

	certPEM, refresh := s.complete()
	if !bytes.Equal(certPEM, h.cm.CertPEM()) || refresh == "" {
		t.Error("credentials not delivered")
	}
	if c := h.clients.FindClient(testClientID); c == nil || !c.Paired {
		t.Errorf("client = %+v", c)
	}
}

func TestPairSAS_Deny(t *testing.T) {
	h := newPairHarness(t)
	updates := listenPairing(t, h)
	defer updates.Close()

	s := h.start(t, ctxWithIP("192.0.2.10"))
	if !s.exchange(testClientID, "") {
		t.Fatalf("Pair ended early: %v", s.result())
	}
	timeout := time.After(10 * time.Second)
	for {
		select {
		case u := <-updates.Sub():
			if u.Updated != nil && u.Updated.SAS != "" {
				if err := h.clients.RemovePairingRequest(u.Updated.RequestID); err != nil {
					t.Fatal(err)
				}
				if err := s.result(); status.Code(err) != codes.PermissionDenied {
					t.Fatalf("got %v, want PermissionDenied", err)
				}
				return
			}
		case <-timeout:
			t.Fatal("no pairing request with a SAS")
		}
	}
}

func TestPingSocketSkipsLimit(t *testing.T) {
	limit := limits.NewIPRate(limits.IPRateConfig{PerMin: 1, Burst: 1})
	srv := NewAuthService(nil, nil, nil, nil, limit)
	for i := 0; i < 10; i++ {
		if _, err := srv.Ping(socketCtx(testClientID), &clientsapi.PingRequest{}); err != nil {
			t.Fatalf("ping %d: %v", i, err)
		}
	}
}

func TestRefresh_SocketBinding(t *testing.T) {
	h := newPairHarness(t)
	td, err := h.jwt.GenerateTokens(testClientID)
	if err != nil {
		t.Fatal(err)
	}
	req := &clientsapi.RefreshRequest{RefreshToken: td.RefreshToken}

	if _, err := h.srv.Refresh(socketCtx("other-client"), req); status.Code(err) != codes.PermissionDenied {
		t.Errorf("wrong socket: %v, want PermissionDenied", err)
	}
	if _, err := h.srv.Refresh(socketCtx(testClientID), req); err != nil {
		t.Errorf("own socket: %v", err)
	}
	if _, err := h.srv.Refresh(ctxWithIP("192.0.2.10"), req); err != nil {
		t.Errorf("tcp: %v", err)
	}
}
