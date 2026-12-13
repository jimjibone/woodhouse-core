package clientsock

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
)

// shortDir returns a temp dir with a short path, as unix socket paths are
// limited to about 100 bytes and t.TempDir can exceed that on macOS.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "cs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestListenStaleAndPerms(t *testing.T) {
	path := filepath.Join(shortDir(t), "core.sock")

	// A stale file at the path is replaced.
	if err := os.WriteFile(path, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := Listen(path, "example-client")
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		t.Errorf("not a socket: %s", fi.Mode())
	}
	if perm := fi.Mode().Perm(); perm != 0o666 {
		t.Errorf("perm = %o, want 666", perm)
	}

	// Accepted connections carry the client identity.
	done := make(chan net.Addr, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			done <- nil
			return
		}
		defer c.Close()
		done <- c.RemoteAddr()
	}()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	addr, ok := (<-done).(Addr)
	if !ok {
		t.Fatal("RemoteAddr is not an Addr")
	}
	if addr.ClientID != "example-client" || addr.Path != path {
		t.Errorf("addr = %+v", addr)
	}
	if addr.Network() != "unix" || addr.String() != "client:example-client" {
		t.Errorf("network %q string %q", addr.Network(), addr.String())
	}

	// Closing removes the socket file.
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("socket file remains after close: %v", err)
	}
}

func TestListenNoClientID(t *testing.T) {
	if _, err := Listen(filepath.Join(shortDir(t), "core.sock"), ""); err == nil {
		t.Fatal("empty client id accepted")
	}
}

func TestClientFromContext(t *testing.T) {
	if _, ok := ClientFromContext(context.Background()); ok {
		t.Error("ok without a peer")
	}
	tcp := peer.NewContext(context.Background(), &peer.Peer{Addr: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1}})
	if _, ok := ClientFromContext(tcp); ok {
		t.Error("ok for a TCP peer")
	}
	sock := peer.NewContext(context.Background(), &peer.Peer{Addr: Addr{ClientID: "a"}})
	if id, ok := ClientFromContext(sock); !ok || id != "a" {
		t.Errorf("got %q, %v", id, ok)
	}
}

type pingServer struct {
	clientsapi.UnimplementedAuthServiceServer
	seen chan string
}

func (s *pingServer) Ping(ctx context.Context, _ *clientsapi.PingRequest) (*clientsapi.PingResponse, error) {
	id, _ := ClientFromContext(ctx)
	s.seen <- id
	return &clientsapi.PingResponse{}, nil
}

func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "example"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// The peer address must survive gRPC's TLS credentials wrapping.
func TestClientFromContextOverGRPCTLS(t *testing.T) {
	path := filepath.Join(shortDir(t), "core.sock")
	l, err := Listen(path, "example-client")
	if err != nil {
		t.Fatal(err)
	}

	srv := grpc.NewServer(grpc.Creds(credentials.NewServerTLSFromCert(func() *tls.Certificate {
		c := selfSigned(t)
		return &c
	}())))
	ps := &pingServer{seen: make(chan string, 1)}
	clientsapi.RegisterAuthServiceServer(srv, ps)
	go func() { _ = srv.Serve(l) }()
	defer srv.Stop()

	cc, err := grpc.NewClient("unix://"+path, grpc.WithTransportCredentials(
		credentials.NewTLS(&tls.Config{InsecureSkipVerify: true, ServerName: "example"})))
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := clientsapi.NewAuthServiceClient(cc).Ping(ctx, &clientsapi.PingRequest{}); err != nil {
		t.Fatal(err)
	}
	if got := <-ps.seen; got != "example-client" {
		t.Errorf("client id in handler = %q", got)
	}
}
