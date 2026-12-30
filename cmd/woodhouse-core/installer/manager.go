// Package installer installs official woodhouse clients (bridges and
// reactors) as sandboxed containers, using rootless podman or Docker, from an
// ML-DSA signed catalogue. The Manager keeps a desired state on disk and
// reconciles the engine's containers towards it; Service is the gRPC front.
package installer

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jimjibone/log"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/config"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/installer/engine"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/pairtoken"
	wcat "github.com/woodhouseio/woodhouse-sign/catalogue"
	"github.com/woodhouseio/woodhouse-sign/sign"
)

// CoreAPIVersion is the client API version this core serves, matched against
// each client's core_api constraint. Bump it with the client API.
const CoreAPIVersion = "2.1.0"

const (
	// watchHeartbeat is how long WatchInstalled is quiet before it sends a
	// heartbeat.
	watchHeartbeat = 5 * time.Second
	// watchProgress is the least time between WatchInstalled messages while
	// a client is pulling, as progress changes with every engine event.
	watchProgress = 500 * time.Millisecond
)

// stopTimeout is how long a container gets to stop before it is killed.
const stopTimeoutSeconds = 10

// Opener connects to a container engine. configured is the socket the admin
// set, or empty to look for one.
type Opener func(ctx context.Context, configured string) (engine.Engine, engine.Info, error)

// Options configure a Manager.
type Options struct {
	// ConfigDir is core's config directory; the installer keeps its files
	// in the installer directory inside it.
	ConfigDir string
	Config    config.InstallerConfig
	// Server serves each client's socket; it is the same server as the TCP
	// API, so it has the same credentials, interceptors and services.
	Server Server
	// Tokens are the install tokens shared with the pairing service.
	Tokens *pairtoken.Store
	// Pairing reports and ends clients' credentials.
	Pairing Pairing
	// Keys are the trusted catalogue keys.
	Keys []*sign.PublicKey
	// Firewall applies the client firewall rules (the woodhouse-os agent).
	// Nil on a self-managed core, which only reports the rules.
	Firewall FirewallApplier
	Opener   Opener
	HTTP     *http.Client
	Now      func() time.Time
	// Notifier raises admin notifications (an update needs approval, was
	// applied or was rolled back). Nil means none are raised.
	Notifier Notifier
	// Location is the time zone of the fixed window from Config.Updates,
	// used when Window is nil. Nil means the host's local zone.
	Location *time.Location
	// Window is where the update window comes from, read whenever it is
	// needed, so a change applies without a restart. Nil means the fixed
	// window of Config.Updates.
	Window func() config.UpdateWindow
	// Hold reports whether the OS asks clients to wait (the woodhouse-os
	// agent). Nil on a self-managed core: nothing is ever held.
	Hold HoldSource
}

// Manager holds the desired state and reconciles containers to it.
type Manager struct {
	cfg         config.InstallerConfig
	instanceID  string
	runtimeDir  string
	server      Server
	tokens      *pairtoken.Store
	pairing     Pairing
	memoryLimit int64
	pidsLimit   int64
	statePath   string
	opener      Opener
	now         func() time.Time
	cat         *Catalogue

	bg     context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup // Async reconciles.

	// mu guards state and status. It is never held across engine calls.
	mu     sync.Mutex
	state  State
	status map[string]*clientStatus
	// pulls are the image pulls in flight, by image ref.
	pulls map[string]*pull
	// rtMu guards listeners and closed. It is never held across engine calls.
	rtMu      sync.Mutex
	listeners map[string]*clientListener // By catalogue id.
	closed    bool
	serveWG   sync.WaitGroup // The listeners being served.
	// stallTimeout is how long a pull may go without progress.
	stallTimeout time.Duration

	// engMu guards the engine connection.
	engMu  sync.Mutex
	eng    engine.Engine
	info   engine.Info
	engErr string

	// changeMu guards changeCh. It is a leaf lock: nothing is taken while
	// it is held, so changed may be called with any other lock held.
	changeMu sync.Mutex
	// changeCh is closed and replaced by each change to what ListInstalled
	// would report; see changed.
	changeCh chan struct{}
	// watchHeartbeat is how long WatchInstalled is quiet before it sends a
	// heartbeat; watchProgress is the least time between its messages while
	// a client is pulling.
	watchHeartbeat time.Duration
	watchProgress  time.Duration

	// firewall applies the rules; nil on a self-managed core. fw is its
	// state (guarded by mu); fwKick wakes the firewall loop.
	firewall FirewallApplier
	fw       firewallState
	fwKick   chan struct{}

	// reconcileMu serialises reconciles and the RPCs that change containers.
	reconcileMu sync.Mutex

	// Updates; see update.go.
	upd         updateOptions
	snapshotDir string
	notifier    Notifier
	loc         *time.Location
	windowFn    func() config.UpdateWindow
	gate        gate
	// osUntil is when the hold after an accepted OS install ends (guarded
	// by mu); see BeginOSInstall.
	osUntil time.Time
	// running are the clients an update goroutine is driving; updPulls are
	// the image pulls of updates, by client id. Both are guarded by mu.
	running  map[string]bool
	updPulls map[string]*pull
	// stepHook, if set, is called before each update step and aborts the
	// update if it fails, leaving the saved state as a crash would. For
	// tests.
	stepHook func(clientID, step string) error
	// freeSpace reports the bytes free where snapshots are kept.
	freeSpace func(dir string) (uint64, error)
}

// clientStatus is what is only known in memory.
type clientStatus struct {
	// pulling and err are of the client's own container.
	pulling bool
	err     string
	// companions are by companion id.
	companions map[string]companionStatus
}

type companionStatus struct {
	pulling bool
	err     string
}

// message is the error reported for the client: its own and its companions'.
func (s clientStatus) message() string {
	var parts []string
	if s.err != "" {
		parts = append(parts, s.err)
	}
	for _, id := range slices.Sorted(maps.Keys(s.companions)) {
		if e := s.companions[id].err; e != "" {
			parts = append(parts, "companion "+id+": "+e)
		}
	}
	return strings.Join(parts, "; ")
}

// New loads the desired state and the cached catalogue. It does no network
// or engine work; see Run.
func New(opts Options) (*Manager, error) {
	if opts.Server == nil || opts.Tokens == nil || opts.Pairing == nil {
		return nil, errors.New("installer needs a server, install tokens and pairing")
	}
	dir := filepath.Join(opts.ConfigDir, "installer")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create installer dir: %w", err)
	}
	runtimeDir := resolveRuntimeDir(opts.Config.RuntimeDir, os.Getenv("XDG_RUNTIME_DIR"), os.Getenv("RUNTIME_DIRECTORY"), dir)
	if err := checkSocketPath(runtimeDir, maxClientIDLen); err != nil {
		return nil, err
	}
	if err := prepareRuntimeDir(runtimeDir); err != nil {
		return nil, fmt.Errorf("create runtime dir: %w", err)
	}
	statePath := filepath.Join(dir, "state.json")
	state, err := loadState(statePath)
	if err != nil {
		return nil, err
	}
	m := &Manager{
		cfg:          opts.Config,
		instanceID:   state.InstanceID,
		runtimeDir:   runtimeDir,
		server:       opts.Server,
		tokens:       opts.Tokens,
		pairing:      opts.Pairing,
		listeners:    map[string]*clientListener{},
		memoryLimit:  opts.Config.MemoryBytes(),
		pidsLimit:    opts.Config.PidsLimit,
		statePath:    statePath,
		opener:       opts.Opener,
		now:          opts.Now,
		state:        state,
		status:       map[string]*clientStatus{},
		stallTimeout: pullStallTimeout,
		pulls:        map[string]*pull{},

		upd:         newUpdateOptions(opts.Config.Updates),
		snapshotDir: filepath.Join(opts.ConfigDir, "client-snapshots"),
		notifier:    opts.Notifier,
		loc:         opts.Location,
		windowFn:    opts.Window,
		gate:        gate{src: opts.Hold, ttl: gateTTL},
		running:     map[string]bool{},
		updPulls:    map[string]*pull{},
		freeSpace:   freeSpace,

		firewall: opts.Firewall,
		fwKick:   make(chan struct{}, 1),

		changeCh:       make(chan struct{}),
		watchHeartbeat: watchHeartbeat,
		watchProgress:  watchProgress,
	}
	if m.now == nil {
		m.now = time.Now
	}
	if m.loc == nil {
		m.loc = time.Local
	}
	if m.opener == nil {
		m.opener = DefaultOpener
	}
	m.bg, m.cancel = context.WithCancel(context.Background())
	// Saves the instance id the first time.
	if err := saveState(statePath, m.state); err != nil {
		return nil, fmt.Errorf("save installer state: %w", err)
	}

	m.cat = NewCatalogue(CatalogueOptions{
		URL:       opts.Config.CatalogueURL,
		Channel:   opts.Config.Channel,
		Keys:      opts.Keys,
		CacheDir:  filepath.Join(dir, "catalogue"),
		HTTP:      opts.HTTP,
		Now:       m.now,
		MinSerial: m.highestSerial,
		Record:    m.recordSerial,
	})
	m.cat.LoadCache()
	return m, nil
}

// Close stops background work.
func (m *Manager) Close() {
	m.cancel()
	m.wg.Wait()
	m.closeListeners()
}

func (m *Manager) highestSerial() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state.Serials[m.cfg.Channel]
}

func (m *Manager) recordSerial(serial uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if serial <= m.state.Serials[m.cfg.Channel] {
		return
	}
	m.state.Serials[m.cfg.Channel] = serial
	if err := saveState(m.statePath, m.state); err != nil {
		log.Errorf("installer: failed to save state: %s", err)
	}
}

// saveLocked writes the state. The caller holds mu.
func (m *Manager) saveLocked() error {
	m.changed()
	m.firewallKick()
	return saveState(m.statePath, m.state)
}

// startListeners serves the sockets of the installed clients. It needs the
// server to have its services registered, so it is not done by New.
func (m *Manager) startListeners() {
	for _, c := range m.desired() {
		if err := m.ensureListener(c); err != nil {
			log.Warnf("installer: %s: %s", c.ClientID, err)
		}
	}
}

// Run serves the clients' sockets, refreshes the catalogue and reconciles on
// startup and on their intervals until ctx ends or the manager is closed.
// The server must have its services registered first.
func (m *Manager) Run(ctx context.Context) {
	m.startListeners()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(m.bg, cancel)()

	// An update or rollback that a restart interrupted carries on.
	m.resumeUpdates()

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		m.refreshLoop(ctx)
	}()
	go func() {
		defer wg.Done()
		m.updateLoop(ctx)
	}()
	go func() {
		defer wg.Done()
		m.firewallLoop(ctx)
	}()
	m.reconcileLoop(ctx)
	wg.Wait()
}

func (m *Manager) refreshLoop(ctx context.Context) {
	m.refreshCatalogue(ctx)
	ticker := time.NewTicker(m.cfg.RefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.refreshCatalogue(ctx)
		}
	}
}

func (m *Manager) refreshCatalogue(ctx context.Context) {
	if err := m.cat.Refresh(ctx); err != nil {
		if ctx.Err() == nil {
			log.Warnf("installer: catalogue refresh failed: %s", err)
		}
		return
	}
	m.checkUpdates(ctx)
}

func (m *Manager) reconcileLoop(ctx context.Context) {
	m.ReconcileAll(ctx)
	ticker := time.NewTicker(m.cfg.ReconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.ReconcileAll(ctx)
		}
	}
}

// --- Engine connection.

// connect finds an engine if none is connected.
func (m *Manager) connect(ctx context.Context) {
	m.engMu.Lock()
	defer m.engMu.Unlock()
	if m.eng != nil {
		return
	}
	// The configured socket always wins. Otherwise the engine the clients
	// were installed on is the only one tried. m.mu is never held while
	// calling engine(), connect or dropEngine, so it nests inside engMu.
	socket, pinned := m.cfg.ContainerSocket, false
	if socket == "" {
		m.mu.Lock()
		socket = m.state.EngineSocket
		m.mu.Unlock()
		pinned = socket != ""
	}
	eng, info, err := m.opener(ctx, socket)
	if err != nil {
		if pinned {
			err = fmt.Errorf("the installed clients run on the container engine at %s, which does not answer (%w); core will not move them to another engine; to move them, set installer.container-socket in core's config", socket, err)
		}
		if m.engErr != err.Error() {
			log.Warnf("installer: no container engine: %s", err)
		}
		m.engErr = err.Error()
		return
	}
	log.Infof("installer: using %s %s at %s (rootless: %t)", info.Kind, info.Version, info.SocketPath, info.Rootless)
	m.eng, m.info, m.engErr = eng, info, ""
	m.pinEngine(info.SocketPath)
	m.changed()
}

// pinEngine records the engine's socket when clients or kept data live on
// it. It covers state from before pinning and a changed configured socket.
func (m *Manager) pinEngine(socket string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.state.Clients) == 0 && len(m.state.Kept) == 0 {
		return
	}
	if m.state.EngineSocket == socket {
		return
	}
	prev := m.state.EngineSocket
	m.state.EngineSocket = socket
	if err := m.saveLocked(); err != nil {
		m.state.EngineSocket = prev
		log.Warnf("installer: save engine socket: %s", err)
	}
}

// engine returns the connected engine, or nil.
func (m *Manager) engine() (engine.Engine, engine.Info, string) {
	m.engMu.Lock()
	defer m.engMu.Unlock()
	return m.eng, m.info, m.engErr
}

// dropEngine forgets a connection that stopped answering.
func (m *Manager) dropEngine(err error) {
	m.engMu.Lock()
	defer m.engMu.Unlock()
	m.eng = nil
	m.engErr = err.Error()
	m.changed()
}

// requireEngine returns a working engine, trying to find one if needed, or
// FailedPrecondition.
func (m *Manager) requireEngine(ctx context.Context) (engine.Engine, engine.Info, error) {
	eng, info, _ := m.engine()
	if eng == nil {
		m.connect(ctx)
		var msg string
		eng, info, msg = m.engine()
		if eng == nil {
			return nil, engine.Info{}, errNoEngine(msg)
		}
	}
	return eng, info, nil
}

// EngineStatus is what GetEngineStatus reports.
type EngineStatus struct {
	Info      engine.Info
	Available bool
	Error     string
	Warnings  []string
}

func (m *Manager) EngineStatus(ctx context.Context) EngineStatus {
	if eng, _, _ := m.engine(); eng == nil {
		m.connect(ctx)
	}
	eng, info, msg := m.engine()
	if eng == nil {
		return EngineStatus{Error: msg}
	}
	status := EngineStatus{Info: info, Available: true}
	if info.Kind == engine.KindDocker && !info.Rootless {
		status.Warnings = append(status.Warnings,
			"Docker runs as root: anyone who can install clients through core can get root on this host. Rootless podman or rootless Docker is recommended.")
	}
	return status
}

// --- Reconcile.

// desired returns a copy of the installed clients.
func (m *Manager) desired() map[string]*InstalledState {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]*InstalledState, len(m.state.Clients))
	for id, c := range m.state.Clients {
		out[id] = c.clone()
	}
	return out
}

func (m *Manager) installed(id string) *InstalledState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.state.Clients[id]; ok {
		return c.clone()
	}
	return nil
}

func (m *Manager) setPulling(id string, pulling bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statusLocked(id).pulling = pulling
}

func (m *Manager) setError(id string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.statusLocked(id)
	if err != nil {
		st.err = err.Error()
	} else {
		st.err = ""
	}
}

func (m *Manager) statusLocked(id string) *clientStatus {
	// Every caller changes the status, so it counts as a change.
	m.changed()
	st := m.status[id]
	if st == nil {
		st = &clientStatus{}
		m.status[id] = st
	}
	return st
}

func (m *Manager) statusOf(id string) clientStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st := m.status[id]; st != nil {
		out := *st
		out.companions = maps.Clone(st.companions)
		return out
	}
	return clientStatus{}
}

// ReconcileAll brings the engine in line with the desired state, and
// removes containers made here for clients that are no longer installed.
func (m *Manager) ReconcileAll(ctx context.Context) {
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()
	// Containers may have changed (a crash) without anything here knowing,
	// so every pass makes watchers look again.
	defer m.changed()

	if eng, _, _ := m.engine(); eng != nil {
		if err := eng.Ping(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Warnf("installer: container engine stopped answering: %s", err)
			m.dropEngine(err)
		}
	}
	m.connect(ctx)
	eng, info, _ := m.engine()
	if eng == nil {
		return
	}

	want := m.desired()
	for _, c := range want {
		if ctx.Err() != nil {
			return
		}
		m.reconcileClient(ctx, eng, info, c, false, "")
	}
	m.removeStrays(ctx, eng, want)
}

// reconcileOne reconciles one client. With restart, a running container is
// restarted.
func (m *Manager) reconcileOne(ctx context.Context, id string, restart bool) error {
	return m.reconcile(ctx, id, restart, "")
}

// reconcile is reconcileOne, or with only set, of that companion alone.
func (m *Manager) reconcile(ctx context.Context, id string, restart bool, only string) error {
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()
	return m.reconcileLocked(ctx, id, restart, only)
}

func (m *Manager) reconcileOneLocked(ctx context.Context, id string, restart bool) error {
	return m.reconcileLocked(ctx, id, restart, "")
}

func (m *Manager) reconcileLocked(ctx context.Context, id string, restart bool, only string) error {
	eng, info, err := m.requireEngine(ctx)
	if err != nil {
		return err
	}
	c := m.installed(id)
	if c == nil {
		return nil
	}
	return m.reconcileClient(ctx, eng, info, c, restart, only)
}

// reconcileAsync reconciles one client in the background, for changes that
// may pull an image.
func (m *Manager) reconcileAsync(id string) {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		_ = m.reconcileOne(m.bg, id, false)
	}()
}

// reconcileClient reconciles a client and its enabled companions, or with
// only set, that companion alone. Each succeeds or fails by itself: a
// companion that cannot be made does not hold back the client.
func (m *Manager) reconcileClient(ctx context.Context, eng engine.Engine, info engine.Info, c *InstalledState, restart bool, only string) error {
	// The reconcile may have started, stopped or recreated containers.
	defer m.changed()
	if c.Update.ownsContainer() {
		// The update owns the containers until it switches the state.
		if only != "" {
			return nil
		}
		err := m.reconcileRuntime(c)
		m.setError(c.ClientID, err)
		if err != nil && ctx.Err() == nil {
			log.Warnf("installer: %s: %s", c.ClientID, err)
		}
		return err
	}
	// A config that cannot be read fails the client below, and leaves the
	// companions as they are.
	companions, cerr := c.Manifest.EnabledCompanions(c.ConfigJSON)
	var netErr error
	if cerr == nil {
		var created bool
		created, netErr = m.prepareCompanions(ctx, eng, c, companions)
		if created {
			// The client's container was removed with the old network.
			only = ""
		}
	}

	var clientErr error
	var companionErrs []error
	client := func() {
		if only != "" {
			return
		}
		// The container mounts the runtime dir, so it comes first.
		waiting, err := false, m.reconcileRuntime(c)
		if err == nil {
			waiting, err = m.reconcileContainer(ctx, eng, info, c, m.clientSpec(c, info), restart)
		}
		if waiting {
			// The pull owns the status until it ends.
			return
		}
		if err == nil && cerr == nil && len(companions) == 0 {
			err = m.removeNetwork(ctx, eng, c.ClientID)
		}
		clientErr = errors.Join(netErr, err)
		m.mu.Lock()
		m.statusLocked(c.ClientID).pulling = m.pullingLocked(waiter{client: c.ClientID})
		m.mu.Unlock()
		m.setError(c.ClientID, clientErr)
		if clientErr != nil && ctx.Err() == nil {
			log.Warnf("installer: %s: %s", c.ClientID, clientErr)
		}
	}
	helpers := func() {
		for i := range companions {
			comp := &companions[i]
			if only != "" && only != comp.ID {
				continue
			}
			waiting, err := m.reconcileContainer(ctx, eng, info, c, m.companionSpec(c, comp, info), restart)
			if waiting {
				continue
			}
			m.setCompanionStatus(c.ClientID, comp.ID, err)
			if err != nil {
				companionErrs = append(companionErrs, fmt.Errorf("companion %s: %w", comp.ID, err))
				if ctx.Err() == nil {
					log.Warnf("installer: %s: companion %s: %s", c.ClientID, comp.ID, err)
				}
			}
		}
	}
	// Companions start after their client, which they talk to, and stop
	// before it.
	if c.DesiredRunning {
		client()
		helpers()
	} else {
		helpers()
		client()
	}
	return errors.Join(append([]error{clientErr}, companionErrs...)...)
}

// pullingLocked reports whether a pull is in flight for the container. The
// caller holds mu.
func (m *Manager) pullingLocked(w waiter) bool {
	for _, p := range m.pulls {
		if p.waiting[w] {
			return true
		}
	}
	return false
}

// setPullingLocked records whether the container is waiting for a pull. The
// caller holds mu.
func (m *Manager) setPullingLocked(w waiter, pulling bool) {
	st := m.statusLocked(w.client)
	if w.companion == "" {
		st.pulling = pulling
		return
	}
	cs := st.companions[w.companion]
	cs.pulling = pulling
	if st.companions == nil {
		st.companions = map[string]companionStatus{}
	}
	st.companions[w.companion] = cs
}

// startPull makes the container wait for the image, pulling it in the
// background if no pull of it is in flight. It never holds reconcileMu.
func (m *Manager) startPull(eng engine.Engine, w waiter, ref string, layers []wcat.ImageLayer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setPullingLocked(w, true)
	if p, ok := m.pulls[ref]; ok {
		p.waiting[w] = true
		return
	}
	if m.bg.Err() != nil {
		m.setPullingLocked(w, false)
		return
	}
	ctx, cancel := context.WithCancel(m.bg)
	p := &pull{
		waiting: map[waiter]bool{w: true},
		cancel:  cancel,
		prog:    newPullProgress(layers),
	}
	p.stall = time.AfterFunc(m.stallTimeout, func() {
		m.mu.Lock()
		if m.pulls[ref] == p {
			p.stalled = true
		}
		m.mu.Unlock()
		cancel()
	})
	m.pulls[ref] = p
	m.wg.Add(1)
	go m.pull(ctx, eng, ref, p)
}

// pullEvent records a progress event of a pull.
func (m *Manager) pullEvent(ref string, p *pull, ev engine.PullEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pulls[ref] != p {
		return
	}
	if p.prog.add(ev, m.now()) {
		p.stall.Reset(m.stallTimeout)
		m.changed()
	}
}

// wantsLocked reports whether the waiting container still runs ref. The
// caller holds mu.
func (m *Manager) wantsLocked(w waiter, ref string) bool {
	c, ok := m.state.Clients[w.client]
	if !ok {
		return false
	}
	if w.companion == "" {
		return c.Image == ref
	}
	comp := enabledCompanion(c, w.companion)
	return comp != nil && comp.Image == ref
}

// pull pulls an image, then reconciles or fails the containers waiting for
// it.
func (m *Manager) pull(ctx context.Context, eng engine.Engine, ref string, p *pull) {
	defer m.wg.Done()
	err := eng.PullImage(ctx, ref, func(ev engine.PullEvent) { m.pullEvent(ref, p, ev) })
	p.stall.Stop()
	p.cancel()

	m.mu.Lock()
	delete(m.pulls, ref)
	if p.stalled && err != nil {
		err = fmt.Errorf("pull stalled: no progress for %s", m.stallTimeout)
	}
	var wanted []waiter
	for w := range p.waiting {
		if !m.wantsLocked(w, ref) {
			continue
		}
		wanted = append(wanted, w)
		m.setPullingLocked(w, m.pullingLocked(w))
		if err == nil {
			continue
		}
		st := m.statusLocked(w.client)
		if w.companion == "" {
			st.err = err.Error()
			continue
		}
		cs := st.companions[w.companion]
		cs.err = err.Error()
		st.companions[w.companion] = cs
	}
	m.mu.Unlock()

	if err != nil {
		if m.bg.Err() == nil {
			log.Warnf("installer: pull %s: %s", ref, err)
		}
		return
	}
	// A client's reconcile covers its companions. A companion's pull must
	// not touch the client, or its error would be lost.
	for _, w := range wanted {
		_ = m.reconcile(m.bg, w.client, false, w.companion)
	}
}

func isUp(state string) bool { return state == "running" || state == "restarting" }

// isStartable reports whether the engine will start a container in this
// state. Other states (stopping, removing, paused, podman's "unknown" while
// the container is locked) pass on their own; the next reconcile looks again.
func isStartable(state string) bool {
	switch state {
	case "created", "exited", "stopped", "configured", "initialized":
		return true
	}
	return false
}

// containerSpec is a container reconcile keeps: a client's, or one of its
// companions'.
type containerSpec struct {
	companion string // Empty for the client.
	image     string
	layers    []wcat.ImageLayer
	req       engine.CreateRequest
	// err is why the container cannot be made.
	err error
}

func (m *Manager) clientSpec(c *InstalledState, info engine.Info) containerSpec {
	req, err := m.buildCreate(c, info)
	return containerSpec{image: c.Image, layers: c.Layers, req: req, err: err}
}

// reconcileContainer reconciles one container. waiting is true if it started
// or joined an image pull; it is reconciled again when that ends.
func (m *Manager) reconcileContainer(ctx context.Context, eng engine.Engine, info engine.Info, c *InstalledState, spec containerSpec, restart bool) (waiting bool, err error) {
	all, err := m.clientContainers(ctx, eng, c.ClientID)
	if err != nil {
		return false, fmt.Errorf("list containers: %w", err)
	}
	list := containersOf(all, spec.companion)
	if spec.err != nil {
		// A container that cannot be built (say, its device is unplugged)
		// can still be stopped.
		if !c.DesiredRunning {
			for _, it := range list {
				if isUp(it.State) {
					if serr := eng.StopContainer(ctx, it.ID, stopTimeoutSeconds); serr != nil {
						return false, fmt.Errorf("stop: %w", serr)
					}
				}
			}
		}
		return false, spec.err
	}

	// Keep one container with the current image and spec, preferring one
	// that is up; everything else is stale or a duplicate.
	hash := spec.req.Labels[labelConfigHash]
	keep := -1
	for i, it := range list {
		if it.Labels[labelImage] != spec.image || it.Labels[labelConfigHash] != hash {
			continue
		}
		if keep < 0 || (isUp(it.State) && !isUp(list[keep].State)) {
			keep = i
		}
	}

	if keep < 0 {
		// Old containers stay until the new image is here.
		ready, err := m.imageReady(ctx, eng, info, spec.image)
		if err != nil {
			return false, err
		}
		if !ready {
			m.startPull(eng, waiter{c.ClientID, spec.companion}, spec.image, spec.layers)
			return true, nil
		}
	}
	for i, it := range list {
		if i != keep {
			if err := removeContainer(ctx, eng, it.ID); err != nil {
				return false, err
			}
		}
	}

	if keep < 0 {
		return false, m.createContainer(ctx, eng, c, spec)
	}
	adopted := list[keep]
	up := isUp(adopted.State)
	switch {
	case c.DesiredRunning && !up && !isStartable(adopted.State):
		log.Debugf("installer: %s: container is %q, starting it later", c.ClientID, adopted.State)
	case c.DesiredRunning && !up:
		if err := eng.StartContainer(ctx, adopted.ID); err != nil {
			return false, fmt.Errorf("start (container %s): %w", adopted.State, err)
		}
	case c.DesiredRunning && restart:
		if err := eng.RestartContainer(ctx, adopted.ID, stopTimeoutSeconds); err != nil {
			return false, fmt.Errorf("restart: %w", err)
		}
	case !c.DesiredRunning && up:
		if err := eng.StopContainer(ctx, adopted.ID, stopTimeoutSeconds); err != nil {
			return false, fmt.Errorf("stop: %w", err)
		}
	}
	return false, nil
}

func removeContainer(ctx context.Context, eng engine.Engine, id string) error {
	if err := eng.RemoveContainer(ctx, id); err != nil && !errors.Is(err, engine.ErrNotFound) {
		return fmt.Errorf("remove container: %w", err)
	}
	return nil
}

func (m *Manager) createContainer(ctx context.Context, eng engine.Engine, c *InstalledState, spec containerSpec) error {
	volume := m.dataVolumeName(c.ClientID, spec.companion)
	if err := eng.CreateVolume(ctx, volume, m.labels(c.ClientID, spec.companion, roleData)); err != nil {
		return fmt.Errorf("create volume: %w", err)
	}
	id, err := eng.CreateContainer(ctx, m.unitName(c.ClientID, spec.companion), spec.req)
	if err != nil {
		return fmt.Errorf("create container: %w", err)
	}
	if c.DesiredRunning {
		if err := eng.StartContainer(ctx, id); err != nil {
			return fmt.Errorf("start: %w", err)
		}
	}
	return nil
}

// imageReady reports whether the engine has the image. If it does, it checks
// that it is the pinned digest, built for this machine.
func (m *Manager) imageReady(ctx context.Context, eng engine.Engine, info engine.Info, ref string) (bool, error) {
	img, err := eng.InspectImage(ctx, ref)
	if errors.Is(err, engine.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect image: %w", err)
	}
	found := false
	for _, d := range img.RepoDigests {
		if d == ref {
			found = true
		}
	}
	if !found {
		return false, fmt.Errorf("image %s does not carry the pinned digest (has %v)", ref, img.RepoDigests)
	}
	if info.Arch != "" && img.Architecture != info.Arch {
		return false, fmt.Errorf("image %s is built for %s, the engine runs %s", ref, img.Architecture, info.Arch)
	}
	return true, nil
}

// removeStrays removes containers and networks made by this core for clients
// that are no longer installed. Their volumes are kept. Containers without
// this core's instance label are never touched.
func (m *Manager) removeStrays(ctx context.Context, eng engine.Engine, want map[string]*InstalledState) {
	list, err := eng.ListContainers(ctx, []string{labelInstance + "=" + m.instanceID})
	if err != nil {
		if ctx.Err() == nil {
			log.Warnf("installer: list containers: %s", err)
		}
		return
	}
	for _, it := range list {
		if _, ok := want[it.Labels[labelClient]]; ok {
			continue
		}
		log.Infof("installer: removing container %s of a client that is not installed", it.ID)
		if err := removeContainer(ctx, eng, it.ID); err != nil {
			log.Warnf("installer: %s", err)
		}
	}
	m.removeStrayNetworks(ctx, eng, want)
}

// clientContainers lists the containers made for a client, its companions'
// included; see containersOf.
func (m *Manager) clientContainers(ctx context.Context, eng engine.Engine, clientID string) ([]engine.ContainerSummary, error) {
	return eng.ListContainers(ctx, []string{
		labelInstance + "=" + m.instanceID,
		labelClient + "=" + clientID,
	})
}
