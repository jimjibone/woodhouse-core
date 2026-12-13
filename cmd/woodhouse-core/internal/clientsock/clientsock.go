// Package clientsock serves a per-client unix socket whose connections carry
// the id of the client the socket belongs to. A connection on client X's
// socket may only pair or authenticate as client X.
package clientsock

import (
	"context"
	"errors"
	"net"
	"os"

	"google.golang.org/grpc/peer"
)

// Addr is the remote address of a connection accepted on a client socket.
type Addr struct {
	ClientID string
	Path     string
}

// Network implements net.Addr.
func (Addr) Network() string { return "unix" }

// String implements net.Addr.
func (a Addr) String() string { return "client:" + a.ClientID }

// Listen removes a stale socket at path, listens on it and makes it world
// writable (the container's user is not core's user). Accepted connections
// report an Addr for clientID as their RemoteAddr. Closing the listener
// removes the socket file.
func Listen(path, clientID string) (net.Listener, error) {
	if clientID == "" {
		return nil, errors.New("clientsock: client id not set")
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o666); err != nil {
		_ = l.Close()
		return nil, err
	}
	if ul, ok := l.(*net.UnixListener); ok {
		// Closing removes the file already; keep it explicit for clarity.
		ul.SetUnlinkOnClose(true)
	}
	return &listener{Listener: l, addr: Addr{ClientID: clientID, Path: path}}, nil
}

type listener struct {
	net.Listener
	addr Addr
}

func (l *listener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &conn{Conn: c, addr: l.addr}, nil
}

type conn struct {
	net.Conn
	addr Addr
}

func (c *conn) RemoteAddr() net.Addr { return c.addr }

// ClientFromContext returns the client id of the socket a gRPC call arrived
// on. ok is false for any other kind of peer.
func ClientFromContext(ctx context.Context) (string, bool) {
	p, ok := peer.FromContext(ctx)
	if !ok || p.Addr == nil {
		return "", false
	}
	a, ok := p.Addr.(Addr)
	if !ok {
		return "", false
	}
	return a.ClientID, true
}
