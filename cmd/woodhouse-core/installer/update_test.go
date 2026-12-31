package installer

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/config"
	wcat "github.com/woodhouseio/woodhouse-sign/catalogue"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// --- Helpers.

const (
	// Digest characters of the example client's versions.
	v100, v110, v120, v130 = 'b', '1', '2', '3'

	udpPort = 9761
)

func port(proto string, n int) wcat.Port {
	return wcat.Port{Protocol: proto, Port: n, Description: "test port"}
}

// exv is a version of the example client. mut may change its manifest.
func exv(v string, digestChar byte, mut func(*wcat.ClientManifest)) wcat.ClientVersion {
	m := testManifest(exampleID, wcat.NetworkOutbound, ">=2.0 <3")
	if mut != nil {
		mut(&m)
	}
	return version(exampleID, v, digestChar, m)
}

func withPorts(ports ...wcat.Port) func(*wcat.ClientManifest) {
	return func(m *wcat.ClientManifest) {
		m.Permissions.Network = wcat.NetworkHost
		m.Permissions.Ports = ports
	}
}

func example(vs ...wcat.ClientVersion) wcat.Client { return wcat.Client{ID: exampleID, Versions: vs} }

// publish serves a new catalogue with the clients and fetches it.
func (h *harness) publish(clients ...wcat.Client) {
	h.t.Helper()
	h.serial++
	idx := &wcat.Index{
		Schema: wcat.SchemaVersion, Channel: "beta", Serial: 100 + h.serial,
		Issued: testNow.Add(-time.Hour), Expires: testNow.Add(24 * time.Hour), Clients: clients,
	}
	for _, image := range h.revoked {
		idx.Revoked = append(idx.Revoked, wcat.Revocation{Image: image, Reason: "test"})
	}
	h.serve(idx)
	if err := h.refresh(); err != nil {
		h.t.Fatal(err)
	}
}

func image(id string, digestChar byte) string {
	return "example.com/woodhouse/" + id + "@" + digest(digestChar)
}

// updateHarness has fast health checks, the update window always open and
// every container connecting to core as soon as it starts, except those of
// the images in neverConnect, which exit at once.
type updateHarness struct {
	*harness
	crash map[string]bool // Images whose containers run but never connect.
}

func newUpdateHarness(t *testing.T, tune ...func(*config.InstallerUpdatesConfig)) *updateHarness {
	t.Helper()
	return newUpdateHarnessWith(t, nil, tune...)
}

func newUpdateHarnessWith(t *testing.T, extra []harnessOption, tune ...func(*config.InstallerUpdatesConfig)) *updateHarness {
	t.Helper()
	h := newHarness(t, append(extra, withUpdates(func(u *config.InstallerUpdatesConfig) {
		u.WindowAlwaysOpen = true
		u.HealthConnectTimeout = 300 * time.Millisecond
		u.HealthStableTime = 100 * time.Millisecond
		u.HealthPollInterval = 10 * time.Millisecond
		for _, f := range tune {
			f(u)
		}
	}))...)
	uh := &updateHarness{harness: h, crash: map[string]bool{}}
	h.eng.onStart = func(c *fakeContainer) {
		if c.state == "running" && !uh.crash[c.req.Image] {
			h.pair.setOnline(c.req.Labels[labelClient], true)
		}
	}
	h.eng.onStop = func(c *fakeContainer) { h.pair.setOnline(c.req.Labels[labelClient], false) }
	return uh
}

// installExample publishes the versions and installs the first as a
// running, connected client with some data.
func (h *updateHarness) installExample(first wcat.ClientVersion, more ...wcat.ClientVersion) {
	h.t.Helper()
	h.publish(example(first))
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	h.eng.mu.Lock()
	h.eng.volData[volumeName(h.m.instanceID, exampleID)] = []byte("data-v1")
	h.eng.mu.Unlock()
	if len(more) > 0 {
		h.publish(example(append([]wcat.ClientVersion{first}, more...)...))
	}
}

func (h *harness) data() string {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	return string(h.eng.volData[volumeName(h.m.instanceID, exampleID)])
}

func (h *harness) updateOf(id string) *clientsapi.ClientUpdate { return h.list()[id].Update }

func (h *harness) wantState(id string, want clientsapi.UpdateState) *clientsapi.ClientUpdate {
	h.t.Helper()
	u := h.updateOf(id)
	if u.State != want {
		h.t.Fatalf("update state = %s, want %s (%+v)", u.State, want, u)
	}
	return u
}

func (h *harness) tick() {
	h.t.Helper()
	h.m.schedulerTick(bg)
	h.settle()
}

func (h *harness) notices() []string {
	var out []string
	for _, n := range h.notes.all() {
		out = append(out, n.Title)
	}
	return out
}

// --- Decisions.

func TestUpdateDecisions(t *testing.T) {
	const wide = `{"type":"object","properties":{"name":{"type":"string"}},"required":["name"],"additionalProperties":false}`
	serialDev := wcat.Device{Kind: wcat.DeviceSerial, Description: "Radio"}
	tests := []struct {
		name      string
		installed wcat.ClientVersion
		offered   []wcat.ClientVersion
		state     clientsapi.UpdateState
		version   string
		growth    int
		paths     bool
		config    bool
	}{
		{"nothing newer", exv("1.0.0", v100, nil), nil, clientsapi.UpdateState_UPDATE_STATE_NONE, "", 0, false, false},
		{"same permissions", exv("1.0.0", v100, nil), []wcat.ClientVersion{exv("1.1.0", v110, nil)}, clientsapi.UpdateState_UPDATE_STATE_SCHEDULED, "1.1.0", 0, false, false},
		{"newest wins", exv("1.0.0", v100, nil), []wcat.ClientVersion{exv("1.1.0", v110, nil), exv("1.2.0", v120, nil)}, clientsapi.UpdateState_UPDATE_STATE_SCHEDULED, "1.2.0", 0, false, false},
		{"network widens", exv("1.0.0", v100, nil), []wcat.ClientVersion{exv("1.1.0", v110, withPorts())}, clientsapi.UpdateState_UPDATE_STATE_NEEDS_APPROVAL, "1.1.0", 1, false, false},
		{"new port", exv("1.0.0", v100, withPorts(port("udp", 9761))),
			[]wcat.ClientVersion{exv("1.1.0", v110, withPorts(port("udp", 9761), port("tcp", 9762)))}, clientsapi.UpdateState_UPDATE_STATE_NEEDS_APPROVAL, "1.1.0", 1, false, false},
		{"same ports", exv("1.0.0", v100, withPorts(port("udp", 9761))),
			[]wcat.ClientVersion{exv("1.1.0", v110, withPorts(port("udp", 9761)))}, clientsapi.UpdateState_UPDATE_STATE_SCHEDULED, "1.1.0", 0, false, false},
		{"permissions shrink", exv("1.0.0", v100, withPorts(port("udp", 9761))),
			[]wcat.ClientVersion{exv("1.1.0", v110, nil)}, clientsapi.UpdateState_UPDATE_STATE_SCHEDULED, "1.1.0", 0, false, false},
		{"new device", exv("1.0.0", v100, nil),
			[]wcat.ClientVersion{exv("1.1.0", v110, func(m *wcat.ClientManifest) { m.Permissions.Devices = []wcat.Device{serialDev} })},
			clientsapi.UpdateState_UPDATE_STATE_NEEDS_APPROVAL, "1.1.0", 1, true, false},
		{"config no longer valid", exv("1.0.0", v100, nil),
			[]wcat.ClientVersion{exv("1.1.0", v110, func(m *wcat.ClientManifest) { m.Config = []byte(wide) })},
			clientsapi.UpdateState_UPDATE_STATE_NEEDS_APPROVAL, "1.1.0", 0, false, true},
		{"not compatible is not offered", exv("1.0.0", v100, nil),
			[]wcat.ClientVersion{exv("1.1.0", v110, nil), exv("1.2.0", v120, func(m *wcat.ClientManifest) { m.CoreAPI = ">=3" })},
			clientsapi.UpdateState_UPDATE_STATE_SCHEDULED, "1.1.0", 0, false, false},
		{"only incompatible", exv("1.0.0", v100, nil),
			[]wcat.ClientVersion{exv("1.2.0", v120, func(m *wcat.ClientManifest) { m.CoreAPI = ">=3" })},
			clientsapi.UpdateState_UPDATE_STATE_NONE, "", 0, false, false},
		{"release candidates are not offered to a stable client", exv("1.0.0", v100, nil),
			[]wcat.ClientVersion{exv("1.1.0-rc.1", v110, nil)}, clientsapi.UpdateState_UPDATE_STATE_NONE, "", 0, false, false},
		{"release candidates are offered to a candidate", exv("1.0.0-rc.1", v100, nil),
			[]wcat.ClientVersion{exv("1.0.0-rc.2", v110, nil)}, clientsapi.UpdateState_UPDATE_STATE_SCHEDULED, "1.0.0-rc.2", 0, false, false},
		{"older is not offered", exv("1.1.0", v110, nil), []wcat.ClientVersion{exv("1.0.0", v100, nil)}, clientsapi.UpdateState_UPDATE_STATE_NONE, "", 0, false, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := newUpdateHarness(t)
			h.installExample(test.installed, append([]wcat.ClientVersion{test.installed}, test.offered...)[1:]...)
			u := h.updateOf(exampleID)
			if u.State != test.state || u.AvailableVersion != test.version {
				t.Fatalf("state %s version %q, want %s %q (%+v)", u.State, u.AvailableVersion, test.state, test.version, u)
			}
			if len(u.PermissionIncrease) != test.growth || u.NeedsDevicePaths != test.paths || u.NeedsConfig != test.config {
				t.Errorf("update = %+v", u)
			}
			if (test.state == clientsapi.UpdateState_UPDATE_STATE_NEEDS_APPROVAL) != (len(u.ApprovalReasons) > 0) {
				t.Errorf("approval reasons = %v", u.ApprovalReasons)
			}
			if test.version != "" && (u.AvailableImage == "" || u.AvailablePermissions == nil || u.AvailableConfigSchemaJson == "") {
				t.Errorf("available details missing: %+v", u)
			}
		})
	}
}

func TestUpdateRevokedNotOffered(t *testing.T) {
	h := newUpdateHarness(t)
	h.revoked = []string{image(exampleID, v120)}
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil), exv("1.2.0", v120, nil))
	if u := h.updateOf(exampleID); u.AvailableVersion != "1.1.0" {
		t.Errorf("offered %q, want 1.1.0", u.AvailableVersion)
	}
}

func TestUpdatePortClashBlocks(t *testing.T) {
	h := newUpdateHarness(t)
	wideManifest := testManifest("woodhouse-wide", wcat.NetworkHost, ">=2.0 <3")
	holder := wcat.Client{ID: "woodhouse-wide", Versions: []wcat.ClientVersion{version("woodhouse-wide", "1.0.0", 'f', wideManifest)}}
	h.publish(example(exv("1.0.0", v100, nil)), holder)
	h.install(&clientsapi.InstallRequest{ClientId: "woodhouse-wide"})
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	// The installed holder has the port (an older release than the
	// catalogue's, which a catalogue cannot hold next to the new example).
	if _, err := h.m.modify("woodhouse-wide", func(c *InstalledState) {
		c.Manifest.Permissions.Ports = []wcat.Port{port("udp", udpPort)}
	}); err != nil {
		t.Fatal(err)
	}
	h.publish(example(exv("1.0.0", v100, nil), exv("1.1.0", v110, withPorts(port("udp", udpPort)))), holder)

	u := h.wantState(exampleID, clientsapi.UpdateState_UPDATE_STATE_BLOCKED)
	if !strings.Contains(u.BlockedReason, "9761") || !strings.Contains(u.BlockedReason, "woodhouse-wide") {
		t.Errorf("blocked reason = %q", u.BlockedReason)
	}
	_, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID, AcceptPermissions: true})
	wantCode(t, err, codes.FailedPrecondition)
	h.tick()
	if got := h.m.installed(exampleID); got.Version != "1.0.0" || got.Update != nil {
		t.Errorf("blocked update ran: %+v", got)
	}
	if len(h.notices()) != 0 {
		t.Errorf("notices = %v", h.notices())
	}
}

// --- The window.

func TestUpdateWindow(t *testing.T) {
	h := newUpdateHarness(t, func(u *config.InstallerUpdatesConfig) { u.WindowAlwaysOpen = false })
	at := func(day, hour, min int) time.Time { return time.Date(2030, 1, day, hour, min, 0, 0, time.UTC) }
	for _, test := range []struct {
		t    time.Time
		open bool
	}{
		{at(2, 1, 59), false}, {at(2, 2, 0), true}, {at(2, 4, 59), true}, {at(2, 5, 0), false}, {at(2, 12, 0), false},
	} {
		if got := h.m.windowOpen(test.t); got != test.open {
			t.Errorf("windowOpen(%s) = %t", test.t.Format("15:04"), got)
		}
	}
	if got := h.m.nextWindow(at(2, 12, 0)); !got.Equal(at(3, 2, 0)) {
		t.Errorf("nextWindow at noon = %s", got)
	}
	if got := h.m.nextWindow(at(2, 1, 0)); !got.Equal(at(2, 2, 0)) {
		t.Errorf("nextWindow before = %s", got)
	}
	if got := h.m.nextWindow(at(2, 3, 0)); !got.Equal(at(2, 3, 0)) {
		t.Errorf("nextWindow inside = %s", got)
	}

	// A window over midnight.
	h.m.upd.windowStart, h.m.upd.windowEnd = 23*60, 1*60
	for _, test := range []struct {
		t    time.Time
		open bool
	}{{at(2, 22, 59), false}, {at(2, 23, 0), true}, {at(3, 0, 30), true}, {at(3, 1, 0), false}} {
		if got := h.m.windowOpen(test.t); got != test.open {
			t.Errorf("wrapped windowOpen(%s) = %t", test.t.Format("15:04"), got)
		}
	}

	// The test override.
	h.m.upd.alwaysOpen = true
	if !h.m.windowOpen(at(2, 12, 0)) {
		t.Error("an always open window was closed")
	}
}

func TestUpdateOnlyAppliedInWindow(t *testing.T) {
	h := newUpdateHarness(t, func(u *config.InstallerUpdatesConfig) { u.WindowAlwaysOpen = false })
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	u := h.wantState(exampleID, clientsapi.UpdateState_UPDATE_STATE_SCHEDULED)
	if want := time.Date(2030, 1, 2, 2, 0, 0, 0, time.UTC).UnixMilli(); u.NextWindowMs != want {
		t.Errorf("next window = %d, want %d", u.NextWindowMs, want)
	}

	// Noon: closed, even though the catalogue was just fetched.
	h.m.checkUpdates(bg)
	h.settle()
	if got := h.m.installed(exampleID); got.Version != "1.0.0" || len(h.eng.callsWith("pull")) != 1 {
		t.Fatalf("updated outside the window: %s, calls %v", got.Version, h.eng.calls)
	}

	h.clock.set(time.Date(2030, 1, 2, 3, 0, 0, 0, time.UTC))
	h.tick()
	if got := h.m.installed(exampleID); got.Version != "1.1.0" || got.Update != nil {
		t.Fatalf("not updated in the window: %+v", got)
	}
	h.wantState(exampleID, clientsapi.UpdateState_UPDATE_STATE_NONE)
}

func TestUpdateOneClientAtATime(t *testing.T) {
	h := newUpdateHarness(t)
	h.eng.mu.Lock()
	h.eng.mu.Unlock()
	wideV := func(v string, c byte) wcat.ClientVersion {
		return version("woodhouse-wide", v, c, testManifest("woodhouse-wide", wcat.NetworkNone, ">=2.0 <3"))
	}
	h.publish(example(exv("1.0.0", v100, nil)), wcat.Client{ID: "woodhouse-wide", Versions: []wcat.ClientVersion{wideV("1.0.0", 'f')}})
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	h.install(&clientsapi.InstallRequest{ClientId: "woodhouse-wide"})
	h.publish(example(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil)),
		wcat.Client{ID: "woodhouse-wide", Versions: []wcat.ClientVersion{wideV("1.0.0", 'f'), wideV("1.1.0", 'e')}})

	release := h.eng.gatePulls()
	h.m.schedulerTick(bg)
	// The first by id is going; the second waits.
	waitFor(t, "the update to start", func() bool { return h.m.installed(exampleID).Update != nil })
	h.m.schedulerTick(bg)
	if h.m.installed("woodhouse-wide").Update != nil {
		t.Fatal("two clients updating at once")
	}
	release()
	h.settle()
	if h.m.installed(exampleID).Version != "1.1.0" || h.m.installed("woodhouse-wide").Version != "1.0.0" {
		t.Fatalf("versions = %s, %s", h.m.installed(exampleID).Version, h.m.installed("woodhouse-wide").Version)
	}
	h.tick()
	if h.m.installed("woodhouse-wide").Version != "1.1.0" {
		t.Errorf("the second client was not updated: %s", h.m.installed("woodhouse-wide").Version)
	}
}

// --- Applying an update.

func TestUpdateAppliesWithSnapshot(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	newImage := image(exampleID, v110)
	oldContainer := h.eng.byClient(exampleID)[0].name
	// The new version migrates the data when it starts.
	prevStart := h.eng.onStart
	h.eng.onStart = func(c *fakeContainer) {
		if c.req.Image == newImage {
			h.eng.mu.Lock()
			h.eng.volData[volumeName(h.m.instanceID, exampleID)] = []byte("data-v2")
			h.eng.mu.Unlock()
		}
		prevStart(c)
	}
	h.eng.clearCalls()

	h.tick()

	c := h.m.installed(exampleID)
	if c.Version != "1.1.0" || c.Image != newImage || c.Update != nil || c.Previous == nil || c.Previous.Version != "1.0.0" || c.Previous.SnapshotAt.IsZero() {
		t.Fatalf("state = %+v previous %+v", c, c.Previous)
	}
	if got := h.data(); got != "data-v2" {
		t.Errorf("data = %q", got)
	}
	snap, err := os.ReadFile(filepath.Join(h.dir, "client-snapshots", exampleID+".tar"))
	if err != nil || string(snap) != "data-v1" {
		t.Errorf("snapshot = %q, %v", snap, err)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "client-snapshots", exampleID+".tar.new")); err == nil {
		t.Error("the temporary snapshot was left behind")
	}
	// Order: pull, stop, snapshot, then the container on the new image.
	var seq []string
	for _, call := range h.eng.calls {
		seq = append(seq, strings.Fields(call)[0])
	}
	if got := strings.Join(seq, " "); !strings.HasPrefix(got, "pull stop copy-from") || !strings.Contains(got, "remove") || !strings.HasSuffix(got, "create start") {
		t.Errorf("calls = %s", got)
	}
	if containers := h.eng.byClient(exampleID); len(containers) != 1 || containers[0].req.Image != newImage || containers[0].name != oldContainer {
		t.Errorf("containers = %+v", containers)
	}
	u := h.updateOf(exampleID)
	if u.PreviousVersion != "1.0.0" || u.SnapshotAtMs == 0 || !u.CanRollback {
		t.Errorf("update = %+v", u)
	}
	if got := h.notices(); len(got) != 1 || !strings.Contains(got[0], "updated to 1.1.0") {
		t.Errorf("notices = %v", got)
	}
	if n := h.notes.all()[0]; n.Level != NoticeSuccess || n.Link != "/settings/store/"+exampleID {
		t.Errorf("notice = %+v", n)
	}
}

func TestUpdateOldContainerRunsDuringPull(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	release := h.eng.gatePulls()
	h.eng.pullEvents = nil
	h.m.schedulerTick(bg)
	waitFor(t, "the update to start", func() bool { return len(h.eng.callsWith("pull")) == 2 })

	if got := h.eng.byClient(exampleID)[0].state; got != "running" {
		t.Errorf("container is %s during the pull", got)
	}
	if len(h.eng.callsWith("stop")) != 0 {
		t.Error("the container was stopped before the pull ended")
	}
	u := h.updateOf(exampleID)
	if u.State != clientsapi.UpdateState_UPDATE_STATE_UPDATING || u.Phase != clientsapi.UpdatePhase_UPDATE_PHASE_PULLING || u.TargetVersion != "1.1.0" || u.Pull == nil {
		t.Errorf("update = %+v", u)
	}
	if st := h.list()[exampleID].State.Status; st != clientsapi.ContainerStatus_CONTAINER_STATUS_RUNNING {
		t.Errorf("container status = %s", st)
	}

	// Nothing else may touch the client meanwhile.
	for name, err := range map[string]error{
		"configure": func() error {
			_, err := h.svc.ConfigureClient(bg, &clientsapi.ConfigureClientRequest{ClientId: exampleID})
			return err
		}(),
		"stop": func() error {
			_, err := h.svc.StopClient(bg, &clientsapi.StopClientRequest{ClientId: exampleID})
			return err
		}(),
		"uninstall": func() error {
			_, err := h.svc.Uninstall(bg, &clientsapi.UninstallRequest{ClientId: exampleID, Data: clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_KEEP})
			return err
		}(),
		"update again": func() error {
			_, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID})
			return err
		}(),
		"rollback": func() error {
			_, err := h.svc.Rollback(bg, &clientsapi.RollbackRequest{ClientId: exampleID})
			return err
		}(),
	} {
		if status.Code(err) != codes.FailedPrecondition {
			t.Errorf("%s while updating: %v", name, err)
		}
	}
	release()
	h.settle()
	if h.m.installed(exampleID).Version != "1.1.0" {
		t.Error("the update did not finish")
	}
}

func TestUpdateNowNeedsNoWindow(t *testing.T) {
	h := newUpdateHarness(t, func(u *config.InstallerUpdatesConfig) { u.WindowAlwaysOpen = false })
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	resp, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Client.Update.State != clientsapi.UpdateState_UPDATE_STATE_UPDATING {
		t.Errorf("state = %s", resp.Client.Update.State)
	}
	h.settle()
	if h.m.installed(exampleID).Version != "1.1.0" {
		t.Error("not updated")
	}
}

func TestUpdateRPCValidation(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil), exv("1.2.0", v120, nil))
	for name, test := range map[string]struct {
		req  *clientsapi.UpdateRequest
		code codes.Code
	}{
		"not installed":   {&clientsapi.UpdateRequest{ClientId: "woodhouse-nope"}, codes.NotFound},
		"unknown version": {&clientsapi.UpdateRequest{ClientId: exampleID, Version: "9.9.9"}, codes.NotFound},
		"same version":    {&clientsapi.UpdateRequest{ClientId: exampleID, Version: "1.0.0"}, codes.FailedPrecondition},
		"bad config":      {&clientsapi.UpdateRequest{ClientId: exampleID, ConfigJson: `{"count":0}`}, codes.InvalidArgument},
		"extra paths":     {&clientsapi.UpdateRequest{ClientId: exampleID, DevicePaths: []string{"/dev/null"}}, codes.InvalidArgument},
	} {
		_, err := h.svc.Update(bg, test.req)
		if status.Code(err) != test.code {
			t.Errorf("%s: %v, want %s", name, err, test.code)
		}
	}
	if h.m.installed(exampleID).Update != nil {
		t.Fatal("a refused update started")
	}
	// An older but newer-than-installed version can be chosen.
	if _, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID, Version: "1.1.0"}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	if got := h.m.installed(exampleID).Version; got != "1.1.0" {
		t.Errorf("version = %s", got)
	}
	// Then nothing newer than 1.2.0 remains once there.
	h.tick()
	if got := h.m.installed(exampleID).Version; got != "1.2.0" {
		t.Errorf("version = %s", got)
	}
}

func TestUpdateNeedsApproval(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, withPorts(port("udp", udpPort))))
	u := h.wantState(exampleID, clientsapi.UpdateState_UPDATE_STATE_NEEDS_APPROVAL)
	if len(u.PermissionIncrease) == 0 || u.AvailablePermissions.Network != wcat.NetworkHost || len(u.AvailablePermissions.Ports) != 1 {
		t.Errorf("update = %+v", u)
	}

	// The scheduler leaves it alone.
	h.tick()
	if h.m.installed(exampleID).Version != "1.0.0" {
		t.Fatal("an update that needs approval was applied")
	}
	// So does a refusal.
	_, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID})
	wantCode(t, err, codes.FailedPrecondition)
	if !strings.Contains(err.Error(), "needs approval") || !strings.Contains(err.Error(), "9761") {
		t.Errorf("error = %v", err)
	}
	if len(h.m.FirewallRules()) != 0 {
		t.Errorf("rules = %v", h.m.FirewallRules())
	}

	// One notification per offered version, however often it is checked.
	h.m.checkUpdates(bg)
	h.m.checkUpdates(bg)
	notes := h.notes.all()
	if len(notes) != 1 || notes[0].Level != NoticeWarning || !strings.Contains(notes[0].Title, "needs approval") || !strings.Contains(notes[0].Body, "1.1.0") {
		t.Fatalf("notices = %+v", notes)
	}

	// Approving applies it and opens the port.
	if _, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID, AcceptPermissions: true}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	if got := h.m.installed(exampleID); got.Version != "1.1.0" {
		t.Fatalf("version = %s", got.Version)
	}
	rules := h.m.FirewallRules()
	if len(rules) != 1 || rules[0].Port != udpPort || rules[0].ClientID != exampleID {
		t.Errorf("rules = %v", rules)
	}
	if h.eng.byClient(exampleID)[0].req.HostConfig.NetworkMode != "host" {
		t.Error("the new container is not on the host network")
	}
	// A newer version prompts again.
	h.publish(example(exv("1.0.0", v100, nil), exv("1.1.0", v110, withPorts(port("udp", udpPort))), exv("1.2.0", v120, withPorts(port("udp", udpPort), port("tcp", 80)))))
	h.m.checkUpdates(bg)
	if got := h.notices(); len(got) != 3 { // needs approval, updated, needs approval
		t.Errorf("notices = %v", got)
	}
}

func TestUpdateNewSettingsAndDevices(t *testing.T) {
	h := newUpdateHarness(t)
	device := filepath.Join(t.TempDir(), "ttyUSB0")
	os.WriteFile(device, nil, 0o600)
	const needName = `{"type":"object","properties":{"name":{"type":"string"}},"required":["name"],"additionalProperties":false}`
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, func(m *wcat.ClientManifest) {
		m.Config = []byte(needName)
		m.Permissions.Devices = []wcat.Device{{Kind: wcat.DeviceSerial, Description: "Radio"}}
	}))
	u := h.wantState(exampleID, clientsapi.UpdateState_UPDATE_STATE_NEEDS_APPROVAL)
	if !u.NeedsConfig || !u.NeedsDevicePaths || u.ConfigError == "" {
		t.Fatalf("update = %+v", u)
	}
	for name, req := range map[string]*clientsapi.UpdateRequest{
		"no settings":    {ClientId: exampleID, AcceptPermissions: true, DevicePaths: []string{device}},
		"no device path": {ClientId: exampleID, AcceptPermissions: true, ConfigJson: `{"name":"x"}`},
	} {
		if _, err := h.svc.Update(bg, req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID, AcceptPermissions: true, ConfigJson: `{"name":"x"}`, DevicePaths: []string{device}}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	c := h.m.installed(exampleID)
	if c.Version != "1.1.0" || c.ConfigJSON != `{"name":"x"}` || len(c.DevicePaths) != 1 {
		t.Errorf("state = %+v", c)
	}
	if c.Previous.ConfigJSON != "{}" || len(c.Previous.DevicePaths) != 0 {
		t.Errorf("previous = %+v", c.Previous)
	}
}

func TestUpdateAutoSetting(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	if !h.updateOf(exampleID).AutoUpdate {
		t.Error("official clients update automatically by default")
	}
	resp, err := h.svc.SetAutoUpdate(bg, &clientsapi.SetAutoUpdateRequest{ClientId: exampleID, Enabled: false})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Client.Update.AutoUpdate || resp.Client.Update.State != clientsapi.UpdateState_UPDATE_STATE_AVAILABLE {
		t.Errorf("update = %+v", resp.Client.Update)
	}
	h.tick()
	if h.m.installed(exampleID).Version != "1.0.0" {
		t.Fatal("updated with automatic updates off")
	}
	// The setting survives a restart.
	m2 := h.newManager()
	if c := m2.installed(exampleID); c.AutoUpdate == nil || *c.AutoUpdate {
		t.Errorf("auto update = %v", c.AutoUpdate)
	}
	// Update now still works, and on again schedules.
	if _, err := h.svc.SetAutoUpdate(bg, &clientsapi.SetAutoUpdateRequest{ClientId: exampleID, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	h.wantState(exampleID, clientsapi.UpdateState_UPDATE_STATE_SCHEDULED)
	_, err = h.svc.SetAutoUpdate(bg, &clientsapi.SetAutoUpdateRequest{ClientId: "woodhouse-nope"})
	wantCode(t, err, codes.NotFound)

	// Not official: off unless turned on.
	if autoEnabled(&InstalledState{ClientID: "acme-thing"}) || !autoEnabled(&InstalledState{ClientID: "woodhouse-thing"}) {
		t.Error("the automatic update default is wrong")
	}
}

func TestUpdateDismiss(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, withPorts(port("udp", udpPort))))
	h.m.checkUpdates(bg)
	if len(h.notices()) != 1 {
		t.Fatalf("notices = %v", h.notices())
	}

	resp, err := h.svc.DismissUpdate(bg, &clientsapi.DismissUpdateRequest{ClientId: exampleID})
	if err != nil {
		t.Fatal(err)
	}
	if u := resp.Client.Update; u.State != clientsapi.UpdateState_UPDATE_STATE_NONE || u.AvailableVersion != "" || u.DismissedVersion != "1.1.0" {
		t.Errorf("update = %+v", u)
	}
	h.m.checkUpdates(bg)
	if len(h.notices()) != 1 {
		t.Errorf("a dismissed version was notified again: %v", h.notices())
	}
	// Dismissing never lowers the hidden version, and a bad one is refused.
	if _, err := h.svc.DismissUpdate(bg, &clientsapi.DismissUpdateRequest{ClientId: exampleID, Version: "0.5.0"}); err != nil {
		t.Fatal(err)
	}
	if got := h.m.installed(exampleID).DismissedVersion; got != "1.1.0" {
		t.Errorf("dismissed = %s", got)
	}
	_, err = h.svc.DismissUpdate(bg, &clientsapi.DismissUpdateRequest{ClientId: exampleID, Version: "banana"})
	wantCode(t, err, codes.InvalidArgument)
	// An admin can still apply it by hand.
	// A newer version is offered again, and is applied by the window.
	h.publish(example(exv("1.0.0", v100, nil), exv("1.1.0", v110, withPorts(port("udp", udpPort))), exv("1.2.0", v120, nil)))
	u := h.wantState(exampleID, clientsapi.UpdateState_UPDATE_STATE_SCHEDULED)
	if u.AvailableVersion != "1.2.0" {
		t.Errorf("offered %s", u.AvailableVersion)
	}
	_, err = h.svc.DismissUpdate(bg, &clientsapi.DismissUpdateRequest{ClientId: "woodhouse-nope"})
	wantCode(t, err, codes.NotFound)

	// A client with nothing offered has nothing to dismiss.
	h.tick()
	_, err = h.svc.DismissUpdate(bg, &clientsapi.DismissUpdateRequest{ClientId: exampleID})
	wantCode(t, err, codes.FailedPrecondition)
}

func TestUpdateDismissedIsNotApplied(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	if _, err := h.svc.DismissUpdate(bg, &clientsapi.DismissUpdateRequest{ClientId: exampleID}); err != nil {
		t.Fatal(err)
	}
	h.tick()
	if h.m.installed(exampleID).Version != "1.0.0" {
		t.Error("a dismissed version was applied by the scheduler")
	}
}

// --- Health and rollback.

func TestUpdateHealthFailureRollsBack(t *testing.T) {
	for name, fail := range map[string]func(h *updateHarness, bad string){
		"never connects": func(h *updateHarness, bad string) { h.crash[bad] = true },
		"exits":          func(h *updateHarness, bad string) { h.eng.exitOnStart[bad] = true },
	} {
		t.Run(name, func(t *testing.T) {
			h := newUpdateHarness(t)
			h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, withPorts(port("udp", udpPort))))
			bad := image(exampleID, v110)
			fail(h, bad)
			// The bad version corrupts the data before it dies.
			prevStart := h.eng.onStart
			h.eng.onStart = func(c *fakeContainer) {
				if c.req.Image == bad {
					h.eng.mu.Lock()
					h.eng.volData[volumeName(h.m.instanceID, exampleID)] = []byte("corrupt")
					h.eng.mu.Unlock()
				}
				prevStart(c)
			}
			if _, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID, AcceptPermissions: true}); err != nil {
				t.Fatal(err)
			}
			h.settle()

			c := h.m.installed(exampleID)
			if c.Version != "1.0.0" || c.Image != image(exampleID, v100) || c.Update != nil || c.Previous != nil {
				t.Fatalf("state = %+v", c)
			}
			if got := h.data(); got != "data-v1" {
				t.Errorf("data = %q, want the snapshot restored", got)
			}
			if len(h.m.FirewallRules()) != 0 {
				t.Errorf("the port stayed open: %v", h.m.FirewallRules())
			}
			// The old version runs again, from the old image.
			containers := h.eng.byClient(exampleID)
			if len(containers) != 1 || containers[0].req.Image != image(exampleID, v100) || containers[0].state != "running" {
				t.Errorf("containers = %+v", containers)
			}
			if _, err := os.Stat(filepath.Join(h.dir, "client-snapshots", exampleID+".tar")); err == nil {
				t.Error("the used snapshot was kept")
			}
			u := h.wantState(exampleID, clientsapi.UpdateState_UPDATE_STATE_ROLLED_BACK)
			if u.AvailableVersion != "1.1.0" || u.FailedVersion != "1.1.0" || u.LastError == "" || u.CanRollback {
				t.Errorf("update = %+v", u)
			}
			notes := h.notes.all()
			if len(notes) != 1 || notes[0].Level != NoticeWarning || !strings.Contains(notes[0].Title, "rolled back to 1.0.0") {
				t.Fatalf("notices = %+v", notes)
			}

			// It is not retried, however often the scheduler looks.
			h.eng.clearCalls()
			h.m.checkUpdates(bg)
			h.tick()
			if len(h.eng.callsWith("pull")) != 0 || h.m.installed(exampleID).Update != nil {
				t.Errorf("a rolled back version was retried: %v", h.eng.calls)
			}

			// A newer version is.
			h.publish(example(exv("1.0.0", v100, nil), exv("1.1.0", v110, withPorts(port("udp", udpPort))), exv("1.2.0", v120, nil)))
			h.wantState(exampleID, clientsapi.UpdateState_UPDATE_STATE_SCHEDULED)
			h.tick()
			if got := h.m.installed(exampleID).Version; got != "1.2.0" {
				t.Errorf("version = %s", got)
			}
		})
	}
}

func TestUpdateRetryOfFailedVersionByHand(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	bad := image(exampleID, v110)
	h.crash[bad] = true
	h.tick()
	h.wantState(exampleID, clientsapi.UpdateState_UPDATE_STATE_ROLLED_BACK)

	// Fixed since: an admin retries it.
	h.crash[bad] = false
	if _, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	if got := h.m.installed(exampleID).Version; got != "1.1.0" {
		t.Errorf("version = %s", got)
	}
}

// A failed version that needed approval says so again, and is refused without.
func TestUpdateRetryNeedsApprovalAgain(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, withPorts(port("udp", udpPort))))
	bad := image(exampleID, v110)
	h.crash[bad] = true
	update := func(accept bool) error {
		_, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID, AcceptPermissions: accept})
		h.settle()
		return err
	}
	if err := update(true); err != nil {
		t.Fatal(err)
	}
	u := h.wantState(exampleID, clientsapi.UpdateState_UPDATE_STATE_ROLLED_BACK)
	if len(u.ApprovalReasons) == 0 || len(u.PermissionIncrease) == 0 || len(u.AvailablePermissions.GetPorts()) != 1 {
		t.Errorf("update = %+v", u)
	}

	h.crash[bad] = false
	wantRefused(t, update(false), codes.FailedPrecondition, "needs approval")
	if err := update(true); err != nil {
		t.Fatal(err)
	}
	if got := h.m.installed(exampleID).Version; got != "1.1.0" {
		t.Errorf("version = %s", got)
	}
}

func TestUpdateDisconnectDuringStableTimeFails(t *testing.T) {
	h := newUpdateHarness(t, func(u *config.InstallerUpdatesConfig) { u.HealthStableTime = 400 * time.Millisecond })
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	newImage := image(exampleID, v110)
	prevStart := h.eng.onStart
	h.eng.onStart = func(c *fakeContainer) {
		prevStart(c)
		if c.req.Image == newImage {
			time.AfterFunc(100*time.Millisecond, func() { h.pair.setOnline(exampleID, false) })
		}
	}
	h.tick()
	if got := h.m.installed(exampleID); got.Version != "1.0.0" || len(got.FailedImages) != 1 {
		t.Errorf("state = %+v", got)
	}
}

func TestUpdateContainerRestartFails(t *testing.T) {
	h := newUpdateHarness(t, func(u *config.InstallerUpdatesConfig) { u.HealthStableTime = 400 * time.Millisecond })
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	newImage := image(exampleID, v110)
	prevStart := h.eng.onStart
	h.eng.onStart = func(c *fakeContainer) {
		prevStart(c)
		if c.req.Image == newImage {
			// Connected, but crash looping.
			time.AfterFunc(100*time.Millisecond, func() {
				h.eng.mu.Lock()
				h.eng.restarts[c.name] = 7
				h.eng.mu.Unlock()
			})
		}
	}
	h.tick()
	if got := h.m.installed(exampleID); got.Version != "1.0.0" || len(got.FailedImages) != 1 {
		t.Errorf("state = %+v", got)
	}
}

func TestUpdatePullFailureKeepsOldRunning(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	h.eng.pullErr = errors.New("registry unreachable")
	h.tick()
	c := h.m.installed(exampleID)
	if c.Version != "1.0.0" || c.Update != nil || c.Previous != nil {
		t.Fatalf("state = %+v", c)
	}
	if containers := h.eng.byClient(exampleID); len(containers) != 1 || containers[0].state != "running" || len(h.eng.callsWith("stop")) != 0 {
		t.Errorf("containers = %+v, calls %v", containers, h.eng.calls)
	}
	u := h.wantState(exampleID, clientsapi.UpdateState_UPDATE_STATE_FAILED)
	if !strings.Contains(u.LastError, "registry unreachable") {
		t.Errorf("update = %+v", u)
	}
	if got := h.notices(); len(got) != 1 || !strings.Contains(got[0], "update failed") {
		t.Errorf("notices = %v", got)
	}
	// Not retried straight away, but after the cooldown.
	h.eng.clearCalls()
	h.tick()
	if len(h.eng.callsWith("pull")) != 0 {
		t.Error("retried at once")
	}
	h.eng.pullErr = nil
	h.clock.advance(7 * time.Hour)
	h.tick()
	if h.m.installed(exampleID).Version != "1.1.0" {
		t.Error("not retried after the cooldown")
	}
}

func TestManualRollback(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, withPorts(port("udp", udpPort))))
	_, err := h.svc.Rollback(bg, &clientsapi.RollbackRequest{ClientId: exampleID})
	wantCode(t, err, codes.FailedPrecondition) // Nothing to go back to yet.
	_, err = h.svc.Rollback(bg, &clientsapi.RollbackRequest{ClientId: "woodhouse-nope"})
	wantCode(t, err, codes.NotFound)

	if _, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID, AcceptPermissions: true}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	h.eng.mu.Lock()
	h.eng.volData[volumeName(h.m.instanceID, exampleID)] = []byte("changed since")
	h.eng.mu.Unlock()
	if len(h.m.FirewallRules()) != 1 {
		t.Fatalf("rules = %v", h.m.FirewallRules())
	}

	resp, err := h.svc.Rollback(bg, &clientsapi.RollbackRequest{ClientId: exampleID})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Client.Update.Phase != clientsapi.UpdatePhase_UPDATE_PHASE_ROLLING_BACK {
		t.Errorf("update = %+v", resp.Client.Update)
	}
	h.settle()
	c := h.m.installed(exampleID)
	if c.Version != "1.0.0" || c.Update != nil || c.Previous != nil || len(h.m.FirewallRules()) != 0 {
		t.Fatalf("state = %+v", c)
	}
	if got := h.data(); got != "data-v1" {
		t.Errorf("data = %q", got)
	}
	// Marked failed, so it is not applied again by itself.
	h.wantState(exampleID, clientsapi.UpdateState_UPDATE_STATE_ROLLED_BACK)
	h.tick()
	if h.m.installed(exampleID).Version != "1.0.0" {
		t.Error("the rolled back version was applied again")
	}
	if n := h.notes.all(); !strings.Contains(n[len(n)-1].Title, "rolled back to 1.0.0") || n[len(n)-1].Level != NoticeInfo {
		t.Errorf("notices = %v", h.notices())
	}
}

// --- Snapshots.

func TestSnapshotAndRestoreAgainstEngine(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil))
	c := h.m.installed(exampleID)
	eng, _, _ := h.m.requireEngine(bg)
	vol := volumeName(h.m.instanceID, exampleID)

	// Snapshot from the (stopped) container.
	if err := eng.StopContainer(bg, h.eng.byClient(exampleID)[0].id, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.takeSnapshot(bg, eng, c, "", 0); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(h.m.snapshotPath(exampleID, "") + ".new"); string(got) != "data-v1" {
		t.Fatalf("snapshot = %q", got)
	}
	os.Rename(h.m.snapshotPath(exampleID, "")+".new", h.m.snapshotPath(exampleID, ""))
	if len(h.eng.callsWith("copy-from")) != 1 || !strings.HasSuffix(h.eng.callsWith("copy-from")[0], " /data/.") {
		t.Errorf("calls = %v", h.eng.calls)
	}

	// Restore into a fresh volume through a container that is never started.
	h.eng.mu.Lock()
	h.eng.volData[vol] = []byte("junk")
	h.eng.mu.Unlock()
	h.eng.clearCalls()
	if err := h.m.restoreSnapshot(bg, eng, c, ""); err != nil {
		t.Fatal(err)
	}
	if got := h.data(); got != "data-v1" {
		t.Errorf("restored data = %q", got)
	}
	var seq []string
	for _, call := range h.eng.calls {
		seq = append(seq, strings.Fields(call)[0])
	}
	if got := strings.Join(seq, " "); got != "remove remove volume-remove volume-create remove create copy-to remove" {
		t.Errorf("calls = %s", got)
	}
	if to := h.eng.callsWith("copy-to"); len(to) != 1 || !strings.HasSuffix(to[0], " /data") {
		t.Errorf("copy-to calls = %v, want one into /data", to)
	}
	if len(h.eng.callsWith("start")) != 0 {
		t.Error("the restore container was started")
	}
	if containers := h.eng.byClient(exampleID); len(containers) != 0 {
		t.Errorf("containers left: %+v", containers)
	}
	// Doing it again is safe.
	if err := h.m.restoreSnapshot(bg, eng, c, ""); err != nil || h.data() != "data-v1" {
		t.Errorf("second restore: %v, %q", err, h.data())
	}
	// A missing snapshot is an error, not an empty restore.
	h.m.removeSnapshot(exampleID)
	if err := h.m.restoreSnapshot(bg, eng, c, ""); err == nil {
		t.Error("restored a missing snapshot")
	}
}

func TestSnapshotTooBigNeedsApproval(t *testing.T) {
	h := newUpdateHarness(t, func(u *config.InstallerUpdatesConfig) { u.SnapshotLimit = "1MiB" })
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	vol := volumeName(h.m.instanceID, exampleID)

	// The engine knows the size: nothing is touched.
	h.eng.mu.Lock()
	h.eng.volSizes[vol] = 2 << 20
	h.eng.mu.Unlock()
	h.eng.clearCalls()
	h.tick()
	if len(h.eng.callsWith("pull"))+len(h.eng.callsWith("stop")) != 0 || h.m.installed(exampleID).Version != "1.0.0" {
		t.Fatalf("calls = %v", h.eng.calls)
	}
	u := h.wantState(exampleID, clientsapi.UpdateState_UPDATE_STATE_NEEDS_APPROVAL)
	if len(u.ApprovalReasons) != 1 || !strings.Contains(u.ApprovalReasons[0], "no snapshot possible") {
		t.Errorf("update = %+v", u)
	}
	if got := h.notices(); len(got) != 1 || !strings.Contains(got[0], "needs approval") {
		t.Errorf("notices = %v", got)
	}
	// Without approval it is refused.
	_, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID})
	wantCode(t, err, codes.FailedPrecondition)

	// Approved: it goes ahead without a snapshot, and cannot be rolled back.
	if _, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID, AcceptPermissions: true}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	c := h.m.installed(exampleID)
	if c.Version != "1.1.0" || c.Previous == nil || !c.Previous.SnapshotAt.IsZero() {
		t.Fatalf("state = %+v", c)
	}
	if len(h.eng.callsWith("copy-from")) != 0 {
		t.Error("copied the data of an approved update without a snapshot")
	}
	if u := h.updateOf(exampleID); u.CanRollback || u.SnapshotAtMs != 0 || u.PreviousVersion != "1.0.0" {
		t.Errorf("update = %+v", u)
	}
	_, err = h.svc.Rollback(bg, &clientsapi.RollbackRequest{ClientId: exampleID})
	wantCode(t, err, codes.FailedPrecondition)
}

func TestSnapshotTooBigFoundWhileCopying(t *testing.T) {
	h := newUpdateHarness(t, func(u *config.InstallerUpdatesConfig) { u.SnapshotLimit = "1MiB" })
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	h.eng.archiveSize = 3 << 20 // The engine did not report a size.
	h.tick()

	c := h.m.installed(exampleID)
	if c.Version != "1.0.0" || c.Update != nil || c.SnapshotRefusal == nil {
		t.Fatalf("state = %+v", c)
	}
	if _, err := os.Stat(h.m.snapshotPath(exampleID, "") + ".new"); err == nil {
		t.Error("the partial snapshot was kept")
	}
	// The old container is back.
	if containers := h.eng.byClient(exampleID); len(containers) != 1 || containers[0].state != "running" || containers[0].req.Image != image(exampleID, v100) {
		t.Errorf("containers = %+v", containers)
	}
	h.wantState(exampleID, clientsapi.UpdateState_UPDATE_STATE_NEEDS_APPROVAL)
	if got := h.notices(); len(got) != 1 {
		t.Errorf("notices = %v", got)
	}
}

func TestSnapshotLowDiskNeedsApproval(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	h.m.freeSpace = func(string) (uint64, error) { return 1 << 20, nil }
	h.tick()
	if h.m.installed(exampleID).Version != "1.0.0" {
		t.Fatal("updated with the disk full")
	}
	u := h.wantState(exampleID, clientsapi.UpdateState_UPDATE_STATE_NEEDS_APPROVAL)
	if !strings.Contains(u.ApprovalReasons[0], "free") {
		t.Errorf("update = %+v", u)
	}
}

func TestUninstallRemovesSnapshot(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	h.tick()
	if _, err := os.Stat(h.m.snapshotPath(exampleID, "")); err != nil {
		t.Fatal(err)
	}
	_, err := h.svc.Uninstall(bg, &clientsapi.UninstallRequest{ClientId: exampleID, Data: clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_DELETE})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(h.m.snapshotPath(exampleID, "")); err == nil {
		t.Error("the snapshot of an uninstalled client was kept")
	}
}

// --- Revoked versions.

func TestRevokedInstalledUpdatesAtOnce(t *testing.T) {
	// Outside the window and with automatic updates off: a revoked client
	// still updates, when the update needs no approval.
	h := newUpdateHarness(t, func(u *config.InstallerUpdatesConfig) { u.WindowAlwaysOpen = false })
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	if _, err := h.svc.SetAutoUpdate(bg, &clientsapi.SetAutoUpdateRequest{ClientId: exampleID, Enabled: false}); err != nil {
		t.Fatal(err)
	}
	h.tick()
	if h.m.installed(exampleID).Version != "1.0.0" {
		t.Fatal("updated outside the window")
	}
	h.revoked = []string{image(exampleID, v100)}
	h.publish(example(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil)))
	if u := h.updateOf(exampleID); !u.InstalledRevoked {
		t.Fatalf("update = %+v", u)
	}
	h.m.checkUpdates(bg)
	h.settle()
	if got := h.m.installed(exampleID); got.Version != "1.1.0" || got.Update != nil {
		t.Errorf("state = %+v", got)
	}
}

func TestRevokedInstalledKeepsRunningWhenApprovalNeeded(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, withPorts(port("udp", udpPort))))
	h.m.checkUpdates(bg) // The ordinary needs approval notice.
	h.revoked = []string{image(exampleID, v100)}
	h.publish(example(exv("1.0.0", v100, nil), exv("1.1.0", v110, withPorts(port("udp", udpPort)))))
	h.m.checkUpdates(bg)
	h.m.checkUpdates(bg)
	h.settle()

	c := h.m.installed(exampleID)
	if c.Version != "1.0.0" || c.Update != nil || len(h.eng.callsWith("stop")) != 0 {
		t.Fatalf("a revoked client that needs approval was touched: %+v", c)
	}
	if containers := h.eng.byClient(exampleID); len(containers) != 1 || containers[0].state != "running" {
		t.Errorf("containers = %+v", containers)
	}
	u := h.wantState(exampleID, clientsapi.UpdateState_UPDATE_STATE_NEEDS_APPROVAL)
	if !u.InstalledRevoked {
		t.Errorf("update = %+v", u)
	}
	notes := h.notes.all()
	if len(notes) != 2 {
		t.Fatalf("notices = %v", h.notices())
	}
	if urgent := notes[1]; urgent.Level != NoticeError || !strings.Contains(urgent.Title, "revoked") || !strings.Contains(urgent.Body, "keeps running") {
		t.Errorf("urgent notice = %+v", urgent)
	}
	// Dismissing does not hide it.
	if resp, err := h.svc.DismissUpdate(bg, &clientsapi.DismissUpdateRequest{ClientId: exampleID}); err != nil || resp.Client.Update.State != clientsapi.UpdateState_UPDATE_STATE_NEEDS_APPROVAL {
		t.Errorf("dismiss: %v %+v", err, resp)
	}
	// Approving updates it.
	if _, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID, AcceptPermissions: true}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	if h.m.installed(exampleID).Version != "1.1.0" {
		t.Error("not updated")
	}
}

// --- Crashes.

// crashAt makes the update stop at step as a power cut would, after the
// step is saved and before it is done, and returns the saved state.
func (h *updateHarness) crashAt(step string, start func()) *InstalledState {
	h.t.Helper()
	h.m.stepHook = func(id, s string) error {
		if s == step {
			return errors.New("power cut")
		}
		return nil
	}
	start()
	h.settle()
	h.m.stepHook = nil
	c := h.m.installed(exampleID)
	if c.Update == nil {
		h.t.Fatalf("the update did not stop at %s: %+v", step, c)
	}
	return c
}

// resume is a restarted core carrying on.
func (h *updateHarness) resume() *Manager {
	h.t.Helper()
	m2 := h.newManager()
	m2.resumeUpdates()
	m2.wg.Wait()
	return m2
}

func TestUpdateResumesAfterCrashAtEachStep(t *testing.T) {
	for _, step := range []string{stepPull, stepStop, stepSnapshot, stepHealth} {
		t.Run(step, func(t *testing.T) {
			h := newUpdateHarness(t)
			h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
			saved := h.crashAt(opUpdate+":"+step, func() { h.tick() })
			if saved.Update.Step != step {
				t.Fatalf("saved step = %s", saved.Update.Step)
			}
			switch step {
			case stepHealth:
				if saved.Version != "1.1.0" || saved.Previous == nil || saved.Previous.Version != "1.0.0" {
					t.Errorf("the switch was not saved with the step: %+v", saved)
				}
			default:
				if saved.Version != "1.0.0" {
					t.Errorf("version = %s before the switch", saved.Version)
				}
			}
			if step == stepStop || step == stepSnapshot {
				// Reconcile must not bring the old container back under the update.
				h.m.ReconcileAll(bg)
				for _, c := range h.eng.byClient(exampleID) {
					if c.state == "running" && step == stepSnapshot {
						t.Errorf("reconcile restarted the container: %+v", c)
					}
				}
			}

			m2 := h.resume()
			c := m2.installed(exampleID)
			if c.Update != nil || c.Version != "1.1.0" || c.Previous == nil || c.Previous.SnapshotAt.IsZero() {
				t.Fatalf("not resumed: %+v", c)
			}
			if got := h.data(); got != "data-v1" {
				t.Errorf("data = %q", got)
			}
			if containers := h.eng.byClient(exampleID); len(containers) != 1 || containers[0].req.Image != image(exampleID, v110) || containers[0].state != "running" {
				t.Errorf("containers = %+v", containers)
			}
			if snap, err := os.ReadFile(m2.snapshotPath(exampleID, "")); err != nil || string(snap) != "data-v1" {
				t.Errorf("snapshot = %q, %v", snap, err)
			}
		})
	}
}

func TestUpdateRollsBackAfterCrashAtRestore(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	h.crash[image(exampleID, v110)] = true
	saved := h.crashAt(opRollback+":"+stepRestore, func() { h.tick() })
	if saved.Update.Kind != opRollback || !saved.Update.Automatic || saved.Version != "1.1.0" {
		t.Fatalf("saved = %+v", saved.Update)
	}
	// The data was already corrupted by the new version.
	h.eng.mu.Lock()
	h.eng.volData[volumeName(h.m.instanceID, exampleID)] = []byte("corrupt")
	h.eng.mu.Unlock()

	m2 := h.resume()
	c := m2.installed(exampleID)
	if c.Version != "1.0.0" || c.Update != nil || c.Previous != nil || !contains(c.FailedImages, image(exampleID, v110)) {
		t.Fatalf("state = %+v", c)
	}
	if got := h.data(); got != "data-v1" {
		t.Errorf("data = %q", got)
	}
	if containers := h.eng.byClient(exampleID); len(containers) != 1 || containers[0].req.Image != image(exampleID, v100) {
		t.Errorf("containers = %+v", containers)
	}
}

func TestUpdateAbandonedWhenResumeFails(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	h.crashAt(opUpdate+":"+stepSnapshot, func() { h.tick() })
	// After the restart the snapshot cannot be taken.
	h.eng.copyFromErr = errors.New("engine says no")
	m2 := h.resume()
	c := m2.installed(exampleID)
	if c.Version != "1.0.0" || c.Update != nil || c.LastUpdateError == "" {
		t.Fatalf("state = %+v", c)
	}
	// The old container runs again.
	if containers := h.eng.byClient(exampleID); len(containers) != 1 || containers[0].state != "running" || containers[0].req.Image != image(exampleID, v100) {
		t.Errorf("containers = %+v", containers)
	}
}

func TestUpdateCrashLeavesPreviousSnapshotUntilReplaced(t *testing.T) {
	// A second update that dies while stopping keeps the first one's
	// rollback possible; it is given up only when the new snapshot lands.
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	h.tick()
	h.publish(example(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil), exv("1.2.0", v120, nil)))
	saved := h.crashAt(opUpdate+":"+stepStop, func() { h.tick() })
	if saved.Previous == nil || saved.Previous.Version != "1.0.0" {
		t.Fatalf("previous = %+v", saved.Previous)
	}
	if _, err := os.Stat(h.m.snapshotPath(exampleID, "")); err != nil {
		t.Fatalf("the first snapshot is gone: %s", err)
	}
	m2 := h.resume()
	c := m2.installed(exampleID)
	if c.Version != "1.2.0" || c.Previous == nil || c.Previous.Version != "1.1.0" {
		t.Errorf("state = %+v", c)
	}
}

// --- Misc.

func TestUpdateNotificationLinksAndInstalledFields(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil))
	u := h.updateOf(exampleID)
	if u.State != clientsapi.UpdateState_UPDATE_STATE_NONE || u.AvailableVersion != "" || u.CanRollback || u.PreviousVersion != "" || !u.AutoUpdate {
		t.Errorf("update = %+v", u)
	}
}

func TestUpdateStateSurvivesRestart(t *testing.T) {
	h := newUpdateHarness(t)
	h.installExample(exv("1.0.0", v100, nil), exv("1.1.0", v110, nil))
	h.tick()
	m2 := h.newManager()
	c := m2.installed(exampleID)
	if c.Previous == nil || c.Previous.Version != "1.0.0" || c.Previous.SnapshotAt.IsZero() || c.Version != "1.1.0" {
		t.Errorf("state = %+v", c)
	}
}
