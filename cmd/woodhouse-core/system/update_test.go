package system

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	_ "time/tzdata"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	localapi "github.com/jimjibone/woodhouse-api/go/v2/local"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/config"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// memWindow keeps the window in memory, validating as the config does.
type memWindow struct {
	mu         sync.Mutex
	w          config.UpdateWindow
	configured bool
	saveErr    error
}

func newMemWindow() *memWindow {
	w, _ := config.NewUpdateWindow(2*60, 5*60, "")
	return &memWindow{w: w}
}

func (m *memWindow) Get() (config.UpdateWindow, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.w, m.configured
}

func (m *memWindow) Set(start, end int, zone string) (config.UpdateWindow, error) {
	w, err := config.NewUpdateWindow(start, end, zone)
	if err != nil {
		return config.UpdateWindow{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.saveErr != nil {
		return config.UpdateWindow{}, &config.SaveError{Err: m.saveErr}
	}
	m.w, m.configured = w, true
	return w, nil
}

func setWindow(start, end uint32, zone string) *clientsapi.SetUpdateWindowRequest {
	return &clientsapi.SetUpdateWindowRequest{Window: &clientsapi.UpdateWindow{StartMinute: start, EndMinute: end, TimeZone: zone}}
}

// --- Forwarding.

type updateAgent struct {
	localapi.UnimplementedAgentServiceServer
	mu         sync.Mutex
	installErr error
	installs   int
	policy     *clientsapi.SetUpdatePolicyRequest
	checks     int
}

func (a *updateAgent) GetUpdateStatus(ctx context.Context, req *clientsapi.GetUpdateStatusRequest) (*clientsapi.GetUpdateStatusResponse, error) {
	return &clientsapi.GetUpdateStatusResponse{CurrentVersion: "1.2.3", HoldClients: true}, nil
}

func (a *updateAgent) CheckForUpdate(ctx context.Context, req *clientsapi.CheckForUpdateRequest) (*clientsapi.CheckForUpdateResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.checks++
	return &clientsapi.CheckForUpdateResponse{}, nil
}

func (a *updateAgent) InstallUpdate(ctx context.Context, req *clientsapi.InstallUpdateRequest) (*clientsapi.InstallUpdateResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.installErr != nil {
		return nil, a.installErr
	}
	a.installs++
	return &clientsapi.InstallUpdateResponse{}, nil
}

func (a *updateAgent) SetUpdatePolicy(ctx context.Context, req *clientsapi.SetUpdatePolicyRequest) (*clientsapi.SetUpdatePolicyResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.policy = req
	return &clientsapi.SetUpdatePolicyResponse{}, nil
}

func TestForwardsUpdateCalls(t *testing.T) {
	agent := &updateAgent{}
	s := New(newAgentClient(t, agent))
	ctx := context.Background()

	st, err := s.GetUpdateStatus(ctx, &clientsapi.GetUpdateStatusRequest{})
	if err != nil || st.CurrentVersion != "1.2.3" || !st.HoldClients {
		t.Fatalf("status %+v err %v", st, err)
	}
	if _, err := s.CheckForUpdate(ctx, &clientsapi.CheckForUpdateRequest{}); err != nil || agent.checks != 1 {
		t.Fatalf("check err %v calls %d", err, agent.checks)
	}
	off := false
	if _, err := s.SetUpdatePolicy(ctx, &clientsapi.SetUpdatePolicyRequest{Auto: &off}); err != nil || agent.policy == nil || agent.policy.Auto == nil || *agent.policy.Auto {
		t.Fatalf("policy err %v forwarded %+v", err, agent.policy)
	}
	if _, err := s.InstallUpdate(ctx, &clientsapi.InstallUpdateRequest{}); err != nil || agent.installs != 1 {
		t.Fatalf("install err %v calls %d", err, agent.installs)
	}
}

// --- InstallUpdate and the client installer.

type fakeClients struct {
	mu       sync.Mutex
	updating string
	begun    []time.Duration
	released int
}

func (f *fakeClients) BeginOSInstall(hold time.Duration) (func(), string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.updating != "" {
		return nil, f.updating
	}
	f.begun = append(f.begun, hold)
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.released++
	}, ""
}

func TestInstallUpdateRefusedWhileAClientIsUpdated(t *testing.T) {
	agent := &updateAgent{}
	s := New(newAgentClient(t, agent))
	clients := &fakeClients{updating: "Example Bridge"}
	s.SetClientUpdates(clients)

	_, err := s.InstallUpdate(context.Background(), &clientsapi.InstallUpdateRequest{})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "Example Bridge") {
		t.Fatalf("err = %v, want FailedPrecondition naming the client", err)
	}
	if agent.installs != 0 {
		t.Error("the agent was asked to install")
	}

	// Nothing updating: held, and the hold stays once the agent accepted.
	clients.updating = ""
	if _, err := s.InstallUpdate(context.Background(), &clientsapi.InstallUpdateRequest{}); err != nil {
		t.Fatal(err)
	}
	if agent.installs != 1 || len(clients.begun) != 1 || clients.begun[0] != osInstallHold || clients.released != 0 {
		t.Errorf("installs %d, holds %v, released %d", agent.installs, clients.begun, clients.released)
	}
}

func TestInstallUpdateReleasesTheHoldWhenTheAgentRefuses(t *testing.T) {
	agent := &updateAgent{installErr: status.Error(codes.FailedPrecondition, "nothing to install")}
	s := New(newAgentClient(t, agent))
	clients := &fakeClients{}
	s.SetClientUpdates(clients)

	_, err := s.InstallUpdate(context.Background(), &clientsapi.InstallUpdateRequest{})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("err = %v", err)
	}
	if clients.released != 1 {
		t.Errorf("released %d times, want 1", clients.released)
	}
}

// --- Get and SetUpdateWindow.

func TestUpdateWindowWithoutAnAgent(t *testing.T) {
	s := New(nil)
	store := newMemWindow()
	s.window = store
	now := time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	// Host zone is whatever this machine has; use an explicit one for the
	// expected next open time below.
	ctx := context.Background()

	resp, err := s.GetUpdateWindow(ctx, &clientsapi.GetUpdateWindowRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Configured || resp.Window.StartMinute != 120 || resp.Window.EndMinute != 300 || resp.Window.TimeZone != "" {
		t.Errorf("default = %+v", resp)
	}

	var changed int
	s.OnWindowChange(func() { changed++ })
	set, err := s.SetUpdateWindow(ctx, setWindow(23*60+30, 1*60+30, "UTC"))
	if err != nil {
		t.Fatal(err)
	}
	cur := set.Current
	if !cur.Configured || cur.Window.StartMinute != 1410 || cur.Window.EndMinute != 90 || cur.Window.TimeZone != "UTC" {
		t.Errorf("current = %+v", cur)
	}
	if want := time.Date(2030, 1, 2, 23, 30, 0, 0, time.UTC).UnixMilli(); cur.NextOpenMs != want {
		t.Errorf("next open = %d, want %d", cur.NextOpenMs, want)
	}
	if changed != 1 {
		t.Errorf("listeners called %d times, want 1", changed)
	}

	// Open now: next open is now.
	now = time.Date(2030, 1, 3, 0, 10, 0, 0, time.UTC)
	got, _ := s.GetUpdateWindow(ctx, &clientsapi.GetUpdateWindowRequest{})
	if got.NextOpenMs != now.UnixMilli() {
		t.Errorf("next open = %d, want now %d", got.NextOpenMs, now.UnixMilli())
	}

	// The same window again changes nothing.
	if _, err := s.SetUpdateWindow(ctx, setWindow(23*60+30, 1*60+30, "UTC")); err != nil || changed != 1 {
		t.Errorf("err %v, listeners called %d times", err, changed)
	}
}

func TestSetUpdateWindowValidation(t *testing.T) {
	s := New(nil)
	store := newMemWindow()
	s.window = store
	var changed int
	s.OnWindowChange(func() { changed++ })
	for name, req := range map[string]*clientsapi.SetUpdateWindowRequest{
		"no window":        {},
		"start too big":    setWindow(1440, 300, ""),
		"end too big":      setWindow(120, 1440, ""),
		"huge":             setWindow(1<<31, 300, ""),
		"too short":        setWindow(120, 179, ""),
		"zero length":      setWindow(120, 120, ""),
		"short over night": setWindow(1430, 40, ""),
		"unknown zone":     setWindow(120, 300, "Mars/Olympus_Mons"),
		"Local":            setWindow(120, 300, "Local"),
		"not UTF-8":        setWindow(120, 300, "Europe/\xff"),
	} {
		if _, err := s.SetUpdateWindow(context.Background(), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: err = %v, want InvalidArgument", name, err)
		}
	}
	if _, configured := store.Get(); configured || changed != 0 {
		t.Errorf("a rejected window was kept (configured %t) or announced (%d)", configured, changed)
	}

	// An hour exactly is fine.
	if _, err := s.SetUpdateWindow(context.Background(), setWindow(120, 180, "Europe/London")); err != nil {
		t.Errorf("an hour: %v", err)
	}
}

func TestSetUpdateWindowSaveFailureIsInternal(t *testing.T) {
	s := New(nil)
	store := newMemWindow()
	store.saveErr = errors.New("disk full")
	s.window = store
	_, err := s.SetUpdateWindow(context.Background(), setWindow(120, 300, ""))
	if status.Code(err) != codes.Internal {
		t.Fatalf("err = %v, want Internal", err)
	}
}

func TestUpdateWindowUsesTheConfig(t *testing.T) {
	// The real store: validates, persists and reads back through config.
	s := New(nil)
	if _, ok := s.window.(configWindow); !ok {
		t.Fatalf("the window is kept in %T, want the config", s.window)
	}
}

// --- Pushing the window to the agent.

type windowAgent struct {
	localapi.UnimplementedAgentServiceServer
	mu      sync.Mutex
	failFor int // Calls that fail with Unavailable first.
	err     error
	calls   []*clientsapi.UpdateWindow
	got     chan struct{}
	block   chan struct{} // If set, calls wait on it.
}

func newWindowAgent() *windowAgent { return &windowAgent{got: make(chan struct{}, 100)} }

func (a *windowAgent) SetUpdateWindow(ctx context.Context, req *clientsapi.SetUpdateWindowRequest) (*clientsapi.SetUpdateWindowResponse, error) {
	a.mu.Lock()
	block := a.block
	a.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, req.GetWindow())
	a.got <- struct{}{}
	if a.err != nil {
		return nil, a.err
	}
	if a.failFor > 0 {
		a.failFor--
		return nil, status.Error(codes.Unavailable, "agent is starting")
	}
	return &clientsapi.SetUpdateWindowResponse{}, nil
}

func (a *windowAgent) last() *clientsapi.UpdateWindow {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.calls) == 0 {
		return nil
	}
	return a.calls[len(a.calls)-1]
}

func (a *windowAgent) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.calls)
}

func fastRetries(t *testing.T) {
	t.Helper()
	lo, hi, timeout := windowRetryMin, windowRetryMax, windowPushTimeout
	windowRetryMin, windowRetryMax, windowPushTimeout = 5*time.Millisecond, 40*time.Millisecond, 500*time.Millisecond
	t.Cleanup(func() { windowRetryMin, windowRetryMax, windowPushTimeout = lo, hi, timeout })
}

func (a *windowAgent) waitCalls(t *testing.T, n int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for a.count() < n {
		select {
		case <-a.got:
		case <-deadline:
			t.Fatalf("timed out waiting for call %d (have %d)", n, a.count())
		}
	}
}

func startRun(t *testing.T, s *Service) (stopped <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return done
}

func TestWindowIsPushedAtStart(t *testing.T) {
	fastRetries(t)
	agent := newWindowAgent()
	s := New(newAgentClient(t, agent))
	s.window = newMemWindow()
	startRun(t, s)
	agent.waitCalls(t, 1)
	if w := agent.last(); w.StartMinute != 120 || w.EndMinute != 300 || w.TimeZone != "" {
		t.Errorf("pushed %+v, want the default window", w)
	}
	// Quiet until something changes.
	time.Sleep(100 * time.Millisecond)
	if n := agent.count(); n != 1 {
		t.Errorf("%d pushes with no change", n)
	}
}

func TestWindowIsPushedOnChange(t *testing.T) {
	fastRetries(t)
	agent := newWindowAgent()
	s := New(newAgentClient(t, agent))
	s.window = newMemWindow()
	startRun(t, s)
	agent.waitCalls(t, 1)

	if _, err := s.SetUpdateWindow(context.Background(), setWindow(3*60, 6*60, "Europe/London")); err != nil {
		t.Fatal(err)
	}
	agent.waitCalls(t, 2)
	if w := agent.last(); w.StartMinute != 180 || w.EndMinute != 360 || w.TimeZone != "Europe/London" {
		t.Errorf("pushed %+v", w)
	}
}

func TestWindowPushRetriesWithTheLatestWindow(t *testing.T) {
	fastRetries(t)
	agent := newWindowAgent()
	agent.failFor = 3
	s := New(newAgentClient(t, agent))
	s.window = newMemWindow()

	// A change is made while the agent is down; Run is not blocked by it.
	ctx := context.Background()
	if _, err := s.SetUpdateWindow(ctx, setWindow(1*60, 3*60, "")); err != nil {
		t.Fatal(err)
	}
	startRun(t, s)
	agent.waitCalls(t, 2) // Two failures.
	// And another before it is accepted.
	if _, err := s.SetUpdateWindow(ctx, setWindow(4*60, 6*60, "UTC")); err != nil {
		t.Fatal(err)
	}
	// Failures are used up by the 4th call; then the latest window goes through.
	deadline := time.Now().Add(5 * time.Second)
	for {
		agent.mu.Lock()
		n, failed := len(agent.calls), agent.failFor
		agent.mu.Unlock()
		if w := agent.last(); failed == 0 && n >= 4 && w != nil && w.StartMinute == 240 && w.TimeZone == "UTC" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the latest window was not pushed: %d calls, last %+v", n, agent.last())
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Accepted, so it stops: no more calls.
	n := agent.count()
	time.Sleep(150 * time.Millisecond)
	if agent.count() != n {
		t.Errorf("pushed again after it was accepted: %d -> %d", n, agent.count())
	}
}

func TestSetUpdateWindowDoesNotWaitForTheAgent(t *testing.T) {
	fastRetries(t)
	agent := newWindowAgent()
	agent.block = make(chan struct{}) // Never answers.
	s := New(newAgentClient(t, agent))
	s.window = newMemWindow()
	startRun(t, s)

	start := time.Now()
	if _, err := s.SetUpdateWindow(context.Background(), setWindow(3*60, 6*60, "")); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 200*time.Millisecond {
		t.Errorf("SetUpdateWindow took %s with a stuck agent", took)
	}
	// Unstick it: the latest window is the one that ends up there.
	close(agent.block)
	deadline := time.Now().Add(5 * time.Second)
	for agent.last() == nil || agent.last().StartMinute != 180 {
		if time.Now().After(deadline) {
			t.Fatalf("last push %+v", agent.last())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestWindowPushStopsForGoodOnUnimplemented(t *testing.T) {
	fastRetries(t)
	agent := newWindowAgent()
	agent.err = status.Error(codes.Unimplemented, "unknown method SetUpdateWindow")
	s := New(newAgentClient(t, agent))
	s.window = newMemWindow()
	done := startRun(t, s)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
	if agent.count() != 1 {
		t.Errorf("%d calls, want 1", agent.count())
	}
	// A later change does not try again, and still works.
	if _, err := s.SetUpdateWindow(context.Background(), setWindow(3*60, 6*60, "")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if agent.count() != 1 {
		t.Errorf("pushed after Unimplemented: %d calls", agent.count())
	}
}

func TestWindowPushRetriesOtherErrors(t *testing.T) {
	fastRetries(t)
	agent := newWindowAgent()
	agent.err = status.Error(codes.Internal, "boom")
	s := New(newAgentClient(t, agent))
	s.window = newMemWindow()
	startRun(t, s)
	agent.waitCalls(t, 4)
	// Backoff is capped, so it keeps trying; a good answer ends it.
	agent.mu.Lock()
	agent.err = nil
	agent.mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for {
		n := agent.count()
		time.Sleep(100 * time.Millisecond)
		if agent.count() == n {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("still pushing")
		}
	}
}
