package installer

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/config"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeHold is the OS agent's answer to "hold the clients?".
type fakeHold struct {
	mu    sync.Mutex
	held  bool
	err   error
	calls int
}

func (f *fakeHold) HoldClients(ctx context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.held, f.err
}

func (f *fakeHold) set(held bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held, f.err = held, err
}

func (f *fakeHold) isHeld() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.held
}

func (f *fakeHold) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// gateHarness is an update harness whose OS agent can hold clients, asked on
// every look (no cache) unless a test says otherwise.
func gateHarness(t *testing.T, tune ...func(*config.InstallerUpdatesConfig)) (*updateHarness, *fakeHold) {
	t.Helper()
	hold := &fakeHold{}
	h := newUpdateHarnessWith(t, []harnessOption{withHold(hold)}, tune...)
	h.m.gate.ttl = 0
	return h, hold
}

func wantOSUpdating(t *testing.T, err error) {
	t.Helper()
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "The operating system is being updated. Try again when it has finished.") {
		t.Fatalf("err = %v, want the OS update refusal", err)
	}
}

func (h *updateHarness) setContainerState(state string) {
	for _, c := range h.eng.byClient(exampleID) {
		h.eng.mu.Lock()
		c.state = state
		h.eng.mu.Unlock()
	}
}

// --- The scheduler.

func TestGateHoldsAutomaticUpdates(t *testing.T) {
	h, hold := gateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	hold.set(true, nil)
	h.eng.clearCalls()
	h.tick()
	if got := h.m.installed(exampleID); got.Version != "1.0.0" || got.Update != nil || len(h.eng.callsWith("pull")) != 0 {
		t.Fatalf("an update started while held: %+v", got)
	}
	h.wantState(exampleID, clientsapi.UpdateState_UPDATE_STATE_SCHEDULED)

	hold.set(false, nil)
	h.tick()
	if got := h.m.installed(exampleID); got.Version != "1.1.0" || got.Update != nil {
		t.Fatalf("not updated once released: %+v", got)
	}
}

func TestGateHoldsRevokedUpdates(t *testing.T) {
	// Revoked versions skip the window, not the OS.
	h, hold := gateHarness(t, func(u *config.InstallerUpdatesConfig) { u.WindowAlwaysOpen = false })
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	h.revoked = []string{image(exampleID, v100)}
	h.publish(example(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil)))
	hold.set(true, nil)
	h.m.checkUpdates(bg)
	h.settle()
	if got := h.m.installed(exampleID); got.Version != "1.0.0" || got.Update != nil {
		t.Fatalf("a revoked version updated while held: %+v", got)
	}
	hold.set(false, nil)
	h.tick()
	if got := h.m.installed(exampleID); got.Version != "1.1.0" {
		t.Fatalf("not updated once released: %+v", got)
	}
}

func TestGateIsAskedBeforeTheFirstUpdateAndOnlyWhenNeeded(t *testing.T) {
	h, hold := gateHarness(t)
	h.m.gate.ttl = gateTTL
	h.publish(example(exv("1.0.0", v100, nil)))
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})

	// Nothing to update: the agent is not bothered.
	h.tick()
	h.tick()
	if hold.count() != 0 {
		t.Errorf("asked %d times with nothing to update", hold.count())
	}

	// An update is due, and held. The answer is used again for the ttl.
	h.publish(example(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil)))
	hold.set(true, nil)
	for range 3 {
		h.tick()
	}
	if hold.count() != 1 {
		t.Errorf("asked %d times in three ticks, want 1", hold.count())
	}
	if h.m.installed(exampleID).Version != "1.0.0" {
		t.Error("updated while held")
	}
}

func TestGateFailuresHoldNothing(t *testing.T) {
	for name, err := range map[string]error{
		"error":         errors.New("connection refused"),
		"unimplemented": status.Error(codes.Unimplemented, "unknown method"),
	} {
		t.Run(name, func(t *testing.T) {
			h, hold := gateHarness(t)
			h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
			hold.set(true, err) // The answer is ignored with an error.
			h.tick()
			if got := h.m.installed(exampleID); got.Version != "1.1.0" {
				t.Fatalf("not updated: %+v", got)
			}
			if hold.count() == 0 {
				t.Error("the agent was not asked")
			}
			h.m.gate.mu.Lock()
			logged := h.m.gate.logged
			h.m.gate.mu.Unlock()
			if logged == "" {
				t.Error("the failure was not logged")
			}
			if _, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID}); status.Code(err) == codes.FailedPrecondition && strings.Contains(err.Error(), "operating system") {
				t.Errorf("a manual update was refused: %v", err)
			}
		})
	}
}

func TestGateWithoutAgentHoldsNothing(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	h.tick()
	if got := h.m.installed(exampleID); got.Version != "1.1.0" {
		t.Fatalf("not updated: %+v", got)
	}
}

// --- Manual updates.

func TestGateRefusesManualUpdateAndRollback(t *testing.T) {
	h, hold := gateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil), exv("1.2.0", v120, nil))
	// Updated to 1.2.0, so there is a version to roll back to.
	if _, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID, Version: "1.1.0"}); err != nil {
		t.Fatal(err)
	}
	h.settle()

	hold.set(true, nil)
	_, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID})
	wantOSUpdating(t, err)
	_, err = h.svc.Rollback(bg, &clientsapi.RollbackRequest{ClientId: exampleID})
	wantOSUpdating(t, err)
	if c := h.m.installed(exampleID); c.Version != "1.1.0" || c.Update != nil {
		t.Fatalf("state = %+v", c)
	}

	hold.set(false, nil)
	if _, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	hold.set(true, nil)
	_, err = h.svc.Rollback(bg, &clientsapi.RollbackRequest{ClientId: exampleID})
	wantOSUpdating(t, err)
	hold.set(false, nil)
	if _, err := h.svc.Rollback(bg, &clientsapi.RollbackRequest{ClientId: exampleID}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	if got := h.m.installed(exampleID).Version; got != "1.1.0" {
		t.Errorf("version = %s", got)
	}
}

// --- The health check.

// holdAtHealth holds clients from the moment the health check begins.
func holdAtHealth(h *updateHarness, hold *fakeHold) {
	h.m.stepHook = func(id, step string) error {
		if step == opUpdate+":"+stepHealth {
			hold.set(true, nil)
		}
		return nil
	}
}

func TestGateFreezesTheHealthCheck(t *testing.T) {
	h, hold := gateHarness(t) // Connect timeout 300ms, stable time 100ms.
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	bad := image(exampleID, v110)
	h.crash[bad] = true // Never connects.
	holdAtHealth(h, hold)
	h.m.schedulerTick(bg)

	// Held for over twice the connect timeout: still waiting.
	time.Sleep(700 * time.Millisecond)
	if c := h.m.installed(exampleID); c.Update == nil || c.Update.Kind != opUpdate || c.Update.Step != stepHealth {
		t.Fatalf("the health check ended while held: %+v", c.Update)
	}

	// Released: it has the whole connect timeout again, then fails.
	released := time.Now()
	hold.set(false, nil)
	h.settle()
	if took := time.Since(released); took < 250*time.Millisecond {
		t.Errorf("failed %s after the release, want a fresh connect timeout (300ms)", took)
	}
	c := h.m.installed(exampleID)
	if c.Version != "1.0.0" || len(c.FailedImages) != 1 || c.Update != nil {
		t.Fatalf("not rolled back: %+v", c)
	}
}

func TestGateHeldDisconnectDoesNotFailTheHealthCheck(t *testing.T) {
	h, hold := gateHarness(t, func(u *config.InstallerUpdatesConfig) { u.HealthStableTime = 200 * time.Millisecond })
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	holdAtHealth(h, hold)
	h.m.schedulerTick(bg)
	waitFor(t, "the health check", hold.isHeld)

	// The OS is installing: the client's container stops and it is
	// disconnected, for longer than the connect timeout.
	h.pair.setOnline(exampleID, false)
	h.setContainerState("exited")
	time.Sleep(700 * time.Millisecond)
	if c := h.m.installed(exampleID); c.Update == nil {
		t.Fatalf("the update ended while held: %+v", c)
	}

	// The OS is done and the machine is back: the client starts and connects.
	h.setContainerState("running")
	hold.set(false, nil)
	h.pair.setOnline(exampleID, true)
	h.settle()
	if c := h.m.installed(exampleID); c.Version != "1.1.0" || c.Update != nil || len(c.FailedImages) != 0 {
		t.Fatalf("the update did not finish: %+v", c)
	}
}

func TestGateHealthCheckStableTimeStartsAfresh(t *testing.T) {
	h, hold := gateHarness(t, func(u *config.InstallerUpdatesConfig) { u.HealthStableTime = 400 * time.Millisecond })
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	h.m.schedulerTick(bg)
	// Connected and stable for part of the time, then held.
	waitFor(t, "the health check", func() bool {
		c := h.m.installed(exampleID)
		return c != nil && c.Update != nil && c.Update.Step == stepHealth
	})
	time.Sleep(200 * time.Millisecond)
	hold.set(true, nil)
	time.Sleep(500 * time.Millisecond) // Longer than the stable time.
	if c := h.m.installed(exampleID); c.Update == nil {
		t.Fatal("the update finished while held")
	}
	released := time.Now()
	hold.set(false, nil)
	h.settle()
	if took := time.Since(released); took < 350*time.Millisecond {
		t.Errorf("finished %s after the release, want the stable time (400ms) again", took)
	}
	if c := h.m.installed(exampleID); c.Version != "1.1.0" || c.Update != nil {
		t.Fatalf("state = %+v", c)
	}
}

func TestGateHoldFreezesTheHealthCheckForAtMostTheBound(t *testing.T) {
	old := maxHealthHold
	maxHealthHold = 300 * time.Millisecond
	t.Cleanup(func() { maxHealthHold = old })

	h, hold := gateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	h.crash[image(exampleID, v110)] = true
	holdAtHealth(h, hold) // And never released.
	start := time.Now()
	h.m.schedulerTick(bg)
	h.settle()
	took := time.Since(start)
	if took < 550*time.Millisecond {
		t.Errorf("failed after %s, want the bound (300ms) plus the connect timeout (300ms)", took)
	}
	if c := h.m.installed(exampleID); c.Version != "1.0.0" || len(c.FailedImages) != 1 {
		t.Fatalf("not rolled back: %+v", c)
	}
}

func TestGateIsCachedForTheHealthPolls(t *testing.T) {
	h, hold := gateHarness(t, func(u *config.InstallerUpdatesConfig) { u.HealthStableTime = 500 * time.Millisecond })
	h.m.gate.ttl = gateTTL
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	h.tick()
	if got := h.m.installed(exampleID); got.Version != "1.1.0" {
		t.Fatalf("state = %+v", got)
	}
	// Dozens of polls at 10ms over the 500ms stable time, one question.
	if n := hold.count(); n != 1 {
		t.Errorf("asked the agent %d times, want 1", n)
	}
}

// --- After an OS install is accepted.

func TestBeginOSInstall(t *testing.T) {
	h, _ := gateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))

	// Held for a while: a client update cannot start, by hand or by itself.
	release, updating := h.m.BeginOSInstall(time.Minute)
	if updating != "" || release == nil {
		t.Fatalf("BeginOSInstall = %q", updating)
	}
	_, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID})
	wantOSUpdating(t, err)
	h.tick()
	if h.m.installed(exampleID).Update != nil || h.m.installed(exampleID).Version != "1.0.0" {
		t.Fatal("a client update started during the hold")
	}
	if err := h.m.beginUpdate(exampleID, UpdateTarget{}, false, false); err == nil {
		t.Fatal("beginUpdate ignored the hold")
	}

	// Ended early, as for an OS install the agent refused.
	release()
	h.tick()
	if got := h.m.installed(exampleID); got.Version != "1.1.0" {
		t.Fatalf("not updated after the release: %+v", got)
	}

	// It runs out by itself.
	h.m.osUntil = time.Now().Add(-time.Second)
	if h.m.osInstallHeld() {
		t.Error("the hold did not run out")
	}
}

func TestBeginOSInstallNamesTheClientBeingUpdated(t *testing.T) {
	h, _ := gateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	gate := h.eng.gatePulls()
	if _, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID}); err != nil {
		t.Fatal(err)
	}
	// Mid-update: refused, naming the client, and no hold is left behind.
	release, updating := h.m.BeginOSInstall(time.Minute)
	if release != nil || updating != h.m.installed(exampleID).Name || updating == "" {
		t.Fatalf("BeginOSInstall = %v, %q", release != nil, updating)
	}
	if h.m.osInstallHeld() {
		t.Error("a refused install left a hold")
	}
	gate()
	h.settle()
}

func TestBeginOSInstallNeverLetsAClientUpdateSlipIn(t *testing.T) {
	// Many of each at once: whenever a client update was recorded, no OS
	// install was accepted, and the other way round.
	for range 20 {
		h, _ := gateHarness(t)
		h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
		var wg sync.WaitGroup
		var updateErr error
		var accepted bool
		wg.Add(2)
		go func() {
			defer wg.Done()
			updateErr = h.m.beginUpdate(exampleID, UpdateTarget{Version: "1.1.0", Image: image(exampleID, v110)}, false, false)
		}()
		go func() {
			defer wg.Done()
			_, updating := h.m.BeginOSInstall(time.Minute)
			accepted = updating == ""
		}()
		wg.Wait()
		if updateErr == nil && accepted {
			t.Fatal("a client update started and an OS install was accepted")
		}
		if updateErr != nil && !accepted {
			t.Fatalf("both were refused: %v", updateErr)
		}
		h.m.cancel()
		h.settle()
	}
}

// --- The live window.

func TestUpdateWindowChangesLive(t *testing.T) {
	at := func(day, hour, min int) time.Time { return time.Date(2030, 1, day, hour, min, 0, 0, time.UTC) }
	var mu sync.Mutex
	win := config.UpdateWindow{StartMinute: 2 * 60, EndMinute: 5 * 60, Location: time.UTC}
	h := newUpdateHarnessWith(t, []harnessOption{withWindow(func() config.UpdateWindow {
		mu.Lock()
		defer mu.Unlock()
		return win
	})}, func(u *config.InstallerUpdatesConfig) { u.WindowAlwaysOpen = false })
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))

	// Noon, window 02:00-05:00.
	u := h.wantState(exampleID, clientsapi.UpdateState_UPDATE_STATE_SCHEDULED)
	if want := at(2, 2, 0).UnixMilli(); u.NextWindowMs != want {
		t.Fatalf("next window = %d, want %d", u.NextWindowMs, want)
	}
	h.tick()
	if h.m.installed(exampleID).Version != "1.0.0" {
		t.Fatal("updated outside the window")
	}

	// The window moves to include noon: watchers are told, the next window
	// follows, and the next tick updates, with no restart.
	changed := h.m.changes()
	mu.Lock()
	win = config.UpdateWindow{StartMinute: 11 * 60, EndMinute: 13 * 60, Location: time.UTC}
	mu.Unlock()
	h.m.WindowChanged()
	select {
	case <-changed:
	default:
		t.Fatal("watchers were not notified")
	}
	if u := h.updateOf(exampleID); u.NextWindowMs != testNow.UnixMilli() {
		t.Errorf("next window = %d, want now (%d)", u.NextWindowMs, testNow.UnixMilli())
	}
	h.tick()
	if got := h.m.installed(exampleID); got.Version != "1.1.0" {
		t.Fatalf("not updated after the window moved: %+v", got)
	}
}

func TestUpdateWindowAlwaysOpenOverridesTheLiveWindow(t *testing.T) {
	h := newUpdateHarnessWith(t, []harnessOption{withWindow(func() config.UpdateWindow {
		return config.UpdateWindow{StartMinute: 2 * 60, EndMinute: 3 * 60, Location: time.UTC}
	})})
	if !h.m.windowOpen(testNow) || !h.m.nextWindow(testNow).Equal(testNow) {
		t.Error("window-always-open did not hold")
	}
}

func TestUpdateWindowInTheConfiguredZone(t *testing.T) {
	london, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Skip("no zone data: ", err)
	}
	win := config.UpdateWindow{StartMinute: 2 * 60, EndMinute: 5 * 60, TimeZone: "Europe/London", Location: london}
	h := newUpdateHarnessWith(t, []harnessOption{withWindow(func() config.UpdateWindow { return win })},
		func(u *config.InstallerUpdatesConfig) { u.WindowAlwaysOpen = false })

	// Summer time: 02:00 in London is 01:00 UTC.
	for _, test := range []struct {
		t    time.Time
		open bool
	}{
		{time.Date(2030, 7, 1, 0, 59, 0, 0, time.UTC), false},
		{time.Date(2030, 7, 1, 1, 0, 0, 0, time.UTC), true},
		{time.Date(2030, 7, 1, 3, 59, 0, 0, time.UTC), true},
		{time.Date(2030, 7, 1, 4, 0, 0, 0, time.UTC), false},
		// Winter time: the same wall clock is the same hour in UTC.
		{time.Date(2030, 1, 1, 1, 59, 0, 0, time.UTC), false},
		{time.Date(2030, 1, 1, 2, 0, 0, 0, time.UTC), true},
	} {
		if got := h.m.windowOpen(test.t); got != test.open {
			t.Errorf("windowOpen(%s) = %t", test.t.Format(time.RFC3339), got)
		}
	}
	if got, want := h.m.nextWindow(time.Date(2030, 7, 1, 12, 0, 0, 0, time.UTC)), time.Date(2030, 7, 2, 1, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("nextWindow = %s, want %s", got, want)
	}
}
