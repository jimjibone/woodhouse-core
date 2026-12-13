package clients

import (
	"context"
	"crypto/ecdh"
	"errors"
	"sync"
	"time"

	"github.com/jimjibone/log"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/core"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/clientsock"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/limits"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/pairtoken"
	"github.com/jimjibone/woodhouse-core/shared/cert"
	"github.com/jimjibone/woodhouse-core/shared/crypt"
	"github.com/jimjibone/woodhouse-core/shared/sas"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// pairingDecisionTimeout bounds how long the server waits for the user to
// confirm or deny a pairing request before aborting.
const pairingDecisionTimeout = 3 * time.Minute

type AuthService struct {
	clientsapi.UnimplementedAuthServiceServer
	log           *log.Context
	cm            *cert.CertManager
	jwt           *JWTManager
	clientManager *core.ClientManager
	pairLimits    *limits.IPRate
	pingLimits    *limits.IPRate
	tokens        *pairtoken.Store

	// pairing holds the client ids with a Pair stream in flight, so a client
	// id cannot be paired twice at once.
	pairingMu sync.Mutex
	pairing   map[string]struct{}
}

func NewAuthService(cm *cert.CertManager, ba *JWTManager, clientManager *core.ClientManager, pairLimits, pingLimits *limits.IPRate) *AuthService {
	return &AuthService{
		log:           log.NewContext(log.DefaultLogger, "clients-auth", log.DebugLevel),
		cm:            cm,
		jwt:           ba,
		clientManager: clientManager,
		pairLimits:    pairLimits,
		pingLimits:    pingLimits,
		pairing:       make(map[string]struct{}),
	}
}

// SetPairTokens enables token pairing using the given install token store.
// Without it, a token proof is always refused.
func (as *AuthService) SetPairTokens(tokens *pairtoken.Store) {
	as.tokens = tokens
}

// beginPairing marks a client id as having a Pair stream in flight. It returns
// false if one already is.
func (as *AuthService) beginPairing(clientID string) bool {
	as.pairingMu.Lock()
	defer as.pairingMu.Unlock()
	if _, busy := as.pairing[clientID]; busy {
		return false
	}
	as.pairing[clientID] = struct{}{}
	return true
}

func (as *AuthService) endPairing(clientID string) {
	as.pairingMu.Lock()
	delete(as.pairing, clientID)
	as.pairingMu.Unlock()
}

// socketClient returns the client id bound to the socket the call arrived on.
// ok is false for ordinary network peers.
func socketClient(ctx context.Context) (string, bool) {
	return clientsock.ClientFromContext(ctx)
}

// checkSocketClient refuses a call on a client's own socket that acts for a
// different client.
func checkSocketClient(ctx context.Context, clientID string) error {
	if sockID, ok := socketClient(ctx); ok && sockID != clientID {
		return status.Errorf(codes.PermissionDenied, "client id does not match this socket")
	}
	return nil
}

func (as *AuthService) Pair(server clientsapi.AuthService_PairServer) error {
	if as.clientManager == nil {
		return status.Errorf(codes.FailedPrecondition, "client manager not configured")
	}

	// A connection on a client's own socket is bound to that client: the
	// source address means nothing there, so the IP rate limit is skipped and
	// token failures are limited per client id instead.
	sockID, onSocket := socketClient(server.Context())

	// Gate on the source IP's rate budget before doing anything else:
	// pairing is unauthenticated, so this is the only thing standing
	// between an attacker and unlimited pairing attempts.
	addr := limits.PeerAddr(server.Context())
	if !onSocket {
		if ok, rejections := as.pairLimits.Allow(addr); !ok {
			if rejections == 1 || rejections%100 == 0 {
				as.log.Warnf("pairing rate limit exceeded from %s (%d consecutive rejections)", addr, rejections)
			} else {
				as.log.Debugf("pairing rate limit exceeded from %s (%d consecutive rejections)", addr, rejections)
			}
			return status.Error(codes.ResourceExhausted, "too many pairing attempts")
		}
	}
	penalise := func() {
		if !onSocket {
			as.pairLimits.Penalise(addr)
		}
	}

	// 1. Receive the client's id and ephemeral public key (PKa).
	req, err := server.Recv()
	if err != nil {
		as.log.Warnf("pairing client failed to receive client id: %s", err)
		return status.Errorf(codes.Unknown, "failed to receive client id")
	}
	if onSocket && req.ClientId != sockID {
		as.log.Warnf("pairing client %q refused: socket belongs to client %q", req.ClientId, sockID)
		return status.Errorf(codes.PermissionDenied, "client id does not match this socket")
	}
	if req.ClientId == "" {
		penalise()
		return status.Errorf(codes.InvalidArgument, "client_id must be set")
	}
	clientID := req.ClientId
	as.log.Infof("pairing client %q started", clientID)

	// One pairing stream per client id at a time, whichever variant it turns
	// out to be.
	if !as.beginPairing(clientID) {
		as.log.Infof("pairing client %q rejected: already in progress", clientID)
		return status.Errorf(codes.AlreadyExists, "a pairing request is already in progress")
	}
	defer as.endPairing(clientID)

	pka := req.ClientPubkey
	clientPub, err := sas.ParsePublicKey(pka)
	if err != nil {
		penalise()
		as.log.Warnf("pairing client %q sent an invalid public key: %s", clientID, err)
		return status.Errorf(codes.InvalidArgument, "invalid client public key")
	}

	// The pairing request is only registered (and so only shown in the UI)
	// once the client turns out not to be pairing with an install token.
	pairingRequest := &core.PairingRequest{
		ClientID:    clientID,
		Name:        req.ClientName,
		Description: req.ClientDescription,
		Version:     req.ClientVersion,
	}

	// 2. Generate our ephemeral key (PKb) and nonce (Nb), and commit to Nb
	// before we learn the client's nonce.
	serverPriv, err := sas.GenerateKey()
	if err != nil {
		as.log.Warnf("pairing client %q failed to generate key: %s", clientID, err)
		return status.Errorf(codes.Internal, "failed to generate key")
	}
	pkb := serverPriv.PublicKey().Bytes()
	nb, err := sas.Nonce()
	if err != nil {
		as.log.Warnf("pairing client %q failed to generate nonce: %s", clientID, err)
		return status.Errorf(codes.Internal, "failed to generate nonce")
	}

	err = server.Send(&clientsapi.PairResponse{
		State:        clientsapi.PairResponse_KeyExchange,
		ServerPubkey: pkb,
		Commitment:   sas.Commit(pkb, pka, clientID, nb),
	})
	if err != nil {
		as.log.Warnf("pairing client %q error when sending key exchange: %s", clientID, err)
		return status.Errorf(codes.Internal, "failed to send key exchange")
	}

	// 3. Receive the client's nonce (Na). With an install token it also
	// carries the token proof, which is what selects the token variant.
	req, err = server.Recv()
	if err != nil {
		as.log.Warnf("pairing client %q failed to receive nonce: %s", clientID, err)
		return status.Errorf(codes.Internal, "failed to receive nonce")
	}
	na := req.ClientNonce
	if len(na) != sas.NonceSize {
		return status.Errorf(codes.InvalidArgument, "invalid client nonce")
	}

	var key []byte
	var token string
	if len(req.TokenProof) > 0 {
		key, token, err = as.verifyToken(clientID, serverPriv, clientPub, pka, pkb, na, req.TokenProof)
		if err != nil {
			return err
		}
	}
	viaToken := key != nil

	var requestID string
	var decision <-chan bool
	if !viaToken {
		// Register the pending request, obtaining its id and the channel that
		// delivers the user's confirm/deny decision.
		requestID, decision, err = as.clientManager.AddPairingRequest(pairingRequest, addr)
		if err != nil {
			if errors.Is(err, core.ErrPairingInProgress) {
				as.log.Infof("pairing client %q rejected: already in progress", clientID)
				return status.Errorf(codes.AlreadyExists, "a pairing request is already in progress")
			}
			if errors.Is(err, core.ErrTooManyPairings) {
				return status.Errorf(codes.ResourceExhausted, "too many pending pairing requests")
			}
			if errors.Is(err, core.ErrTooManyPairingsFromSource) {
				as.log.Infof("pairing client %q rejected: too many pending pairing requests from %s", clientID, addr)
				return status.Errorf(codes.ResourceExhausted, "too many pending pairing requests from this source")
			}
			as.log.Warnf("pairing client %q failed to add pairing request: %s", clientID, err)
			return status.Errorf(codes.Internal, "failed to add pairing request")
		}
		defer func() { _ = as.clientManager.RemovePairingRequest(requestID) }()
	}

	// 4. Reveal our nonce (Nb) so the client can verify the commitment.
	err = server.Send(&clientsapi.PairResponse{
		State:       clientsapi.PairResponse_Reveal,
		ServerNonce: nb,
	})
	if err != nil {
		as.log.Warnf("pairing client %q error when sending reveal: %s", clientID, err)
		return status.Errorf(codes.Internal, "failed to send reveal")
	}

	// 5. Derive the SAS (compared by the user) and the AES-256 session key.
	sasCode, sessionKey, err := sas.Derive(serverPriv, clientPub, pka, pkb, clientID, na, nb)
	if err != nil {
		as.log.Warnf("pairing client %q failed to derive sas: %s", clientID, err)
		return status.Errorf(codes.Internal, "failed to derive sas")
	}

	var serverProof []byte
	if viaToken {
		// The install token stands in for the user's confirmation.
		serverProof = as.serverProof(key, clientID, pka, pkb, na)
	} else {
		// 6. Publish the SAS so the web UI shows it, then wait for the user.
		if err := as.clientManager.SetPairingSAS(requestID, sasCode); err != nil {
			as.log.Warnf("pairing client %q failed to publish sas: %s", clientID, err)
			return status.Errorf(codes.Internal, "failed to publish sas")
		}
		as.log.Infof("pairing client %q awaiting user confirmation", clientID)

		// 7. Block until the user confirms or denies, sending keepalives meanwhile.
		confirmed, err := as.awaitDecision(server, clientID, decision)
		if err != nil {
			return err
		}
		if !confirmed {
			as.log.Infof("pairing client %q denied", clientID)
			return status.Errorf(codes.PermissionDenied, "pairing denied")
		}
	}

	// 8. Send the server certificate, encrypted under the session key. A
	// token pairing also proves the server holds the token.
	encrypted, err := crypt.Encrypt(as.cm.CertPEM(), sessionKey)
	if err != nil {
		as.log.Warnf("pairing client %q failed to encrypt cert: %s", clientID, err)
		return status.Errorf(codes.Internal, "failed to encrypt cert")
	}
	err = server.Send(&clientsapi.PairResponse{
		State:      clientsapi.PairResponse_Confirmed,
		Data:       encrypted,
		TokenProof: serverProof,
	})
	if err != nil {
		as.log.Warnf("pairing client %q error when sending cert: %s", clientID, err)
		return status.Errorf(codes.Internal, "failed to send cert")
	}

	// A token pairing can take over a client that is already paired (for
	// example a manual install): its old credentials stop working.
	if viaToken {
		if c := as.clientManager.FindClient(clientID); c != nil && c.Paired {
			as.log.Infof("pairing client %q replaces its existing credentials", clientID)
			as.jwt.RevokeClient(clientID)
			// Until the new credentials are delivered the client has none,
			// so it counts as unpaired: if this stream fails, the installer
			// issues a fresh token instead of leaving it stuck.
			if err := as.clientManager.SetClientPaired(clientID, false); err != nil {
				as.log.Warnf("pairing client %q failed to mark it unpaired: %s", clientID, err)
			}
		}
	}

	// 9. Generate and send the refresh token, encrypted under the session key.
	tokens, err := as.jwt.GenerateTokens(clientID)
	if err != nil {
		as.log.Warnf("pairing client %q failed to generate token: %s", clientID, err)
		return status.Errorf(codes.Internal, "failed to generate token")
	}
	encrypted, err = crypt.Encrypt([]byte(tokens.RefreshToken), sessionKey)
	if err != nil {
		as.log.Warnf("pairing client %q failed to encrypt token: %s", clientID, err)
		return status.Errorf(codes.Internal, "failed to encrypt token")
	}
	err = server.Send(&clientsapi.PairResponse{Data: encrypted})
	if err != nil {
		as.log.Warnf("pairing client %q error when sending token: %s", clientID, err)
		return status.Errorf(codes.Internal, "failed to send token")
	}

	if viaToken {
		// Spent only now that the credentials are delivered, so a dropped
		// connection does not cost the client its token. No other stream can
		// use it meanwhile: this client id is guarded.
		as.tokens.Spend(clientID, token)
		as.log.Infof("pairing client %q approved by install token", clientID)
	}
	as.clientManager.FinalisePairingRequest(pairingRequest)
	as.log.Infof("pairing client %q finished", clientID)
	return nil
}

// verifyToken checks the client's install token proof. On success it returns
// the proof key K and the token. On failure it records the failure against the client id and
// returns a PermissionDenied error: there is no fallback to the SAS flow and
// the token is not spent.
func (as *AuthService) verifyToken(clientID string, serverPriv *ecdh.PrivateKey, clientPub *ecdh.PublicKey, pka, pkb, na, proof []byte) ([]byte, string, error) {
	if as.tokens == nil {
		return nil, "", status.Errorf(codes.PermissionDenied, "invalid install token")
	}
	if !as.tokens.AllowAttempt(clientID) {
		as.log.Warnf("pairing client %q: too many failed install token attempts", clientID)
		return nil, "", status.Errorf(codes.ResourceExhausted, "too many failed attempts")
	}
	deny := func(reason string) ([]byte, string, error) {
		as.tokens.Fail(clientID)
		as.log.Warnf("pairing client %q refused: %s", clientID, reason)
		return nil, "", status.Errorf(codes.PermissionDenied, "invalid install token")
	}

	token, ok := as.tokens.Get(clientID)
	if !ok {
		return deny("no valid install token")
	}
	key, err := sas.TokenKey(serverPriv, clientPub, token)
	if err != nil {
		return deny("token key derivation failed")
	}
	transcript := sas.TokenTranscript(pka, pkb, clientID, na)
	if !sas.VerifyTokenProof(key, sas.RoleClient, transcript, proof) {
		return deny("install token proof did not verify")
	}
	return key, token, nil
}

// serverProof returns the proof sent to the client so it knows this server
// holds the install token.
func (as *AuthService) serverProof(key []byte, clientID string, pka, pkb, na []byte) []byte {
	return sas.TokenProof(key, sas.RoleServer, sas.TokenTranscript(pka, pkb, clientID, na))
}

// awaitDecision blocks until the user confirms (true) or denies (false) the
// pairing request, the client disconnects, or the decision times out. It sends
// periodic Pending keepalives so the stream and any intermediaries stay alive
// and a dead client is detected while waiting.
func (as *AuthService) awaitDecision(server clientsapi.AuthService_PairServer, clientID string, decision <-chan bool) (bool, error) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	timeout := time.NewTimer(pairingDecisionTimeout)
	defer timeout.Stop()

	for {
		select {
		case <-server.Context().Done():
			return false, status.Errorf(codes.Canceled, "context canceled")

		case ok := <-decision:
			return ok, nil

		case <-timeout.C:
			as.log.Infof("pairing client %q timed out awaiting confirmation", clientID)
			return false, status.Errorf(codes.DeadlineExceeded, "pairing timed out")

		case <-ticker.C:
			err := server.Send(&clientsapi.PairResponse{State: clientsapi.PairResponse_Pending})
			if err != nil {
				code := status.Code(err)
				if code == codes.Unavailable {
					as.log.Infof("pairing client %q went offline", clientID)
					return false, status.Errorf(code, "client offline")
				}
				as.log.Warnf("pairing client %q error when sending pending: %s", clientID, err)
				return false, status.Errorf(code, "failed to send pending")
			}
		}
	}
}

func (as *AuthService) Refresh(ctx context.Context, req *clientsapi.RefreshRequest) (*clientsapi.RefreshResponse, error) {
	claims, err := as.jwt.VerifyRefreshToken(req.RefreshToken)
	if err != nil {
		return nil, status.Errorf(codes.Unauthenticated, "%s", err)
	}
	if err := checkSocketClient(ctx, claims.ClientID); err != nil {
		return nil, err
	}

	// How many days has the refresh token got left before expiry?
	exp := claims.ExpiresAt.Time
	remainingDays := time.Until(exp).Hours() / 24.0
	renewDays := (refreshTokenDuration / 2).Hours() / 24.0

	// If requested, don't revoke or replace the refresh token.
	refreshToken := ""
	accessToken := ""
	if remainingDays < renewDays {
		// Generate both tokens.
		tokens, err := as.jwt.GenerateTokens(claims.ClientID)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to generate tokens: %s", err)
		}
		refreshToken = tokens.RefreshToken
		accessToken = tokens.AccessToken
		// Rotate: revoke the old refresh allocation now that a new one
		// has been issued, so any access tokens still bound to it die
		// immediately instead of lingering until their own expiry.
		as.jwt.RevokeToken(claims.RefreshUUID)
	} else {
		// Generate only the access token.
		token, err := as.jwt.GenerateAccessToken(claims.ClientID, claims.RefreshUUID)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to generate access token: %s", err)
		}
		refreshToken = req.RefreshToken
		accessToken = token
	}

	res := &clientsapi.RefreshResponse{
		RefreshToken: refreshToken,
		AccessToken:  accessToken,
	}

	return res, nil
}

func (as *AuthService) Logout(ctx context.Context, req *clientsapi.LogoutRequest) (*clientsapi.LogoutResponse, error) {
	claims, err := as.jwt.VerifyRefreshToken(req.RefreshToken)
	if err != nil {
		return nil, status.Errorf(codes.Unauthenticated, "refresh token is invalid")
	}
	if err := checkSocketClient(ctx, claims.ClientID); err != nil {
		return nil, err
	}

	as.jwt.RevokeToken(claims.RefreshUUID)

	return &clientsapi.LogoutResponse{}, nil
}

func (as *AuthService) Ping(ctx context.Context, req *clientsapi.PingRequest) (*clientsapi.PingResponse, error) {
	// Socket peers have no source address to limit by.
	if _, ok := socketClient(ctx); ok {
		return &clientsapi.PingResponse{}, nil
	}
	addr := limits.PeerAddr(ctx)
	if ok, rejections := as.pingLimits.Allow(addr); !ok {
		if rejections == 1 || rejections%100 == 0 {
			as.log.Warnf("ping rate limit exceeded from %s (%d consecutive rejections)", addr, rejections)
		} else {
			as.log.Debugf("ping rate limit exceeded from %s (%d consecutive rejections)", addr, rejections)
		}
		return nil, status.Error(codes.ResourceExhausted, "too many pings")
	}
	return &clientsapi.PingResponse{}, nil
}
