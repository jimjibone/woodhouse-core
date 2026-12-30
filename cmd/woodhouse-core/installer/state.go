package installer

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"time"

	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/jsonfile"
	wcat "github.com/woodhouseio/woodhouse-sign/catalogue"
)

// State is the installer's desired state, kept in state.json.
type State struct {
	// InstanceID tells this core's containers from anyone else's.
	InstanceID string `json:"instance_id"`
	// Serials is the highest catalogue serial ever accepted, per channel.
	Serials map[string]uint64          `json:"serials"`
	Clients map[string]*InstalledState `json:"clients"`
	// Kept are clients uninstalled with their data kept: catalogue id ->
	// woodhouse client id. A reinstall as the same woodhouse client picks
	// up its volume and credentials instead of taking the client over.
	Kept map[string]string `json:"kept,omitempty"`
	// EngineSocket is the socket of the engine the installed clients and
	// kept volumes live on. While set and no socket is configured, it is
	// the only socket tried.
	EngineSocket string `json:"engine_socket,omitempty"`
}

// InstalledState is one installed client.
type InstalledState struct {
	ClientID string `json:"client_id"`
	// WoodhouseClientID is the id the client has in core; the catalogue id
	// unless the install set another.
	WoodhouseClientID string `json:"woodhouse_client_id"`
	Name              string `json:"name"`
	Kind              string `json:"kind"`
	Version           string `json:"version"`
	// Image is the digest-pinned reference.
	Image string `json:"image"`
	// Manifest is kept so the container can be rebuilt without the
	// catalogue.
	Manifest wcat.ClientManifest `json:"manifest"`
	// Layers are the image's compressed layers for this engine's platform,
	// from the catalogue. Empty if it listed none. They give pull progress
	// a known total.
	Layers      []wcat.ImageLayer `json:"layers,omitempty"`
	ConfigJSON  string            `json:"config_json"`
	DevicePaths []string          `json:"device_paths"`
	// CompanionDevices are the device paths of the companions: companion
	// id -> device kind -> path.
	CompanionDevices map[string]map[string]string `json:"companion_devices,omitempty"`
	DesiredRunning   bool                         `json:"desired_running"`
	InstalledAt      time.Time                    `json:"installed_at"`
	UpdatedAt        time.Time                    `json:"updated_at"`

	// AutoUpdate is the admin's choice about automatic updates. Nil means
	// the default: on for official clients.
	AutoUpdate *bool `json:"auto_update,omitempty"`
	// DismissedVersion is the newest version the admin hid. Versions up to
	// it are not offered; a newer one is.
	DismissedVersion string `json:"dismissed_version,omitempty"`
	// FailedImages are images that failed their health check and were
	// rolled back (or were rolled back by hand). They are not retried
	// automatically.
	FailedImages  []string `json:"failed_images,omitempty"`
	FailedVersion string   `json:"failed_version,omitempty"`
	// Previous is what a rollback restores: the state before the last
	// update. Nil if there is nothing to roll back to.
	Previous *PreviousState `json:"previous,omitempty"`
	// Update is the update or rollback in progress, if any. It is saved
	// before each step so a restart resumes it.
	Update *UpdateOp `json:"update,omitempty"`
	// LastUpdateError is why the last update attempt did not apply, or why
	// it was rolled back. Cleared when the next attempt starts.
	LastUpdateError string `json:"last_update_error,omitempty"`
	// Attempt is the last update that failed before it changed anything
	// (pull or snapshot failure), so automatic retries wait.
	Attempt *UpdateAttempt `json:"attempt,omitempty"`
	// SnapshotRefusal says why no snapshot can be taken for an update to
	// an image, which makes that update need approval.
	SnapshotRefusal *SnapshotRefusal `json:"snapshot_refusal,omitempty"`
	// Notified is the key of the last needs-approval notification, so one
	// is sent once per offered version.
	Notified string `json:"notified,omitempty"`
}

// PreviousState is the installed client as it was before an update.
type PreviousState struct {
	Version     string              `json:"version"`
	Image       string              `json:"image"`
	Manifest    wcat.ClientManifest `json:"manifest"`
	Layers      []wcat.ImageLayer   `json:"layers,omitempty"`
	ConfigJSON  string              `json:"config_json"`
	DevicePaths []string            `json:"device_paths"`

	CompanionDevices map[string]map[string]string `json:"companion_devices,omitempty"`
	// CompanionSnapshots are the companions whose data was copied aside
	// with the client's.
	CompanionSnapshots []string `json:"companion_snapshots,omitempty"`
	// SnapshotAt is when /data was copied to the client's snapshot file.
	// Zero if no snapshot was taken (the update was approved without one).
	SnapshotAt time.Time `json:"snapshot_at,omitempty"`
}

// Update and rollback kinds, and their steps. A step is saved before it is
// done, and every step can be done again, so a restart repeats the saved one.
const (
	opUpdate   = "update"
	opRollback = "rollback"

	// Update steps, in order. The old container runs through stepPull.
	stepPull     = "pull"     // Pull the new image.
	stepStop     = "stop"     // Stop the container.
	stepSnapshot = "snapshot" // Copy /data aside, then switch the state to the new version.
	stepHealth   = "health"   // The new version is recorded and running; check it.
	// Rollback has one step: restore the data and switch the state back.
	stepRestore = "restore"
)

// UpdateOp is an update or rollback in progress.
type UpdateOp struct {
	Kind string `json:"kind"`
	Step string `json:"step"`
	// Target is the version being updated to. Unused by a rollback.
	Target UpdateTarget `json:"target"`
	// Auto is set when core started it (the window, or a revoked version)
	// rather than an admin.
	Auto bool `json:"auto,omitempty"`
	// NoSnapshot is set when an admin approved updating without a snapshot.
	NoSnapshot bool      `json:"no_snapshot,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	// Automatic and Reason are set on a rollback core started because the
	// update failed its health check.
	Automatic bool   `json:"automatic,omitempty"`
	Reason    string `json:"reason,omitempty"`
	// Err is the last error of a step that will be retried.
	Err string `json:"err,omitempty"`
}

// UpdateTarget is the version an update installs and the settings it runs
// with.
type UpdateTarget struct {
	Version     string              `json:"version"`
	Image       string              `json:"image"`
	Manifest    wcat.ClientManifest `json:"manifest"`
	Layers      []wcat.ImageLayer   `json:"layers,omitempty"`
	ConfigJSON  string              `json:"config_json"`
	DevicePaths []string            `json:"device_paths"`

	CompanionDevices map[string]map[string]string `json:"companion_devices,omitempty"`
}

// UpdateAttempt is a failed attempt to update to an image.
type UpdateAttempt struct {
	Image string    `json:"image"`
	At    time.Time `json:"at"`
	Err   string    `json:"err"`
}

// SnapshotRefusal is why an update to Image cannot take a snapshot.
type SnapshotRefusal struct {
	Image  string `json:"image"`
	Reason string `json:"reason"`
}

func (c *InstalledState) clone() *InstalledState {
	out := *c
	out.DevicePaths = append([]string(nil), c.DevicePaths...)
	out.Layers = append([]wcat.ImageLayer(nil), c.Layers...)
	out.CompanionDevices = cloneDevices(c.CompanionDevices)
	out.FailedImages = append([]string(nil), c.FailedImages...)
	if c.AutoUpdate != nil {
		v := *c.AutoUpdate
		out.AutoUpdate = &v
	}
	if c.Previous != nil {
		p := *c.Previous
		p.DevicePaths = append([]string(nil), p.DevicePaths...)
		p.Layers = append([]wcat.ImageLayer(nil), p.Layers...)
		p.CompanionDevices = cloneDevices(p.CompanionDevices)
		p.CompanionSnapshots = append([]string(nil), p.CompanionSnapshots...)
		out.Previous = &p
	}
	if c.Update != nil {
		u := *c.Update
		u.Target.DevicePaths = append([]string(nil), u.Target.DevicePaths...)
		u.Target.Layers = append([]wcat.ImageLayer(nil), u.Target.Layers...)
		u.Target.CompanionDevices = cloneDevices(u.Target.CompanionDevices)
		out.Update = &u
	}
	if c.Attempt != nil {
		a := *c.Attempt
		out.Attempt = &a
	}
	if c.SnapshotRefusal != nil {
		r := *c.SnapshotRefusal
		out.SnapshotRefusal = &r
	}
	return &out
}

func cloneDevices(in map[string]map[string]string) map[string]map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]map[string]string, len(in))
	for id, paths := range in {
		out[id] = maps.Clone(paths)
	}
	return out
}

func loadState(path string) (State, error) {
	var s State
	if err := jsonfile.LoadFile(&s, path); err != nil {
		return State{}, fmt.Errorf("load %s: %w", path, err)
	}
	if s.InstanceID == "" {
		id := make([]byte, 8)
		if _, err := rand.Read(id); err != nil {
			return State{}, err
		}
		s.InstanceID = hex.EncodeToString(id)
	}
	if s.Serials == nil {
		s.Serials = map[string]uint64{}
	}
	if s.Clients == nil {
		s.Clients = map[string]*InstalledState{}
	}
	for id, c := range s.Clients {
		if c.WoodhouseClientID == "" {
			c.WoodhouseClientID = id
		}
	}
	return s, nil
}

func saveState(path string, s State) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return jsonfile.SaveFile(s, path)
}
