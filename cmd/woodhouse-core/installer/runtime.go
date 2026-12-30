package installer

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jimjibone/log"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/clientsock"
)

const (
	sockName  = "core.sock"
	tokenName = "pair-token"

	// tokenTTL is how long an install token is valid.
	tokenTTL = time.Hour

	// maxSocketPath is the longest unix socket path that is portable
	// (sun_path is 108 bytes with the terminating zero).
	maxSocketPath = 107

	// maxClientIDLen is the longest catalogue client id the runtime dir
	// must leave room for. Catalogue ids may be up to 64 bytes, but real
	// ones are far shorter, so this keeps the default dirs usable. Install
	// checks the real id.
	maxClientIDLen = 32
)

// Server serves gRPC on a listener. A *grpc.Server is one.
type Server interface {
	Serve(net.Listener) error
}

// Pairing is what the installer needs to know about, and do to, a client's
// credentials. clients.Lifecycle is one.
type Pairing interface {
	IsPaired(id string) bool
	// IsOnline reports whether the client is connected to core now.
	IsOnline(id string) bool
	Revoke(id string) error
	RevokeAndDelete(id string) error
}

// resolveRuntimeDir picks the runtime dir: the configured one, else
// $XDG_RUNTIME_DIR/woodhouse, else the first entry of $RUNTIME_DIRECTORY,
// else the installer dir's "run".
func resolveRuntimeDir(configured, xdg, systemd, installerDir string) string {
	switch {
	case configured != "":
		return configured
	case xdg != "":
		return filepath.Join(xdg, "woodhouse")
	case systemd != "":
		first, _, _ := strings.Cut(systemd, ":")
		if first != "" {
			return first
		}
	}
	return filepath.Join(installerDir, "run")
}

// checkSocketPath fails if a socket for a client id of the given length
// would not fit in the runtime dir.
func checkSocketPath(runtimeDir string, idLen int) error {
	path := filepath.Join(runtimeDir, "clients", strings.Repeat("x", idLen), sockName)
	if len(path) > maxSocketPath {
		return fmt.Errorf("runtime dir %q is too long: a client socket path would be %d bytes, the limit is %d; set installer.runtime-dir to a shorter path", runtimeDir, len(path), maxSocketPath)
	}
	return nil
}

// prepareRuntimeDir makes the runtime dir and its clients dir. The parent is
// private to core's user; the per-client dirs are opened up for the
// containers.
func prepareRuntimeDir(runtimeDir string) error {
	if err := os.MkdirAll(filepath.Join(runtimeDir, "clients"), 0o755); err != nil {
		return err
	}
	// MkdirAll applies the umask and leaves existing dirs alone.
	return os.Chmod(runtimeDir, 0o700)
}

// clientRuntimeDir is the dir mounted into the client's container.
func (m *Manager) clientRuntimeDir(clientID string) string {
	return filepath.Join(m.runtimeDir, "clients", clientID)
}

// clientListener is the socket served for one client.
type clientListener struct {
	ln          net.Listener
	woodhouseID string
	done        chan struct{}
}

// ensureListener makes sure the client's dir and socket exist and are being
// served. It recreates a socket whose file has vanished.
func (m *Manager) ensureListener(c *InstalledState) error {
	m.rtMu.Lock()
	defer m.rtMu.Unlock()
	if m.closed {
		return errors.New("installer is closed")
	}
	if err := checkSocketPath(m.runtimeDir, len(c.ClientID)); err != nil {
		return err
	}
	dir := m.clientRuntimeDir(c.ClientID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create runtime dir: %w", err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return fmt.Errorf("create runtime dir: %w", err)
	}
	sock := filepath.Join(dir, sockName)
	if cl := m.listeners[c.ClientID]; cl != nil {
		_, err := os.Lstat(sock)
		if err == nil && cl.woodhouseID == c.WoodhouseClientID {
			return nil
		}
		m.closeListenerLocked(c.ClientID)
	}
	ln, err := clientsock.Listen(sock, c.WoodhouseClientID)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", sock, err)
	}
	cl := &clientListener{ln: ln, woodhouseID: c.WoodhouseClientID, done: make(chan struct{})}
	m.listeners[c.ClientID] = cl
	m.serveWG.Add(1)
	go func() {
		defer m.serveWG.Done()
		defer close(cl.done)
		if err := m.server.Serve(ln); err != nil && !errors.Is(err, net.ErrClosed) {
			m.rtMu.Lock()
			current := m.listeners[c.ClientID] == cl
			m.rtMu.Unlock()
			if current {
				log.Warnf("installer: %s: serving the client socket: %s", c.ClientID, err)
			}
		}
	}()
	return nil
}

// closeListenerLocked closes the client's listener, if any. The caller holds
// rtMu.
func (m *Manager) closeListenerLocked(id string) {
	cl := m.listeners[id]
	if cl == nil {
		return
	}
	delete(m.listeners, id)
	_ = cl.ln.Close()
}

// removeRuntime closes the client's socket, removes its dir and forgets its
// install token.
func (m *Manager) removeRuntime(c *InstalledState) {
	m.rtMu.Lock()
	m.closeListenerLocked(c.ClientID)
	m.rtMu.Unlock()
	if err := os.RemoveAll(m.clientRuntimeDir(c.ClientID)); err != nil {
		log.Warnf("installer: %s: remove runtime dir: %s", c.ClientID, err)
	}
	if err := os.RemoveAll(m.companionsDir(c.ClientID)); err != nil {
		log.Warnf("installer: %s: remove companion runtime dirs: %s", c.ClientID, err)
	}
	m.tokens.Revoke(c.WoodhouseClientID)
}

// closeListeners closes every client socket. The dirs stay: a running
// container has one mounted, and a recreated dir would not be the one it
// sees.
func (m *Manager) closeListeners() {
	m.rtMu.Lock()
	m.closed = true
	for id := range m.listeners {
		m.closeListenerLocked(id)
	}
	m.rtMu.Unlock()
	m.serveWG.Wait()
}

// reconcileToken makes the client's token file match its pairing: an
// unpaired client has a valid token, a paired one has none.
func (m *Manager) reconcileToken(c *InstalledState) error {
	path := filepath.Join(m.clientRuntimeDir(c.ClientID), tokenName)
	wid := c.WoodhouseClientID
	if m.pairing.IsPaired(wid) {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove pair token: %w", err)
		}
		m.tokens.Revoke(wid)
		return nil
	}
	token, ok := m.tokens.Get(wid)
	if !ok {
		var err error
		if token, _, err = m.tokens.Issue(wid, tokenTTL); err != nil {
			return fmt.Errorf("issue pair token: %w", err)
		}
	}
	if have, err := os.ReadFile(path); err == nil && string(have) == token {
		return nil
	}
	if err := writeFileAtomic(path, []byte(token), 0o644); err != nil {
		return fmt.Errorf("write pair token: %w", err)
	}
	return nil
}

// writeFileAtomic writes to a temp file in the same dir, then renames it.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-"+filepath.Base(path)+"-")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(perm)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(name, path)
	}
	if err != nil {
		_ = os.Remove(name)
	}
	return err
}

// reconcileRuntime ensures the client's socket and token file.
func (m *Manager) reconcileRuntime(c *InstalledState) error {
	if err := m.ensureListener(c); err != nil {
		return err
	}
	return m.reconcileToken(c)
}
