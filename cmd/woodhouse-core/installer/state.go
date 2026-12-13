package installer

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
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
}

// InstalledState is one installed client.
type InstalledState struct {
	ClientID string `json:"client_id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Version  string `json:"version"`
	// Image is the digest-pinned reference.
	Image string `json:"image"`
	// Manifest is kept so the container can be rebuilt without the
	// catalogue.
	Manifest wcat.ClientManifest `json:"manifest"`
	// Layers are the image's compressed layers for this engine's platform,
	// from the catalogue. Empty if it listed none. They give pull progress
	// a known total.
	Layers         []wcat.ImageLayer `json:"layers,omitempty"`
	ConfigJSON     string            `json:"config_json"`
	DevicePaths    []string          `json:"device_paths"`
	DesiredRunning bool              `json:"desired_running"`
	InstalledAt    time.Time         `json:"installed_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
}

func (c *InstalledState) clone() *InstalledState {
	out := *c
	out.DevicePaths = append([]string(nil), c.DevicePaths...)
	out.Layers = append([]wcat.ImageLayer(nil), c.Layers...)
	return &out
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
	return s, nil
}

func saveState(path string, s State) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return jsonfile.SaveFile(s, path)
}
