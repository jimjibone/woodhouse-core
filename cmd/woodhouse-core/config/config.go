package config

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/yamlfile"
)

type CoreConfig struct {
	Changed      bool   `yaml:"-"`
	InstanceName string `yaml:"instance-name"`
	// ShowInstanceName opts the admin interface into showing InstanceName in
	// place of the Woodhouse product name. Off by default, so a single-server
	// install just says "Woodhouse".
	ShowInstanceName bool `yaml:"show-instance-name"`
	// UpdateWindow is the daily window for automatic OS and client updates.
	// Left out of the file while unset; see UpdateWindowConfig.
	UpdateWindow UpdateWindowConfig `yaml:"update-window,omitempty"`
	Server       ServerConfig       `yaml:"server"`
	History      HistoryConfig      `yaml:"history"`
	Installer    InstallerConfig    `yaml:"installer"`
}

type ServerConfig struct {
	ApiAddr string `yaml:"api-addr"`
	WebAddr string `yaml:"web-addr"`
}

// HistoryConfig configures the history (time series) store, which lives in
// history.sqlite in the config directory.
type HistoryConfig struct {
	Enabled   bool                   `yaml:"enabled"`
	Retention HistoryRetentionConfig `yaml:"retention"`
}

// HistoryRetentionConfig is how long each kind of history is kept. Zero keeps
// it forever. Raw samples are the bulk of the data, so they are kept for the
// shortest time; the rollups they are summarised into last much longer.
type HistoryRetentionConfig struct {
	Raw      time.Duration `yaml:"raw"`
	Rollup1m time.Duration `yaml:"rollup-1m"`
	Rollup1h time.Duration `yaml:"rollup-1h"`
	States   time.Duration `yaml:"states"`
	Events   time.Duration `yaml:"events"`
	Actions  time.Duration `yaml:"actions"`
}

// InstallerConfig configures the client installer, which runs official
// clients as containers from a signed catalogue. Its state lives in the
// installer directory of the config directory.
type InstallerConfig struct {
	Enabled bool `yaml:"enabled"`
	// ContainerSocket is the container engine's unix socket. Empty means
	// the engine installed clients live on, or with none installed, look
	// for rootless podman, then Docker.
	ContainerSocket string `yaml:"container-socket"`
	// Channel is the catalogue channel to follow.
	Channel string `yaml:"channel"`
	// CatalogueURL is where the channel's signed index is fetched from;
	// "{channel}" is replaced by the channel. The signature is the same URL
	// plus ".sig".
	CatalogueURL string `yaml:"catalogue-url"`
	// TrustedKeys are public key files trusted in addition to the official
	// key, for tests and self-hosted catalogues.
	TrustedKeys       []string      `yaml:"trusted-keys"`
	RefreshInterval   time.Duration `yaml:"refresh-interval"`
	ReconcileInterval time.Duration `yaml:"reconcile-interval"`
	// MemoryLimit is the per-container memory limit: a byte count, or a
	// number with a unit such as "256MiB".
	MemoryLimit string `yaml:"memory-limit"`
	PidsLimit   int64  `yaml:"pids-limit"`
	// RuntimeDir holds the per-client sockets and pair tokens. Empty means
	// $XDG_RUNTIME_DIR/woodhouse, else $RUNTIME_DIRECTORY, else the
	// installer directory's "run".
	RuntimeDir string `yaml:"runtime-dir"`
	// Updates configures in-place client updates.
	Updates InstallerUpdatesConfig `yaml:"updates"`
}

// InstallerUpdatesConfig configures automatic client updates. The defaults
// are right for a real install; the window override and the health durations
// exist for tests and are not meant for admins.
type InstallerUpdatesConfig struct {
	// WindowStart and WindowEnd bound the nightly window, in the core
	// host's local time, as "HH:MM". Updates that need no approval are
	// applied inside it, one client at a time. A window that ends before
	// it starts runs over midnight. Default 02:00 to 05:00. Used only
	// while the top-level update-window is not set.
	WindowStart string `yaml:"window-start"`
	WindowEnd   string `yaml:"window-end"`
	// WindowAlwaysOpen keeps the window open at all hours. TEST ONLY: it
	// makes automatic updates apply as soon as they are scheduled.
	WindowAlwaysOpen bool `yaml:"window-always-open"`
	// CheckInterval is how often the scheduler looks for an update to
	// apply. Default 1m.
	CheckInterval time.Duration `yaml:"check-interval"`
	// HealthConnectTimeout is how long an updated client has to connect to
	// core, from the start of the health check. Default 60s. TEST ONLY
	// to shorten.
	HealthConnectTimeout time.Duration `yaml:"health-connect-timeout"`
	// HealthStableTime is how long it must then stay connected, without its
	// container restarting. Default 3m. TEST ONLY to shorten.
	HealthStableTime time.Duration `yaml:"health-stable-time"`
	// HealthPollInterval is how often the health check looks. Default 1s.
	HealthPollInterval time.Duration `yaml:"health-poll-interval"`
	// SnapshotLimit is the most /data an update snapshots: a byte count or
	// a size such as "512MiB". A client with more needs approval to
	// update, without a snapshot. Default 512MiB.
	SnapshotLimit string `yaml:"snapshot-limit"`
}

const (
	DefaultUpdateWindowStart   = "02:00"
	DefaultUpdateWindowEnd     = "05:00"
	DefaultUpdateSnapshotLimit = "512MiB"
)

const (
	// DefaultInstallerChannel is "beta" because no other channel exists
	// until the first release is promoted to stable.
	DefaultInstallerChannel      = "beta"
	DefaultInstallerCatalogueURL = "https://raw.githubusercontent.com/woodhouseio/woodhouse-catalogue/main/channels/{channel}/index.json"
	DefaultInstallerMemoryLimit  = "256MiB"
	DefaultInstallerPidsLimit    = 128
)

var LoadedConfig CoreConfig = defaultConfig

var defaultConfig = CoreConfig{
	Installer: InstallerConfig{
		Enabled:           true,
		Channel:           DefaultInstallerChannel,
		CatalogueURL:      DefaultInstallerCatalogueURL,
		RefreshInterval:   6 * time.Hour,
		ReconcileInterval: time.Minute,
		MemoryLimit:       DefaultInstallerMemoryLimit,
		PidsLimit:         DefaultInstallerPidsLimit,
		Updates: InstallerUpdatesConfig{
			WindowStart:          DefaultUpdateWindowStart,
			WindowEnd:            DefaultUpdateWindowEnd,
			CheckInterval:        time.Minute,
			HealthConnectTimeout: 60 * time.Second,
			HealthStableTime:     3 * time.Minute,
			HealthPollInterval:   time.Second,
			SnapshotLimit:        DefaultUpdateSnapshotLimit,
		},
	},
	Server: ServerConfig{
		ApiAddr: "localhost:4000",
		WebAddr: "localhost:4080",
	},
	History: HistoryConfig{
		Enabled: true,
		Retention: HistoryRetentionConfig{
			Raw:      30 * 24 * time.Hour,
			Rollup1m: 365 * 24 * time.Hour,
			Rollup1h: 0, // Forever.
			States:   0, // Forever, they are sparse.
			Events:   365 * 24 * time.Hour,
			Actions:  365 * 24 * time.Hour,
		},
	},
}

// mu guards LoadedConfig and path. Startup reads are single-threaded, but the
// settings RPC lets a user change the instance name while the server is
// running, so every runtime access goes through the accessors below.
var mu sync.RWMutex

// path is where LoadedConfig was loaded from, and where Save writes it back.
// It is set once from main so that persistence does not have to live there.
var path string

// SetPath records the config file location for later saves.
func SetPath(configPath string) {
	mu.Lock()
	defer mu.Unlock()
	path = configPath
}

// Path returns the config file location.
func Path() string {
	mu.RLock()
	defer mu.RUnlock()
	return path
}

// InstanceName returns the name this server advertises on the local network.
func InstanceName() string {
	mu.RLock()
	defer mu.RUnlock()
	return LoadedConfig.InstanceName
}

// SetInstanceName validates and stores a new instance name, persisting the
// config to disk. It returns the name as stored, which may differ from the
// input because it is normalised. Setting the name it already has is a no-op.
//
// Note that this only changes the configured name - re-announcing the new name
// on the network is the caller's job. Use core.SettingsManager to do both.
func SetInstanceName(name string) (string, error) {
	normalised, err := ValidateInstanceName(name)
	if err != nil {
		return "", err
	}

	mu.Lock()
	defer mu.Unlock()

	if LoadedConfig.InstanceName == normalised {
		return normalised, nil
	}

	previous := LoadedConfig.InstanceName
	LoadedConfig.InstanceName = normalised
	if err := save(); err != nil {
		// Leave the in-memory config matching what is on disk.
		LoadedConfig.InstanceName = previous
		return "", err
	}
	return normalised, nil
}

// ShowInstanceName reports whether the admin interface should show the
// instance name instead of the Woodhouse product name.
func ShowInstanceName() bool {
	mu.RLock()
	defer mu.RUnlock()
	return LoadedConfig.ShowInstanceName
}

// SetShowInstanceName stores the preference and persists the config to disk.
// Unlike the instance name this is purely cosmetic, so nothing is re-announced.
func SetShowInstanceName(show bool) error {
	mu.Lock()
	defer mu.Unlock()

	if LoadedConfig.ShowInstanceName == show {
		return nil
	}

	previous := LoadedConfig.ShowInstanceName
	LoadedConfig.ShowInstanceName = show
	if err := save(); err != nil {
		// Leave the in-memory config matching what is on disk.
		LoadedConfig.ShowInstanceName = previous
		return err
	}
	return nil
}

// maxInstanceNameBytes is the DNS label limit. A DNS-SD service instance name
// is a single label, so a longer name cannot be advertised.
const maxInstanceNameBytes = 63

// ValidateInstanceName checks that a name is usable as a DNS-SD service
// instance name and returns it normalised. RFC 6763 section 4.1.1 allows any
// UTF-8, including spaces and punctuation, so the only limits are the label
// length and characters that cannot survive the wire format.
func ValidateInstanceName(name string) (string, error) {
	normalised := strings.TrimSpace(name)
	if normalised == "" {
		return "", fmt.Errorf("instance name must not be empty")
	}
	if !utf8.ValidString(normalised) {
		return "", fmt.Errorf("instance name must be valid UTF-8")
	}
	if len(normalised) > maxInstanceNameBytes {
		return "", fmt.Errorf("instance name must be %d bytes or fewer, got %d", maxInstanceNameBytes, len(normalised))
	}
	for _, r := range normalised {
		// Covers the C0 range plus DEL and the C1 range.
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return "", fmt.Errorf("instance name must not contain control characters")
		}
	}
	return normalised, nil
}

// Save writes the config to disk and clears the Changed flag.
func Save() error {
	mu.Lock()
	defer mu.Unlock()
	return save()
}

// save writes the config to disk. The caller must hold mu.
func save() error {
	if path == "" {
		return fmt.Errorf("config path not set")
	}
	if err := yamlfile.SaveFile(LoadedConfig, path); err != nil {
		return fmt.Errorf("failed to save config to %s: %w", path, err)
	}
	LoadedConfig.Changed = false
	return nil
}

// Returns an error if the config is not valid.
func (c *CoreConfig) Verify() error {
	// Default the instance name to the system hostname if not set.
	if c.InstanceName == "" {
		hostname, err := os.Hostname()
		if err != nil {
			return fmt.Errorf("instance-name not set and failed to get hostname: %w", err)
		}
		name, err := ValidateInstanceName(hostname)
		if err != nil {
			return fmt.Errorf("instance-name not set and hostname %q is not usable: %w", hostname, err)
		}
		c.InstanceName = name
		c.Changed = true
	} else {
		name, err := ValidateInstanceName(c.InstanceName)
		if err != nil {
			return fmt.Errorf("invalid instance-name: %w", err)
		}
		if name != c.InstanceName {
			c.InstanceName = name
			c.Changed = true
		}
	}
	before := c.UpdateWindow
	if err := c.UpdateWindow.Verify(); err != nil {
		return err
	}
	if c.UpdateWindow != before {
		c.Changed = true
	}
	if err := c.Server.Verify(); err != nil {
		return err
	}
	if err := c.History.Verify(); err != nil {
		return err
	}
	if err := c.Installer.Verify(); err != nil {
		return err
	}
	return nil
}

// Returns an error if the config is not valid.
func (c HistoryConfig) Verify() error {
	r := c.Retention
	for name, d := range map[string]time.Duration{
		"raw": r.Raw, "rollup-1m": r.Rollup1m, "rollup-1h": r.Rollup1h,
		"states": r.States, "events": r.Events, "actions": r.Actions,
	} {
		if d < 0 {
			return fmt.Errorf("history.retention.%s must not be negative", name)
		}
	}
	return nil
}

// Verify fills in defaults for unset fields and returns an error if the
// config is not valid.
func (c *InstallerConfig) Verify() error {
	if c.Channel == "" {
		c.Channel = DefaultInstallerChannel
	}
	if !channelRE.MatchString(c.Channel) || len(c.Channel) > 32 {
		return fmt.Errorf("installer.channel %q must be lowercase a-z, 0-9 and single hyphens", c.Channel)
	}
	if c.CatalogueURL == "" {
		c.CatalogueURL = DefaultInstallerCatalogueURL
	}
	if c.RefreshInterval == 0 {
		c.RefreshInterval = 6 * time.Hour
	}
	if c.RefreshInterval < 0 {
		return fmt.Errorf("installer.refresh-interval must not be negative")
	}
	if c.ReconcileInterval == 0 {
		c.ReconcileInterval = time.Minute
	}
	if c.ReconcileInterval < 0 {
		return fmt.Errorf("installer.reconcile-interval must not be negative")
	}
	if c.MemoryLimit == "" {
		c.MemoryLimit = DefaultInstallerMemoryLimit
	}
	if _, err := ParseByteSize(c.MemoryLimit); err != nil {
		return fmt.Errorf("installer.memory-limit: %w", err)
	}
	if c.PidsLimit == 0 {
		c.PidsLimit = DefaultInstallerPidsLimit
	}
	if c.PidsLimit < 0 {
		return fmt.Errorf("installer.pids-limit must not be negative")
	}
	return c.Updates.Verify()
}

// Verify fills in defaults for unset fields and returns an error if the
// config is not valid.
func (c *InstallerUpdatesConfig) Verify() error {
	if c.WindowStart == "" {
		c.WindowStart = DefaultUpdateWindowStart
	}
	if c.WindowEnd == "" {
		c.WindowEnd = DefaultUpdateWindowEnd
	}
	for name, v := range map[string]string{"window-start": c.WindowStart, "window-end": c.WindowEnd} {
		if _, err := ParseClockTime(v); err != nil {
			return fmt.Errorf("installer.updates.%s: %w", name, err)
		}
	}
	for name, d := range map[string]*time.Duration{
		"check-interval":         &c.CheckInterval,
		"health-connect-timeout": &c.HealthConnectTimeout,
		"health-stable-time":     &c.HealthStableTime,
		"health-poll-interval":   &c.HealthPollInterval,
	} {
		if *d < 0 {
			return fmt.Errorf("installer.updates.%s must not be negative", name)
		}
	}
	if c.CheckInterval == 0 {
		c.CheckInterval = time.Minute
	}
	if c.HealthConnectTimeout == 0 {
		c.HealthConnectTimeout = 60 * time.Second
	}
	if c.HealthStableTime == 0 {
		c.HealthStableTime = 3 * time.Minute
	}
	if c.HealthPollInterval == 0 {
		c.HealthPollInterval = time.Second
	}
	if c.SnapshotLimit == "" {
		c.SnapshotLimit = DefaultUpdateSnapshotLimit
	}
	if _, err := ParseByteSize(c.SnapshotLimit); err != nil {
		return fmt.Errorf("installer.updates.snapshot-limit: %w", err)
	}
	return nil
}

// SnapshotLimitBytes returns the snapshot limit in bytes, or 0 if it does
// not parse (Verify rejects that).
func (c InstallerUpdatesConfig) SnapshotLimitBytes() int64 {
	n, _ := ParseByteSize(c.SnapshotLimit)
	return n
}

// ParseClockTime parses "HH:MM" into minutes after midnight.
func ParseClockTime(s string) (int, error) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return 0, fmt.Errorf("%q is not a time such as 02:00", s)
	}
	return t.Hour()*60 + t.Minute(), nil
}

// MemoryBytes returns the memory limit in bytes, or 0 if it does not parse
// (Verify rejects that).
func (c InstallerConfig) MemoryBytes() int64 {
	n, _ := ParseByteSize(c.MemoryLimit)
	return n
}

var channelRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

var byteUnits = map[string]int64{
	"": 1, "b": 1,
	"k": 1 << 10, "kib": 1 << 10, "m": 1 << 20, "mib": 1 << 20, "g": 1 << 30, "gib": 1 << 30,
	"kb": 1000, "mb": 1000 * 1000, "gb": 1000 * 1000 * 1000,
}

// ParseByteSize parses a positive byte count with an optional unit: B, KiB,
// MiB, GiB (also k, m, g), or KB, MB, GB for powers of ten.
func ParseByteSize(s string) (int64, error) {
	text := strings.ToLower(strings.TrimSpace(s))
	i := 0
	for i < len(text) && text[i] >= '0' && text[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, fmt.Errorf("%q is not a size such as 256MiB", s)
	}
	n, err := strconv.ParseInt(text[:i], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is not a size such as 256MiB", s)
	}
	unit, ok := byteUnits[strings.TrimSpace(text[i:])]
	if !ok {
		return 0, fmt.Errorf("%q has an unknown unit", s)
	}
	if n <= 0 || n > (1<<62)/unit {
		return 0, fmt.Errorf("%q is out of range", s)
	}
	return n * unit, nil
}

// Returns an error if the config is not valid.
func (c ServerConfig) Verify() error {
	if c.ApiAddr == "" {
		return fmt.Errorf("server.api-addr must be defined")
	}
	if c.WebAddr == "" {
		return fmt.Errorf("server.web-addr must be defined")
	}
	return nil
}
