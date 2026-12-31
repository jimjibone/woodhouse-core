package installer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jimjibone/log"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/installer/engine"
	wcat "github.com/woodhouseio/woodhouse-sign/catalogue"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Companions are helper containers installed with a client
// (CLIENT-STORE-PLAN section 9.3). Which ones are enabled follows from the
// manifest and the config, so it is not stored. They share an internal
// network with their client, carry its labels plus labelCompanion, and keep
// their own data volume, which only an uninstall that deletes data removes.

const (
	// companionMount is where a companion with a web UI puts its socket.
	companionMount = "/run/companion"
	webSockName    = "web.sock"
)

// unitName is the name of the client's container, or with companion set, of
// that companion's. Ids cannot contain "--".
func (m *Manager) unitName(clientID, companion string) string {
	name := containerName(m.instanceID, clientID)
	if companion != "" {
		name += "--" + companion
	}
	return name
}

// dataVolumeName is the data volume of the client, or of a companion.
func (m *Manager) dataVolumeName(clientID, companion string) string {
	return m.unitName(clientID, companion) + "-data"
}

// networkName is the name of the client's private network.
func (m *Manager) networkName(clientID string) string {
	return containerName(m.instanceID, clientID)
}

// labels are the labels of something made for the client, or a companion.
func (m *Manager) labels(clientID, companion, role string) map[string]string {
	out := map[string]string{
		labelInstance: m.instanceID,
		labelClient:   clientID,
		labelRole:     role,
	}
	if companion != "" {
		out[labelCompanion] = companion
	}
	return out
}

// clientFilter selects what was made for a client.
func (m *Manager) clientFilter(clientID string) []string {
	return []string{labelInstance + "=" + m.instanceID, labelClient + "=" + clientID}
}

// containersOf picks the client's own containers from a list, or with
// companion set, that companion's.
func containersOf(list []engine.ContainerSummary, companion string) []engine.ContainerSummary {
	var out []engine.ContainerSummary
	for _, it := range list {
		if it.Labels[labelCompanion] == companion {
			out = append(out, it)
		}
	}
	return out
}

// companionsFirst orders containers for stopping and removing.
func companionsFirst(list []engine.ContainerSummary) []engine.ContainerSummary {
	out := slices.Clone(list)
	slices.SortStableFunc(out, func(a, b engine.ContainerSummary) int {
		ac, bc := a.Labels[labelCompanion] != "", b.Labels[labelCompanion] != ""
		switch {
		case ac == bc:
			return 0
		case ac:
			return -1
		}
		return 1
	})
	return out
}

// enabledCompanion is the client's companion of that id if it is enabled,
// else nil.
func enabledCompanion(c *InstalledState, id string) *wcat.Companion {
	list, err := c.Manifest.EnabledCompanions(c.ConfigJSON)
	if err != nil {
		return nil
	}
	for i := range list {
		if list[i].ID == id {
			return &list[i]
		}
	}
	return nil
}

// manifestCompanion is the manifest's companion of that id, enabled or not,
// else nil.
func manifestCompanion(manifest *wcat.ClientManifest, id string) *wcat.Companion {
	for i := range manifest.Companions {
		if manifest.Companions[i].ID == id {
			return &manifest.Companions[i]
		}
	}
	return nil
}

// companionsDir holds the runtime dirs of the client's companions.
func (m *Manager) companionsDir(clientID string) string {
	return filepath.Join(m.runtimeDir, "companions", clientID)
}

// checkCompanionSocket fails if a companion's web socket path is too long to
// connect to.
func (m *Manager) checkCompanionSocket(clientID, companion string) error {
	path := filepath.Join(m.companionsDir(clientID), companion, webSockName)
	if len(path) > maxSocketPath {
		return fmt.Errorf("runtime dir %q is too long: the socket path of companion %q would be %d bytes, the limit is %d; set installer.runtime-dir to a shorter path", m.runtimeDir, companion, len(path), maxSocketPath)
	}
	return nil
}

// checkCompanions refuses a config that enables a companion which could not
// be made: a device without a path, or a socket path too long.
func (m *Manager) checkCompanions(clientID string, manifest *wcat.ClientManifest, configJSON string, devices map[string]map[string]string) error {
	companions, err := manifest.EnabledCompanions(configJSON)
	if err != nil {
		return &errInvalidConfig{err.Error()}
	}
	for _, comp := range companions {
		for _, d := range comp.Permissions.Devices {
			if devices[comp.ID][d.Kind] == "" {
				return &errInvalidConfig{fmt.Sprintf("companion %q needs a path for its %s device", comp.ID, d.Kind)}
			}
		}
		if comp.WebUI != "" {
			if err := m.checkCompanionSocket(clientID, comp.ID); err != nil {
				return status.Error(codes.FailedPrecondition, err.Error())
			}
		}
	}
	return nil
}

// joinPrivateNetwork puts a container on the client's private network under
// alias, keeping the engine's default network if network allows it out.
func (m *Manager) joinPrivateNetwork(req *engine.CreateRequest, info engine.Info, clientID, network, alias string) {
	private := m.networkName(clientID)
	endpoints := map[string]engine.EndpointSettings{private: {Aliases: []string{alias}}}
	req.HostConfig.NetworkMode = private
	if network == wcat.NetworkOutbound {
		def := "bridge"
		if info.Kind == engine.KindPodman {
			def = "podman"
		}
		req.HostConfig.NetworkMode = def
		endpoints[def] = engine.EndpointSettings{}
	}
	req.NetworkingConfig = &engine.NetworkingConfig{EndpointsConfig: endpoints}
}

// buildCompanion makes the create request for a companion: the client's
// sandbox, but no way to core. Its env can hold passwords, so it is never
// logged.
func (m *Manager) buildCompanion(c *InstalledState, comp *wcat.Companion, info engine.Info) (engine.CreateRequest, error) {
	devices := map[string]string{}
	var paths []string
	for _, d := range comp.Permissions.Devices {
		path := c.CompanionDevices[comp.ID][d.Kind]
		if path == "" {
			return engine.CreateRequest{}, fmt.Errorf("no path for its %s device", d.Kind)
		}
		// Resolved here rather than when stored, so a by-id link that comes
		// to point elsewhere changes the spec and the container is remade.
		target, err := filepath.EvalSymlinks(path)
		if err != nil {
			return engine.CreateRequest{}, fmt.Errorf("device %s not found: %w", path, err)
		}
		devices[d.Kind] = target
		paths = append(paths, target)
	}
	mounts := []engine.Mount{{Type: "volume", Source: m.dataVolumeName(c.ClientID, comp.ID), Target: dataMount}}
	env := wcat.CompanionEnv{ClientHost: c.ClientID, Devices: devices}
	if comp.WebUI != "" {
		if err := m.checkCompanionSocket(c.ClientID, comp.ID); err != nil {
			return engine.CreateRequest{}, err
		}
		mounts = append(mounts, engine.Mount{Type: "bind", Source: filepath.Join(m.companionsDir(c.ClientID), comp.ID), Target: companionMount})
		env.WebSocket = companionMount + "/" + webSockName
		env.WebBaseURL = "/companions/" + c.ClientID + "/" + comp.ID
	}
	config, err := c.Manifest.ConfigValues(c.ConfigJSON)
	if err != nil {
		return engine.CreateRequest{}, err
	}
	vars, err := comp.RenderEnv(config, env)
	if err != nil {
		return engine.CreateRequest{}, err
	}
	hostConfig := m.sandbox(info, mounts)
	if err := addDevices(&hostConfig, info, paths); err != nil {
		return engine.CreateRequest{}, err
	}
	req := engine.CreateRequest{
		Image:      comp.Image,
		User:       sandboxUser,
		Env:        vars,
		Labels:     m.labels(c.ClientID, comp.ID, roleCompanion),
		HostConfig: hostConfig,
	}
	req.Labels[labelImage] = comp.Image
	m.joinPrivateNetwork(&req, info, c.ClientID, comp.Permissions.Network, comp.ID)
	req.Labels[labelConfigHash] = specHash(req)
	return req, nil
}

// companionSpec builds a companion's container and makes its runtime dir,
// which must exist before the container starts.
func (m *Manager) companionSpec(c *InstalledState, comp *wcat.Companion, info engine.Info) containerSpec {
	req, err := m.buildCompanion(c, comp, info)
	if err == nil && comp.WebUI != "" {
		err = prepareCompanionDir(filepath.Join(m.companionsDir(c.ClientID), comp.ID))
	}
	return containerSpec{companion: comp.ID, image: comp.Image, req: req, err: err}
}

// prepareCompanionDir makes the dir a companion puts its socket in. It is
// writable by all as the container's user is not core's; the runtime dir
// above it is private.
func prepareCompanionDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create runtime dir: %w", err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		return fmt.Errorf("create runtime dir: %w", err)
	}
	return nil
}

// prepareCompanions removes what is left of companions that are not enabled,
// keeping their volumes, and makes the private network if one is. created
// reports that the network was not there: the client's containers were
// removed, as they would hold the id of a network that has gone.
func (m *Manager) prepareCompanions(ctx context.Context, eng engine.Engine, c *InstalledState, companions []wcat.Companion) (created bool, err error) {
	id := c.ClientID
	enabled := map[string]bool{}
	for _, comp := range companions {
		enabled[comp.ID] = true
	}
	m.mu.Lock()
	if st := m.status[id]; st != nil {
		for comp := range st.companions {
			if !enabled[comp] {
				delete(st.companions, comp)
			}
		}
	}
	m.mu.Unlock()

	list, err := m.clientContainers(ctx, eng, id)
	if err != nil {
		return false, fmt.Errorf("list containers: %w", err)
	}
	var errs []error
	for _, it := range list {
		if comp := it.Labels[labelCompanion]; comp != "" && !enabled[comp] {
			errs = append(errs, removeContainer(ctx, eng, it.ID))
		}
	}
	dirs, err := os.ReadDir(m.companionsDir(id))
	if err != nil && !os.IsNotExist(err) {
		errs = append(errs, err)
	}
	for _, d := range dirs {
		if !enabled[d.Name()] {
			errs = append(errs, os.RemoveAll(filepath.Join(m.companionsDir(id), d.Name())))
		}
	}
	if len(companions) == 0 {
		return false, errors.Join(errs...)
	}

	found, err := m.hasNetwork(ctx, eng, id)
	if err != nil || found {
		return false, errors.Join(append(errs, err)...)
	}
	// Removed first, so a crash in between is repeated.
	list, err = m.clientContainers(ctx, eng, id)
	if err != nil {
		return false, fmt.Errorf("list containers: %w", err)
	}
	for _, it := range companionsFirst(withoutTemp(list)) {
		if err := removeContainer(ctx, eng, it.ID); err != nil {
			return false, errors.Join(append(errs, err)...)
		}
	}
	if err := eng.CreateNetwork(ctx, m.networkName(id), m.labels(id, "", roleNetwork), true); err != nil {
		errs = append(errs, fmt.Errorf("create network: %w", err))
	}
	return true, errors.Join(errs...)
}

func (m *Manager) hasNetwork(ctx context.Context, eng engine.Engine, clientID string) (bool, error) {
	names, err := eng.ListNetworks(ctx, m.clientFilter(clientID))
	if err != nil {
		return false, fmt.Errorf("list networks: %w", err)
	}
	return slices.Contains(names, m.networkName(clientID)), nil
}

// removeNetwork removes the client's private network, if it has one. No
// container may be on it.
func (m *Manager) removeNetwork(ctx context.Context, eng engine.Engine, clientID string) error {
	found, err := m.hasNetwork(ctx, eng, clientID)
	if err != nil || !found {
		return err
	}
	if err := eng.RemoveNetwork(ctx, m.networkName(clientID)); err != nil && !errors.Is(err, engine.ErrNotFound) {
		return fmt.Errorf("remove network: %w", err)
	}
	return nil
}

// removeStrayNetworks removes the networks of clients that are not
// installed. Their containers must be gone.
func (m *Manager) removeStrayNetworks(ctx context.Context, eng engine.Engine, want map[string]*InstalledState) {
	names, err := eng.ListNetworks(ctx, []string{labelInstance + "=" + m.instanceID})
	if err != nil {
		if ctx.Err() == nil {
			log.Warnf("installer: list networks: %s", err)
		}
		return
	}
	keep := map[string]bool{}
	for id := range want {
		keep[m.networkName(id)] = true
	}
	for _, name := range names {
		if keep[name] {
			continue
		}
		log.Infof("installer: removing network %s of a client that is not installed", name)
		if err := eng.RemoveNetwork(ctx, name); err != nil && !errors.Is(err, engine.ErrNotFound) {
			log.Warnf("installer: remove network: %s", err)
		}
	}
}

// companionVolumes lists the companions that have a data volume for the
// client, enabled or not.
func (m *Manager) companionVolumes(ctx context.Context, eng engine.Engine, clientID string) ([]string, error) {
	names, err := eng.ListVolumes(ctx, m.clientFilter(clientID))
	if err != nil {
		return nil, fmt.Errorf("list volumes: %w", err)
	}
	var out []string
	for _, name := range names {
		rest, ok := strings.CutPrefix(name, containerName(m.instanceID, clientID)+"--")
		if !ok {
			continue
		}
		if comp, ok := strings.CutSuffix(rest, "-data"); ok {
			out = append(out, comp)
		}
	}
	slices.Sort(out)
	return out, nil
}

// removeVolumes removes every data volume of the client and its companions.
func (m *Manager) removeVolumes(ctx context.Context, eng engine.Engine, clientID string) error {
	names, err := eng.ListVolumes(ctx, m.clientFilter(clientID))
	if err != nil {
		return fmt.Errorf("list volumes: %w", err)
	}
	if own := volumeName(m.instanceID, clientID); !slices.Contains(names, own) {
		names = append(names, own)
	}
	for _, name := range names {
		if err := eng.RemoveVolume(ctx, name); err != nil && !errors.Is(err, engine.ErrNotFound) {
			return fmt.Errorf("remove volume: %w", err)
		}
	}
	return nil
}

// setCompanionStatus records the outcome of reconciling a companion.
func (m *Manager) setCompanionStatus(clientID, companion string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w := waiter{clientID, companion}
	m.setPullingLocked(w, m.pullingLocked(w))
	st := m.statusLocked(clientID)
	cs := st.companions[companion]
	cs.err = ""
	if err != nil {
		cs.err = err.Error()
	}
	st.companions[companion] = cs
}
