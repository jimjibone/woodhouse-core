// Package engine is a minimal client for the Docker-compatible REST API that
// rootless podman and Docker both serve on a unix socket. Only the fields
// the installer uses are modelled. Paths are unversioned on purpose: Docker
// rejects old API versions and podman's compat API tops out lower, so no
// version prefix is the common ground.
package engine

import (
	"context"
	"errors"
	"io"
)

// Kind is the engine implementation.
type Kind int

const (
	KindUnknown Kind = iota
	KindPodman
	KindDocker
)

func (k Kind) String() string {
	switch k {
	case KindPodman:
		return "podman"
	case KindDocker:
		return "docker"
	}
	return "unknown"
}

// ErrNotFound is returned (wrapped) when the engine answers 404.
var ErrNotFound = errors.New("not found")

// Info describes the engine behind a socket.
type Info struct {
	Kind       Kind
	Version    string
	Arch       string // Normalised: amd64, arm64, ...
	Rootless   bool
	SocketPath string
}

// Engine is what the installer needs from a container engine. Names are
// container or volume names or ids.
type Engine interface {
	Ping(ctx context.Context) error

	// PullImage pulls ref and waits for the pull to finish. progress, if
	// not nil, is called for each progress event the engine sends.
	PullImage(ctx context.Context, ref string, progress func(PullEvent)) error
	InspectImage(ctx context.Context, ref string) (ImageInfo, error)

	CreateContainer(ctx context.Context, name string, req CreateRequest) (id string, err error)
	StartContainer(ctx context.Context, id string) error
	StopContainer(ctx context.Context, id string, timeoutSeconds int) error
	RestartContainer(ctx context.Context, id string, timeoutSeconds int) error
	RemoveContainer(ctx context.Context, id string) error
	InspectContainer(ctx context.Context, id string) (ContainerInfo, error)
	// ListContainers lists all containers (running or not) that carry every
	// label, each "key" or "key=value".
	ListContainers(ctx context.Context, labels []string) ([]ContainerSummary, error)
	// Logs calls fn for each log line until the logs end, fn fails or ctx
	// ends.
	Logs(ctx context.Context, id string, opts LogOptions, fn func(LogLine) error) error

	CreateVolume(ctx context.Context, name string, labels map[string]string) error
	RemoveVolume(ctx context.Context, name string) error
	ListVolumes(ctx context.Context, labels []string) ([]string, error)
	// VolumeSize returns the bytes a volume uses. ok is false if the engine
	// does not report it.
	VolumeSize(ctx context.Context, name string) (size int64, ok bool, err error)

	// CreateNetwork creates a bridge network. An internal one has no route
	// out of the host.
	CreateNetwork(ctx context.Context, name string, labels map[string]string, internal bool) error
	RemoveNetwork(ctx context.Context, name string) error
	// ListNetworks lists the names of the networks that carry every label.
	ListNetworks(ctx context.Context, labels []string) ([]string, error)

	// CopyFrom returns a tar of path in the container, which may be stopped
	// (GET /containers/{id}/archive). The entries are named from the last
	// element of path: "/data" gives "data/...". The caller closes it.
	CopyFrom(ctx context.Context, id, path string) (io.ReadCloser, error)
	// CopyTo extracts a tar into the directory path of the container, which
	// may be created and never started (PUT /containers/{id}/archive).
	CopyTo(ctx context.Context, id, path string, tar io.Reader) error
}

// PullEvent is one progress line of an image pull. ID is the layer, as the
// engine names it: the first 12 hex digits of its blob digest on Docker,
// possibly more on podman. Current and Total are bytes, and are only set on
// events that carry progress.
type PullEvent struct {
	ID      string
	Status  string
	Current int64
	Total   int64
}

// ImageInfo is the part of an image inspect the installer checks.
type ImageInfo struct {
	ID           string
	RepoDigests  []string
	Architecture string
}

// CreateRequest is the body of a container create.
type CreateRequest struct {
	Image      string            `json:"Image"`
	User       string            `json:"User,omitempty"`
	Env        []string          `json:"Env,omitempty"`
	Labels     map[string]string `json:"Labels,omitempty"`
	HostConfig HostConfig        `json:"HostConfig"`
	// NetworkingConfig joins user defined networks. Nil is left out, so a
	// spec without it hashes as it did before the field existed.
	NetworkingConfig *NetworkingConfig `json:"NetworkingConfig,omitempty"`
}

type NetworkingConfig struct {
	EndpointsConfig map[string]EndpointSettings `json:"EndpointsConfig"`
}

type EndpointSettings struct {
	// Aliases are names other containers on the network find this one by.
	Aliases []string `json:"Aliases,omitempty"`
}

type HostConfig struct {
	NetworkMode    string            `json:"NetworkMode,omitempty"`
	ReadonlyRootfs bool              `json:"ReadonlyRootfs,omitempty"`
	Tmpfs          map[string]string `json:"Tmpfs,omitempty"`
	CapDrop        []string          `json:"CapDrop,omitempty"`
	SecurityOpt    []string          `json:"SecurityOpt,omitempty"`
	Memory         int64             `json:"Memory,omitempty"`
	PidsLimit      int64             `json:"PidsLimit,omitempty"`
	RestartPolicy  RestartPolicy     `json:"RestartPolicy"`
	Mounts         []Mount           `json:"Mounts,omitempty"`
	Devices        []DeviceMapping   `json:"Devices,omitempty"`
	GroupAdd       []string          `json:"GroupAdd,omitempty"`
	ExtraHosts     []string          `json:"ExtraHosts,omitempty"`
	Annotations    map[string]string `json:"Annotations,omitempty"`
	LogConfig      LogConfig         `json:"LogConfig"`
}

type RestartPolicy struct {
	Name string `json:"Name"`
}

type Mount struct {
	Type   string `json:"Type"`
	Source string `json:"Source"`
	Target string `json:"Target"`
	// ReadOnly makes the mount read-only inside the container.
	ReadOnly bool `json:"ReadOnly,omitempty"`
}

type DeviceMapping struct {
	PathOnHost        string `json:"PathOnHost"`
	PathInContainer   string `json:"PathInContainer"`
	CgroupPermissions string `json:"CgroupPermissions"`
}

type LogConfig struct {
	Type   string            `json:"Type"`
	Config map[string]string `json:"Config,omitempty"`
}

// ContainerSummary is one row of a container list.
type ContainerSummary struct {
	ID     string
	Names  []string
	Image  string
	Labels map[string]string
	State  string // The engine's state word, e.g. "running".
}

// ContainerInfo is the part of a container inspect the installer reports.
type ContainerInfo struct {
	ID           string
	Name         string
	Labels       map[string]string
	Status       string // The engine's state word, e.g. "running".
	ExitCode     int
	StartedAtMs  int64 // Zero if never started.
	FinishedAtMs int64 // Zero if never finished.
	RestartCount int
}

// LogOptions selects which logs to read.
type LogOptions struct {
	Tail       int
	Follow     bool
	Timestamps bool
}

// LogLine is one line of container output.
type LogLine struct {
	Stderr bool
	TimeMs int64 // Zero if timestamps were not requested.
	Line   string
}

// compile-time check that Client implements Engine.
var _ Engine = (*Client)(nil)
