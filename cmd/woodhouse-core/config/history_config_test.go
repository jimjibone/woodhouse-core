package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/yamlfile"
)

func TestHistoryDefaults(t *testing.T) {
	h := defaultConfig.History
	if !h.Enabled {
		t.Error("history must be enabled by default")
	}
	day := 24 * time.Hour
	want := HistoryRetentionConfig{Raw: 30 * day, Rollup1m: 365 * day, Rollup1h: 0, States: 0, Events: 365 * day, Actions: 365 * day}
	if h.Retention != want {
		t.Errorf("retention = %+v, want %+v", h.Retention, want)
	}
}

// A config file that predates the history section, or sets part of it, keeps
// the defaults for the rest.
func TestHistoryConfigLoadKeepsDefaults(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		enabled bool
		raw     time.Duration
		events  time.Duration
	}{
		{"no history section", "instance-name: banana\n", true, 30 * 24 * time.Hour, 365 * 24 * time.Hour},
		{"disabled", "history:\n  enabled: false\n", false, 30 * 24 * time.Hour, 365 * 24 * time.Hour},
		{"one retention", "history:\n  retention:\n    raw: 48h\n", true, 48 * time.Hour, 365 * 24 * time.Hour},
		{"forever", "history:\n  retention:\n    events: 0s\n", true, 30 * 24 * time.Hour, 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "woodhouse.yaml")
			if err := os.WriteFile(path, []byte(test.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := defaultConfig
			if err := yamlfile.LoadFile(&cfg, path); err != nil {
				t.Fatalf("LoadFile: %s", err)
			}
			if cfg.History.Enabled != test.enabled || cfg.History.Retention.Raw != test.raw || cfg.History.Retention.Events != test.events {
				t.Errorf("history = %+v", cfg.History)
			}
			if err := cfg.History.Verify(); err != nil {
				t.Errorf("Verify: %s", err)
			}
		})
	}
}

func TestHistoryConfigRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "woodhouse.yaml")
	cfg := defaultConfig
	cfg.History.Retention.Raw = 90 * time.Hour
	if err := yamlfile.SaveFile(cfg, path); err != nil {
		t.Fatal(err)
	}
	loaded := CoreConfig{}
	if err := yamlfile.LoadFile(&loaded, path); err != nil {
		t.Fatal(err)
	}
	if loaded.History != cfg.History {
		t.Errorf("loaded %+v, want %+v", loaded.History, cfg.History)
	}
}

func TestHistoryVerifyRejectsNegativeRetention(t *testing.T) {
	cfg := defaultConfig
	cfg.History.Retention.Actions = -time.Hour
	if err := cfg.History.Verify(); err == nil {
		t.Error("Verify accepted a negative retention")
	}
	core := defaultConfig
	core.InstanceName = "banana"
	core.History.Retention.Raw = -1
	if err := core.Verify(); err == nil {
		t.Error("CoreConfig.Verify accepted a negative retention")
	}
}
