package installer

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/installer/engine"
	"google.golang.org/grpc/codes"
)

var bg = context.Background()

// ready makes a harness with the catalogue loaded.
func ready(t *testing.T, opts ...harnessOption) *harness {
	t.Helper()
	h := newHarness(t, opts...)
	if err := h.refresh(); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *harness) install(req *clientsapi.InstallRequest) *clientsapi.InstalledClient {
	h.t.Helper()
	req.AcceptPermissions = true
	resp, err := h.svc.Install(bg, req)
	if err != nil {
		h.t.Fatalf("Install: %s", err)
	}
	h.settle()
	return resp.Client
}

func (h *harness) list() map[string]*clientsapi.InstalledClient {
	h.t.Helper()
	resp, err := h.svc.ListInstalled(bg, &clientsapi.ListInstalledRequest{})
	if err != nil {
		h.t.Fatal(err)
	}
	out := map[string]*clientsapi.InstalledClient{}
	for _, c := range resp.Clients {
		out[c.ClientId] = c
	}
	return out
}

func TestInstallRefusals(t *testing.T) {
	h := ready(t)
	device := filepath.Join(t.TempDir(), "ttyUSB0")
	os.WriteFile(device, nil, 0o600)

	tests := []struct {
		name string
		req  *clientsapi.InstallRequest
		code codes.Code
	}{
		{"permissions not accepted", &clientsapi.InstallRequest{ClientId: exampleID}, codes.InvalidArgument},
		{"no client id", &clientsapi.InstallRequest{AcceptPermissions: true}, codes.InvalidArgument},
		{"unknown client", &clientsapi.InstallRequest{ClientId: "woodhouse-nope", AcceptPermissions: true}, codes.NotFound},
		{"unknown version", &clientsapi.InstallRequest{ClientId: exampleID, Version: "9.9.9", AcceptPermissions: true}, codes.NotFound},
		{"revoked version", &clientsapi.InstallRequest{ClientId: exampleID, Version: "0.9.0", AcceptPermissions: true}, codes.FailedPrecondition},
		{"incompatible version", &clientsapi.InstallRequest{ClientId: exampleID, Version: "2.0.0", AcceptPermissions: true}, codes.FailedPrecondition},
		{"config not matching the schema", &clientsapi.InstallRequest{ClientId: exampleID, ConfigJson: `{"count":0}`, AcceptPermissions: true}, codes.InvalidArgument},
		{"unknown config key", &clientsapi.InstallRequest{ClientId: exampleID, ConfigJson: `{"nope":1}`, AcceptPermissions: true}, codes.InvalidArgument},
		{"format is asserted", &clientsapi.InstallRequest{ClientId: exampleID, ConfigJson: `{"email":"not an address"}`, AcceptPermissions: true}, codes.InvalidArgument},
		{"config not json", &clientsapi.InstallRequest{ClientId: exampleID, ConfigJson: `{`, AcceptPermissions: true}, codes.InvalidArgument},
		{"config not an object", &clientsapi.InstallRequest{ClientId: exampleID, ConfigJson: `[1]`, AcceptPermissions: true}, codes.InvalidArgument},
		{"too many device paths", &clientsapi.InstallRequest{ClientId: exampleID, DevicePaths: []string{device}, AcceptPermissions: true}, codes.InvalidArgument},
		{"missing device path", &clientsapi.InstallRequest{ClientId: serialID, AcceptPermissions: true}, codes.InvalidArgument},
		{"device does not exist", &clientsapi.InstallRequest{ClientId: serialID, DevicePaths: []string{device + "-gone"}, AcceptPermissions: true}, codes.InvalidArgument},
		{"relative device", &clientsapi.InstallRequest{ClientId: serialID, DevicePaths: []string{"ttyUSB0"}, AcceptPermissions: true}, codes.InvalidArgument},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := h.svc.Install(bg, test.req)
			wantCode(t, err, test.code)
		})
	}
	if got := len(h.list()); got != 0 {
		t.Errorf("%d clients installed by refused requests", got)
	}
	if calls := h.eng.callsWith("create"); len(calls) != 0 {
		t.Errorf("containers created: %v", calls)
	}
}

func TestInstallVersionSelection(t *testing.T) {
	h := ready(t)

	// Latest stable that is compatible and not revoked: 1.0.0, not the
	// newer rc and not the incompatible 2.0.0.
	c := h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	if c.Version != "1.0.0" || !strings.HasSuffix(c.Image, "@"+digest('b')) {
		t.Errorf("default version = %s (%s)", c.Version, c.Image)
	}

	// A client with only a prerelease gets it.
	device := filepath.Join(t.TempDir(), "ttyUSB0")
	os.WriteFile(device, nil, 0o600)
	c = h.install(&clientsapi.InstallRequest{ClientId: serialID, DevicePaths: []string{device}})
	if c.Version != "1.0.0-rc.1" {
		t.Errorf("prerelease-only version = %s", c.Version)
	}

	// An explicit prerelease is allowed.
	h2 := ready(t)
	c = h2.install(&clientsapi.InstallRequest{ClientId: exampleID, Version: "1.1.0-rc.1"})
	if c.Version != "1.1.0-rc.1" {
		t.Errorf("explicit version = %s", c.Version)
	}
}

func TestInstallAlreadyInstalledAndEmptyConfig(t *testing.T) {
	h := ready(t)
	c := h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	if c.ConfigJson != "{}" || !c.DesiredRunning || c.Name == "" || c.Kind != "bridge" {
		t.Errorf("installed = %+v", c)
	}
	_, err := h.svc.Install(bg, &clientsapi.InstallRequest{ClientId: exampleID, AcceptPermissions: true})
	wantCode(t, err, codes.AlreadyExists)

	cat, _ := h.svc.GetCatalogue(bg, &clientsapi.GetCatalogueRequest{})
	for _, cc := range cat.Clients {
		want := ""
		if cc.Id == exampleID {
			want = "1.0.0"
		}
		if cc.InstalledVersion != want {
			t.Errorf("%s installed_version = %q, want %q", cc.Id, cc.InstalledVersion, want)
		}
	}
}

func TestInstallStatusWhilePulling(t *testing.T) {
	h := ready(t)
	if _, err := h.svc.Install(bg, &clientsapi.InstallRequest{ClientId: exampleID, AcceptPermissions: true}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	if got := h.list()[exampleID].State.Status; got != clientsapi.ContainerStatus_CONTAINER_STATUS_RUNNING {
		t.Errorf("status after install = %s", got)
	}

	h.m.setPulling(exampleID, true)
	if got := h.list()[exampleID].State.Status; got != clientsapi.ContainerStatus_CONTAINER_STATUS_PULLING {
		t.Errorf("status while pulling = %s", got)
	}
}

func createBody(t *testing.T, h *harness, clientID string) engine.CreateRequest {
	t.Helper()
	cs := h.eng.byClient(clientID)
	if len(cs) != 1 {
		t.Fatalf("%d containers for %s", len(cs), clientID)
	}
	return cs[0].req
}

func TestCreateBodyPodman(t *testing.T) {
	h := ready(t)
	device := filepath.Join(t.TempDir(), "ttyUSB0")
	os.WriteFile(device, nil, 0o600)
	link := filepath.Join(t.TempDir(), "by-id")
	if err := os.Symlink(device, link); err != nil {
		t.Fatal(err)
	}
	resolved, _ := filepath.EvalSymlinks(device)

	c := h.install(&clientsapi.InstallRequest{ClientId: serialID, ConfigJson: "{ \"count\": 2 }", DevicePaths: []string{link}})
	if len(c.DevicePaths) != 1 || c.DevicePaths[0] != resolved {
		t.Errorf("device paths = %v, want the resolved %s", c.DevicePaths, resolved)
	}
	req := createBody(t, h, serialID)
	hc := req.HostConfig

	if req.Image != "example.com/woodhouse/"+serialID+"@"+digest('e') {
		t.Errorf("image = %s", req.Image)
	}
	if req.User != "65532:65532" || !hc.ReadonlyRootfs || hc.Tmpfs["/tmp"] != "rw,noexec,nosuid,size=16m" {
		t.Errorf("sandbox: user %q ro %t tmpfs %v", req.User, hc.ReadonlyRootfs, hc.Tmpfs)
	}
	if len(hc.CapDrop) != 1 || hc.CapDrop[0] != "ALL" || len(hc.SecurityOpt) != 1 || hc.SecurityOpt[0] != "no-new-privileges" {
		t.Errorf("caps %v sec %v", hc.CapDrop, hc.SecurityOpt)
	}
	if hc.Memory != 256<<20 || hc.PidsLimit != 128 || hc.RestartPolicy.Name != "unless-stopped" {
		t.Errorf("limits: %d %d %q", hc.Memory, hc.PidsLimit, hc.RestartPolicy.Name)
	}
	vol := volumeName(h.m.instanceID, serialID)
	wantMounts := []engine.Mount{
		{Type: "volume", Source: vol, Target: "/data"},
		{Type: "bind", Source: filepath.Join(h.run, "clients", serialID), Target: "/run/woodhouse", ReadOnly: true},
	}
	if !reflect.DeepEqual(hc.Mounts, wantMounts) {
		t.Errorf("mounts = %+v", hc.Mounts)
	}
	if _, ok := h.eng.volumes[vol]; !ok || h.eng.volumes[vol][labelInstance] != h.m.instanceID {
		t.Errorf("volume %s labels = %v", vol, h.eng.volumes[vol])
	}

	if hc.NetworkMode != "host" || len(hc.ExtraHosts) != 0 {
		t.Errorf("network %q extra hosts %v", hc.NetworkMode, hc.ExtraHosts)
	}
	wantEnv := []string{
		"WOODHOUSE_CLIENT_ID=" + serialID,
		"WOODHOUSE_CORE_ADDR=unix:///run/woodhouse/core.sock",
		"WOODHOUSE_PAIR_TOKEN_FILE=/run/woodhouse/pair-token",
		`WOODHOUSE_CLIENT_CONFIG={"count":2}`,
	}
	if strings.Join(req.Env, "|") != strings.Join(wantEnv, "|") {
		t.Errorf("env = %v", req.Env)
	}

	// Podman devices: keep groups by annotation, no GroupAdd.
	if len(hc.Devices) != 1 || hc.Devices[0] != (engine.DeviceMapping{PathOnHost: resolved, PathInContainer: resolved, CgroupPermissions: "rwm"}) {
		t.Errorf("devices = %+v", hc.Devices)
	}
	if len(hc.GroupAdd) != 0 || hc.Annotations["run.oci.keep_original_groups"] != "1" {
		t.Errorf("group add %v annotations %v", hc.GroupAdd, hc.Annotations)
	}
	if hc.LogConfig.Type != "k8s-file" || hc.LogConfig.Config["max-size"] != "10m" {
		t.Errorf("log config = %+v", hc.LogConfig)
	}

	wantLabels := map[string]string{
		labelInstance: h.m.instanceID, labelClient: serialID, labelImage: req.Image,
		labelConfigHash: specHash(req), labelRole: "client",
	}
	if len(req.Labels) != len(wantLabels) {
		t.Errorf("labels = %v", req.Labels)
	}
	for k, v := range wantLabels {
		if req.Labels[k] != v {
			t.Errorf("label %s = %q, want %q", k, req.Labels[k], v)
		}
	}
	for k := range req.Labels {
		if !strings.HasPrefix(k, "io.woodhouse.installer.") {
			t.Errorf("label %s is outside the installer prefix", k)
		}
	}
	if got := h.eng.byClient(serialID)[0].name; got != "wh-"+h.m.instanceID[:8]+"-"+serialID {
		t.Errorf("container name = %s", got)
	}
	if got := h.eng.byClient(serialID)[0].state; got != "running" {
		t.Errorf("state = %s", got)
	}
}

func TestCreateBodyDocker(t *testing.T) {
	h := ready(t, withInfo(engine.Info{Kind: engine.KindDocker, Version: "29.0.0", Arch: "amd64", Rootless: true}))
	device := filepath.Join(t.TempDir(), "ttyUSB0")
	os.WriteFile(device, nil, 0o600)

	h.install(&clientsapi.InstallRequest{ClientId: serialID, DevicePaths: []string{device}})
	hc := createBody(t, h, serialID).HostConfig
	st, err := os.Stat(device)
	if err != nil {
		t.Fatal(err)
	}
	wantGID := strconv.FormatUint(uint64(statGID(t, st)), 10)
	if len(hc.GroupAdd) != 1 || hc.GroupAdd[0] != wantGID {
		t.Errorf("group add = %v, want [%s]", hc.GroupAdd, wantGID)
	}
	if hc.Annotations != nil {
		t.Errorf("annotations on docker: %v", hc.Annotations)
	}
	if hc.LogConfig.Type != "json-file" || hc.LogConfig.Config["max-size"] != "10m" || hc.LogConfig.Config["max-file"] != "3" {
		t.Errorf("log config = %+v", hc.LogConfig)
	}

	// The default network on Docker needs no extra hosts.
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	req := createBody(t, h, exampleID)
	if req.HostConfig.NetworkMode != "" || len(req.HostConfig.ExtraHosts) != 0 {
		t.Errorf("network %q extra hosts %v", req.HostConfig.NetworkMode, req.HostConfig.ExtraHosts)
	}
	if req.Env[1] != "WOODHOUSE_CORE_ADDR=unix:///run/woodhouse/core.sock" || req.Env[3] != "WOODHOUSE_CLIENT_CONFIG={}" {
		t.Errorf("env = %v", req.Env)
	}
}

func TestCreateBodyNetworks(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	h.install(&clientsapi.InstallRequest{ClientId: "woodhouse-wide"})
	h.install(&clientsapi.InstallRequest{ClientId: serialID, DevicePaths: []string{h.fakeDevice()}})
	for id, mode := range map[string]string{exampleID: "", "woodhouse-wide": "none", serialID: "host"} {
		req := createBody(t, h, id)
		if req.HostConfig.NetworkMode != mode || len(req.HostConfig.ExtraHosts) != 0 {
			t.Errorf("%s: network %q extra hosts %v", id, req.HostConfig.NetworkMode, req.HostConfig.ExtraHosts)
		}
		wantEnv := []string{
			"WOODHOUSE_CLIENT_ID=" + id,
			"WOODHOUSE_CORE_ADDR=unix:///run/woodhouse/core.sock",
			"WOODHOUSE_PAIR_TOKEN_FILE=/run/woodhouse/pair-token",
			"WOODHOUSE_CLIENT_CONFIG={}",
		}
		if !reflect.DeepEqual(req.Env, wantEnv) {
			t.Errorf("%s: env = %v", id, req.Env)
		}
		mounts := req.HostConfig.Mounts
		if len(mounts) != 2 || mounts[1] != (engine.Mount{Type: "bind", Source: filepath.Join(h.run, "clients", id), Target: "/run/woodhouse", ReadOnly: true}) {
			t.Errorf("%s: mounts = %+v", id, mounts)
		}
		if id != serialID && (len(req.HostConfig.Devices) != 0 || req.HostConfig.Annotations != nil) {
			t.Errorf("%s: devices %v annotations %v", id, req.HostConfig.Devices, req.HostConfig.Annotations)
		}
	}
}

// fakeDevice makes a file to stand in for a device.
func (h *harness) fakeDevice() string {
	h.t.Helper()
	device := filepath.Join(h.t.TempDir(), "ttyUSB0")
	if err := os.WriteFile(device, nil, 0o600); err != nil {
		h.t.Fatal(err)
	}
	return device
}

func TestImageChecks(t *testing.T) {
	t.Run("pull failure", func(t *testing.T) {
		h := ready(t)
		h.eng.pullErr = context.DeadlineExceeded
		h.install(&clientsapi.InstallRequest{ClientId: exampleID})
		c := h.list()[exampleID]
		if c.State.Status != clientsapi.ContainerStatus_CONTAINER_STATUS_MISSING || !strings.Contains(c.State.Error, "deadline") || len(h.eng.containers) != 0 {
			t.Errorf("state = %+v", c.State)
		}
	})
	t.Run("digest mismatch", func(t *testing.T) {
		h := ready(t)
		h.eng.badDigests = true
		h.install(&clientsapi.InstallRequest{ClientId: exampleID})
		if c := h.list()[exampleID]; !strings.Contains(c.State.Error, "pinned digest") || len(h.eng.containers) != 0 {
			t.Errorf("state = %+v, %d containers", c.State, len(h.eng.containers))
		}
	})
	t.Run("architecture mismatch", func(t *testing.T) {
		h := ready(t)
		h.eng.arch = "arm64"
		h.install(&clientsapi.InstallRequest{ClientId: exampleID})
		if c := h.list()[exampleID]; !strings.Contains(c.State.Error, "arm64") || len(h.eng.containers) != 0 {
			t.Errorf("state = %+v, %d containers", c.State, len(h.eng.containers))
		}
	})
	t.Run("present image is not pulled again", func(t *testing.T) {
		h := ready(t)
		h.eng.images["example.com/woodhouse/"+exampleID+"@"+digest('b')] = true
		h.install(&clientsapi.InstallRequest{ClientId: exampleID})
		if pulls := h.eng.callsWith("pull"); len(pulls) != 0 {
			t.Errorf("pulls = %v", pulls)
		}
	})
}

func TestEngineUnavailable(t *testing.T) {
	h := ready(t)
	available := false
	h.m.opener = func(ctx context.Context, configured string) (engine.Engine, engine.Info, error) {
		if !available {
			return nil, engine.Info{}, context.DeadlineExceeded
		}
		return h.eng, h.info, nil
	}

	st, err := h.svc.GetEngineStatus(bg, &clientsapi.GetEngineStatusRequest{})
	if err != nil || st.Available || st.Error == "" {
		t.Fatalf("status = %+v, %v", st, err)
	}
	// The catalogue still works.
	if cat, err := h.svc.GetCatalogue(bg, &clientsapi.GetCatalogueRequest{}); err != nil || len(cat.Clients) == 0 {
		t.Errorf("GetCatalogue = %+v, %v", cat, err)
	}
	_, err = h.svc.Install(bg, &clientsapi.InstallRequest{ClientId: exampleID, AcceptPermissions: true})
	wantCode(t, err, codes.FailedPrecondition)
	_, err = h.svc.StartClient(bg, &clientsapi.StartClientRequest{ClientId: exampleID})
	wantCode(t, err, codes.NotFound)

	// Detection is retried on the next reconcile.
	available = true
	h.m.ReconcileAll(bg)
	st, _ = h.svc.GetEngineStatus(bg, &clientsapi.GetEngineStatusRequest{})
	if !st.Available || st.Kind != clientsapi.EngineKind_ENGINE_KIND_PODMAN || !st.Rootless || st.Version != "5.4.0" || st.SocketPath != "/run/example.sock" || len(st.Warnings) != 0 {
		t.Errorf("status = %+v", st)
	}
}

func TestEngineWarnings(t *testing.T) {
	h := newHarness(t, withInfo(engine.Info{Kind: engine.KindDocker, Version: "29.0.0", Arch: "amd64", Rootless: false}))
	st, _ := h.svc.GetEngineStatus(bg, &clientsapi.GetEngineStatusRequest{})
	if st.Kind != clientsapi.EngineKind_ENGINE_KIND_DOCKER || len(st.Warnings) != 1 || !strings.Contains(st.Warnings[0], "root") {
		t.Errorf("status = %+v", st)
	}
	h = newHarness(t, withInfo(engine.Info{Kind: engine.KindDocker, Version: "29.0.0", Arch: "amd64", Rootless: true}))
	if st, _ := h.svc.GetEngineStatus(bg, &clientsapi.GetEngineStatusRequest{}); len(st.Warnings) != 0 {
		t.Errorf("rootless docker warned: %v", st.Warnings)
	}
}

func TestCandidateSockets(t *testing.T) {
	got := candidateSockets("", "/run/user/1000", 1000)
	want := []string{"/run/user/1000/podman/podman.sock", "/run/user/1000/podman/podman.sock", "/var/run/docker.sock"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("candidates = %v", got)
	}
	if got := candidateSockets("", "", 1000); len(got) != 2 || got[0] != "/run/user/1000/podman/podman.sock" {
		t.Errorf("no xdg: %v", got)
	}
	if got := candidateSockets("/x.sock", "/run/user/1000", 1000); len(got) != 1 || got[0] != "/x.sock" {
		t.Errorf("configured: %v", got)
	}
}

func TestSpecHash(t *testing.T) {
	h := ready(t)
	c := &InstalledState{
		ClientID: exampleID, Image: "example.com/x@" + digest('b'), DesiredRunning: true,
		Manifest: testManifest(exampleID, "outbound", ">=2 <3"),
	}
	hash := func(mutate func(*InstalledState, *Manager)) string {
		t.Helper()
		cc := c.clone()
		m := h.m
		saved := [3]any{m.memoryLimit, m.pidsLimit, m.runtimeDir}
		defer func() {
			m.memoryLimit, m.pidsLimit, m.runtimeDir = saved[0].(int64), saved[1].(int64), saved[2].(string)
		}()
		cc.ConfigJSON = `{"b": 1, "a": [1, 2]}`
		cc.DevicePaths = nil
		if mutate != nil {
			mutate(cc, m)
		}
		req, err := m.buildCreate(cc, h.info)
		if err != nil {
			t.Fatal(err)
		}
		if req.Labels[labelConfigHash] != specHash(req) {
			t.Error("label is not the spec hash")
		}
		return req.Labels[labelConfigHash]
	}
	base := hash(nil)
	if got := hash(func(c *InstalledState, _ *Manager) { c.ConfigJSON = "{\"a\":[1,2],\n\"b\":1}" }); got != base {
		t.Error("equal configs hash differently")
	}
	different := map[string]func(*InstalledState, *Manager){
		"config":       func(c *InstalledState, _ *Manager) { c.ConfigJSON = `{"b":2,"a":[1,2]}` },
		"device":       func(c *InstalledState, _ *Manager) { c.DevicePaths = []string{"/dev/y"} },
		"memory limit": func(_ *InstalledState, m *Manager) { m.memoryLimit++ },
		"pids limit":   func(_ *InstalledState, m *Manager) { m.pidsLimit++ },
		"runtime dir":  func(_ *InstalledState, m *Manager) { m.runtimeDir = "/run/other" },
		"woodhouse id": func(c *InstalledState, _ *Manager) { c.WoodhouseClientID = "other" },
	}
	for name, mutate := range different {
		if hash(mutate) == base {
			t.Errorf("a different %s hashes equally", name)
		}
	}
	if _, err := h.m.buildCreate(&InstalledState{ClientID: exampleID, ConfigJSON: "{"}, h.info); err == nil {
		t.Error("invalid config built")
	}
}

func TestUninstallFinishesWhenCallerGoes(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	h.settle()

	// The caller is gone before the call starts: the uninstall still
	// happens in full.
	ctx, cancel := context.WithCancel(bg)
	cancel()
	if _, err := h.svc.Uninstall(ctx, &clientsapi.UninstallRequest{ClientId: exampleID, Data: clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_DELETE}); err != nil {
		t.Fatal(err)
	}
	if len(h.list()) != 0 || len(h.eng.byClient(exampleID)) != 0 {
		t.Errorf("left installed: %v, containers %d", h.list(), len(h.eng.byClient(exampleID)))
	}
}

// openerRecorder fails with err while err is set, and records the sockets
// it was asked for.
type openerRecorder struct {
	h       *harness
	err     error
	sockets []string
}

func (o *openerRecorder) open(ctx context.Context, configured string) (engine.Engine, engine.Info, error) {
	o.sockets = append(o.sockets, configured)
	if o.err != nil {
		return nil, engine.Info{}, o.err
	}
	return o.h.eng, o.h.info, nil
}

func (h *harness) engineSocket() string {
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	return h.m.state.EngineSocket
}

func (h *harness) dropAndReconnect() {
	h.m.dropEngine(context.Canceled)
	h.m.connect(bg)
}

func TestInstallRecordsEnginePin(t *testing.T) {
	h := ready(t)
	if got := h.engineSocket(); got != "" {
		t.Fatalf("pin before install = %q", got)
	}
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	if got := h.engineSocket(); got != h.info.SocketPath {
		t.Errorf("pin = %q, want %q", got, h.info.SocketPath)
	}
	// Persisted.
	st, err := loadState(h.m.statePath)
	if err != nil || st.EngineSocket != h.info.SocketPath {
		t.Errorf("saved state = %+v, %v", st, err)
	}
}

func TestPinnedEngineDoesNotFallBack(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	rec := &openerRecorder{h: h, err: context.DeadlineExceeded}
	h.m.opener = rec.open
	h.dropAndReconnect()

	if len(rec.sockets) != 1 || rec.sockets[0] != h.info.SocketPath {
		t.Fatalf("opener sockets = %v", rec.sockets)
	}
	st, _ := h.svc.GetEngineStatus(bg, &clientsapi.GetEngineStatusRequest{})
	if st.Available {
		t.Fatal("engine available")
	}
	for _, want := range []string{h.info.SocketPath, "container-socket", "will not move"} {
		if !strings.Contains(st.Error, want) {
			t.Errorf("error %q lacks %q", st.Error, want)
		}
	}
	_, err := h.svc.Install(bg, &clientsapi.InstallRequest{ClientId: serialID, AcceptPermissions: true})
	wantCode(t, err, codes.FailedPrecondition)
	if err == nil || !strings.Contains(err.Error(), "container-socket") {
		t.Errorf("install error = %v", err)
	}
	for _, s := range rec.sockets {
		if s != h.info.SocketPath {
			t.Errorf("opener asked for %q", s)
		}
	}
}

func TestConfiguredSocketOverridesPin(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	h.m.cfg.ContainerSocket = "/run/other.sock"
	h.info.SocketPath = "/run/other.sock"
	rec := &openerRecorder{h: h}
	h.m.opener = rec.open
	h.dropAndReconnect()

	if len(rec.sockets) != 1 || rec.sockets[0] != "/run/other.sock" {
		t.Fatalf("opener sockets = %v", rec.sockets)
	}
	if got := h.engineSocket(); got != "/run/other.sock" {
		t.Errorf("pin = %q", got)
	}
}

func TestPinAddedToStateFromBeforePinning(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	h.m.mu.Lock()
	h.m.state.EngineSocket = ""
	h.m.mu.Unlock()
	rec := &openerRecorder{h: h}
	h.m.opener = rec.open
	h.dropAndReconnect()

	if len(rec.sockets) != 1 || rec.sockets[0] != "" {
		t.Fatalf("opener sockets = %v", rec.sockets)
	}
	if got := h.engineSocket(); got != h.info.SocketPath {
		t.Errorf("pin = %q", got)
	}
}

func TestNoPinWithoutClients(t *testing.T) {
	h := ready(t)
	h.m.connect(bg)
	if got := h.engineSocket(); got != "" {
		t.Errorf("pin = %q", got)
	}
}

func TestUninstallClearsPin(t *testing.T) {
	for _, keep := range []bool{false, true} {
		h := ready(t)
		h.install(&clientsapi.InstallRequest{ClientId: exampleID})
		data := clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_DELETE
		if keep {
			data = clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_KEEP
		}
		if _, err := h.svc.Uninstall(bg, &clientsapi.UninstallRequest{ClientId: exampleID, Data: data}); err != nil {
			t.Fatal(err)
		}
		got := h.engineSocket()
		if keep && got != h.info.SocketPath {
			t.Errorf("keep: pin = %q, want kept", got)
		}
		if !keep && got != "" {
			t.Errorf("delete: pin = %q, want cleared", got)
		}
	}
}
