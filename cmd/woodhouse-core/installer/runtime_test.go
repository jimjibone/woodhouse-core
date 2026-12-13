package installer

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/pairtoken"
	"google.golang.org/grpc/codes"
)

func TestResolveRuntimeDir(t *testing.T) {
	tests := []struct {
		name                           string
		configured, xdg, systemd, want string
	}{
		{"configured wins", "/run/a", "/run/user/1", "/run/b", "/run/a"},
		{"xdg", "", "/run/user/1", "/run/b", "/run/user/1/woodhouse"},
		{"systemd", "", "", "/run/b", "/run/b"},
		{"systemd first of many", "", "", "/run/b:/run/c", "/run/b"},
		{"installer dir", "", "", "", "/etc/example/installer/run"},
	}
	for _, test := range tests {
		got := resolveRuntimeDir(test.configured, test.xdg, test.systemd, "/etc/example/installer")
		if got != test.want {
			t.Errorf("%s: got %q, want %q", test.name, got, test.want)
		}
	}
}

func TestRuntimeDirFromEnv(t *testing.T) {
	h := newHarness(t)
	xdg, err := os.MkdirTemp("/tmp", "whx")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(xdg)
	t.Setenv("XDG_RUNTIME_DIR", xdg)
	h.cfg.RuntimeDir = ""
	m := h.newManager()
	if want := filepath.Join(xdg, "woodhouse"); m.runtimeDir != want {
		t.Errorf("runtime dir = %q, want %q", m.runtimeDir, want)
	}
	for dir, perm := range map[string]os.FileMode{m.runtimeDir: 0o700, filepath.Join(m.runtimeDir, "clients"): 0o755} {
		st, err := os.Stat(dir)
		if err != nil || st.Mode().Perm() != perm {
			t.Errorf("%s: %v, %v", dir, st, err)
		}
	}
}

func TestRuntimeDirTooLong(t *testing.T) {
	h := newHarness(t)
	h.cfg.RuntimeDir = filepath.Join(h.run, strings.Repeat("d", 80))
	_, err := New(Options{
		ConfigDir: h.dir, Config: h.cfg, Server: h.fsrv, Tokens: h.toks, Pairing: h.pair,
	})
	if err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("New = %v", err)
	}
	if err := checkSocketPath("/run/user/1000/woodhouse", maxClientIDLen); err != nil {
		t.Error(err)
	}
	if err := checkSocketPath("/run/user/1000/woodhouse/extra", 64); err == nil {
		t.Error("a 64 byte id fits in a 30 byte runtime dir")
	}
}

func TestNewNeedsDependencies(t *testing.T) {
	h := newHarness(t)
	if _, err := New(Options{ConfigDir: h.dir, Config: h.cfg}); err == nil {
		t.Error("New without a server, tokens and pairing worked")
	}
}

func sockPath(h *harness, id string) string {
	return filepath.Join(h.run, "clients", id, "core.sock")
}

// dialSock connects to the socket and reports whether it was accepted.
func dialSock(path string) bool {
	c, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func (h *harness) accepted() int {
	h.fsrv.mu.Lock()
	defer h.fsrv.mu.Unlock()
	return h.fsrv.accepted
}

func TestClientListenerLifecycle(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	sock := sockPath(h, exampleID)

	st, err := os.Stat(filepath.Dir(sock))
	if err != nil || st.Mode().Perm() != 0o755 {
		t.Errorf("client dir: %v, %v", st, err)
	}
	if !dialSock(sock) {
		t.Fatal("cannot connect to the socket after install")
	}
	waitFor(t, "a connection", func() bool { return h.accepted() == 1 })
	waitFor(t, "one listener", func() bool { return h.fsrv.served() == 1 })

	// A vanished socket is recreated by reconcile.
	if err := os.Remove(sock); err != nil {
		t.Fatal(err)
	}
	h.m.ReconcileAll(bg)
	if !dialSock(sock) {
		t.Fatal("cannot connect after reconcile")
	}
	// Serve runs in its own goroutine, so the dial can win the race.
	waitFor(t, "a second listener", func() bool { return h.fsrv.served() == 2 })
	// A socket that is there is left alone.
	h.m.ReconcileAll(bg)
	if h.fsrv.served() != 2 {
		t.Errorf("served %d listeners after a no-op reconcile", h.fsrv.served())
	}

	if _, err := h.svc.Uninstall(bg, &clientsapi.UninstallRequest{ClientId: exampleID, Data: clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_KEEP}); err != nil {
		t.Fatal(err)
	}
	if dialSock(sock) {
		t.Error("socket still accepts after uninstall")
	}
	if _, err := os.Stat(filepath.Dir(sock)); !os.IsNotExist(err) {
		t.Errorf("client dir left: %v", err)
	}
}

func TestListenersStartAndClose(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	sock := sockPath(h, exampleID)

	// A restarted core serves the installed clients when it runs.
	h.m.Close()
	if dialSock(sock) {
		t.Fatal("socket accepts after Close")
	}
	m2 := h.newManager()
	if dialSock(sock) {
		t.Fatal("New served a socket before Run")
	}
	m2.startListeners()
	if !dialSock(sock) {
		t.Fatal("startListeners did not serve the socket")
	}
	// The dir stays across Close: a container has it mounted.
	m2.Close()
	if _, err := os.Stat(filepath.Dir(sock)); err != nil {
		t.Errorf("client dir after Close: %s", err)
	}
}

func readToken(t *testing.T, h *harness, id string) (string, error) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(h.run, "clients", id, "pair-token"))
	return string(b), err
}

func TestPairTokenFile(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})

	first, err := readToken(t, h, exampleID)
	if err != nil || !strings.HasPrefix(first, pairtoken.Prefix) {
		t.Fatalf("token file = %q, %v", first, err)
	}
	if got, ok := h.toks.Get(exampleID); !ok || got != first {
		t.Errorf("store has %q (%t)", got, ok)
	}
	st, _ := os.Stat(filepath.Join(h.run, "clients", exampleID, "pair-token"))
	if st.Mode().Perm() != 0o644 {
		t.Errorf("token mode = %v", st.Mode())
	}

	// A valid token is kept.
	h.m.ReconcileAll(bg)
	if again, _ := readToken(t, h, exampleID); again != first {
		t.Error("a valid token was replaced")
	}

	// A token the store lost (expired, or a core restart) is replaced.
	*h.clock = h.clock.Add(tokenTTL + time.Minute)
	h.m.ReconcileAll(bg)
	second, _ := readToken(t, h, exampleID)
	if second == first || !strings.HasPrefix(second, pairtoken.Prefix) {
		t.Errorf("expired token was not rotated: %q", second)
	}
	if got, _ := h.toks.Get(exampleID); got != second {
		t.Error("store and file disagree")
	}
	h.toks.Revoke(exampleID)
	h.m.ReconcileAll(bg)
	if third, _ := readToken(t, h, exampleID); third == second || third == "" {
		t.Errorf("lost token was not reissued: %q", third)
	}

	// A paired client has no token.
	h.pair.setPaired(exampleID, true)
	h.m.ReconcileAll(bg)
	if _, err := readToken(t, h, exampleID); !os.IsNotExist(err) {
		t.Errorf("token file of a paired client: %v", err)
	}
	if _, ok := h.toks.Get(exampleID); ok {
		t.Error("store still has the token of a paired client")
	}

	// Credentials revoked: a new token.
	h.pair.setPaired(exampleID, false)
	h.m.ReconcileAll(bg)
	if tok, err := readToken(t, h, exampleID); err != nil || tok == "" {
		t.Errorf("no token after unpairing: %q, %v", tok, err)
	}
	// No temp files are left behind.
	entries, _ := os.ReadDir(filepath.Join(h.run, "clients", exampleID))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp") {
			t.Errorf("left %s", e.Name())
		}
	}
}

func TestPairTokenUsesWoodhouseID(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID, WoodhouseClientId: "site-example"})
	tok, err := readToken(t, h, exampleID)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := h.toks.Get("site-example"); !ok || got != tok {
		t.Error("token is not for the woodhouse client id")
	}
	if _, ok := h.toks.Get(exampleID); ok {
		t.Error("token for the catalogue id")
	}
	h.pair.setPaired("site-example", true)
	h.m.ReconcileAll(bg)
	if _, err := readToken(t, h, exampleID); !os.IsNotExist(err) {
		t.Errorf("token file after pairing: %v", err)
	}
}

func TestInstallAdoption(t *testing.T) {
	h := ready(t)
	h.pair.setPaired(exampleID, true)

	// Not asking to take over an existing client is refused.
	_, err := h.svc.Install(bg, &clientsapi.InstallRequest{ClientId: exampleID, AcceptPermissions: true})
	wantCode(t, err, codes.AlreadyExists)
	if !strings.Contains(err.Error(), "woodhouse_client_id") {
		t.Errorf("error = %v", err)
	}
	if len(h.list()) != 0 || len(h.pair.revokedIDs()) != 0 {
		t.Error("a refused install changed something")
	}

	// Asking for it takes it over: unpaired, so a token is issued.
	c := h.install(&clientsapi.InstallRequest{ClientId: exampleID, WoodhouseClientId: exampleID})
	if c.WoodhouseClientId != exampleID {
		t.Errorf("woodhouse client id = %q", c.WoodhouseClientId)
	}
	if got := h.pair.revokedIDs(); len(got) != 1 || got[0] != exampleID {
		t.Errorf("revoked = %v", got)
	}
	if tok, err := readToken(t, h, exampleID); err != nil || tok == "" {
		t.Errorf("no token: %q, %v", tok, err)
	}
}

func TestInstallWoodhouseClientID(t *testing.T) {
	h := ready(t)

	// Left out, it is the catalogue id; an unpaired record does not block.
	c := h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	if c.WoodhouseClientId != exampleID {
		t.Errorf("default = %q", c.WoodhouseClientId)
	}
	if got := h.list()[exampleID].WoodhouseClientId; got != exampleID {
		t.Errorf("listed as %q", got)
	}
	if got := h.pair.revokedIDs(); len(got) != 0 {
		t.Errorf("revoked %v for a plain install", got)
	}

	// Two installed clients cannot share one.
	_, err := h.svc.Install(bg, &clientsapi.InstallRequest{ClientId: "woodhouse-wide", WoodhouseClientId: exampleID, AcceptPermissions: true})
	wantCode(t, err, codes.FailedPrecondition)

	for _, bad := range []string{"has space", "../x", "-lead", strings.Repeat("a", 65), "caf\u00e9"} {
		_, err := h.svc.Install(bg, &clientsapi.InstallRequest{ClientId: "woodhouse-wide", WoodhouseClientId: bad, AcceptPermissions: true})
		wantCode(t, err, codes.InvalidArgument)
	}

	// A different id is used in the env and the saved state.
	c = h.install(&clientsapi.InstallRequest{ClientId: "woodhouse-wide", WoodhouseClientId: "Site_Wide.1"})
	if c.WoodhouseClientId != "Site_Wide.1" {
		t.Errorf("woodhouse client id = %q", c.WoodhouseClientId)
	}
	req := createBody(t, h, "woodhouse-wide")
	if req.Env[0] != "WOODHOUSE_CLIENT_ID=Site_Wide.1" {
		t.Errorf("env = %v", req.Env)
	}
	if !strings.HasSuffix(req.HostConfig.Mounts[1].Source, filepath.Join("clients", "woodhouse-wide")) {
		t.Errorf("mount = %+v", req.HostConfig.Mounts[1])
	}
	if m2 := h.newManager(); m2.installed("woodhouse-wide").WoodhouseClientID != "Site_Wide.1" {
		t.Error("woodhouse client id not saved")
	}
}

func TestOldStateDefaultsWoodhouseID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	old := `{"instance_id":"abc","serials":{},"clients":{"woodhouse-example":{"client_id":"woodhouse-example"}}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Clients[exampleID].WoodhouseClientID; got != exampleID {
		t.Errorf("woodhouse client id = %q", got)
	}
}

func TestRevokeFailureAbortsAdoption(t *testing.T) {
	h := ready(t)
	h.pair.setPaired(exampleID, true)
	h.pair.revokeFn = func(string) error { return os.ErrPermission }
	_, err := h.svc.Install(bg, &clientsapi.InstallRequest{ClientId: exampleID, WoodhouseClientId: exampleID, AcceptPermissions: true})
	wantCode(t, err, codes.Internal)
	if len(h.list()) != 0 {
		t.Error("client installed despite the failed revoke")
	}
}

func TestReinstallAfterKeep(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	h.settle()
	h.pair.setPaired(exampleID, true)

	if _, err := h.svc.Uninstall(bg, &clientsapi.UninstallRequest{ClientId: exampleID, Data: clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_KEEP}); err != nil {
		t.Fatal(err)
	}
	// A plain reinstall picks the kept client up: not refused, not taken
	// over, and no token because it is still paired.
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	h.settle()
	if got := h.pair.revokedIDs(); len(got) != 0 {
		t.Errorf("revoked %v on reinstall", got)
	}
	h.m.ReconcileAll(bg)
	if tok, err := readToken(t, h, exampleID); err == nil && tok != "" {
		t.Errorf("token issued for a resumed client")
	}

	// Once deleted, the client is no longer kept: a paired record of that
	// id is someone else's again.
	if _, err := h.svc.Uninstall(bg, &clientsapi.UninstallRequest{ClientId: exampleID, Data: clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_DELETE}); err != nil {
		t.Fatal(err)
	}
	h.pair.setPaired(exampleID, true)
	_, err := h.svc.Install(bg, &clientsapi.InstallRequest{ClientId: exampleID, AcceptPermissions: true})
	wantCode(t, err, codes.AlreadyExists)
}
