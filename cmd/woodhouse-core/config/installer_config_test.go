package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/yamlfile"
)

func TestInstallerDefaults(t *testing.T) {
	i := defaultConfig.Installer
	if !i.Enabled || i.Channel != "beta" || i.RefreshInterval != 6*time.Hour || i.ReconcileInterval != time.Minute {
		t.Errorf("defaults = %+v", i)
	}
	if i.MemoryBytes() != 256<<20 || i.PidsLimit != 128 {
		t.Errorf("limits = %d, %d", i.MemoryBytes(), i.PidsLimit)
	}
	if i.CatalogueURL != DefaultInstallerCatalogueURL {
		t.Errorf("url = %q", i.CatalogueURL)
	}
}

func TestInstallerConfigLoad(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		enabled bool
		channel string
		memory  int64
		pids    int64
	}{
		{"no section", "instance-name: banana\n", true, "beta", 256 << 20, 128},
		{"disabled", "installer:\n  enabled: false\n", false, "beta", 256 << 20, 128},
		{"channel and limits", "installer:\n  channel: stable\n  memory-limit: 1GiB\n  pids-limit: 64\n", true, "stable", 1 << 30, 64},
		{"memory as bytes", "installer:\n  memory-limit: 33554432\n", true, "beta", 32 << 20, 128},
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
			if err := cfg.Installer.Verify(); err != nil {
				t.Fatalf("Verify: %s", err)
			}
			i := cfg.Installer
			if i.Enabled != test.enabled || i.Channel != test.channel || i.MemoryBytes() != test.memory || i.PidsLimit != test.pids {
				t.Errorf("installer = %+v", i)
			}
		})
	}
}

func TestInstallerVerifyFillsDefaults(t *testing.T) {
	var i InstallerConfig
	if err := i.Verify(); err != nil {
		t.Fatal(err)
	}
	if i.Channel != "beta" || i.CatalogueURL != DefaultInstallerCatalogueURL || i.RefreshInterval != 6*time.Hour ||
		i.ReconcileInterval != time.Minute || i.MemoryBytes() != 256<<20 || i.PidsLimit != 128 {
		t.Errorf("filled = %+v", i)
	}
}

func TestInstallerConfigRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "woodhouse.yaml")
	cfg := defaultConfig
	cfg.Installer.ContainerSocket = "/run/example.sock"
	cfg.Installer.TrustedKeys = []string{"/etc/example.pub"}
	if err := yamlfile.SaveFile(cfg, path); err != nil {
		t.Fatal(err)
	}
	loaded := CoreConfig{}
	if err := yamlfile.LoadFile(&loaded, path); err != nil {
		t.Fatal(err)
	}
	if loaded.Installer.ContainerSocket != "/run/example.sock" || len(loaded.Installer.TrustedKeys) != 1 ||
		loaded.Installer.MemoryBytes() != cfg.Installer.MemoryBytes() {
		t.Errorf("loaded %+v", loaded.Installer)
	}
}

func TestInstallerVerifyRejectsBadValues(t *testing.T) {
	for name, mutate := range map[string]func(*InstallerConfig){
		"channel":   func(i *InstallerConfig) { i.Channel = "Bad Channel" },
		"memory":    func(i *InstallerConfig) { i.MemoryLimit = "lots" },
		"memory 0":  func(i *InstallerConfig) { i.MemoryLimit = "0" },
		"unit":      func(i *InstallerConfig) { i.MemoryLimit = "5 parsecs" },
		"pids":      func(i *InstallerConfig) { i.PidsLimit = -1 },
		"refresh":   func(i *InstallerConfig) { i.RefreshInterval = -time.Second },
		"reconcile": func(i *InstallerConfig) { i.ReconcileInterval = -time.Second },
	} {
		cfg := defaultConfig
		cfg.InstanceName = "banana"
		mutate(&cfg.Installer)
		if err := cfg.Verify(); err == nil {
			t.Errorf("%s: Verify accepted it", name)
		}
	}
}

func TestParseByteSize(t *testing.T) {
	for in, want := range map[string]int64{
		"1024": 1024, "1KiB": 1024, "256MiB": 256 << 20, "2g": 2 << 30, "5MB": 5000000, " 3 mib ": 3 << 20,
	} {
		got, err := ParseByteSize(in)
		if err != nil || got != want {
			t.Errorf("ParseByteSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
}

func TestInstallerRuntimeDir(t *testing.T) {
	path := filepath.Join(t.TempDir(), "woodhouse.yaml")
	if err := os.WriteFile(path, []byte("installer:\n  runtime-dir: /run/example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig
	if err := yamlfile.LoadFile(&cfg, path); err != nil {
		t.Fatalf("LoadFile: %s", err)
	}
	if err := cfg.Installer.Verify(); err != nil {
		t.Fatalf("Verify: %s", err)
	}
	if cfg.Installer.RuntimeDir != "/run/example" {
		t.Errorf("runtime dir = %q", cfg.Installer.RuntimeDir)
	}
	if defaultConfig.Installer.RuntimeDir != "" {
		t.Errorf("default runtime dir = %q", defaultConfig.Installer.RuntimeDir)
	}
}

func TestInstallerUpdatesConfig(t *testing.T) {
	var i InstallerConfig
	if err := i.Verify(); err != nil {
		t.Fatal(err)
	}
	u := i.Updates
	if u.WindowStart != "02:00" || u.WindowEnd != "05:00" || u.WindowAlwaysOpen ||
		u.HealthConnectTimeout != 60*time.Second || u.HealthStableTime != 3*time.Minute ||
		u.SnapshotLimitBytes() != 512<<20 || u.CheckInterval != time.Minute || u.HealthPollInterval != time.Second {
		t.Errorf("defaults = %+v", u)
	}
	if i := defaultConfig.Installer.Updates; i.SnapshotLimitBytes() != 512<<20 {
		t.Errorf("defaultConfig = %+v", i)
	}

	path := filepath.Join(t.TempDir(), "woodhouse.yaml")
	yaml := "installer:\n  updates:\n    window-start: \"23:30\"\n    window-end: \"01:15\"\n    window-always-open: true\n    health-connect-timeout: 2s\n    health-stable-time: 5s\n    snapshot-limit: 1MiB\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig
	if err := yamlfile.LoadFile(&cfg, path); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Installer.Verify(); err != nil {
		t.Fatal(err)
	}
	u = cfg.Installer.Updates
	if u.WindowStart != "23:30" || u.WindowEnd != "01:15" || !u.WindowAlwaysOpen || u.HealthConnectTimeout != 2*time.Second ||
		u.HealthStableTime != 5*time.Second || u.SnapshotLimitBytes() != 1<<20 {
		t.Errorf("loaded = %+v", u)
	}

	for name, mutate := range map[string]func(*InstallerUpdatesConfig){
		"window":   func(u *InstallerUpdatesConfig) { u.WindowStart = "25:00" },
		"end":      func(u *InstallerUpdatesConfig) { u.WindowEnd = "soon" },
		"health":   func(u *InstallerUpdatesConfig) { u.HealthStableTime = -time.Second },
		"snapshot": func(u *InstallerUpdatesConfig) { u.SnapshotLimit = "lots" },
	} {
		var i InstallerConfig
		mutate(&i.Updates)
		if err := i.Verify(); err == nil {
			t.Errorf("%s: Verify accepted it", name)
		}
	}
}
