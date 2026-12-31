package installer

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jimjibone/log"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/installer/engine"
	wcat "github.com/woodhouseio/woodhouse-sign/catalogue"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Service serves clients.ClientInstallService. Authorization (admin only)
// happens in the gRPC interceptor before calls get here.
type Service struct {
	clientsapi.UnimplementedClientInstallServiceServer
	m *Manager
}

func NewService(m *Manager) *Service { return &Service{m: m} }

func errNoEngine(msg string) error {
	if msg == "" {
		msg = "none found"
	}
	return status.Error(codes.FailedPrecondition, "no container engine available: "+msg)
}

// DisabledService is registered in place of Service when the installer is
// turned off or could not start. The authorization policy names every
// ClientInstallService RPC, and the server refuses to start if one is not
// registered, so the service is always registered.
type DisabledService struct {
	clientsapi.UnimplementedClientInstallServiceServer
}

var errDisabled = status.Error(codes.FailedPrecondition, "the client installer is not available")

func (DisabledService) GetEngineStatus(context.Context, *clientsapi.GetEngineStatusRequest) (*clientsapi.GetEngineStatusResponse, error) {
	return &clientsapi.GetEngineStatusResponse{Error: errDisabled.Error()}, nil
}

func (DisabledService) GetCatalogue(context.Context, *clientsapi.GetCatalogueRequest) (*clientsapi.GetCatalogueResponse, error) {
	return nil, errDisabled
}

func (DisabledService) Install(context.Context, *clientsapi.InstallRequest) (*clientsapi.InstallResponse, error) {
	return nil, errDisabled
}

func (DisabledService) ConfigureClient(context.Context, *clientsapi.ConfigureClientRequest) (*clientsapi.ConfigureClientResponse, error) {
	return nil, errDisabled
}

func (DisabledService) Uninstall(context.Context, *clientsapi.UninstallRequest) (*clientsapi.UninstallResponse, error) {
	return nil, errDisabled
}

func (DisabledService) StartClient(context.Context, *clientsapi.StartClientRequest) (*clientsapi.StartClientResponse, error) {
	return nil, errDisabled
}

func (DisabledService) StopClient(context.Context, *clientsapi.StopClientRequest) (*clientsapi.StopClientResponse, error) {
	return nil, errDisabled
}

func (DisabledService) RestartClient(context.Context, *clientsapi.RestartClientRequest) (*clientsapi.RestartClientResponse, error) {
	return nil, errDisabled
}

func (DisabledService) ListInstalled(context.Context, *clientsapi.ListInstalledRequest) (*clientsapi.ListInstalledResponse, error) {
	return nil, errDisabled
}

func (DisabledService) WatchInstalled(*clientsapi.WatchInstalledRequest, clientsapi.ClientInstallService_WatchInstalledServer) error {
	return errDisabled
}

func (DisabledService) Update(context.Context, *clientsapi.UpdateRequest) (*clientsapi.UpdateResponse, error) {
	return nil, errDisabled
}

func (DisabledService) Rollback(context.Context, *clientsapi.RollbackRequest) (*clientsapi.RollbackResponse, error) {
	return nil, errDisabled
}

func (DisabledService) SetAutoUpdate(context.Context, *clientsapi.SetAutoUpdateRequest) (*clientsapi.SetAutoUpdateResponse, error) {
	return nil, errDisabled
}

func (DisabledService) DismissUpdate(context.Context, *clientsapi.DismissUpdateRequest) (*clientsapi.DismissUpdateResponse, error) {
	return nil, errDisabled
}

func (DisabledService) StreamLogs(*clientsapi.StreamLogsRequest, clientsapi.ClientInstallService_StreamLogsServer) error {
	return errDisabled
}

// fail turns an error into a gRPC status.
func fail(ctx context.Context, err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return status.FromContextError(ctxErr).Err()
	}
	var invalid *errInvalidConfig
	switch {
	case errors.As(err, &invalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, engine.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	}
	return status.Error(codes.Internal, err.Error())
}

// maxWoodhouseClientIDLen is the longest woodhouse client id accepted.
const maxWoodhouseClientIDLen = 64

var woodhouseClientIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// validWoodhouseClientID reports whether id is a sane client id. Core only
// requires one to be set; this keeps out anything odd in logs and env.
func validWoodhouseClientID(id string) bool {
	return len(id) <= maxWoodhouseClientIDLen && woodhouseClientIDRE.MatchString(id)
}

// updating is the error for changing a client that is being updated.
func updating(id string) error {
	return status.Errorf(codes.FailedPrecondition, "client %q is being updated or rolled back", id)
}

func notInstalled(id string) error {
	return status.Errorf(codes.NotFound, "client %q is not installed", id)
}

// --- Engine and catalogue.

func (s *Service) GetEngineStatus(ctx context.Context, _ *clientsapi.GetEngineStatusRequest) (*clientsapi.GetEngineStatusResponse, error) {
	st := s.m.EngineStatus(ctx)
	resp := &clientsapi.GetEngineStatusResponse{
		Version:    st.Info.Version,
		SocketPath: st.Info.SocketPath,
		Rootless:   st.Info.Rootless,
		Available:  st.Available,
		Error:      st.Error,
		Warnings:   st.Warnings,
	}
	switch st.Info.Kind {
	case engine.KindPodman:
		resp.Kind = clientsapi.EngineKind_ENGINE_KIND_PODMAN
	case engine.KindDocker:
		resp.Kind = clientsapi.EngineKind_ENGINE_KIND_DOCKER
	}
	return resp, nil
}

func companionPB(c wcat.Companion) *clientsapi.Companion {
	out := &clientsapi.Companion{
		Id:          c.ID,
		Image:       c.Image,
		Permissions: permissionsPB(c.Permissions),
		WebUi:       c.WebUI,
	}
	if w := c.EnabledWhen; w != nil {
		out.EnabledWhenKey, out.EnabledWhenValue = w.Key, w.Equals
	}
	return out
}

// companionsPB is every companion of the manifest, with whether the config
// turns it on and the paths known for it. Their states are not set.
func companionsPB(manifest *wcat.ClientManifest, configJSON string, devices map[string]map[string]string) []*clientsapi.InstalledCompanion {
	// A config that cannot be read turns none on.
	enabled, _ := manifest.EnabledCompanions(configJSON)
	var out []*clientsapi.InstalledCompanion
	for _, comp := range manifest.Companions {
		item := &clientsapi.InstalledCompanion{
			Companion: companionPB(comp),
			Enabled:   slices.ContainsFunc(enabled, func(e wcat.Companion) bool { return e.ID == comp.ID }),
		}
		for _, d := range comp.Permissions.Devices {
			item.DevicePaths = append(item.DevicePaths, devices[comp.ID][d.Kind])
		}
		out = append(out, item)
	}
	return out
}

// versionCompat reports whether this core serves the version's core_api.
func versionCompat(v *wcat.ClientVersion) (bool, string) {
	constraint, err := wcat.ParseConstraint(v.Manifest.CoreAPI)
	if err != nil {
		return false, err.Error()
	}
	ok, err := constraint.Satisfied(CoreAPIVersion)
	if err != nil {
		return false, err.Error()
	}
	if !ok {
		return false, fmt.Sprintf("needs core API %s, this core serves %s", v.Manifest.CoreAPI, CoreAPIVersion)
	}
	return true, ""
}

func permissionsPB(p wcat.Permissions) *clientsapi.ClientPermissions {
	out := &clientsapi.ClientPermissions{Network: p.Network}
	for _, d := range p.Devices {
		out.Devices = append(out.Devices, &clientsapi.DevicePermission{Kind: d.Kind, Description: d.Description})
	}
	for _, p := range p.Ports {
		out.Ports = append(out.Ports, &clientsapi.PortPermission{Protocol: p.Protocol, Port: uint32(p.Port), Description: p.Description})
	}
	return out
}

func (s *Service) GetCatalogue(ctx context.Context, req *clientsapi.GetCatalogueRequest) (*clientsapi.GetCatalogueResponse, error) {
	if req.GetRefresh() {
		// The failure is reported in last_error.
		_ = s.m.cat.Refresh(ctx)
	}
	snap := s.m.cat.Snapshot()
	resp := &clientsapi.GetCatalogueResponse{LastError: snap.LastError}
	if !snap.FetchedAt.IsZero() {
		resp.FetchedAtMs = snap.FetchedAt.UnixMilli()
	}
	idx := snap.Index
	if idx == nil {
		return resp, nil
	}
	resp.Channel = idx.Channel
	resp.Serial = idx.Serial
	resp.IssuedMs = idx.Issued.UnixMilli()
	resp.ExpiresMs = idx.Expires.UnixMilli()

	for i := range idx.Clients {
		entry := &idx.Clients[i]
		out := &clientsapi.CatalogueClient{Id: entry.ID, Publisher: "official"}
		if latest := wcat.LatestVersion(entry.Versions, false); latest != nil {
			out.Name = latest.Manifest.Name
			out.Kind = latest.Manifest.Kind
			out.Description = latest.Manifest.Description
		}
		if c := s.m.installed(entry.ID); c != nil {
			out.InstalledVersion = c.Version
		}
		for j := range entry.Versions {
			v := &entry.Versions[j]
			ok, reason := versionCompat(v)
			var companions []*clientsapi.Companion
			for _, comp := range v.Manifest.Companions {
				companions = append(companions, companionPB(comp))
			}
			out.Versions = append(out.Versions, &clientsapi.CatalogueVersion{
				Version:            v.Version,
				Image:              v.Image,
				PublishedMs:        v.Published.UnixMilli(),
				CoreApi:            v.Manifest.CoreAPI,
				Compatible:         ok,
				IncompatibleReason: reason,
				Revoked:            idx.IsRevoked(v.Image),
				Permissions:        permissionsPB(v.Manifest.Permissions),
				ConfigSchemaJson:   string(v.Manifest.Config),
				Companions:         companions,
			})
		}
		resp.Clients = append(resp.Clients, out)
	}
	return resp, nil
}

// --- Install and change.

// pickVersion chooses the version to install: the one asked for, or the
// latest stable (else latest) that is compatible and not revoked.
func pickVersion(idx *wcat.Index, entry *wcat.Client, requested string) (*wcat.ClientVersion, error) {
	usable := func(v *wcat.ClientVersion) error {
		if idx.IsRevoked(v.Image) {
			return status.Errorf(codes.FailedPrecondition, "%s %s is revoked", entry.ID, v.Version)
		}
		if ok, reason := versionCompat(v); !ok {
			return status.Errorf(codes.FailedPrecondition, "%s %s is not compatible: %s", entry.ID, v.Version, reason)
		}
		return nil
	}
	if requested != "" {
		for i := range entry.Versions {
			if entry.Versions[i].Version == requested {
				if err := usable(&entry.Versions[i]); err != nil {
					return nil, err
				}
				return &entry.Versions[i], nil
			}
		}
		return nil, status.Errorf(codes.NotFound, "%s has no version %s", entry.ID, requested)
	}
	var candidates []wcat.ClientVersion
	for i := range entry.Versions {
		if usable(&entry.Versions[i]) == nil {
			candidates = append(candidates, entry.Versions[i])
		}
	}
	best := wcat.LatestVersion(candidates, true)
	if best == nil {
		best = wcat.LatestVersion(candidates, false)
	}
	if best == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "%s has no compatible version that is not revoked", entry.ID)
	}
	return best, nil
}

func (s *Service) Install(ctx context.Context, req *clientsapi.InstallRequest) (*clientsapi.InstallResponse, error) {
	m := s.m
	id := req.GetClientId()
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "client_id is required")
	}
	if !req.GetAcceptPermissions() {
		return nil, status.Error(codes.InvalidArgument, "accept_permissions must be true")
	}
	// Adopting is asking for a woodhouse client id; leaving it out never
	// takes over an existing client.
	adopt := req.GetWoodhouseClientId() != ""
	wid := req.GetWoodhouseClientId()
	if wid == "" {
		wid = id
	}
	if !validWoodhouseClientID(wid) {
		return nil, status.Errorf(codes.InvalidArgument, "woodhouse_client_id %q is not valid: use letters, digits, '.', '_' or '-', at most %d characters", wid, maxWoodhouseClientIDLen)
	}
	_, info, err := m.requireEngine(ctx)
	if err != nil {
		return nil, err
	}
	snap := m.cat.Snapshot()
	if snap.Index == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "no catalogue available: %s", snap.LastError)
	}
	if snap.Expired {
		return nil, status.Errorf(codes.FailedPrecondition, "the catalogue has expired and clients cannot be installed from it: %s", snap.LastError)
	}
	entry := snap.Index.Find(id)
	if entry == nil {
		return nil, status.Errorf(codes.NotFound, "client %q is not in the catalogue", id)
	}
	if m.installed(id) != nil {
		return nil, status.Errorf(codes.AlreadyExists, "client %q is already installed", id)
	}
	if err := checkSocketPath(m.runtimeDir, len(id)); err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	m.mu.Lock()
	resume := m.state.Kept[id] == wid
	m.mu.Unlock()
	// Reinstalling a client kept at uninstall reuses its credentials, so
	// it is neither refused nor taken over.
	paired := m.pairing.IsPaired(wid) && !resume
	if paired && !adopt {
		return nil, status.Errorf(codes.AlreadyExists, "client %q already exists; set woodhouse_client_id to take it over", wid)
	}
	version, err := pickVersion(snap.Index, entry, req.GetVersion())
	if err != nil {
		return nil, err
	}
	configJSON, err := validateConfig(&version.Manifest, req.GetConfigJson())
	if err != nil {
		return nil, fail(ctx, err)
	}
	devices, err := resolveDevices(&version.Manifest, req.GetDevicePaths())
	if err != nil {
		return nil, fail(ctx, err)
	}
	companionDevices, err := mergeCompanionDevices(&version.Manifest, nil, req.GetCompanionDevices())
	if err != nil {
		return nil, fail(ctx, err)
	}
	if err := m.checkCompanions(id, &version.Manifest, configJSON, companionDevices); err != nil {
		return nil, fail(ctx, err)
	}

	now := m.now()
	c := &InstalledState{
		ClientID:          id,
		WoodhouseClientID: wid,
		Name:              version.Manifest.Name,
		Kind:              version.Manifest.Kind,
		Version:           version.Version,
		Image:             version.Image,
		Manifest:          version.Manifest,
		Layers:            append([]wcat.ImageLayer(nil), version.Layers["linux/"+info.Arch]...),
		ConfigJSON:        configJSON,
		DevicePaths:       devices,
		CompanionDevices:  companionDevices,
		DesiredRunning:    true,
		InstalledAt:       now,
		UpdatedAt:         now,
	}
	m.mu.Lock()
	if _, exists := m.state.Clients[id]; exists {
		m.mu.Unlock()
		return nil, status.Errorf(codes.AlreadyExists, "client %q is already installed", id)
	}
	for _, other := range m.state.Clients {
		if other.WoodhouseClientID == wid {
			m.mu.Unlock()
			return nil, status.Errorf(codes.FailedPrecondition, "client %q is already installed as woodhouse client %q", other.ClientID, wid)
		}
	}
	if holder, port := m.portClashLocked(&version.Manifest); holder != "" {
		m.mu.Unlock()
		return nil, status.Errorf(codes.FailedPrecondition, "cannot install %q: %s port %d is already opened for the installed client %q", id, strings.ToUpper(port.Protocol), port.Port, holder)
	}
	m.state.Clients[id] = c
	prevSocket := m.state.EngineSocket
	m.state.EngineSocket = info.SocketPath
	keptAs, wasKept := m.state.Kept[id]
	delete(m.state.Kept, id)
	if err := m.saveLocked(); err != nil {
		delete(m.state.Clients, id)
		m.state.EngineSocket = prevSocket
		if wasKept {
			m.state.Kept[id] = keptAs
		}
		m.mu.Unlock()
		return nil, status.Errorf(codes.Internal, "save state: %s", err)
	}
	m.statusLocked(id).pulling = true
	m.statusLocked(id).err = ""
	m.mu.Unlock()

	if paired {
		// Taking over: unpair so the install token can replace the
		// credentials, and the old process loses access.
		if err := m.pairing.Revoke(wid); err != nil {
			m.mu.Lock()
			delete(m.state.Clients, id)
			delete(m.status, id)
			if len(m.state.Clients) == 0 && len(m.state.Kept) == 0 {
				m.state.EngineSocket = ""
			}
			_ = m.saveLocked()
			m.mu.Unlock()
			return nil, status.Errorf(codes.Internal, "revoke client %q: %s", wid, err)
		}
	}
	// The socket and token are ready before the image has been pulled.
	m.reconcileMu.Lock()
	err = m.reconcileRuntime(c)
	m.reconcileMu.Unlock()
	if err != nil {
		m.setError(id, err)
		log.Warnf("installer: %s: %s", id, err)
	}
	m.reconcileAsync(id)
	return &clientsapi.InstallResponse{Client: m.view(ctx, c.clone())}, nil
}

func (s *Service) ConfigureClient(ctx context.Context, req *clientsapi.ConfigureClientRequest) (*clientsapi.ConfigureClientResponse, error) {
	ctx, cancel := detach(ctx)
	defer cancel()
	m := s.m
	id := req.GetClientId()
	c := m.installed(id)
	if c == nil {
		return nil, notInstalled(id)
	}
	if c.Update != nil {
		return nil, updating(id)
	}
	if _, _, err := m.requireEngine(ctx); err != nil {
		return nil, err
	}
	configJSON, err := validateConfig(&c.Manifest, req.GetConfigJson())
	if err != nil {
		return nil, fail(ctx, err)
	}
	devices, err := resolveDevices(&c.Manifest, req.GetDevicePaths())
	if err != nil {
		return nil, fail(ctx, err)
	}
	companionDevices, err := mergeCompanionDevices(&c.Manifest, c.CompanionDevices, req.GetCompanionDevices())
	if err != nil {
		return nil, fail(ctx, err)
	}
	if err := m.checkCompanions(id, &c.Manifest, configJSON, companionDevices); err != nil {
		return nil, fail(ctx, err)
	}
	// After the checks, so a bad request is not reported as needing consent.
	if !req.GetAcceptPermissions() {
		if growth := wcat.PermissionGrowth(onlyEnabled(c.Manifest, c.ConfigJSON), onlyEnabled(c.Manifest, configJSON)); len(growth) > 0 {
			return nil, status.Errorf(codes.FailedPrecondition, "the new settings need approval (set accept_permissions): %s", strings.Join(growth, "; "))
		}
	}

	updated, err := m.update(id, func(c *InstalledState) {
		c.ConfigJSON = configJSON
		c.DevicePaths = devices
		c.CompanionDevices = companionDevices
	})
	if err != nil {
		return nil, fail(ctx, err)
	}
	m.reconcileAsync(id)
	return &clientsapi.ConfigureClientResponse{Client: m.view(ctx, updated)}, nil
}

// update changes an installed client and saves the state. It returns the
// updated copy, or NotFound.
func (m *Manager) update(id string, change func(*InstalledState)) (*InstalledState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.state.Clients[id]
	if !ok {
		return nil, notInstalled(id)
	}
	before := c.clone()
	change(c)
	c.UpdatedAt = m.now()
	if err := m.saveLocked(); err != nil {
		m.state.Clients[id] = before
		return nil, status.Errorf(codes.Internal, "save state: %s", err)
	}
	return c.clone(), nil
}

// detachTimeout bounds RPC work that carries on after the caller goes away.
const detachTimeout = 2 * time.Minute

// detach keeps a change going when the caller disconnects (a closed browser
// tab), so a client is never left half uninstalled or half reconfigured.
// Stopping a container can take its whole stop timeout.
func detach(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), detachTimeout)
}

func (s *Service) Uninstall(ctx context.Context, req *clientsapi.UninstallRequest) (*clientsapi.UninstallResponse, error) {
	ctx, cancel := detach(ctx)
	defer cancel()
	m := s.m
	id := req.GetClientId()
	data := req.GetData()
	if data != clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_KEEP && data != clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_DELETE {
		return nil, status.Error(codes.InvalidArgument, "choose whether to keep or delete the client's data")
	}
	c := m.installed(id)
	if c == nil {
		return nil, notInstalled(id)
	}
	if c.Update != nil {
		return nil, updating(id)
	}
	eng, _, err := m.requireEngine(ctx)
	if err != nil {
		return nil, err
	}

	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()

	list, err := m.clientContainers(ctx, eng, id)
	if err != nil {
		return nil, fail(ctx, err)
	}
	for _, it := range companionsFirst(list) {
		if err := removeContainer(ctx, eng, it.ID); err != nil {
			return nil, fail(ctx, err)
		}
	}
	if err := m.removeNetwork(ctx, eng, id); err != nil {
		return nil, fail(ctx, err)
	}
	if data == clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_DELETE {
		if err := m.removeVolumes(ctx, eng, id); err != nil {
			return nil, fail(ctx, err)
		}
		if err := m.pairing.RevokeAndDelete(c.WoodhouseClientID); err != nil {
			return nil, fail(ctx, fmt.Errorf("delete client %q: %w", c.WoodhouseClientID, err))
		}
	}

	m.mu.Lock()
	delete(m.state.Clients, id)
	delete(m.status, id)
	if data == clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_KEEP {
		if m.state.Kept == nil {
			m.state.Kept = map[string]string{}
		}
		m.state.Kept[id] = c.WoodhouseClientID
	} else {
		delete(m.state.Kept, id)
	}
	if len(m.state.Clients) == 0 && len(m.state.Kept) == 0 {
		m.state.EngineSocket = ""
	}
	err = m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "save state: %s", err)
	}
	m.removeRuntime(c)
	m.removeSnapshot(id)
	return &clientsapi.UninstallResponse{}, nil
}

// setRunning records whether the client should run and acts on it. With
// restart, a running client is restarted.
func (s *Service) setRunning(ctx context.Context, id string, running, restart bool) (*clientsapi.InstalledClient, error) {
	ctx, cancel := detach(ctx)
	defer cancel()
	m := s.m
	cur := m.installed(id)
	if cur == nil {
		return nil, notInstalled(id)
	}
	if cur.Update != nil {
		return nil, updating(id)
	}
	if _, _, err := m.requireEngine(ctx); err != nil {
		return nil, err
	}
	c, err := m.update(id, func(c *InstalledState) { c.DesiredRunning = running })
	if err != nil {
		return nil, fail(ctx, err)
	}
	if err := m.reconcileOne(ctx, id, restart); err != nil {
		return nil, fail(ctx, err)
	}
	return m.view(ctx, c), nil
}

func (s *Service) StartClient(ctx context.Context, req *clientsapi.StartClientRequest) (*clientsapi.StartClientResponse, error) {
	c, err := s.setRunning(ctx, req.GetClientId(), true, false)
	if err != nil {
		return nil, err
	}
	return &clientsapi.StartClientResponse{Client: c}, nil
}

func (s *Service) StopClient(ctx context.Context, req *clientsapi.StopClientRequest) (*clientsapi.StopClientResponse, error) {
	c, err := s.setRunning(ctx, req.GetClientId(), false, false)
	if err != nil {
		return nil, err
	}
	return &clientsapi.StopClientResponse{Client: c}, nil
}

func (s *Service) RestartClient(ctx context.Context, req *clientsapi.RestartClientRequest) (*clientsapi.RestartClientResponse, error) {
	c, err := s.setRunning(ctx, req.GetClientId(), true, true)
	if err != nil {
		return nil, err
	}
	return &clientsapi.RestartClientResponse{Client: c}, nil
}

// --- Listing and logs.

func (s *Service) ListInstalled(ctx context.Context, _ *clientsapi.ListInstalledRequest) (*clientsapi.ListInstalledResponse, error) {
	return &clientsapi.ListInstalledResponse{Clients: s.m.listInstalled(ctx)}, nil
}

// listInstalled is the installed clients, by id, with their live containers.
// It does not fail when the engine is unavailable: the clients are listed
// with their container missing and the engine's error.
func (m *Manager) listInstalled(ctx context.Context) []*clientsapi.InstalledClient {
	want := m.desired()
	ids := make([]string, 0, len(want))
	for id := range want {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]*clientsapi.InstalledClient, 0, len(ids))
	for _, id := range ids {
		out = append(out, m.view(ctx, want[id]))
	}
	return out
}

// view is the client as reported over the API, with its live containers.
func (m *Manager) view(ctx context.Context, c *InstalledState) *clientsapi.InstalledClient {
	// The status is read before the containers are listed, so a pull that
	// ends in between does not show as a missing container.
	st := m.statusOf(c.ClientID)
	found := m.engineContainers(ctx, c.ClientID)
	state := m.containerState(ctx, found, waiter{client: c.ClientID}, st.pulling, st.err)
	companions := companionsPB(&c.Manifest, c.ConfigJSON, c.CompanionDevices)
	for _, comp := range companions {
		if !comp.Enabled {
			continue
		}
		id := comp.Companion.Id
		cs := st.companions[id]
		comp.State = m.containerState(ctx, found, waiter{c.ClientID, id}, cs.pulling, cs.err)
	}
	return &clientsapi.InstalledClient{
		ClientId:          c.ClientID,
		WoodhouseClientId: c.WoodhouseClientID,
		Name:              c.Name,
		Kind:              c.Kind,
		Version:           c.Version,
		Image:             c.Image,
		ConfigJson:        c.ConfigJSON,
		DevicePaths:       c.DevicePaths,
		Permissions:       permissionsPB(c.Manifest.Permissions),
		DesiredRunning:    c.DesiredRunning,
		InstalledAtMs:     c.InstalledAt.UnixMilli(),
		UpdatedAtMs:       c.UpdatedAt.UnixMilli(),
		State:             state,
		Update:            m.updateView(c, state),
		Companions:        companions,
	}
}

// engineContainers is what the engine has for a client, listed once for a
// view of the client and its companions.
type engineContainers struct {
	eng    engine.Engine
	engErr string // Why there is no engine.
	list   []engine.ContainerSummary
	err    error
}

func (m *Manager) engineContainers(ctx context.Context, clientID string) engineContainers {
	eng, _, msg := m.engine()
	out := engineContainers{eng: eng, engErr: msg}
	if eng != nil {
		out.list, out.err = m.clientContainers(ctx, eng, clientID)
	}
	return out
}

// containerState is the state of the client's container, or of a
// companion's. pulling and problem are what is known of it in memory.
func (m *Manager) containerState(ctx context.Context, found engineContainers, w waiter, pulling bool, problem string) *clientsapi.ContainerState {
	out := &clientsapi.ContainerState{Error: problem}
	if pulling {
		out.Status = clientsapi.ContainerStatus_CONTAINER_STATUS_PULLING
		out.Pull = m.pullProgress(w)
		return out
	}
	if found.eng == nil {
		out.Status = clientsapi.ContainerStatus_CONTAINER_STATUS_MISSING
		if out.Error == "" {
			out.Error = "no container engine available: " + found.engErr
		}
		return out
	}
	list := withoutTemp(containersOf(found.list, w.companion))
	err := found.err
	if err == nil && len(list) > 0 {
		var info engine.ContainerInfo
		if info, err = found.eng.InspectContainer(ctx, list[0].ID); err == nil {
			out.Status = mapStatus(info.Status)
			out.ContainerId = info.ID
			out.StartedAtMs = info.StartedAtMs
			out.FinishedAtMs = info.FinishedAtMs
			out.ExitCode = int32(info.ExitCode)
			out.RestartCount = int32(info.RestartCount)
			return out
		}
	}
	if err != nil {
		out.Status = clientsapi.ContainerStatus_CONTAINER_STATUS_ERROR
		if out.Error == "" {
			out.Error = err.Error()
		}
		return out
	}
	out.Status = clientsapi.ContainerStatus_CONTAINER_STATUS_MISSING
	return out
}

func mapStatus(state string) clientsapi.ContainerStatus {
	switch strings.ToLower(state) {
	case "created", "configured", "initialized":
		return clientsapi.ContainerStatus_CONTAINER_STATUS_CREATED
	case "running":
		return clientsapi.ContainerStatus_CONTAINER_STATUS_RUNNING
	case "restarting":
		return clientsapi.ContainerStatus_CONTAINER_STATUS_RESTARTING
	case "exited", "stopped":
		return clientsapi.ContainerStatus_CONTAINER_STATUS_EXITED
	}
	// Dead, removing, paused and anything unknown.
	return clientsapi.ContainerStatus_CONTAINER_STATUS_ERROR
}

func (s *Service) StreamLogs(req *clientsapi.StreamLogsRequest, stream clientsapi.ClientInstallService_StreamLogsServer) error {
	ctx := stream.Context()
	m := s.m
	id := req.GetClientId()
	c := m.installed(id)
	if c == nil {
		return notInstalled(id)
	}
	companion := req.GetCompanionId()
	if companion != "" && manifestCompanion(&c.Manifest, companion) == nil {
		return status.Errorf(codes.NotFound, "client %q has no companion %q", id, companion)
	}
	eng, _, err := m.requireEngine(ctx)
	if err != nil {
		return err
	}
	list, err := m.clientContainers(ctx, eng, id)
	if err != nil {
		return fail(ctx, err)
	}
	list = withoutTemp(containersOf(list, companion))
	if len(list) == 0 {
		switch {
		case companion == "":
			return status.Errorf(codes.FailedPrecondition, "client %q has no container yet", id)
		case enabledCompanion(c, companion) == nil:
			return status.Errorf(codes.FailedPrecondition, "companion %q of client %q has no container: the settings turn it off", companion, id)
		}
		return status.Errorf(codes.FailedPrecondition, "companion %q of client %q has no container yet", companion, id)
	}
	tail := int(req.GetTail())
	if tail <= 0 {
		tail = 100
	}
	opts := engine.LogOptions{Tail: tail, Follow: req.GetFollow(), Timestamps: req.GetTimestamps()}
	err = eng.Logs(ctx, list[0].ID, opts, func(l engine.LogLine) error {
		out := &clientsapi.LogLine{Stream: clientsapi.LogStream_LOG_STREAM_STDOUT, TimeMs: l.TimeMs, Line: l.Line}
		if l.Stderr {
			out.Stream = clientsapi.LogStream_LOG_STREAM_STDERR
		}
		return stream.Send(out)
	})
	if err != nil {
		return fail(ctx, err)
	}
	return nil
}

// withoutTemp drops the containers made only to copy data.
func withoutTemp(list []engine.ContainerSummary) []engine.ContainerSummary {
	out := list[:0:0]
	for _, it := range list {
		if it.Labels[labelRole] != roleTemp {
			out = append(out, it)
		}
	}
	return out
}
