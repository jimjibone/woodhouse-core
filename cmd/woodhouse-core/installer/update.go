package installer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jimjibone/log"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/config"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/installer/engine"
	wcat "github.com/woodhouseio/woodhouse-sign/catalogue"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Updates (CLIENT-STORE-PLAN section 10).
//
// An update is a persisted state machine, UpdateOp in state.json, so a
// restart or power cut at any step resumes it instead of leaving a half
// state:
//
//	pull      pull the new images; the old containers keep running
//	stop      stop the companions, then the client (no reconcile touches
//	          them from here on)
//	snapshot  copy /data of the client and of every companion volume aside;
//	          then, in one saved change, record the old version as Previous
//	          and the new one as the desired state
//	health    the containers are recreated on the new digests; the client
//	          must connect to core and stay connected, and it and the enabled
//	          companions stay up, without restarting
//
// A failed health check turns the op into a rollback, which restores the
// snapshots into fresh volumes and then, in one saved change, the previous
// version's state. A volume the failed update made is left alone. Every step
// can be repeated, so a restart repeats the saved one. A failure before the
// state is switched (the pull, the stop, the snapshot) abandons the update
// and lets reconcile restart the old containers.

// updateOptions are the update settings of the config, parsed.
type updateOptions struct {
	windowStart, windowEnd int // Minutes after midnight.
	alwaysOpen             bool
	checkInterval          time.Duration
	connectTimeout         time.Duration
	stableTime             time.Duration
	pollInterval           time.Duration
	snapshotLimit          int64
	// offlineWait is how long to wait for core to notice the stopped
	// client has gone before the new one starts.
	offlineWait time.Duration
	// retryAfter is how long an automatic update waits after one failed.
	retryAfter time.Duration
}

func newUpdateOptions(c config.InstallerUpdatesConfig) updateOptions {
	_ = c.Verify() // Fills in what was left out.
	start, _ := config.ParseClockTime(c.WindowStart)
	end, _ := config.ParseClockTime(c.WindowEnd)
	return updateOptions{
		windowStart: start, windowEnd: end, alwaysOpen: c.WindowAlwaysOpen,
		checkInterval:  c.CheckInterval,
		connectTimeout: c.HealthConnectTimeout,
		stableTime:     c.HealthStableTime,
		pollInterval:   c.HealthPollInterval,
		snapshotLimit:  c.SnapshotLimitBytes(),
		offlineWait:    min(5*time.Second, c.HealthConnectTimeout),
		retryAfter:     6 * time.Hour,
	}
}

// ownsContainer reports whether the update has the client's container, so
// reconcile leaves it alone.
func (u *UpdateOp) ownsContainer() bool {
	if u == nil {
		return false
	}
	return u.Kind == opRollback || u.Step == stepStop || u.Step == stepSnapshot
}

// --- The update window.

// window is the update window now. It is read each time, so a change to it
// applies at once.
func (m *Manager) window() config.UpdateWindow {
	if m.windowFn != nil {
		return m.windowFn()
	}
	return config.UpdateWindow{StartMinute: m.upd.windowStart, EndMinute: m.upd.windowEnd, Location: m.loc}
}

// windowOpen reports whether t is inside the nightly window.
func (m *Manager) windowOpen(t time.Time) bool {
	return m.upd.alwaysOpen || m.window().Open(t)
}

// nextWindow is when the window is next open: t if it is open now.
func (m *Manager) nextWindow(t time.Time) time.Time {
	if m.upd.alwaysOpen {
		return t
	}
	return m.window().NextOpen(t)
}

// WindowChanged tells the manager that the update window was changed, so
// watchers get the next window of each update again. The scheduler reads the
// window on its next tick.
func (m *Manager) WindowChanged() { m.changed() }

// --- Deciding what to offer.

const (
	stateNone          = clientsapi.UpdateState_UPDATE_STATE_NONE
	stateAvailable     = clientsapi.UpdateState_UPDATE_STATE_AVAILABLE
	stateScheduled     = clientsapi.UpdateState_UPDATE_STATE_SCHEDULED
	stateNeedsApproval = clientsapi.UpdateState_UPDATE_STATE_NEEDS_APPROVAL
	stateBlocked       = clientsapi.UpdateState_UPDATE_STATE_BLOCKED
	stateUpdating      = clientsapi.UpdateState_UPDATE_STATE_UPDATING
	stateRolledBack    = clientsapi.UpdateState_UPDATE_STATE_ROLLED_BACK
	stateFailed        = clientsapi.UpdateState_UPDATE_STATE_FAILED
)

// updateEval is what the catalogue offers an installed client.
type updateEval struct {
	state clientsapi.UpdateState
	// cand is the version offered; nil if none.
	cand *wcat.ClientVersion
	// growth is how cand asks for more permissions.
	growth []string
	// reasons are everything that makes cand need approval; empty if none.
	reasons     []string
	needsPaths  bool
	needsConfig bool
	configErr   string
	// snapshotRefused is set when no snapshot can be taken for cand.
	snapshotRefused bool
	blocked         string
	// revoked is set when the installed image is revoked.
	revoked bool
	// auto is set when core may apply cand by itself: no approval, not
	// blocked, not hidden, not failed before.
	auto bool
}

// autoEnabled reports whether the client updates itself.
func autoEnabled(c *InstalledState) bool {
	if c.AutoUpdate != nil {
		return *c.AutoUpdate
	}
	return wcat.IsOfficialID(c.ClientID)
}

// newestOffered picks the version an update would install: the newest
// compatible, not revoked version above the installed one. Release
// candidates are only offered to a client that runs one.
func newestOffered(idx *wcat.Index, entry *wcat.Client, c *InstalledState) *wcat.ClientVersion {
	installedPre := false
	if v, err := wcat.ParseVersion(c.Version); err == nil {
		installedPre = v.Prerelease()
	}
	var cands []wcat.ClientVersion
	for i := range entry.Versions {
		v := &entry.Versions[i]
		if v.Image == c.Image || idx.IsRevoked(v.Image) {
			continue
		}
		if ok, _ := versionCompat(v); !ok {
			continue
		}
		if cmp, err := wcat.CompareVersions(v.Version, c.Version); err != nil || cmp <= 0 {
			continue
		}
		cands = append(cands, *v)
	}
	return wcat.LatestVersion(cands, !installedPre)
}

func sameDeviceKinds(a, b []wcat.Device) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Kind != b[i].Kind {
			return false
		}
	}
	return true
}

// onlyEnabled drops the companions the config turns off, which ask for
// nothing. With a config that cannot be read they all stay.
func onlyEnabled(manifest wcat.ClientManifest, configJSON string) wcat.ClientManifest {
	if enabled, err := manifest.EnabledCompanions(configJSON); err == nil {
		manifest.Companions = enabled
	}
	return manifest
}

// assess compares the installed client with a candidate version.
func (m *Manager) assess(c *InstalledState, cand *wcat.ClientVersion) updateEval {
	ev := updateEval{cand: cand}
	next := onlyEnabled(cand.Manifest, c.ConfigJSON)
	ev.growth = wcat.PermissionGrowth(onlyEnabled(c.Manifest, c.ConfigJSON), next)
	ev.reasons = append(ev.reasons, ev.growth...)
	if !sameDeviceKinds(c.Manifest.Permissions.Devices, cand.Manifest.Permissions.Devices) {
		ev.needsPaths = true
		// A new kind is already in the growth; this covers a changed count.
		if len(ev.growth) == 0 || !strings.Contains(strings.Join(ev.growth, "\n"), "new device") {
			ev.reasons = append(ev.reasons, "device permissions changed: device paths are needed")
		}
	}
	companions, _ := cand.Manifest.EnabledCompanions(c.ConfigJSON)
	for _, comp := range companions {
		for _, d := range comp.Permissions.Devices {
			// Not needsPaths, which is about the client's own devices.
			if c.CompanionDevices[comp.ID][d.Kind] == "" {
				ev.reasons = append(ev.reasons, fmt.Sprintf("companion %s needs a path for its %s device", comp.ID, d.Kind))
			}
		}
	}
	if _, err := validateConfig(&cand.Manifest, c.ConfigJSON); err != nil {
		ev.needsConfig = true
		ev.configErr = err.Error()
		ev.reasons = append(ev.reasons, "the settings need input: "+ev.configErr)
	}
	if r := c.SnapshotRefusal; r != nil && r.Image == cand.Image {
		ev.snapshotRefused = true
		ev.reasons = append(ev.reasons, r.Reason)
	}
	m.mu.Lock()
	holder, port := m.portClashLocked(&cand.Manifest)
	m.mu.Unlock()
	if holder != "" {
		ev.blocked = fmt.Sprintf("%s port %d is already opened for the installed client %q", strings.ToUpper(port.Protocol), port.Port, holder)
	}
	return ev
}

// evaluate decides what to offer an installed client.
func (m *Manager) evaluate(c *InstalledState, snap Snapshot) updateEval {
	var ev updateEval
	if snap.Index != nil {
		ev.revoked = snap.Index.IsRevoked(c.Image)
	}
	if c.Update != nil {
		ev.state = stateUpdating
		return ev
	}
	ev.state = stateNone
	if snap.Index == nil || snap.Expired {
		return ev
	}
	entry := snap.Index.Find(c.ClientID)
	if entry == nil {
		return ev
	}
	cand := newestOffered(snap.Index, entry, c)
	if cand == nil {
		return ev
	}
	revoked := ev.revoked
	ev = m.assess(c, cand)
	ev.revoked = revoked

	// A revoked installed version is urgent, so hiding does not apply.
	if !revoked && c.DismissedVersion != "" {
		if cmp, err := wcat.CompareVersions(cand.Version, c.DismissedVersion); err == nil && cmp <= 0 {
			ev.cand, ev.growth, ev.reasons, ev.blocked = nil, nil, nil, ""
			ev.needsPaths, ev.needsConfig, ev.configErr, ev.snapshotRefused = false, false, "", false
			ev.state = stateNone
			return ev
		}
	}
	switch {
	case ev.blocked != "":
		ev.state = stateBlocked
	case contains(c.FailedImages, cand.Image):
		ev.state = stateRolledBack
	case len(ev.reasons) > 0:
		ev.state = stateNeedsApproval
	case c.Attempt != nil && c.Attempt.Image == cand.Image && m.now().Sub(c.Attempt.At) < m.upd.retryAfter:
		ev.state = stateFailed
	case autoEnabled(c) || revoked:
		ev.state = stateScheduled
		ev.auto = true
	default:
		ev.state = stateAvailable
	}
	return ev
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// --- Checking and scheduling.

// updateLoop applies scheduled updates, and carries on stuck ones, on every
// tick.
func (m *Manager) updateLoop(ctx context.Context) {
	ticker := time.NewTicker(m.upd.checkInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.schedulerTick(ctx)
		}
	}
}

// checkUpdates looks for updates after the catalogue changed: it tells the
// admin about those that need approval, then lets the scheduler act.
func (m *Manager) checkUpdates(ctx context.Context) {
	snap := m.cat.Snapshot()
	for id, c := range m.desired() {
		ev := m.evaluate(c, snap)
		m.notifyApproval(id, c, ev)
	}
	m.changed()
	m.schedulerTick(ctx)
}

// notifyApproval tells the admin that an update needs approval, once for
// each offered version.
func (m *Manager) notifyApproval(id string, c *InstalledState, ev updateEval) {
	if ev.state != stateNeedsApproval || ev.cand == nil {
		return
	}
	key := "approval|" + ev.cand.Image
	if ev.revoked {
		key += "|revoked"
	}
	if c.Notified == key {
		return
	}
	if _, err := m.modify(id, func(c *InstalledState) { c.Notified = key }); err != nil {
		return
	}
	n := Notice{
		Level:       NoticeWarning,
		Title:       fmt.Sprintf("%s update needs approval", c.Name),
		Body:        fmt.Sprintf("Version %s asks for more than %s: %s.", ev.cand.Version, c.Version, strings.Join(ev.reasons, "; ")),
		CollapseKey: "client-update:" + id,
		Link:        clientLink(id),
	}
	if ev.revoked {
		n.Level = NoticeError
		n.Title = fmt.Sprintf("%s is revoked and needs an update", c.Name)
		n.Body = fmt.Sprintf("The installed version %s has been revoked. Version %s needs approval: %s. The client keeps running until it is approved.", c.Version, ev.cand.Version, strings.Join(ev.reasons, "; "))
	}
	m.notify(n)
}

// schedulerTick resumes updates that are not being driven, then, with none
// in progress, starts the next automatic update: in the window, or at once
// if the installed version is revoked. One client updates at a time.
func (m *Manager) schedulerTick(ctx context.Context) {
	if ctx.Err() != nil || m.bg.Err() != nil {
		return
	}
	want := m.desired()
	ids := make([]string, 0, len(want))
	for id := range want {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	busy := false
	for _, id := range ids {
		if want[id].Update != nil {
			busy = true
			m.startDrive(id)
		}
	}
	if busy {
		return
	}
	open := m.windowOpen(m.now())
	snap := m.cat.Snapshot()
	asked, held := false, false
	for _, id := range ids {
		c := want[id]
		ev := m.evaluate(c, snap)
		if !ev.auto || !(open || ev.revoked) {
			continue
		}
		// The OS goes first. It is asked only when there is something to
		// start, and once per tick, whether or not the version is revoked.
		if !asked {
			asked, held = true, m.holding(ctx, false)
		}
		if held {
			return
		}
		if m.startAuto(ctx, c, ev) {
			return
		}
	}
}

// startAuto starts an automatic update. It reports whether one was started.
func (m *Manager) startAuto(ctx context.Context, c *InstalledState, ev updateEval) bool {
	eng, info, err := m.requireEngine(ctx)
	if err != nil {
		return false
	}
	if reason := m.snapshotPreflight(ctx, eng, c); reason != "" {
		// Without a snapshot an admin has to approve it.
		_, _ = m.modify(c.ClientID, func(c *InstalledState) {
			c.SnapshotRefusal = &SnapshotRefusal{Image: ev.cand.Image, Reason: reason}
		})
		if cur := m.installed(c.ClientID); cur != nil {
			m.notifyApproval(c.ClientID, cur, m.evaluate(cur, m.cat.Snapshot()))
		}
		return false
	}
	target := targetFor(ev.cand, info, c.ConfigJSON, c.DevicePaths, c.CompanionDevices)
	if err := m.beginUpdate(c.ClientID, target, true, false); err != nil {
		log.Warnf("installer: %s: cannot start the update: %s", c.ClientID, err)
		return false
	}
	log.Infof("installer: %s: updating %s to %s", c.ClientID, c.Version, target.Version)
	return true
}

// targetFor is the update target for a catalogue version.
func targetFor(v *wcat.ClientVersion, info engine.Info, configJSON string, devices []string, companionDevices map[string]map[string]string) UpdateTarget {
	return UpdateTarget{
		Version:     v.Version,
		Image:       v.Image,
		Manifest:    v.Manifest,
		Layers:      append([]wcat.ImageLayer(nil), v.Layers["linux/"+info.Arch]...),
		ConfigJSON:  configJSON,
		DevicePaths: append([]string(nil), devices...),

		CompanionDevices: pruneCompanionDevices(&v.Manifest, companionDevices),
	}
}

// modify changes an installed client and saves the state, without counting
// as an update of the client. It returns the changed copy, or NotFound.
func (m *Manager) modify(id string, change func(*InstalledState)) (*InstalledState, error) {
	return m.modifyIf(id, nil, change)
}

// modifyIf is modify, but first calls check under the same lock, and makes no
// change if it returns an error.
func (m *Manager) modifyIf(id string, check func(*InstalledState) error, change func(*InstalledState)) (*InstalledState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.state.Clients[id]
	if !ok {
		return nil, notInstalled(id)
	}
	if check != nil {
		if err := check(c); err != nil {
			return nil, err
		}
	}
	before := c.clone()
	change(c)
	if err := m.saveLocked(); err != nil {
		m.state.Clients[id] = before
		return nil, status.Errorf(codes.Internal, "save state: %s", err)
	}
	return c.clone(), nil
}

// beginUpdate records an update and starts driving it. It does not wait for
// the reconcile that may be running: the pull does not touch the container.
func (m *Manager) beginUpdate(id string, target UpdateTarget, auto, noSnapshot bool) error {
	if _, err := m.modifyIf(id, func(c *InstalledState) error {
		if c.Update != nil {
			return status.Errorf(codes.FailedPrecondition, "client %q is already being updated", id)
		}
		// Checked with the update recorded in one step, so it cannot
		// slip in after an OS install was accepted; see BeginOSInstall.
		return m.osInstallHoldLocked()
	}, func(c *InstalledState) {
		c.Update = &UpdateOp{Kind: opUpdate, Step: stepPull, Target: target, Auto: auto, NoSnapshot: noSnapshot, StartedAt: m.now()}
		c.LastUpdateError = ""
		c.Attempt = nil
		c.SnapshotRefusal = nil
	}); err != nil {
		return err
	}
	m.startDrive(id)
	return nil
}

// beginRollback records a rollback and starts driving it. It waits for any
// reconcile to finish, which must not see the container while it is torn
// down.
func (m *Manager) beginRollback(id string, automatic bool, reason string) error {
	m.reconcileMu.Lock()
	_, err := m.modifyIf(id, func(c *InstalledState) error {
		if c.Update != nil {
			return updating(id)
		}
		if automatic {
			return nil
		}
		return m.osInstallHoldLocked()
	}, func(c *InstalledState) {
		c.Update = &UpdateOp{
			Kind: opRollback, Step: stepRestore, Automatic: automatic, Reason: reason, StartedAt: m.now(),
			Target: UpdateTarget{Version: c.Version, Image: c.Image},
		}
	})
	m.reconcileMu.Unlock()
	if err != nil {
		return err
	}
	m.startDrive(id)
	return nil
}

// --- Driving an update.

// resumeUpdates carries on the updates and rollbacks a restart interrupted.
func (m *Manager) resumeUpdates() {
	for id, c := range m.desired() {
		if c.Update != nil {
			log.Infof("installer: %s: resuming the %s at %q", id, c.Update.Kind, c.Update.Step)
			m.startDrive(id)
		}
	}
}

// startDrive drives the client's update in the background, unless it is
// already being driven.
func (m *Manager) startDrive(id string) {
	m.mu.Lock()
	if m.running[id] || m.bg.Err() != nil {
		m.mu.Unlock()
		return
	}
	m.running[id] = true
	m.mu.Unlock()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer func() {
			m.mu.Lock()
			delete(m.running, id)
			m.mu.Unlock()
			m.changed()
		}()
		m.drive(m.bg, id)
	}()
}

// errStopped means the update goroutine should end without changing the
// saved state: core is shutting down, or a test simulates a crash.
var errStopped = errors.New("stopped")

func (m *Manager) hook(id, step string) error {
	if m.stepHook != nil {
		if err := m.stepHook(id, step); err != nil {
			return fmt.Errorf("%w: %s", errStopped, err)
		}
	}
	return nil
}

// drive runs the client's saved update or rollback to its end.
func (m *Manager) drive(ctx context.Context, id string) {
	for ctx.Err() == nil {
		c := m.installed(id)
		if c == nil || c.Update == nil {
			return
		}
		var done bool
		var err error
		if c.Update.Kind == opRollback {
			err = m.stepRollback(ctx, c)
			done = err == nil
		} else {
			done, err = m.stepUpdate(ctx, c)
		}
		if err != nil {
			if !m.stepFailed(ctx, c, err) {
				return
			}
			continue
		}
		if done {
			return
		}
	}
}

// stepUpdate does the saved step of an update and saves the next. It
// reports whether the update is over.
func (m *Manager) stepUpdate(ctx context.Context, c *InstalledState) (done bool, err error) {
	id, op := c.ClientID, c.Update
	if err := m.hook(id, opUpdate+":"+op.Step); err != nil {
		return false, err
	}
	switch op.Step {
	case stepPull:
		if err := m.stepPull(ctx, c); err != nil {
			return false, err
		}
		return false, m.setStep(id, stepStop)
	case stepStop:
		if err := m.stepStop(ctx, c); err != nil {
			return false, err
		}
		return false, m.setStep(id, stepSnapshot)
	case stepSnapshot:
		return false, m.stepSnapshot(ctx, c)
	case stepHealth:
		return true, m.stepHealth(ctx, c)
	}
	return false, fmt.Errorf("unknown update step %q", op.Step)
}

// setStep saves the next step. It waits for a reconcile in progress, so the
// next one sees whose the container is.
func (m *Manager) setStep(id, step string) error {
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()
	_, err := m.modify(id, func(c *InstalledState) {
		if c.Update != nil {
			c.Update.Step = step
		}
	})
	return err
}

// stepFailed ends an update step that failed. It reports whether the update
// went on as a rollback, which the caller drives.
func (m *Manager) stepFailed(ctx context.Context, c *InstalledState, err error) bool {
	id := c.ClientID
	if errors.Is(err, errStopped) || ctx.Err() != nil {
		// A restart repeats the step.
		return false
	}
	op := c.Update
	if op.Kind == opRollback {
		// The container is gone or the data half restored: the next
		// scheduler tick tries again.
		log.Warnf("installer: %s: rollback: %s", id, err)
		_, _ = m.modify(id, func(c *InstalledState) {
			if c.Update != nil {
				c.Update.Err = err.Error()
			}
		})
		return false
	}
	log.Warnf("installer: %s: update to %s: %s at %q", id, op.Target.Version, err, op.Step)
	if op.Step == stepHealth {
		// The new version is recorded, so go back to the old.
		if rerr := m.beginRollbackFromHealth(id, err.Error()); rerr != nil {
			log.Warnf("installer: %s: %s", id, rerr)
			return false
		}
		return true
	}
	m.abandonUpdate(ctx, c, err)
	return false
}

// beginRollbackFromHealth turns a failed health check into a rollback.
func (m *Manager) beginRollbackFromHealth(id, reason string) error {
	m.reconcileMu.Lock()
	_, err := m.modify(id, func(c *InstalledState) {
		if c.Update == nil {
			return
		}
		c.Update = &UpdateOp{
			Kind: opRollback, Step: stepRestore, Automatic: true, Reason: reason, StartedAt: m.now(),
			Target: UpdateTarget{Version: c.Version, Image: c.Image},
		}
	})
	m.reconcileMu.Unlock()
	return err
}

// abandonUpdate ends an update that failed before it changed the client's
// state: the old container is started again by reconcile.
func (m *Manager) abandonUpdate(ctx context.Context, c *InstalledState, err error) {
	id, op := c.ClientID, c.Update
	tooBig := errors.Is(err, errSnapshotTooBig)
	m.reconcileMu.Lock()
	_, merr := m.modify(id, func(c *InstalledState) {
		c.Update = nil
		if tooBig {
			c.SnapshotRefusal = &SnapshotRefusal{Image: op.Target.Image, Reason: "no snapshot possible: " + err.Error()}
			return
		}
		c.LastUpdateError = err.Error()
		c.Attempt = &UpdateAttempt{Image: op.Target.Image, At: m.now(), Err: err.Error()}
	})
	m.reconcileMu.Unlock()
	if merr != nil {
		log.Warnf("installer: %s: %s", id, merr)
		return
	}
	// The old container may have been stopped.
	_ = m.reconcileOne(context.WithoutCancel(ctx), id, false)
	if tooBig {
		if cur := m.installed(id); cur != nil {
			m.notifyApproval(id, cur, m.evaluate(cur, m.cat.Snapshot()))
		}
		return
	}
	m.notify(Notice{
		Level:       NoticeWarning,
		Title:       fmt.Sprintf("%s update failed", c.Name),
		Body:        fmt.Sprintf("Updating to %s failed and %s keeps running: %s.", op.Target.Version, c.Version, err),
		CollapseKey: "client-update:" + id,
		Link:        clientLink(id),
	})
}

// stepPull pulls the new images: the client's, and those of the companions
// the new settings enable. The old containers keep running.
func (m *Manager) stepPull(ctx context.Context, c *InstalledState) error {
	eng, info, err := m.requireEngine(ctx)
	if err != nil {
		return err
	}
	id, t := c.ClientID, &c.Update.Target
	companions, err := t.Manifest.EnabledCompanions(t.ConfigJSON)
	if err != nil {
		return err
	}
	defer func() {
		m.mu.Lock()
		delete(m.updPulls, id)
		m.mu.Unlock()
		m.changed()
	}()
	ready, err := m.imageReady(ctx, eng, info, t.Image)
	if err != nil {
		return err
	}
	if !ready {
		// Only the client's image reports progress.
		p := &pull{prog: newPullProgress(t.Layers)}
		m.mu.Lock()
		m.updPulls[id] = p
		m.mu.Unlock()
		m.changed()
		if err := m.pullForUpdate(ctx, eng, info, t.Image, p); err != nil {
			return err
		}
	}
	for _, comp := range companions {
		ready, err := m.imageReady(ctx, eng, info, comp.Image)
		if err == nil && !ready {
			err = m.pullForUpdate(ctx, eng, info, comp.Image, &pull{prog: newPullProgress(nil)})
		}
		if err != nil {
			return fmt.Errorf("companion %s: %w", comp.ID, err)
		}
	}
	return nil
}

// pullForUpdate pulls one image of an update and checks it.
func (m *Manager) pullForUpdate(ctx context.Context, eng engine.Engine, info engine.Info, ref string, p *pull) error {
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	p.stall = time.AfterFunc(m.stallTimeout, func() {
		m.mu.Lock()
		p.stalled = true
		m.mu.Unlock()
		cancel()
	})
	defer p.stall.Stop()

	err := eng.PullImage(pctx, ref, func(ev engine.PullEvent) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if p.prog.add(ev, m.now()) {
			p.stall.Reset(m.stallTimeout)
			m.changed()
		}
	})
	m.mu.Lock()
	stalled := p.stalled
	m.mu.Unlock()
	if err != nil {
		if stalled {
			return fmt.Errorf("pull stalled: no progress for %s", m.stallTimeout)
		}
		return err
	}
	ready, err := m.imageReady(ctx, eng, info, ref)
	if err != nil {
		return err
	}
	if !ready {
		return fmt.Errorf("image %s is missing after the pull", ref)
	}
	return nil
}

// updatePull is the progress of the client's update pull, if one is running.
func (m *Manager) updatePull(id string) *pull {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.updPulls[id]
}

// stepStop stops the containers, companions first, and waits for core to see
// the client leave.
func (m *Manager) stepStop(ctx context.Context, c *InstalledState) error {
	eng, _, err := m.requireEngine(ctx)
	if err != nil {
		return err
	}
	list, err := m.clientContainers(ctx, eng, c.ClientID)
	if err != nil {
		return fmt.Errorf("list containers: %w", err)
	}
	for _, it := range companionsFirst(list) {
		if isUp(it.State) {
			if err := eng.StopContainer(ctx, it.ID, stopTimeoutSeconds); err != nil && !errors.Is(err, engine.ErrNotFound) {
				return fmt.Errorf("stop: %w", err)
			}
		}
	}
	// The health check wants to see the new container connect, so the old
	// connection must be gone first.
	deadline := time.Now().Add(m.upd.offlineWait)
	for m.pairing.IsOnline(c.WoodhouseClientID) && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(m.upd.pollInterval, 100*time.Millisecond)):
		}
	}
	return nil
}

// stepSnapshot copies /data aside, then switches the client to the new
// version.
func (m *Manager) stepSnapshot(ctx context.Context, c *InstalledState) error {
	id, op := c.ClientID, c.Update
	snapshotted := !op.NoSnapshot
	var companions []string
	if snapshotted {
		eng, _, err := m.requireEngine(ctx)
		if err != nil {
			return err
		}
		if companions, err = m.takeSnapshots(ctx, eng, c); err != nil {
			return err
		}
	}
	// The snapshot replaces the last one, so what it was for goes first.
	if _, err := m.modify(id, func(c *InstalledState) { c.Previous = nil }); err != nil {
		return err
	}
	if snapshotted {
		m.removeSnapshotFiles(id, ".tar")
		for _, comp := range append([]string{""}, companions...) {
			path := m.snapshotPath(id, comp)
			if err := os.Rename(path+".new", path); err != nil {
				return fmt.Errorf("keep snapshot: %w", err)
			}
		}
	} else {
		m.removeSnapshot(id)
	}
	return m.switchTo(ctx, id, snapshotted, companions)
}

// switchTo records the old version as Previous and the target as the
// desired state, in one saved change, then recreates the container.
func (m *Manager) switchTo(ctx context.Context, id string, snapshotted bool, companions []string) error {
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()
	cur := m.installed(id)
	if cur == nil || cur.Update == nil {
		return errors.New("the update is gone")
	}
	m.mu.Lock()
	holder, port := m.portClashLocked(&cur.Update.Target.Manifest)
	m.mu.Unlock()
	if holder != "" {
		return fmt.Errorf("%s port %d is already opened for the installed client %q", strings.ToUpper(port.Protocol), port.Port, holder)
	}
	_, err := m.update(id, func(c *InstalledState) {
		prev := &PreviousState{
			Version: c.Version, Image: c.Image, Manifest: c.Manifest, Layers: c.Layers,
			ConfigJSON: c.ConfigJSON, DevicePaths: c.DevicePaths,
			CompanionDevices: c.CompanionDevices, CompanionSnapshots: companions,
		}
		if snapshotted {
			prev.SnapshotAt = m.now()
		}
		c.Previous = prev
		t := c.Update.Target
		c.Version, c.Image, c.Manifest, c.Layers = t.Version, t.Image, t.Manifest, t.Layers
		c.Name, c.Kind = t.Manifest.Name, t.Manifest.Kind
		c.ConfigJSON, c.DevicePaths = t.ConfigJSON, t.DevicePaths
		c.CompanionDevices = t.CompanionDevices
		c.Update.Step = stepHealth
	})
	if err != nil {
		return err
	}
	// Recreates the container on the new digest. A failure shows up in the
	// health check.
	_ = m.reconcileOneLocked(ctx, id, false)
	return nil
}

// stepHealth waits for the updated client to connect and stay connected.
// A failure is returned; a pass ends the update.
func (m *Manager) stepHealth(ctx context.Context, c *InstalledState) error {
	id := c.ClientID
	if c.DesiredRunning {
		if err := m.reconcileOne(ctx, id, false); err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if err := m.waitHealthy(ctx, c); err != nil {
			return err
		}
	}
	return m.finishUpdate(ctx, id)
}

// waitHealthy is the health check: the client connects to core within the
// connect timeout, then stays connected for the stable time, and its
// container does not restart.
//
// With companions, the stable time starts once the client is connected and
// every enabled companion is running, which the connect timeout covers too.
// Until then a companion may restart, as it may be waiting for its client;
// from then on it must keep running.
//
// While the OS holds clients (it is being updated, and with it the machine
// may stop or reboot) the check waits: its clock does not run, and a
// disconnect or a container that stopped or restarted does not fail it.
// When the hold ends the check starts afresh, with the full connect timeout
// and stable time. A hold freezes one check for at most maxHealthHold in
// total.
func (m *Manager) waitHealthy(ctx context.Context, c *InstalledState) error {
	eng, _, err := m.requireEngine(ctx)
	if err != nil {
		return err
	}
	companions, err := c.Manifest.EnabledCompanions(c.ConfigJSON)
	if err != nil {
		return err
	}
	var (
		start       = time.Now()
		connectedAt time.Time
		upAt        time.Time // When the stable time started.
		baseline    = -1
		baselines   map[string]int // Restart counts of the companions at upAt.
		frozen      time.Duration  // Total time spent held.
		heldSince   time.Time
		ignoreHold  bool
	)
	ticker := time.NewTicker(m.upd.pollInterval)
	defer ticker.Stop()
	for {
		now := time.Now()
		if !ignoreHold && m.holding(ctx, false) {
			if heldSince.IsZero() {
				heldSince = now
				log.Infof("installer: %s: the health check waits while the operating system is updated", c.ClientID)
			}
			if frozen+now.Sub(heldSince) > maxHealthHold {
				log.Warnf("installer: %s: the operating system has held clients for over %s; the health check goes on", c.ClientID, maxHealthHold)
				ignoreHold = true
			}
		} else if !heldSince.IsZero() {
			frozen += now.Sub(heldSince)
			heldSince = time.Time{}
			// Starts afresh.
			start, connectedAt, baseline = now, time.Time{}, -1
			upAt, baselines = time.Time{}, nil
			log.Infof("installer: %s: the health check goes on", c.ClientID)
		}
		if heldSince.IsZero() {
			if err := m.checkContainer(ctx, eng, c, &baseline); err != nil {
				return err
			}
			online := m.pairing.IsOnline(c.WoodhouseClientID)
			switch {
			case connectedAt.IsZero() && online:
				connectedAt = now
			case connectedAt.IsZero() && now.Sub(start) >= m.upd.connectTimeout:
				return fmt.Errorf("the client did not connect to core within %s", m.upd.connectTimeout)
			case !connectedAt.IsZero() && !online:
				return errors.New("the client disconnected from core again")
			}
			restarts, down, err := m.checkCompanionContainers(ctx, eng, c, companions)
			if err != nil {
				return err
			}
			switch {
			case !upAt.IsZero():
				if down != nil {
					return down
				}
				for _, comp := range companions {
					if restarts[comp.ID] > baselines[comp.ID] {
						return fmt.Errorf("companion %s: the container restarted", comp.ID)
					}
				}
			case !connectedAt.IsZero() && down == nil:
				upAt, baselines = now, restarts
			case !connectedAt.IsZero() && now.Sub(start) >= m.upd.connectTimeout:
				return fmt.Errorf("not up within %s: %w", m.upd.connectTimeout, down)
			}
			if !upAt.IsZero() && now.Sub(upAt) >= m.upd.stableTime {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// checkCompanionContainers looks at the companions' containers. down says
// which are not running, or nil; restarts are the counts of those that are.
func (m *Manager) checkCompanionContainers(ctx context.Context, eng engine.Engine, c *InstalledState, companions []wcat.Companion) (restarts map[string]int, down, err error) {
	if len(companions) == 0 {
		return nil, nil, nil
	}
	list, err := m.clientContainers(ctx, eng, c.ClientID)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, fmt.Errorf("list containers: %w", err)
	}
	restarts = map[string]int{}
	var problems []string
	for _, comp := range companions {
		problem := "the container is missing"
		for _, it := range withoutTemp(containersOf(list, comp.ID)) {
			info, err := eng.InspectContainer(ctx, it.ID)
			if errors.Is(err, engine.ErrNotFound) {
				continue
			}
			if err != nil {
				if ctx.Err() != nil {
					return nil, nil, ctx.Err()
				}
				return nil, nil, fmt.Errorf("inspect container: %w", err)
			}
			problem = ""
			if info.Status != "running" {
				problem = fmt.Sprintf("the container is %s (exit code %d)", info.Status, info.ExitCode)
			}
			restarts[comp.ID] = info.RestartCount
			break
		}
		if problem == "" {
			continue
		}
		if e := m.statusOf(c.ClientID).companions[comp.ID].err; e != "" {
			problem += ": " + e
		}
		problems = append(problems, "companion "+comp.ID+": "+problem)
	}
	if len(problems) > 0 {
		down = errors.New(strings.Join(problems, "; "))
	}
	return restarts, down, nil
}

// checkContainer fails if the client's container is not running, or has
// restarted since the first look (baseline).
func (m *Manager) checkContainer(ctx context.Context, eng engine.Engine, c *InstalledState, baseline *int) error {
	list, err := m.clientContainers(ctx, eng, c.ClientID)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("list containers: %w", err)
	}
	for _, it := range withoutTemp(containersOf(list, "")) {
		info, err := eng.InspectContainer(ctx, it.ID)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("inspect container: %w", err)
		}
		if info.Status != "running" {
			msg := fmt.Sprintf("the container is %s (exit code %d)", info.Status, info.ExitCode)
			if e := m.statusOf(c.ClientID).err; e != "" {
				msg += ": " + e
			}
			return errors.New(msg)
		}
		if *baseline < 0 {
			*baseline = info.RestartCount
		} else if info.RestartCount > *baseline {
			return errors.New("the container restarted")
		}
		return nil
	}
	msg := "the container is missing"
	if e := m.statusOf(c.ClientID).err; e != "" {
		msg += ": " + e
	}
	return errors.New(msg)
}

// finishUpdate ends a healthy update.
func (m *Manager) finishUpdate(ctx context.Context, id string) error {
	var before *InstalledState
	c, err := m.modify(id, func(c *InstalledState) {
		before = c.clone()
		c.Update = nil
		c.LastUpdateError = ""
		c.Attempt = nil
	})
	if err != nil {
		return err
	}
	log.Infof("installer: %s: updated to %s", id, c.Version)
	body := fmt.Sprintf("%s was updated to %s.", c.Name, c.Version)
	if before.Previous != nil {
		body = fmt.Sprintf("%s was updated from %s to %s.", c.Name, before.Previous.Version, c.Version)
	}
	m.notify(Notice{Level: NoticeSuccess, Title: fmt.Sprintf("%s updated to %s", c.Name, c.Version), Body: body, CollapseKey: "client-update:" + id, Link: clientLink(id)})
	return nil
}

// stepRollback restores the data snapshot and the previous version's state.
func (m *Manager) stepRollback(ctx context.Context, c *InstalledState) error {
	id, op := c.ClientID, c.Update
	if err := m.hook(id, opRollback+":"+op.Step); err != nil {
		return err
	}
	p := c.Previous
	if p == nil {
		// Nothing to go back to: leave the client as it is.
		_, err := m.modify(id, func(c *InstalledState) {
			c.Update = nil
			c.LastUpdateError = "cannot roll back: there is no previous version"
		})
		return err
	}
	eng, _, err := m.requireEngine(ctx)
	if err != nil {
		return err
	}
	restored := false
	if !p.SnapshotAt.IsZero() {
		if _, serr := os.Stat(m.snapshotPath(id, "")); serr == nil {
			if err := m.restoreSnapshot(ctx, eng, c, ""); err != nil {
				return err
			}
			restored = true
		} else {
			log.Warnf("installer: %s: the snapshot is missing, rolling back without restoring the data", id)
		}
	}
	var lost []string // Companions whose snapshot is missing.
	for _, comp := range p.CompanionSnapshots {
		if _, serr := os.Stat(m.snapshotPath(id, comp)); serr != nil {
			log.Warnf("installer: %s: companion %s: the snapshot is missing, rolling back without restoring its data", id, comp)
			lost = append(lost, comp)
			continue
		}
		if err := m.restoreSnapshot(ctx, eng, c, comp); err != nil {
			return fmt.Errorf("companion %s: %w", comp, err)
		}
	}

	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()
	// Without a restore the container still has to go: it runs the
	// version being rolled back.
	failedImage, failedVersion := c.Image, c.Version
	_, err = m.update(id, func(c *InstalledState) {
		prev := c.Previous
		c.Version, c.Image, c.Manifest, c.Layers = prev.Version, prev.Image, prev.Manifest, prev.Layers
		c.Name, c.Kind = prev.Manifest.Name, prev.Manifest.Kind
		c.ConfigJSON, c.DevicePaths = prev.ConfigJSON, prev.DevicePaths
		c.CompanionDevices = prev.CompanionDevices
		c.Previous = nil
		c.Update = nil
		if !contains(c.FailedImages, failedImage) {
			c.FailedImages = append(c.FailedImages, failedImage)
		}
		c.FailedVersion = failedVersion
		c.LastUpdateError = ""
		if op.Automatic {
			c.LastUpdateError = fmt.Sprintf("%s failed its health check: %s", failedVersion, op.Reason)
		}
	})
	if err != nil {
		return err
	}
	m.removeSnapshot(id)
	// Recreates the container on the previous digest.
	_ = m.reconcileOneLocked(ctx, id, false)

	data := "its data was restored from the snapshot taken " + p.SnapshotAt.Format(time.RFC3339)
	if !restored {
		data = "its data was kept as it is, as there was no snapshot to restore"
	}
	if len(lost) > 0 {
		data += "; the data of " + strings.Join(lost, ", ") + " was kept as it is, as its snapshot is missing"
	}
	n := Notice{CollapseKey: "client-update:" + id, Link: clientLink(id)}
	if op.Automatic {
		n.Level = NoticeWarning
		n.Title = fmt.Sprintf("%s rolled back to %s", c.Name, p.Version)
		n.Body = fmt.Sprintf("Version %s failed its health check (%s) and was rolled back to %s; %s. It is not retried automatically.", failedVersion, op.Reason, p.Version, data)
	} else {
		n.Level = NoticeInfo
		n.Title = fmt.Sprintf("%s rolled back to %s", c.Name, p.Version)
		n.Body = fmt.Sprintf("%s was rolled back from %s to %s; %s.", c.Name, failedVersion, p.Version, data)
	}
	log.Infof("installer: %s: rolled back to %s", id, p.Version)
	m.notify(n)
	return nil
}
