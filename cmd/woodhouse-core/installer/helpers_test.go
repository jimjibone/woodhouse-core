package installer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/config"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/installer/engine"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/pairtoken"
	wcat "github.com/woodhouseio/woodhouse-sign/catalogue"
	"github.com/woodhouseio/woodhouse-sign/sign"
)

// --- A fake engine.

type fakeContainer struct {
	id    string
	name  string
	req   engine.CreateRequest
	state string
}

type fakeNetwork struct {
	labels   map[string]string
	internal bool
}

type fakeEngine struct {
	mu         sync.Mutex
	images     map[string]bool
	arch       string // Architecture of pulled images.
	badDigests bool   // Pulled images report no matching digest.
	pullErr    error
	pullGate   chan struct{}      // If set, PullImage blocks until it is closed.
	pullEvents []engine.PullEvent // Replayed by PullImage before it waits.
	pullBefore func(i int)        // If set, called before replaying event i.
	containers []*fakeContainer
	volumes    map[string]map[string]string
	networks   map[string]fakeNetwork
	calls      []string
	nextID     int
	logs       []engine.LogLine
	pingErr    error

	// Data volumes, as the tar the archive API moves in and out.
	volData  map[string][]byte
	volSizes map[string]int64 // What VolumeSize reports; absent means unknown.
	// archiveSize, if set, makes CopyFrom return that many bytes.
	archiveSize int64
	copyFromErr error
	copyToErr   error
	restarts    map[string]int  // Restart count by container name; others report 2.
	exitOnStart map[string]bool // Images whose containers exit as soon as they start.
	onStart     func(c *fakeContainer)
	onStop      func(c *fakeContainer)
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{
		images: map[string]bool{}, arch: "amd64", volumes: map[string]map[string]string{}, networks: map[string]fakeNetwork{},
		volData: map[string][]byte{}, volSizes: map[string]int64{}, restarts: map[string]int{}, exitOnStart: map[string]bool{},
	}
}

func (f *fakeEngine) record(format string, args ...any) {
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
}

// callsWith returns the recorded calls that start with prefix.
func (f *fakeEngine) callsWith(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeEngine) clearCalls() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
}

func (f *fakeEngine) find(id string) *fakeContainer {
	for _, c := range f.containers {
		if c.id == id || c.name == id {
			return c
		}
	}
	return nil
}

// byClient returns the containers labelled for a client.
func (f *fakeEngine) byClient(clientID string) []*fakeContainer {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*fakeContainer
	for _, c := range f.containers {
		if c.req.Labels[labelClient] == clientID {
			out = append(out, c)
		}
	}
	return out
}

// add puts a container straight into the engine.
func (f *fakeEngine) add(name string, labels map[string]string, state string) *fakeContainer {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	c := &fakeContainer{id: fmt.Sprintf("id%d", f.nextID), name: name, req: engine.CreateRequest{Labels: labels}, state: state}
	f.containers = append(f.containers, c)
	return c
}

func (f *fakeEngine) Ping(ctx context.Context) error { return f.pingErr }

func (f *fakeEngine) PullImage(ctx context.Context, ref string, progress func(engine.PullEvent)) error {
	f.mu.Lock()
	f.record("pull %s", ref)
	gate := f.pullGate
	events := append([]engine.PullEvent(nil), f.pullEvents...)
	before := f.pullBefore
	f.mu.Unlock()
	for i, ev := range events {
		if before != nil {
			before(i)
		}
		if progress != nil {
			progress(ev)
		}
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pullErr != nil {
		return f.pullErr
	}
	f.images[ref] = true
	return nil
}

// gatePulls makes pulls block until the returned function is called.
func (f *fakeEngine) gatePulls() (release func()) {
	gate := make(chan struct{})
	f.mu.Lock()
	f.pullGate = gate
	f.mu.Unlock()
	return func() { close(gate) }
}

func (f *fakeEngine) InspectImage(ctx context.Context, ref string) (engine.ImageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.images[ref] {
		return engine.ImageInfo{}, fmt.Errorf("image: %w", engine.ErrNotFound)
	}
	digests := []string{ref}
	if f.badDigests {
		digests = []string{"example.com/other@sha256:" + strings.Repeat("0", 64)}
	}
	return engine.ImageInfo{ID: "img", RepoDigests: digests, Architecture: f.arch}, nil
}

func (f *fakeEngine) CreateContainer(ctx context.Context, name string, req engine.CreateRequest) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("create %s", name)
	if f.find(name) != nil {
		return "", fmt.Errorf("name %s is in use", name)
	}
	f.nextID++
	c := &fakeContainer{id: fmt.Sprintf("id%d", f.nextID), name: name, req: req, state: "created"}
	f.containers = append(f.containers, c)
	return c.id, nil
}

func (f *fakeEngine) StartContainer(ctx context.Context, id string) error {
	f.mu.Lock()
	f.record("start %s", id)
	c := f.find(id)
	if c == nil {
		f.mu.Unlock()
		return engine.ErrNotFound
	}
	c.state = "running"
	if f.exitOnStart[c.req.Image] {
		c.state = "exited"
	}
	hook := f.onStart
	f.mu.Unlock()
	if hook != nil {
		hook(c)
	}
	return nil
}

func (f *fakeEngine) StopContainer(ctx context.Context, id string, timeout int) error {
	f.mu.Lock()
	f.record("stop %s", id)
	c := f.find(id)
	if c == nil {
		f.mu.Unlock()
		return engine.ErrNotFound
	}
	c.state = "exited"
	hook := f.onStop
	f.mu.Unlock()
	if hook != nil {
		hook(c)
	}
	return nil
}

func (f *fakeEngine) RestartContainer(ctx context.Context, id string, timeout int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("restart %s", id)
	c := f.find(id)
	if c == nil {
		return engine.ErrNotFound
	}
	c.state = "running"
	return nil
}

func (f *fakeEngine) RemoveContainer(ctx context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("remove %s", id)
	for i, c := range f.containers {
		if c.id == id {
			f.containers = append(f.containers[:i], f.containers[i+1:]...)
			return nil
		}
	}
	return engine.ErrNotFound
}

func (f *fakeEngine) InspectContainer(ctx context.Context, id string) (engine.ContainerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.find(id)
	if c == nil {
		return engine.ContainerInfo{}, engine.ErrNotFound
	}
	restarts := 2
	if n, ok := f.restarts[c.name]; ok {
		restarts = n
	}
	return engine.ContainerInfo{ID: c.id, Name: c.name, Labels: c.req.Labels, Status: c.state, ExitCode: 3, StartedAtMs: 1000, RestartCount: restarts}, nil
}

func matchLabels(have map[string]string, want []string) bool {
	for _, w := range want {
		key, value, hasValue := strings.Cut(w, "=")
		got, ok := have[key]
		if !ok || (hasValue && got != value) {
			return false
		}
	}
	return true
}

func (f *fakeEngine) ListContainers(ctx context.Context, labels []string) ([]engine.ContainerSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []engine.ContainerSummary
	for _, c := range f.containers {
		if matchLabels(c.req.Labels, labels) {
			out = append(out, engine.ContainerSummary{ID: c.id, Names: []string{"/" + c.name}, Labels: c.req.Labels, State: c.state})
		}
	}
	return out, nil
}

func (f *fakeEngine) Logs(ctx context.Context, id string, opts engine.LogOptions, fn func(engine.LogLine) error) error {
	f.mu.Lock()
	f.record("logs %s tail=%d follow=%t ts=%t", id, opts.Tail, opts.Follow, opts.Timestamps)
	lines := append([]engine.LogLine(nil), f.logs...)
	f.mu.Unlock()
	for _, l := range lines {
		if err := fn(l); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeEngine) CreateVolume(ctx context.Context, name string, labels map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("volume-create %s", name)
	// Creating a volume that exists changes nothing, as in the engines.
	if _, ok := f.volumes[name]; !ok {
		delete(f.volData, name)
	}
	f.volumes[name] = labels
	return nil
}

func (f *fakeEngine) RemoveVolume(ctx context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("volume-remove %s", name)
	if _, ok := f.volumes[name]; !ok {
		return engine.ErrNotFound
	}
	delete(f.volumes, name)
	delete(f.volData, name)
	return nil
}

func (f *fakeEngine) ListVolumes(ctx context.Context, labels []string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for name, l := range f.volumes {
		if matchLabels(l, labels) {
			out = append(out, name)
		}
	}
	return out, nil
}

func (f *fakeEngine) VolumeSize(ctx context.Context, name string) (int64, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.volSizes[name]
	return n, ok, nil
}

func (f *fakeEngine) CreateNetwork(ctx context.Context, name string, labels map[string]string, internal bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("network-create %s", name)
	if _, ok := f.networks[name]; ok {
		return fmt.Errorf("network %s exists", name)
	}
	f.networks[name] = fakeNetwork{labels: labels, internal: internal}
	return nil
}

// RemoveNetwork refuses a network with containers on it, as the engines do
// for running ones.
func (f *fakeEngine) RemoveNetwork(ctx context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("network-remove %s", name)
	if _, ok := f.networks[name]; !ok {
		return engine.ErrNotFound
	}
	for _, c := range f.containers {
		if n := c.req.NetworkingConfig; n != nil {
			if _, on := n.EndpointsConfig[name]; on {
				return fmt.Errorf("network %s is in use by %s", name, c.name)
			}
		}
	}
	delete(f.networks, name)
	return nil
}

func (f *fakeEngine) ListNetworks(ctx context.Context, labels []string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for name, n := range f.networks {
		if matchLabels(n.labels, labels) {
			out = append(out, name)
		}
	}
	return out, nil
}

// dataVolume is the volume a container mounts at /data.
func (f *fakeEngine) dataVolume(c *fakeContainer) string {
	for _, m := range c.req.HostConfig.Mounts {
		if m.Target == dataMount {
			return m.Source
		}
	}
	return ""
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func (f *fakeEngine) CopyFrom(ctx context.Context, id, path string) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("copy-from %s %s", id, path)
	c := f.find(id)
	if c == nil {
		return nil, engine.ErrNotFound
	}
	if f.copyFromErr != nil {
		return nil, f.copyFromErr
	}
	if f.archiveSize > 0 {
		return io.NopCloser(io.LimitReader(zeroReader{}, f.archiveSize)), nil
	}
	return io.NopCloser(bytes.NewReader(f.volData[f.dataVolume(c)])), nil
}

func (f *fakeEngine) CopyTo(ctx context.Context, id, path string, tar io.Reader) error {
	body, err := io.ReadAll(tar)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("copy-to %s %s", id, path)
	c := f.find(id)
	if c == nil {
		return engine.ErrNotFound
	}
	if err != nil {
		return err
	}
	if f.copyToErr != nil {
		return f.copyToErr
	}
	f.volData[f.dataVolume(c)] = body
	return nil
}

// --- The harness: a manager, a fake engine and a catalogue server.

var testNow = time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)

func digest(c byte) string { return "sha256:" + strings.Repeat(string(c), 64) }

const (
	exampleID = "woodhouse-example"
	serialID  = "woodhouse-serial"
)

const exampleSchema = `{"type":"object","properties":{"count":{"type":"integer","minimum":1},"email":{"type":"string","format":"email"}},"additionalProperties":false}`

func testManifest(id, network, coreAPI string, devices ...wcat.Device) wcat.ClientManifest {
	return wcat.ClientManifest{
		ID: id, Name: "Example " + id, Kind: wcat.KindBridge, Description: "A test client",
		CoreAPI:     coreAPI,
		Permissions: wcat.Permissions{Network: network, Devices: devices},
		Config:      []byte(exampleSchema),
	}
}

func version(id, v string, digestChar byte, manifest wcat.ClientManifest) wcat.ClientVersion {
	return wcat.ClientVersion{
		Version: v, Image: "example.com/woodhouse/" + id + "@" + digest(digestChar),
		Published: testNow.Add(-time.Hour), Manifest: manifest,
	}
}

// layer is a catalogue layer whose digest is c repeated.
func layer(c byte, size int64) wcat.ImageLayer {
	return wcat.ImageLayer{Digest: digest(c), Size: size}
}

// withLayers adds layers for a platform to every version in idx.
func withLayers(idx *wcat.Index, platform string, layers ...wcat.ImageLayer) *wcat.Index {
	for i := range idx.Clients {
		for j := range idx.Clients[i].Versions {
			v := &idx.Clients[i].Versions[j]
			if v.Layers == nil {
				v.Layers = map[string][]wcat.ImageLayer{}
			}
			v.Layers[platform] = layers
		}
	}
	return idx
}

// testIndex has:
//
//	woodhouse-example: 0.9.0 (revoked), 1.0.0, 1.1.0-rc.1, 2.0.0 (needs core API 3)
//	woodhouse-serial:  1.0.0-rc.1 only, host network, one serial device
//	woodhouse-wide:    1.0.0 only, "none" network
func testIndex(serial uint64) *wcat.Index {
	compatible := ">=2.0 <3"
	serialManifest := testManifest(serialID, wcat.NetworkHost, compatible, wcat.Device{Kind: wcat.DeviceSerial, Description: "Radio"})
	return &wcat.Index{
		Schema: wcat.SchemaVersion, Channel: "beta", Serial: serial,
		Issued: testNow.Add(-time.Hour), Expires: testNow.Add(24 * time.Hour),
		Clients: []wcat.Client{
			{ID: exampleID, Versions: []wcat.ClientVersion{
				version(exampleID, "0.9.0", 'a', testManifest(exampleID, wcat.NetworkOutbound, compatible)),
				version(exampleID, "1.0.0", 'b', testManifest(exampleID, wcat.NetworkOutbound, compatible)),
				version(exampleID, "1.1.0-rc.1", 'c', testManifest(exampleID, wcat.NetworkOutbound, compatible)),
				version(exampleID, "2.0.0", 'd', testManifest(exampleID, wcat.NetworkOutbound, ">=3")),
			}},
			{ID: serialID, Versions: []wcat.ClientVersion{version(serialID, "1.0.0-rc.1", 'e', serialManifest)}},
			{ID: "woodhouse-wide", Versions: []wcat.ClientVersion{
				version("woodhouse-wide", "1.0.0", 'f', testManifest("woodhouse-wide", wcat.NetworkNone, compatible)),
			}},
		},
		Revoked: []wcat.Revocation{{Image: "example.com/woodhouse/" + exampleID + "@" + digest('a'), Reason: "test"}},
	}
}

// fakeServer accepts connections on the listeners it is given and closes
// them again.
type fakeServer struct {
	mu        sync.Mutex
	listeners []net.Listener
	accepted  int
}

func (f *fakeServer) Serve(ln net.Listener) error {
	f.mu.Lock()
	f.listeners = append(f.listeners, ln)
	f.mu.Unlock()
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		f.mu.Lock()
		f.accepted++
		f.mu.Unlock()
		c.Close()
	}
}

func (f *fakeServer) served() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.listeners)
}

// fakePairing records calls and reports the clients in paired.
type fakePairing struct {
	mu       sync.Mutex
	online   map[string]bool
	paired   map[string]bool
	revoked  []string
	deleted  []string
	revokeFn func(id string) error
}

func newFakePairing() *fakePairing {
	return &fakePairing{paired: map[string]bool{}, online: map[string]bool{}}
}

func (f *fakePairing) IsOnline(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.online[id]
}

func (f *fakePairing) setOnline(id string, online bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.online[id] = online
}

func (f *fakePairing) IsPaired(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.paired[id]
}

func (f *fakePairing) setPaired(id string, paired bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paired[id] = paired
}

func (f *fakePairing) Revoke(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revoked = append(f.revoked, id)
	f.paired[id] = false
	if f.revokeFn != nil {
		return f.revokeFn(id)
	}
	return nil
}

func (f *fakePairing) RevokeAndDelete(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, id)
	f.paired[id] = false
	return nil
}

func (f *fakePairing) deletedIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

func (f *fakePairing) revokedIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.revoked...)
}

type harness struct {
	t     *testing.T
	dir   string
	run   string // Short, as socket paths are limited.
	fsrv  *fakeServer
	pair  *fakePairing
	toks  *pairtoken.Store
	m     *Manager
	svc   *Service
	eng   *fakeEngine
	info  engine.Info
	priv  *sign.PrivateKey
	pub   *sign.PublicKey
	srv   *httptest.Server
	cfg   config.InstallerConfig
	clock *fakeClock
	mu    sync.Mutex
	body  []byte
	sig   []byte
	fail  int // Status served instead of the catalogue, if not zero.

	updates func(*config.InstallerUpdatesConfig) // Adjusts the update config.
	hold    HoldSource                           // Nil: no agent.
	window  func() config.UpdateWindow           // Nil: the fixed window of the config.
	notes   *fakeNotifier
	serial  uint64
	revoked []string // Revoked images, for publish.
}

// fakeNotifier collects the installer's notices.
type fakeNotifier struct {
	mu      sync.Mutex
	notices []Notice
}

func (f *fakeNotifier) Notify(n Notice) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notices = append(f.notices, n)
}

func (f *fakeNotifier) all() []Notice {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Notice(nil), f.notices...)
}

type harnessOption func(*harness)

func withInfo(info engine.Info) harnessOption { return func(h *harness) { h.info = info } }

// withUpdates adjusts the update config before the manager is made.
func withUpdates(f func(*config.InstallerUpdatesConfig)) harnessOption {
	return func(h *harness) { h.updates = f }
}

// withHold gives the manager an OS agent to ask.
func withHold(src HoldSource) harnessOption { return func(h *harness) { h.hold = src } }

// withWindow gives the manager a live update window.
func withWindow(f func() config.UpdateWindow) harnessOption {
	return func(h *harness) { h.window = f }
}

func newHarness(t *testing.T, opts ...harnessOption) *harness {
	t.Helper()
	pubText, privText, err := sign.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{
		t: t, dir: t.TempDir(), eng: newFakeEngine(),
		info:  engine.Info{Kind: engine.KindPodman, Version: "5.4.0", Arch: "amd64", Rootless: true, SocketPath: "/run/example.sock"},
		clock: &fakeClock{t: testNow}, notes: &fakeNotifier{},
	}
	if h.pub, err = sign.ParsePublicKey(pubText); err != nil {
		t.Fatal(err)
	}
	if h.priv, err = sign.ParsePrivateKey(privText); err != nil {
		t.Fatal(err)
	}
	for _, opt := range opts {
		opt(h)
	}
	h.serve(testIndex(1))
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.fail != 0 {
			http.Error(w, "nope", h.fail)
			return
		}
		switch r.URL.Path {
		case "/channels/beta/index.json":
			w.Write(h.body)
		case "/channels/beta/index.json.sig":
			w.Write(h.sig)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(h.srv.Close)

	// t.TempDir is too long for a unix socket on macOS.
	h.run, err = os.MkdirTemp("/tmp", "whi")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(h.run) })
	h.fsrv = &fakeServer{}
	h.pair = newFakePairing()
	h.toks = pairtoken.NewWithClock(h.clock.now)

	h.cfg = config.InstallerConfig{
		RuntimeDir: h.run,
		Enabled:    true, Channel: "beta", CatalogueURL: h.srv.URL + "/channels/{channel}/index.json",
	}
	if h.updates != nil {
		h.updates(&h.cfg.Updates)
	}
	if err := h.cfg.Verify(); err != nil {
		t.Fatal(err)
	}
	h.m = h.newManager()
	h.svc = NewService(h.m)
	return h
}

// fakeClock is read by the manager's goroutines while a test moves it.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// newManager makes a manager over the harness's directory, engine and clock,
// as a restarted core would.
func (h *harness) newManager() *Manager {
	h.t.Helper()
	m, err := New(Options{
		ConfigDir: h.dir, Config: h.cfg, Keys: []*sign.PublicKey{h.pub},
		Server: h.fsrv, Tokens: h.toks, Pairing: h.pair,
		Opener: func(ctx context.Context, configured string) (engine.Engine, engine.Info, error) {
			return h.eng, h.info, nil
		},
		Now:      h.clock.now,
		Notifier: h.notes, Location: time.UTC, Hold: h.hold, Window: h.window,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(m.Close)
	return m
}

// serve signs idx with the harness key and serves it.
func (h *harness) serve(idx *wcat.Index) {
	h.t.Helper()
	h.serveWith(h.priv, idx)
}

func (h *harness) serveWith(priv *sign.PrivateKey, idx *wcat.Index) {
	h.t.Helper()
	body, sig, err := wcat.SignIndex(priv, idx)
	if err != nil {
		h.t.Fatal(err)
	}
	h.mu.Lock()
	h.body, h.sig = body, sig
	h.mu.Unlock()
}

func (h *harness) refresh() error { return h.m.cat.Refresh(context.Background()) }

// settle waits for background reconciles.
func (h *harness) settle() { h.m.wg.Wait() }
