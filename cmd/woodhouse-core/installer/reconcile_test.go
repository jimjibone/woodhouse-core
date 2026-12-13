package installer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/installer/engine"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

func TestReconcileCreatesMissingContainer(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})

	// Lose the container and the engine forgets it; reconcile makes it again.
	h.eng.mu.Lock()
	h.eng.containers = nil
	h.eng.mu.Unlock()
	if got := h.list()[exampleID].State.Status; got != clientsapi.ContainerStatus_CONTAINER_STATUS_MISSING {
		t.Fatalf("status = %s", got)
	}
	h.eng.clearCalls()
	h.m.ReconcileAll(bg)
	if len(h.eng.callsWith("create")) != 1 || len(h.eng.callsWith("start")) != 1 || len(h.eng.callsWith("pull")) != 0 {
		t.Errorf("calls = %v", h.eng.calls)
	}
	st := h.list()[exampleID].State
	if st.Status != clientsapi.ContainerStatus_CONTAINER_STATUS_RUNNING || st.ContainerId == "" || st.StartedAtMs != 1000 || st.ExitCode != 3 || st.RestartCount != 2 {
		t.Errorf("state = %+v", st)
	}
}

func TestReconcileAdoptsUntouched(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	before := h.eng.byClient(exampleID)[0].id

	// A restarted core finds the container it made.
	m2 := h.newManager()
	h.eng.clearCalls()
	m2.ReconcileAll(bg)
	if len(h.eng.calls) != 0 {
		t.Errorf("adopting touched the engine: %v", h.eng.calls)
	}
	if got := h.eng.byClient(exampleID); len(got) != 1 || got[0].id != before {
		t.Errorf("containers = %v", got)
	}
	if m2.instanceID != h.m.instanceID {
		t.Error("instance id changed across restarts")
	}
}

func TestReconcileStartsAndStopsToMatchDesired(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	c := h.eng.byClient(exampleID)[0]

	// Desired running but it exited: start it.
	c.state = "exited"
	h.eng.clearCalls()
	h.m.ReconcileAll(bg)
	if c.state != "running" || len(h.eng.callsWith("create")) != 0 {
		t.Errorf("state %s, calls %v", c.state, h.eng.calls)
	}
	// Restarting counts as up.
	c.state = "restarting"
	h.eng.clearCalls()
	h.m.ReconcileAll(bg)
	if len(h.eng.calls) != 0 {
		t.Errorf("calls = %v", h.eng.calls)
	}

	// Not desired running but it is: stop it.
	if _, err := h.m.update(exampleID, func(c *InstalledState) { c.DesiredRunning = false }); err != nil {
		t.Fatal(err)
	}
	c.state = "running"
	h.m.ReconcileAll(bg)
	if c.state != "exited" {
		t.Errorf("state = %s, want exited", c.state)
	}
	h.eng.clearCalls()
	h.m.ReconcileAll(bg)
	if len(h.eng.calls) != 0 {
		t.Errorf("a stopped client was touched: %v", h.eng.calls)
	}
}

func TestReconcileRecreatesOnDrift(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	old := h.eng.byClient(exampleID)[0]
	vol := volumeName(h.m.instanceID, exampleID)

	// Drifted config hash.
	old.req.Labels[labelConfigHash] = "stale"
	h.eng.clearCalls()
	h.m.ReconcileAll(bg)
	got := h.eng.byClient(exampleID)
	if len(got) != 1 || got[0] == old || got[0].state != "running" {
		t.Fatalf("containers = %v", got)
	}
	if len(h.eng.callsWith("remove")) != 1 || len(h.eng.callsWith("volume-remove")) != 0 {
		t.Errorf("calls = %v", h.eng.calls)
	}
	if _, ok := h.eng.volumes[vol]; !ok {
		t.Error("the volume was lost")
	}

	// Drifted image.
	got[0].req.Labels[labelImage] = "example.com/old@" + digest('0')
	h.m.ReconcileAll(bg)
	if now := h.eng.byClient(exampleID); len(now) != 1 || now[0] == got[0] {
		t.Errorf("image drift did not recreate: %v", now)
	}
}

func TestReconcileRemovesDuplicates(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	keep := h.eng.byClient(exampleID)[0]
	labels := map[string]string{}
	for k, v := range keep.req.Labels {
		labels[k] = v
	}
	dup := h.eng.add("dup", labels, "exited")
	h.m.ReconcileAll(bg)
	got := h.eng.byClient(exampleID)
	if len(got) != 1 || got[0] != keep || h.eng.find(dup.id) != nil {
		t.Errorf("containers = %v", got)
	}
}

func TestReconcileRemovesStraysButNotOthers(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	stray := h.eng.add("wh-old", map[string]string{labelInstance: h.m.instanceID, labelClient: "woodhouse-gone", labelRole: "client"}, "running")
	other := h.eng.add("other-core", map[string]string{labelInstance: "ffffffffffffffff", labelClient: "woodhouse-gone"}, "running")
	plain := h.eng.add("unrelated", map[string]string{"app": "web"}, "running")
	bare := h.eng.add("bare", nil, "running")
	h.eng.volumes["wh-old-data"] = map[string]string{labelInstance: h.m.instanceID}

	h.m.ReconcileAll(bg)
	if h.eng.find(stray.id) != nil {
		t.Error("the stray was kept")
	}
	for _, c := range []*fakeContainer{other, plain, bare} {
		if h.eng.find(c.id) == nil {
			t.Errorf("container %s was removed", c.name)
		}
	}
	if _, ok := h.eng.volumes["wh-old-data"]; !ok {
		t.Error("a stray's volume was removed")
	}
	if len(h.eng.byClient(exampleID)) != 1 {
		t.Error("the installed client lost its container")
	}
}

func TestConfigureRecreatesWithNewConfig(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID, ConfigJson: `{"count":1}`})
	old := h.eng.byClient(exampleID)[0]

	_, err := h.svc.ConfigureClient(bg, &clientsapi.ConfigureClientRequest{ClientId: exampleID, ConfigJson: `{"count":0}`})
	wantCode(t, err, codes.InvalidArgument)
	_, err = h.svc.ConfigureClient(bg, &clientsapi.ConfigureClientRequest{ClientId: "woodhouse-nope"})
	wantCode(t, err, codes.NotFound)

	resp, err := h.svc.ConfigureClient(bg, &clientsapi.ConfigureClientRequest{ClientId: exampleID, ConfigJson: `{"count":7}`})
	if err != nil {
		t.Fatal(err)
	}
	h.settle()
	if resp.Client.ConfigJson != `{"count":7}` {
		t.Errorf("config = %s", resp.Client.ConfigJson)
	}
	got := h.eng.byClient(exampleID)
	if len(got) != 1 || got[0] == old || !strings.Contains(strings.Join(got[0].req.Env, " "), `{"count":7}`) {
		t.Errorf("containers = %v", got)
	}
	if _, ok := h.eng.volumes[volumeName(h.m.instanceID, exampleID)]; !ok {
		t.Error("configure lost the data volume")
	}

	// The change survives a restart.
	m2 := h.newManager()
	if c := m2.installed(exampleID); c == nil || c.ConfigJSON != `{"count":7}` {
		t.Errorf("reloaded = %+v", c)
	}
}

func TestConfigureDevicePaths(t *testing.T) {
	h := ready(t)
	dir := t.TempDir()
	a, b := dir+"/a", dir+"/b"
	os.WriteFile(a, nil, 0o600)
	os.WriteFile(b, nil, 0o600)
	h.install(&clientsapi.InstallRequest{ClientId: serialID, DevicePaths: []string{a}})

	_, err := h.svc.ConfigureClient(bg, &clientsapi.ConfigureClientRequest{ClientId: serialID})
	wantCode(t, err, codes.InvalidArgument)
	if _, err := h.svc.ConfigureClient(bg, &clientsapi.ConfigureClientRequest{ClientId: serialID, DevicePaths: []string{b}}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	devs := h.eng.byClient(serialID)[0].req.HostConfig.Devices
	if len(devs) != 1 || !strings.HasSuffix(devs[0].PathOnHost, "/b") {
		t.Errorf("devices = %+v", devs)
	}
}

func TestStartStopRestart(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	c := h.eng.byClient(exampleID)[0]

	stopped, err := h.svc.StopClient(bg, &clientsapi.StopClientRequest{ClientId: exampleID})
	if err != nil {
		t.Fatal(err)
	}
	if stopped.Client.DesiredRunning || c.state != "exited" || stopped.Client.State.Status != clientsapi.ContainerStatus_CONTAINER_STATUS_EXITED {
		t.Errorf("after stop: %+v, container %s", stopped.Client, c.state)
	}
	// Stopped stays stopped across reconciles and restarts of core.
	h.m.ReconcileAll(bg)
	h.newManager().ReconcileAll(bg)
	if c.state != "exited" {
		t.Errorf("a stopped client was started again: %s", c.state)
	}

	started, err := h.svc.StartClient(bg, &clientsapi.StartClientRequest{ClientId: exampleID})
	if err != nil || !started.Client.DesiredRunning || c.state != "running" {
		t.Errorf("after start: %+v, %v, container %s", started, err, c.state)
	}

	h.eng.clearCalls()
	if _, err := h.svc.RestartClient(bg, &clientsapi.RestartClientRequest{ClientId: exampleID}); err != nil {
		t.Fatal(err)
	}
	if len(h.eng.callsWith("restart")) != 1 || len(h.eng.callsWith("create")) != 0 {
		t.Errorf("calls = %v", h.eng.calls)
	}

	// Restart of a stopped client starts it.
	if _, err := h.svc.StopClient(bg, &clientsapi.StopClientRequest{ClientId: exampleID}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.RestartClient(bg, &clientsapi.RestartClientRequest{ClientId: exampleID}); err != nil || c.state != "running" {
		t.Errorf("restart of stopped: %v, %s", err, c.state)
	}

	for _, call := range []func() error{
		func() error {
			_, err := h.svc.StartClient(bg, &clientsapi.StartClientRequest{ClientId: "woodhouse-nope"})
			return err
		},
		func() error {
			_, err := h.svc.StopClient(bg, &clientsapi.StopClientRequest{ClientId: "woodhouse-nope"})
			return err
		},
		func() error {
			_, err := h.svc.RestartClient(bg, &clientsapi.RestartClientRequest{ClientId: "woodhouse-nope"})
			return err
		},
	} {
		wantCode(t, call(), codes.NotFound)
	}
}

func TestUninstall(t *testing.T) {
	for _, keep := range []bool{false, true} {
		h := ready(t)
		h.install(&clientsapi.InstallRequest{ClientId: exampleID})
		vol := volumeName(h.m.instanceID, exampleID)
		data := clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_DELETE
		if keep {
			data = clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_KEEP
		}

		if _, err := h.svc.Uninstall(bg, &clientsapi.UninstallRequest{ClientId: exampleID, Data: data}); err != nil {
			t.Fatal(err)
		}
		if len(h.eng.byClient(exampleID)) != 0 {
			t.Errorf("keep=%t: container left", keep)
		}
		if _, ok := h.eng.volumes[vol]; ok != keep {
			t.Errorf("keep=%t: volume present = %t", keep, ok)
		}
		deleted := h.pair.deletedIDs()
		if keep && len(deleted) != 0 || !keep && (len(deleted) != 1 || deleted[0] != exampleID) {
			t.Errorf("keep=%t: RevokeAndDelete calls = %v", keep, deleted)
		}
		if len(h.pair.revokedIDs()) != 0 {
			t.Errorf("keep=%t: Revoke calls = %v", keep, h.pair.revokedIDs())
		}
		if _, ok := h.toks.Get(exampleID); ok {
			t.Errorf("keep=%t: token left", keep)
		}
		if _, err := os.Stat(filepath.Join(h.run, "clients", exampleID)); !os.IsNotExist(err) {
			t.Errorf("keep=%t: runtime dir left: %v", keep, err)
		}
		if len(h.list()) != 0 {
			t.Errorf("keep=%t: still listed", keep)
		}
		if m2 := h.newManager(); m2.installed(exampleID) != nil {
			t.Errorf("keep=%t: still in the saved state", keep)
		}
		_, err := h.svc.Uninstall(bg, &clientsapi.UninstallRequest{ClientId: exampleID, Data: data})
		wantCode(t, err, codes.NotFound)

		// Installing again is allowed, and finds the kept data.
		h.install(&clientsapi.InstallRequest{ClientId: exampleID})
		if len(h.eng.byClient(exampleID)) != 1 {
			t.Errorf("keep=%t: reinstall made %d containers", keep, len(h.eng.byClient(exampleID)))
		}
	}
}

func TestUninstallRequiresChoice(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	_, err := h.svc.Uninstall(bg, &clientsapi.UninstallRequest{ClientId: exampleID})
	wantCode(t, err, codes.InvalidArgument)
	if len(h.eng.byClient(exampleID)) != 1 || len(h.list()) != 1 || len(h.pair.deletedIDs()) != 0 {
		t.Error("an undecided uninstall changed something")
	}
	if _, err := os.Stat(filepath.Join(h.run, "clients", exampleID, "core.sock")); err != nil {
		t.Errorf("socket gone: %s", err)
	}
}

func TestStatusMapping(t *testing.T) {
	for state, want := range map[string]clientsapi.ContainerStatus{
		"created":    clientsapi.ContainerStatus_CONTAINER_STATUS_CREATED,
		"configured": clientsapi.ContainerStatus_CONTAINER_STATUS_CREATED,
		"running":    clientsapi.ContainerStatus_CONTAINER_STATUS_RUNNING,
		"restarting": clientsapi.ContainerStatus_CONTAINER_STATUS_RESTARTING,
		"exited":     clientsapi.ContainerStatus_CONTAINER_STATUS_EXITED,
		"stopped":    clientsapi.ContainerStatus_CONTAINER_STATUS_EXITED,
		"dead":       clientsapi.ContainerStatus_CONTAINER_STATUS_ERROR,
		"removing":   clientsapi.ContainerStatus_CONTAINER_STATUS_ERROR,
	} {
		if got := mapStatus(state); got != want {
			t.Errorf("mapStatus(%q) = %s, want %s", state, got, want)
		}
	}
}

func TestStateSurvivesRestart(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID, ConfigJson: `{"count":3}`})
	m2 := h.newManager()
	c := m2.installed(exampleID)
	if c == nil || c.Version != "1.0.0" || c.ConfigJSON != `{"count":3}` || !c.DesiredRunning || c.Manifest.ID != exampleID || len(c.Manifest.Config) == 0 {
		t.Errorf("reloaded = %+v", c)
	}
	if len(m2.instanceID) != 16 || m2.instanceID != h.m.instanceID {
		t.Errorf("instance id = %q", m2.instanceID)
	}
	if m2.highestSerial() != 1 {
		t.Errorf("serial = %d", m2.highestSerial())
	}
	// The state file is not world readable: it holds client config.
	info, err := os.Stat(h.dir + "/installer")
	if err != nil || info.Mode().Perm()&0o077 != 0 {
		t.Errorf("installer dir mode = %v, %v", info, err)
	}
}

// logStream is a StreamLogs server stream that collects lines.
type logStream struct {
	grpc.ServerStream
	ctx   context.Context
	lines []*clientsapi.LogLine
}

func (s *logStream) Context() context.Context { return s.ctx }
func (s *logStream) Send(l *clientsapi.LogLine) error {
	s.lines = append(s.lines, l)
	return nil
}

func TestStreamLogs(t *testing.T) {
	h := ready(t)
	stream := &logStream{ctx: bg}
	wantCode(t, h.svc.StreamLogs(&clientsapi.StreamLogsRequest{ClientId: exampleID}, stream), codes.NotFound)

	// Installed with no container yet.
	h.eng.pullErr = context.Canceled
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	wantCode(t, h.svc.StreamLogs(&clientsapi.StreamLogsRequest{ClientId: exampleID}, stream), codes.FailedPrecondition)

	h.eng.pullErr = nil
	h.m.ReconcileAll(bg)
	h.settle()
	h.eng.logs = []engine.LogLine{{Line: "one", TimeMs: 5}, {Stderr: true, Line: "two"}}
	err := h.svc.StreamLogs(&clientsapi.StreamLogsRequest{ClientId: exampleID, Follow: true, Timestamps: true}, stream)
	if err != nil {
		t.Fatal(err)
	}
	if len(stream.lines) != 2 || stream.lines[0].Line != "one" || stream.lines[0].TimeMs != 5 ||
		stream.lines[0].Stream != clientsapi.LogStream_LOG_STREAM_STDOUT || stream.lines[1].Stream != clientsapi.LogStream_LOG_STREAM_STDERR {
		t.Errorf("lines = %+v", stream.lines)
	}
	if calls := h.eng.callsWith("logs"); len(calls) != 1 || !strings.Contains(calls[0], "tail=100 follow=true ts=true") {
		t.Errorf("calls = %v", calls)
	}
	h.eng.clearCalls()
	h.svc.StreamLogs(&clientsapi.StreamLogsRequest{ClientId: exampleID, Tail: 5}, stream)
	if calls := h.eng.callsWith("logs"); len(calls) != 1 || !strings.Contains(calls[0], "tail=5 follow=false ts=false") {
		t.Errorf("calls = %v", calls)
	}
}

// waitFor polls until cond holds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestPullDoesNotBlockOtherClients(t *testing.T) {
	h := ready(t)
	// This client has its image already.
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})

	h.eng.clearCalls()
	release := h.eng.gatePulls()
	if _, err := h.svc.Install(bg, &clientsapi.InstallRequest{ClientId: "woodhouse-wide", AcceptPermissions: true}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the pull to start", func() bool { return len(h.eng.callsWith("pull")) > 0 })
	if got := h.list()["woodhouse-wide"].State.Status; got != clientsapi.ContainerStatus_CONTAINER_STATUS_PULLING {
		t.Errorf("status while pulling = %s", got)
	}

	done := make(chan error, 1)
	go func() {
		if _, err := h.svc.StopClient(bg, &clientsapi.StopClientRequest{ClientId: exampleID}); err != nil {
			done <- err
			return
		}
		_, err := h.svc.StartClient(bg, &clientsapi.StartClientRequest{ClientId: exampleID})
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stop and start waited for another client's pull")
	}
	if got := h.list()[exampleID].State.Status; got != clientsapi.ContainerStatus_CONTAINER_STATUS_RUNNING {
		t.Errorf("status = %s", got)
	}

	release()
	h.settle()
	st := h.list()["woodhouse-wide"].State
	if st.Status != clientsapi.ContainerStatus_CONTAINER_STATUS_RUNNING || st.Error != "" || len(h.eng.byClient("woodhouse-wide")) != 1 {
		t.Errorf("state = %+v", st)
	}
}

func TestUpdateKeepsOldContainerWhilePulling(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	old := h.eng.byClient(exampleID)[0]
	oldImage := h.m.installed(exampleID).Image

	// Simulate an update to a version whose image is not here yet.
	newImage := "example.com/woodhouse/" + exampleID + "@" + digest('c')
	if _, err := h.m.update(exampleID, func(c *InstalledState) { c.Image = newImage }); err != nil {
		t.Fatal(err)
	}
	h.eng.clearCalls()
	release := h.eng.gatePulls()
	h.m.reconcileAsync(exampleID)
	waitFor(t, "the pull to start", func() bool { return len(h.eng.callsWith("pull")) > 0 })

	got := h.eng.byClient(exampleID)
	if len(got) != 1 || got[0] != old || got[0].state != "running" || got[0].req.Labels[labelImage] != oldImage {
		t.Errorf("old container not kept: %v", got)
	}
	if st := h.list()[exampleID].State; st.Status != clientsapi.ContainerStatus_CONTAINER_STATUS_PULLING {
		t.Errorf("status = %s", st.Status)
	}

	release()
	h.settle()
	got = h.eng.byClient(exampleID)
	if len(got) != 1 || got[0] == old || got[0].state != "running" || got[0].req.Labels[labelImage] != newImage {
		t.Errorf("containers after pull: %v", got)
	}
	if st := h.list()[exampleID].State; st.Status != clientsapi.ContainerStatus_CONTAINER_STATUS_RUNNING || st.Error != "" {
		t.Errorf("state = %+v", st)
	}
}

func TestPullFailure(t *testing.T) {
	h := ready(t)
	h.eng.pullErr = errors.New("registry unreachable")
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	st := h.list()[exampleID].State
	if st.Status == clientsapi.ContainerStatus_CONTAINER_STATUS_PULLING || !strings.Contains(st.Error, "registry unreachable") {
		t.Errorf("state = %+v", st)
	}
	if len(h.eng.containers) != 0 || len(h.eng.callsWith("create")) != 0 {
		t.Errorf("containers = %v", h.eng.containers)
	}
	if h.m.statusOf(exampleID).pulling {
		t.Error("still pulling")
	}
}

func TestMemoryLimitChangeRecreates(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	old := h.eng.byClient(exampleID)[0]

	// A core restart with a new limit.
	h.cfg.MemoryLimit = "128MiB"
	m2 := h.newManager()
	if m2.memoryLimit == h.m.memoryLimit {
		t.Fatal("limit did not change")
	}
	m2.ReconcileAll(bg)
	got := h.eng.byClient(exampleID)
	if len(got) != 1 || got[0] == old || got[0].state != "running" || got[0].req.HostConfig.Memory != m2.memoryLimit {
		t.Errorf("containers = %v", got)
	}
}

func TestStopWithDeviceGone(t *testing.T) {
	h := ready(t, withInfo(engine.Info{Kind: engine.KindDocker, Version: "29.0.0", Arch: "amd64", Rootless: true}))
	device := filepath.Join(t.TempDir(), "ttyUSB0")
	os.WriteFile(device, nil, 0o600)
	h.install(&clientsapi.InstallRequest{ClientId: serialID, DevicePaths: []string{device}})
	c := h.eng.byClient(serialID)[0]
	if c.state != "running" {
		t.Fatalf("state = %s", c.state)
	}

	// The device's group cannot be read now, so the spec cannot be built,
	// but stopping must still work.
	os.Remove(device)
	if _, err := h.svc.StopClient(bg, &clientsapi.StopClientRequest{ClientId: serialID}); err == nil {
		t.Error("stop reported no error with the device gone")
	}
	if c.state != "exited" {
		t.Errorf("container %s after stop with the device gone", c.state)
	}
}

func TestReconcileWaitsForUnstartableState(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	c := h.eng.byClient(exampleID)[0]

	// A container on its way somewhere (or locked, for podman) is left to
	// it: starting it would fail.
	for _, state := range []string{"stopping", "removing", "paused", "unknown"} {
		h.eng.mu.Lock()
		c.state = state
		h.eng.mu.Unlock()
		h.eng.clearCalls()
		h.m.ReconcileAll(bg)
		if got := h.eng.callsWith("start"); len(got) != 0 {
			t.Errorf("%s: started: %v", state, got)
		}
		if st := h.m.statusOf(exampleID); st.err != "" {
			t.Errorf("%s: error %q", state, st.err)
		}
	}
	// Once it settles it is started.
	h.eng.mu.Lock()
	c.state = "stopped"
	h.eng.mu.Unlock()
	h.m.ReconcileAll(bg)
	if c.state != "running" {
		t.Errorf("state %s after it settled", c.state)
	}
}
