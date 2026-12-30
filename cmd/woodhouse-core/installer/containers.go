package installer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"syscall"

	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/installer/engine"
	wcat "github.com/woodhouseio/woodhouse-sign/catalogue"
)

// Labels on containers and volumes made here. They are not under
// io.woodhouse.client, which images use for their manifest and containers
// inherit.
const (
	labelPrefix     = "io.woodhouse.installer."
	labelInstance   = labelPrefix + "instance"
	labelClient     = labelPrefix + "client"
	labelImage      = labelPrefix + "image"
	labelConfigHash = labelPrefix + "config-hash"
	labelRole       = labelPrefix + "role"

	// labelCompanion is the companion id, on a companion's containers and
	// volumes. They carry the client's labels too.
	labelCompanion = labelPrefix + "companion"

	roleClient    = "client"
	roleCompanion = "companion"
	roleNetwork   = "network"
	roleData      = "data"
	roleTemp      = "temp" // A container made to copy /data, never started.
)

const (
	sandboxUser = "65532:65532"
	dataMount   = "/data"
	runMount    = "/run/woodhouse"
)

// containerName is the name of the client's container; the volume adds
// "-data".
func containerName(instanceID, clientID string) string {
	short := instanceID
	if len(short) > 8 {
		short = short[:8]
	}
	return "wh-" + short + "-" + clientID
}

func volumeName(instanceID, clientID string) string {
	return containerName(instanceID, clientID) + "-data"
}

// specHash identifies a container spec: the sha256 of the request's JSON,
// without the config-hash label.
func specHash(req engine.CreateRequest) string {
	labels := make(map[string]string, len(req.Labels))
	for k, v := range req.Labels {
		if k != labelConfigHash {
			labels[k] = v
		}
	}
	req.Labels = labels
	b, err := json.Marshal(req)
	if err != nil {
		// Plain strings and numbers only, so this cannot happen.
		panic(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// sandbox is the host config clients and companions share: no privileges, a
// read-only root, limits and size capped logs.
func (m *Manager) sandbox(info engine.Info, mounts []engine.Mount) engine.HostConfig {
	hostConfig := engine.HostConfig{
		ReadonlyRootfs: true,
		Tmpfs:          map[string]string{"/tmp": "rw,noexec,nosuid,size=16m"},
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges"},
		Memory:         m.memoryLimit,
		PidsLimit:      m.pidsLimit,
		RestartPolicy:  engine.RestartPolicy{Name: "unless-stopped"},
		Mounts:         mounts,
	}
	if info.Kind == engine.KindPodman {
		// Rootless podman's default journald driver cannot be read back by
		// the user, so logs are kept in files.
		hostConfig.LogConfig = engine.LogConfig{Type: "k8s-file", Config: map[string]string{"max-size": "10m"}}
	} else {
		hostConfig.LogConfig = engine.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}}
	}
	return hostConfig
}

// addDevices maps the host devices into the container.
func addDevices(hostConfig *engine.HostConfig, info engine.Info, paths []string) error {
	for _, path := range paths {
		hostConfig.Devices = append(hostConfig.Devices, engine.DeviceMapping{
			PathOnHost: path, PathInContainer: path, CgroupPermissions: "rwm",
		})
		if info.Kind == engine.KindPodman {
			// Rootless podman cannot add groups, so the user's own groups
			// are kept instead.
			hostConfig.Annotations = map[string]string{"run.oci.keep_original_groups": "1"}
			continue
		}
		gid, err := deviceGID(path)
		if err != nil {
			return fmt.Errorf("device %s: %w", path, err)
		}
		hostConfig.GroupAdd = append(hostConfig.GroupAdd, strconv.FormatUint(uint64(gid), 10))
	}
	return nil
}

// buildCreate makes the create request for a client: the sandbox, its
// labels, env, data volume and devices, and the private network if it has a
// companion.
func (m *Manager) buildCreate(c *InstalledState, info engine.Info) (engine.CreateRequest, error) {
	network := c.Manifest.Permissions.Network
	hostConfig := m.sandbox(info, []engine.Mount{
		{
			Type:   "volume",
			Source: volumeName(m.instanceID, c.ClientID),
			Target: dataMount,
		},
		{
			Type:     "bind",
			Source:   m.clientRuntimeDir(c.ClientID),
			Target:   runMount,
			ReadOnly: true,
		},
	})

	// Clients reach core over the socket in the run mount, so no network
	// is needed for that.
	switch network {
	case wcat.NetworkHost:
		hostConfig.NetworkMode = "host"
	case wcat.NetworkNone:
		hostConfig.NetworkMode = "none"
	}

	if err := addDevices(&hostConfig, info, c.DevicePaths); err != nil {
		return engine.CreateRequest{}, err
	}

	configJSON := c.ConfigJSON
	if configJSON == "" {
		configJSON = "{}"
	}
	if !json.Valid([]byte(configJSON)) {
		return engine.CreateRequest{}, errors.New("config: invalid JSON")
	}
	companions, err := c.Manifest.EnabledCompanions(c.ConfigJSON)
	if err != nil {
		return engine.CreateRequest{}, err
	}

	req := engine.CreateRequest{
		Image: c.Image,
		User:  sandboxUser,
		Env: []string{
			"WOODHOUSE_CLIENT_ID=" + c.WoodhouseClientID,
			"WOODHOUSE_CORE_ADDR=unix://" + runMount + "/" + sockName,
			"WOODHOUSE_PAIR_TOKEN_FILE=" + runMount + "/" + tokenName,
			"WOODHOUSE_CLIENT_CONFIG=" + canonicalConfig(configJSON),
		},
		Labels: map[string]string{
			labelInstance: m.instanceID,
			labelClient:   c.ClientID,
			labelImage:    c.Image,
			labelRole:     roleClient,
		},
		HostConfig: hostConfig,
	}
	if len(companions) > 0 {
		m.joinPrivateNetwork(&req, info, c.ClientID, network, c.ClientID)
	}
	req.Labels[labelConfigHash] = specHash(req)
	return req, nil
}

func deviceGID(path string) (uint32, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("cannot read the group of %s", path)
	}
	return st.Gid, nil
}
