package installer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"

	"github.com/jimjibone/log"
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

	roleClient = "client"
	roleData   = "data"
)

const (
	sandboxUser = "65532:65532"
	dataMount   = "/data"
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

// corePort returns the port of core's API listen address.
func corePort(apiAddr string) string {
	if _, port, err := net.SplitHostPort(apiAddr); err == nil {
		return port
	}
	return apiAddr[strings.LastIndex(apiAddr, ":")+1:]
}

// coreAddress is where the container reaches core, and the extra hosts entry
// that makes it resolve.
func coreAddress(network string, kind engine.Kind, port string) (addr string, extraHosts []string) {
	switch {
	case network == wcat.NetworkHost:
		return "localhost:" + port, nil
	case kind == engine.KindPodman:
		return "host.containers.internal:" + port, nil
	default:
		return "host.docker.internal:" + port, []string{"host.docker.internal:host-gateway"}
	}
}

// buildCreate makes the create request for a client: the sandbox, its
// labels, env, data volume and devices.
func (m *Manager) buildCreate(c *InstalledState, info engine.Info) (engine.CreateRequest, error) {
	network := c.Manifest.Permissions.Network
	hostConfig := engine.HostConfig{
		ReadonlyRootfs: true,
		Tmpfs:          map[string]string{"/tmp": "rw,noexec,nosuid,size=16m"},
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges"},
		Memory:         m.memoryLimit,
		PidsLimit:      m.pidsLimit,
		RestartPolicy:  engine.RestartPolicy{Name: "unless-stopped"},
		Mounts: []engine.Mount{{
			Type:   "volume",
			Source: volumeName(m.instanceID, c.ClientID),
			Target: dataMount,
		}},
	}

	// Every client reaches core over TCP, so "none" cannot be honoured yet
	// and is treated like "outbound".
	// TODO: network "none" once clients can reach core without TCP.
	switch network {
	case wcat.NetworkHost:
		hostConfig.NetworkMode = "host"
	case wcat.NetworkNone:
		log.Debugf("installer: %s asks for network none, which cannot be honoured; using the default network", c.ClientID)
	}

	addr, extraHosts := coreAddress(network, info.Kind, m.apiPort)
	hostConfig.ExtraHosts = extraHosts

	for _, path := range c.DevicePaths {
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
			return engine.CreateRequest{}, fmt.Errorf("device %s: %w", path, err)
		}
		hostConfig.GroupAdd = append(hostConfig.GroupAdd, strconv.FormatUint(uint64(gid), 10))
	}

	if info.Kind == engine.KindPodman {
		// Rootless podman's default journald driver cannot be read back by
		// the user, so logs are kept in files.
		hostConfig.LogConfig = engine.LogConfig{Type: "k8s-file", Config: map[string]string{"max-size": "10m"}}
	} else {
		hostConfig.LogConfig = engine.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}}
	}

	configJSON := c.ConfigJSON
	if configJSON == "" {
		configJSON = "{}"
	}
	if !json.Valid([]byte(configJSON)) {
		return engine.CreateRequest{}, errors.New("config: invalid JSON")
	}

	req := engine.CreateRequest{
		Image: c.Image,
		User:  sandboxUser,
		Env: []string{
			"WOODHOUSE_CLIENT_ID=" + c.ClientID,
			"WOODHOUSE_CORE_ADDR=" + addr,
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
