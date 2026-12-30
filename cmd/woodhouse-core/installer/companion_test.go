package installer

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/config"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/installer/engine"
	wcat "github.com/woodhouseio/woodhouse-sign/catalogue"
	"google.golang.org/grpc/codes"
)

const (
	helperID = "helper"
	// helperSchema turns the helper on with "mode".
	helperSchema = `{"type":"object","properties":{"mode":{"type":"string","enum":["install","existing"],"default":"install"},"password":{"type":"string"}},"additionalProperties":false}`

	helperOn  = `{"mode":"install","password":"example-pass"}`
	helperOff = `{"mode":"existing"}`

	// Digest characters of the helper's images.
	helper1, helper2 = '7', '8'
)

func helper(digestChar byte, mut ...func(*wcat.Companion)) wcat.Companion {
	c := wcat.Companion{
		ID: helperID, Image: image(helperID, digestChar),
		Permissions: wcat.Permissions{Network: wcat.NetworkNone},
		Config:      []byte(`{"type":"object"}`),
		EnabledWhen: &wcat.EnabledWhen{Key: "mode", Equals: "install"},
		Env: map[string]string{
			"HOST":   "{{.Client.Host}}",
			"SECRET": "{{.Config.password}}",
			"SOCKET": "{{.Web.Socket}}",
			"BASE":   "{{.Web.BaseURL}}",
		},
		WebUI: "Helper",
	}
	for _, f := range mut {
		f(&c)
	}
	return c
}

func withDevice(c *wcat.Companion) {
	c.Permissions.Devices = []wcat.Device{{Kind: wcat.DeviceSerial, Description: "Radio"}}
	c.Env["PORT"] = "{{.Devices.serial}}"
}

// hv is a version of the example client with companions.
func hv(v string, digestChar byte, network string, companions ...wcat.Companion) wcat.ClientVersion {
	m := testManifest(exampleID, network, ">=2.1 <3")
	m.Config = []byte(helperSchema)
	m.Companions = companions
	return version(exampleID, v, digestChar, m)
}

// installHelper publishes the version and installs it with the config.
func (h *harness) installHelper(v wcat.ClientVersion, configJSON string) {
	h.t.Helper()
	h.publish(example(v))
	h.install(&clientsapi.InstallRequest{ClientId: exampleID, ConfigJson: configJSON})
}

func (h *harness) configure(configJSON string) {
	h.t.Helper()
	if _, err := h.svc.ConfigureClient(bg, &clientsapi.ConfigureClientRequest{ClientId: exampleID, ConfigJson: configJSON}); err != nil {
		h.t.Fatal(err)
	}
	h.settle()
}

// container returns the client's container, or with companion set, that
// companion's; nil if there is none.
func (h *harness) container(companion string) *fakeContainer {
	h.t.Helper()
	var out []*fakeContainer
	for _, c := range h.eng.byClient(exampleID) {
		if c.req.Labels[labelCompanion] == companion && c.req.Labels[labelRole] != roleTemp {
			out = append(out, c)
		}
	}
	if len(out) > 1 {
		h.t.Fatalf("%d containers for %q", len(out), companion)
	}
	if len(out) == 0 {
		return nil
	}
	return out[0]
}

func (h *harness) volumeData(name string) string {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	return string(h.eng.volData[name])
}

func (h *harness) setVolumeData(name, data string) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	h.eng.volData[name] = []byte(data)
}

func (h *harness) hasVolume(name string) bool {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	_, ok := h.eng.volumes[name]
	return ok
}

func (h *harness) networkNames() []string {
	h.t.Helper()
	names, err := h.eng.ListNetworks(bg, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	return names
}

func (h *harness) helperVolume() string { return h.m.dataVolumeName(exampleID, helperID) }

func TestCompanionSpecs(t *testing.T) {
	for kind, def := range map[engine.Kind]string{engine.KindPodman: "podman", engine.KindDocker: "bridge"} {
		for _, network := range []string{wcat.NetworkOutbound, wcat.NetworkNone} {
			t.Run(kind.String()+" "+network, func(t *testing.T) {
				h := ready(t, withInfo(engine.Info{Kind: kind, Arch: "amd64", Rootless: true}))
				h.installHelper(hv("1.0.0", v100, network, helper(helper1, func(c *wcat.Companion) { c.Permissions.Network = network })), helperOn)

				private := "wh-" + h.m.instanceID[:8] + "-" + exampleID
				n, ok := h.eng.networks[private]
				if !ok || !n.internal || n.labels[labelRole] != roleNetwork || n.labels[labelClient] != exampleID || n.labels[labelInstance] != h.m.instanceID {
					t.Fatalf("networks = %+v", h.eng.networks)
				}
				client, comp := h.container(""), h.container(helperID)
				if client == nil || comp == nil || client.state != "running" || comp.state != "running" {
					t.Fatalf("containers: %+v %+v", client, comp)
				}
				for alias, c := range map[string]*fakeContainer{exampleID: client, helperID: comp} {
					want := map[string]engine.EndpointSettings{private: {Aliases: []string{alias}}}
					mode := private
					if network == wcat.NetworkOutbound {
						want[def] = engine.EndpointSettings{}
						mode = def
					}
					if c.req.HostConfig.NetworkMode != mode || c.req.NetworkingConfig == nil || !reflect.DeepEqual(c.req.NetworkingConfig.EndpointsConfig, want) {
						t.Errorf("%s: mode %q networking %+v", alias, c.req.HostConfig.NetworkMode, c.req.NetworkingConfig)
					}
				}

				if comp.name != private+"--helper" {
					t.Errorf("name = %s", comp.name)
				}
				req, hc := comp.req, comp.req.HostConfig
				dir := filepath.Join(h.run, "companions", exampleID, helperID)
				wantMounts := []engine.Mount{
					{Type: "volume", Source: private + "--helper-data", Target: "/data"},
					{Type: "bind", Source: dir, Target: "/run/companion"},
				}
				if !reflect.DeepEqual(hc.Mounts, wantMounts) {
					t.Errorf("mounts = %+v", hc.Mounts)
				}
				if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o777 {
					t.Errorf("runtime dir: %v %v", st, err)
				}
				wantEnv := []string{
					"BASE=/companions/" + exampleID + "/helper", "HOST=" + exampleID,
					"SECRET=example-pass", "SOCKET=/run/companion/web.sock",
				}
				if !reflect.DeepEqual(req.Env, wantEnv) {
					t.Errorf("env = %v", req.Env)
				}
				// The same sandbox as the client.
				want := client.req.HostConfig
				want.Mounts, want.NetworkMode = hc.Mounts, hc.NetworkMode
				if req.User != sandboxUser || !reflect.DeepEqual(hc, want) {
					t.Errorf("sandbox = %q %+v", req.User, hc)
				}
				wantLabels := map[string]string{
					labelInstance: h.m.instanceID, labelClient: exampleID, labelCompanion: helperID,
					labelRole: roleCompanion, labelImage: image(helperID, helper1), labelConfigHash: specHash(req),
				}
				if !reflect.DeepEqual(req.Labels, wantLabels) {
					t.Errorf("labels = %v", req.Labels)
				}
				if v := h.eng.volumes[h.helperVolume()]; v[labelCompanion] != helperID || v[labelRole] != roleData || v[labelClient] != exampleID {
					t.Errorf("volume labels = %v", v)
				}
				if got := h.list()[exampleID].State; got.ContainerId != client.id || got.Error != "" {
					t.Errorf("state = %+v", got)
				}
			})
		}
	}
}

func TestCompanionDevices(t *testing.T) {
	for _, kind := range []engine.Kind{engine.KindPodman, engine.KindDocker} {
		h := ready(t, withInfo(engine.Info{Kind: kind, Arch: "amd64", Rootless: true}))
		h.installHelper(hv("1.0.0", v100, wcat.NetworkOutbound, helper(helper1, withDevice)), helperOff)
		device := h.fakeDevice()
		if _, err := h.m.modify(exampleID, func(c *InstalledState) {
			c.CompanionDevices = map[string]map[string]string{helperID: {"serial": device}}
		}); err != nil {
			t.Fatal(err)
		}
		// The known path is carried over, so turning it on works.
		h.configure(helperOn)
		comp := h.container(helperID)
		hc := comp.req.HostConfig
		if len(hc.Devices) != 1 || hc.Devices[0].PathOnHost != device || !slices.Contains(comp.req.Env, "PORT="+device) {
			t.Fatalf("devices %+v env %v", hc.Devices, comp.req.Env)
		}
		if kind == engine.KindPodman && (hc.Annotations == nil || hc.GroupAdd != nil) ||
			kind == engine.KindDocker && (hc.Annotations != nil || len(hc.GroupAdd) != 1) {
			t.Errorf("%s: annotations %v groups %v", kind, hc.Annotations, hc.GroupAdd)
		}
		if len(h.container("").req.HostConfig.Devices) != 0 {
			t.Error("the client got the companion's device")
		}
	}
}

func TestCompanionRefusals(t *testing.T) {
	h := ready(t)
	h.publish(example(hv("1.0.0", v100, wcat.NetworkOutbound, helper(helper1, withDevice))))
	_, err := h.svc.Install(bg, &clientsapi.InstallRequest{ClientId: exampleID, AcceptPermissions: true, ConfigJson: helperOn})
	wantCode(t, err, codes.InvalidArgument)
	if !strings.Contains(err.Error(), `companion "helper" needs a path for its serial device`) {
		t.Errorf("error = %v", err)
	}
	h.install(&clientsapi.InstallRequest{ClientId: exampleID, ConfigJson: helperOff})
	_, err = h.svc.ConfigureClient(bg, &clientsapi.ConfigureClientRequest{ClientId: exampleID, ConfigJson: helperOn})
	wantCode(t, err, codes.InvalidArgument)

	// A socket path that is too long.
	h = ready(t)
	h.publish(example(hv("1.0.0", v100, wcat.NetworkOutbound, helper(helper1))))
	// Long enough for the companion socket only.
	h.m.runtimeDir = filepath.Join(h.run, strings.Repeat("d", 67-len(h.run)))
	_, err = h.svc.Install(bg, &clientsapi.InstallRequest{ClientId: exampleID, AcceptPermissions: true, ConfigJson: helperOn})
	wantCode(t, err, codes.FailedPrecondition)
	if h.m.installed(exampleID) != nil {
		t.Error("installed all the same")
	}
}

func TestCompanionEnableDisable(t *testing.T) {
	h := ready(t)
	h.installHelper(hv("1.0.0", v100, wcat.NetworkOutbound, helper(helper1)), helperOff)
	if h.container(helperID) != nil || len(h.networkNames()) != 0 || h.container("").req.NetworkingConfig != nil {
		t.Fatalf("made something for a disabled companion: %v", h.eng.calls)
	}

	h.configure(helperOn)
	if h.container(helperID) == nil || len(h.networkNames()) != 1 || h.container("").req.NetworkingConfig == nil {
		t.Fatalf("not enabled: %v", h.eng.calls)
	}
	dir := filepath.Join(h.run, "companions", exampleID, helperID)
	h.setVolumeData(h.helperVolume(), "network-key")

	h.configure(helperOff)
	if h.container(helperID) != nil || len(h.networkNames()) != 0 || h.container("").req.NetworkingConfig != nil {
		t.Fatalf("not disabled: %v", h.eng.calls)
	}
	if h.volumeData(h.helperVolume()) != "network-key" {
		t.Error("the volume was not kept")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("runtime dir kept: %v", err)
	}
}

func TestCompanionRemovedFromManifest(t *testing.T) {
	h := newUpdateHarness(t)
	h.installHelper(hv("1.0.0", v100, wcat.NetworkOutbound, helper(helper1)), helperOn)
	h.publish(example(hv("1.0.0", v100, wcat.NetworkOutbound, helper(helper1)), hv("1.1.0", v110, wcat.NetworkOutbound)))
	h.tick()
	if c := h.m.installed(exampleID); c.Version != "1.1.0" || c.Update != nil {
		t.Fatalf("state = %+v", c)
	}
	if h.container(helperID) != nil || len(h.networkNames()) != 0 || !h.hasVolume(h.helperVolume()) {
		t.Errorf("calls = %v", h.eng.calls)
	}
}

func TestCompanionPullFailure(t *testing.T) {
	h := ready(t)
	h.publish(example(hv("1.0.0", v100, wcat.NetworkOutbound, helper(helper1))))
	h.eng.images[image(exampleID, v100)] = true
	h.eng.pullErr = errors.New("registry unreachable")
	h.install(&clientsapi.InstallRequest{ClientId: exampleID, ConfigJson: helperOn})

	if c := h.container(""); c == nil || c.state != "running" {
		t.Fatalf("the client was held back: %+v", c)
	}
	st := h.list()[exampleID].State
	if st.Status != clientsapi.ContainerStatus_CONTAINER_STATUS_RUNNING || st.Error != "companion helper: registry unreachable" {
		t.Errorf("state = %+v", st)
	}

	// A companion's pull that works does not clear the client's own error.
	h.m.setError(exampleID, errors.New("client trouble"))
	h.eng.pullErr = nil
	h.eng.mu.Lock()
	h.eng.images = map[string]bool{image(exampleID, v100): true}
	h.eng.mu.Unlock()
	release := h.eng.gatePulls()
	h.m.startPull(h.eng, waiter{exampleID, helperID}, image(helperID, helper1), nil)
	if st := h.m.statusOf(exampleID); st.pulling || !st.companions[helperID].pulling {
		t.Errorf("status = %+v", st)
	}
	release()
	h.settle()
	if got := h.list()[exampleID].State.Error; got != "client trouble" {
		t.Errorf("error = %q", got)
	}
	if h.container(helperID) == nil {
		t.Error("the companion was not made")
	}
	h.m.ReconcileAll(bg)
	if got := h.list()[exampleID].State.Error; got != "" {
		t.Errorf("error = %q", got)
	}
}

func TestCompanionNetworkVanished(t *testing.T) {
	h := ready(t)
	h.installHelper(hv("1.0.0", v100, wcat.NetworkOutbound, helper(helper1)), helperOn)
	client, comp := h.container("").id, h.container(helperID).id
	h.eng.mu.Lock()
	clear(h.eng.networks)
	h.eng.mu.Unlock()
	h.m.ReconcileAll(bg)
	if len(h.networkNames()) != 1 || h.container("").id == client || h.container(helperID).id == comp {
		t.Errorf("not recreated: %v", h.eng.calls)
	}
}

func TestCompanionStopStartRestart(t *testing.T) {
	h := ready(t)
	h.installHelper(hv("1.0.0", v100, wcat.NetworkOutbound, helper(helper1)), helperOn)
	client, comp := h.container("").id, h.container(helperID).id
	for _, test := range []struct {
		name string
		call func() error
		want []string
	}{
		{"stop", func() error {
			_, err := h.svc.StopClient(bg, &clientsapi.StopClientRequest{ClientId: exampleID})
			return err
		}, []string{"stop " + comp, "stop " + client}},
		{"start", func() error {
			_, err := h.svc.StartClient(bg, &clientsapi.StartClientRequest{ClientId: exampleID})
			return err
		}, []string{"start " + client, "start " + comp}},
		{"restart", func() error {
			_, err := h.svc.RestartClient(bg, &clientsapi.RestartClientRequest{ClientId: exampleID})
			return err
		}, []string{"restart " + client, "restart " + comp}},
	} {
		h.eng.clearCalls()
		if err := test.call(); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(h.eng.calls, test.want) {
			t.Errorf("%s: calls = %v, want %v", test.name, h.eng.calls, test.want)
		}
	}
}

func TestCompanionAdoptedAndStrays(t *testing.T) {
	h := ready(t)
	h.installHelper(hv("1.0.0", v100, wcat.NetworkOutbound, helper(helper1)), helperOn)
	h.eng.clearCalls()
	m2 := h.newManager()
	m2.ReconcileAll(bg)
	m2.wg.Wait()
	if len(h.eng.calls) != 0 {
		t.Errorf("a restarted core changed things: %v", h.eng.calls)
	}

	// The client is forgotten.
	m2.mu.Lock()
	delete(m2.state.Clients, exampleID)
	m2.mu.Unlock()
	m2.ReconcileAll(bg)
	if len(h.eng.byClient(exampleID)) != 0 || len(h.networkNames()) != 0 || !h.hasVolume(h.helperVolume()) {
		t.Errorf("calls = %v", h.eng.calls)
	}
}

func TestCompanionUninstall(t *testing.T) {
	h := ready(t)
	h.installHelper(hv("1.0.0", v100, wcat.NetworkOutbound, helper(helper1)), helperOn)
	h.setVolumeData(h.helperVolume(), "network-key")
	uninstall := func(data clientsapi.DataOnUninstall) {
		t.Helper()
		if _, err := h.svc.Uninstall(bg, &clientsapi.UninstallRequest{ClientId: exampleID, Data: data}); err != nil {
			t.Fatal(err)
		}
		if len(h.eng.byClient(exampleID)) != 0 || len(h.networkNames()) != 0 {
			t.Errorf("left behind: %v", h.eng.calls)
		}
		if _, err := os.Stat(filepath.Join(h.run, "companions", exampleID)); !os.IsNotExist(err) {
			t.Errorf("runtime dir kept: %v", err)
		}
	}
	uninstall(clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_KEEP)
	if h.volumeData(h.helperVolume()) != "network-key" {
		t.Fatal("the volume was not kept")
	}
	h.install(&clientsapi.InstallRequest{ClientId: exampleID, ConfigJson: helperOn})
	if h.volumeData(h.helperVolume()) != "network-key" || h.container(helperID) == nil {
		t.Fatal("the reinstall did not pick up the volume")
	}
	// Deleting takes the volume of a companion that is off, too.
	h.configure(helperOff)
	uninstall(clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_DELETE)
	if len(h.eng.volumes) != 0 {
		t.Errorf("volumes = %v", h.eng.volumes)
	}
}

// --- Updates.

// companionUpdate is an update harness with the client and helper installed,
// each with data, and 1.1.0 (a new helper image) on offer.
func companionUpdate(t *testing.T, tune ...func(*config.InstallerUpdatesConfig)) *updateHarness {
	t.Helper()
	h := newUpdateHarness(t, tune...)
	first := hv("1.0.0", v100, wcat.NetworkOutbound, helper(helper1))
	h.installHelper(first, helperOn)
	h.setVolumeData(volumeName(h.m.instanceID, exampleID), "data-v1")
	h.setVolumeData(h.helperVolume(), "key-v1")
	h.publish(example(first, hv("1.1.0", v110, wcat.NetworkOutbound, helper(helper2))))
	// The new versions migrate their data when they start.
	prev := h.eng.onStart
	h.eng.onStart = func(c *fakeContainer) {
		switch c.req.Image {
		case image(exampleID, v110):
			h.setVolumeData(volumeName(h.m.instanceID, exampleID), "data-v2")
		case image(helperID, helper2):
			h.setVolumeData(h.helperVolume(), "key-v2")
		}
		prev(c)
	}
	h.eng.clearCalls()
	return h
}

func (h *updateHarness) wantVersion(version string, helperDigest byte, data, key string) {
	h.t.Helper()
	c := h.m.installed(exampleID)
	if c.Version != version || c.Update != nil {
		h.t.Fatalf("state = %+v (%+v)", c, c.Update)
	}
	comp := h.container(helperID)
	if comp == nil || comp.req.Image != image(helperID, helperDigest) || comp.state != "running" {
		h.t.Errorf("companion = %+v", comp)
	}
	if client := h.container(""); client == nil || client.state != "running" {
		h.t.Errorf("client = %+v", client)
	}
	if got := h.data(); got != data {
		h.t.Errorf("data = %q, want %q", got, data)
	}
	if got := h.volumeData(h.helperVolume()); got != key {
		h.t.Errorf("companion data = %q, want %q", got, key)
	}
}

func TestCompanionUpdateAndRollback(t *testing.T) {
	h := companionUpdate(t)
	client, comp := h.container("").id, h.container(helperID).id
	h.tick()
	h.wantVersion("1.1.0", helper2, "data-v2", "key-v2")
	if got := h.eng.callsWith("stop"); !reflect.DeepEqual(got, []string{"stop " + comp, "stop " + client}) {
		t.Errorf("stops = %v", got)
	}
	if got := h.eng.callsWith("pull"); len(got) != 2 {
		t.Errorf("pulls = %v", got)
	}
	prev := h.m.installed(exampleID).Previous
	if !reflect.DeepEqual(prev.CompanionSnapshots, []string{helperID}) {
		t.Errorf("companion snapshots = %v", prev.CompanionSnapshots)
	}
	if got, err := os.ReadFile(h.m.snapshotPath(exampleID, helperID)); err != nil || string(got) != "key-v1" {
		t.Errorf("snapshot = %q, %v", got, err)
	}

	if _, err := h.svc.Rollback(bg, &clientsapi.RollbackRequest{ClientId: exampleID}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	h.wantVersion("1.0.0", helper1, "data-v1", "key-v1")
	if left, _ := os.ReadDir(h.m.snapshotDir); len(left) != 0 {
		t.Errorf("snapshots left: %v", left)
	}
}

func TestCompanionRollbackMissingSnapshot(t *testing.T) {
	h := companionUpdate(t)
	h.tick()
	if err := os.Remove(h.m.snapshotPath(exampleID, helperID)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Rollback(bg, &clientsapi.RollbackRequest{ClientId: exampleID}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	h.wantVersion("1.0.0", helper1, "data-v1", "key-v2")
	notes := h.notes.all()
	if body := notes[len(notes)-1].Body; !strings.Contains(body, "snapshot is missing") || !strings.Contains(body, helperID) {
		t.Errorf("notice = %q", body)
	}
}

// A companion the update did not snapshot, as it is off, is still copied if
// it has data.
func TestCompanionSnapshotOfDisabled(t *testing.T) {
	h := companionUpdate(t)
	h.configure(helperOff)
	h.tick()
	if got, err := os.ReadFile(h.m.snapshotPath(exampleID, helperID)); err != nil || string(got) != "key-v1" {
		t.Errorf("snapshot = %q, %v", got, err)
	}
	if len(h.eng.byClient(exampleID)) != 1 {
		t.Errorf("temporary containers left: %v", h.eng.calls)
	}
}

func TestCompanionSnapshotLimit(t *testing.T) {
	// Each volume fits by itself; together they do not.
	h := companionUpdate(t, func(u *config.InstallerUpdatesConfig) { u.SnapshotLimit = "1KiB" })
	h.setVolumeData(volumeName(h.m.instanceID, exampleID), strings.Repeat("a", 700))
	h.setVolumeData(h.helperVolume(), strings.Repeat("b", 700))
	h.tick()
	c := h.m.installed(exampleID)
	if c.Version != "1.0.0" || c.Update != nil || c.SnapshotRefusal == nil {
		t.Fatalf("state = %+v", c)
	}
	if left, _ := os.ReadDir(h.m.snapshotDir); len(left) != 0 {
		t.Errorf("files left: %v", left)
	}
	if h.container(helperID).state != "running" {
		t.Error("the companion was not started again")
	}
}

func TestCompanionUpdateFailsHealth(t *testing.T) {
	bad := image(helperID, helper2)
	for name, test := range map[string]struct {
		reason string
		fail   func(h *updateHarness)
	}{
		"never runs": {"not up within", func(h *updateHarness) { h.eng.exitOnStart[bad] = true }},
		"restarts when stable": {"companion helper: the container restarted", func(h *updateHarness) {
			prev := h.eng.onStart
			h.eng.onStart = func(c *fakeContainer) {
				prev(c)
				if c.req.Image == bad {
					time.AfterFunc(100*time.Millisecond, func() {
						h.eng.mu.Lock()
						h.eng.restarts[c.name] = 7
						h.eng.mu.Unlock()
					})
				}
			}
		}},
		"stops when stable": {"companion helper: the container is exited", func(h *updateHarness) {
			prev := h.eng.onStart
			h.eng.onStart = func(c *fakeContainer) {
				prev(c)
				if c.req.Image == bad {
					time.AfterFunc(100*time.Millisecond, func() {
						h.eng.mu.Lock()
						c.state = "exited"
						h.eng.mu.Unlock()
					})
				}
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h := companionUpdate(t, func(u *config.InstallerUpdatesConfig) { u.HealthStableTime = 400 * time.Millisecond })
			test.fail(h)
			h.tick()
			h.wantVersion("1.0.0", helper1, "data-v1", "key-v1")
			if got := h.m.installed(exampleID).LastUpdateError; !strings.Contains(got, test.reason) || !strings.Contains(got, helperID) {
				t.Errorf("error = %q", got)
			}
		})
	}
}

// Restarts before every container is up are the companion waiting.
func TestCompanionUpdateRestartsWhileWaiting(t *testing.T) {
	h := companionUpdate(t)
	prev := h.eng.onStart
	h.eng.onStart = func(c *fakeContainer) {
		if c.req.Image != image(exampleID, v110) {
			prev(c)
			if c.req.Image == image(helperID, helper2) {
				h.eng.mu.Lock()
				h.eng.restarts[c.name] = 5
				h.eng.mu.Unlock()
				// The client connects only later.
				time.AfterFunc(50*time.Millisecond, func() { h.pair.setOnline(exampleID, true) })
			}
		}
	}
	h.tick()
	if got := h.m.installed(exampleID).Version; got != "1.1.0" {
		t.Errorf("version = %s (%s)", got, h.m.installed(exampleID).LastUpdateError)
	}
}

// A volume the failed update made is kept.
func TestCompanionRollbackKeepsNewVolume(t *testing.T) {
	h := newUpdateHarness(t)
	first := hv("1.0.0", v100, wcat.NetworkOutbound)
	h.installHelper(first, helperOn)
	h.setVolumeData(volumeName(h.m.instanceID, exampleID), "data-v1")
	h.publish(example(first, hv("1.1.0", v110, wcat.NetworkOutbound, helper(helper2))))
	h.eng.exitOnStart[image(helperID, helper2)] = true
	if _, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID, AcceptPermissions: true}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	if c := h.m.installed(exampleID); c.Version != "1.0.0" {
		t.Fatalf("state = %+v", c)
	}
	if h.container(helperID) != nil || len(h.networkNames()) != 0 || !h.hasVolume(h.helperVolume()) || h.data() != "data-v1" {
		t.Errorf("calls = %v", h.eng.calls)
	}
}

func TestCompanionUpdateApproval(t *testing.T) {
	for _, test := range []struct {
		name   string
		config string
		next   wcat.Companion
		state  clientsapi.UpdateState
		paths  bool
	}{
		{"new and off", helperOff, helper(helper1), clientsapi.UpdateState_UPDATE_STATE_SCHEDULED, false},
		{"new and on", helperOn, helper(helper1), clientsapi.UpdateState_UPDATE_STATE_NEEDS_APPROVAL, false},
		{"new device", helperOn, helper(helper1, withDevice), clientsapi.UpdateState_UPDATE_STATE_NEEDS_APPROVAL, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newUpdateHarness(t)
			first := hv("1.0.0", v100, wcat.NetworkOutbound)
			h.installHelper(first, test.config)
			h.publish(example(first, hv("1.1.0", v110, wcat.NetworkOutbound, test.next)))
			u := h.wantState(exampleID, test.state)
			if u.NeedsDevicePaths != test.paths {
				t.Errorf("update = %+v", u)
			}
			if !test.paths {
				return
			}
			_, err := h.svc.Update(bg, &clientsapi.UpdateRequest{ClientId: exampleID, AcceptPermissions: true})
			wantCode(t, err, codes.InvalidArgument)
			if !strings.Contains(err.Error(), "needs a path") {
				t.Errorf("error = %v", err)
			}
		})
	}
}

func TestCompanionUpdateResumesAfterCrash(t *testing.T) {
	for _, step := range []string{stepPull, stepStop, stepSnapshot, stepHealth} {
		t.Run(step, func(t *testing.T) {
			h := companionUpdate(t)
			h.crashAt(opUpdate+":"+step, func() { h.tick() })
			h.m = h.resume()
			h.wantVersion("1.1.0", helper2, "data-v2", "key-v2")
			for comp, want := range map[string]string{"": "data-v1", helperID: "key-v1"} {
				if got, err := os.ReadFile(h.m.snapshotPath(exampleID, comp)); err != nil || string(got) != want {
					t.Errorf("snapshot %q = %q, %v", comp, got, err)
				}
			}
		})
	}
	t.Run(stepRestore, func(t *testing.T) {
		h := companionUpdate(t)
		h.eng.exitOnStart[image(helperID, helper2)] = true
		h.crashAt(opRollback+":"+stepRestore, func() { h.tick() })
		h.m = h.resume()
		h.wantVersion("1.0.0", helper1, "data-v1", "key-v1")
	})
}

func TestStateWithoutCompanionFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	old := `{"instance_id":"0123456789abcdef","serials":{},"clients":{"woodhouse-example":{
		"client_id":"woodhouse-example","version":"1.1.0","device_paths":null,
		"previous":{"version":"1.0.0","device_paths":null},
		"update":{"kind":"update","step":"pull","target":{"version":"1.2.0","device_paths":null}}}}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	c := s.Clients[exampleID].clone()
	if c.CompanionDevices != nil || c.Previous.CompanionDevices != nil || c.Previous.CompanionSnapshots != nil || c.Update.Target.CompanionDevices != nil {
		t.Errorf("state = %+v", c)
	}
}
