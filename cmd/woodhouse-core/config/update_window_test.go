package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/yamlfile"
)

// withLoadedConfig runs a test against a config file in a temp dir.
func withLoadedConfig(t *testing.T, cfg CoreConfig) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "woodhouse.yaml")
	previousPath := Path()
	previousConfig := LoadedConfig
	t.Cleanup(func() {
		SetPath(previousPath)
		LoadedConfig = previousConfig
	})
	SetPath(path)
	LoadedConfig = cfg
	return path
}

func minutes(t *testing.T, s string) int {
	t.Helper()
	m, err := ParseClockTime(s)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestUpdateWindowIsLeftOutWhileUnset(t *testing.T) {
	path := withLoadedConfig(t, defaultConfig)
	LoadedConfig.InstanceName = "example-host"
	if err := Save(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "update-window") {
		t.Errorf("an unset window was saved:\n%s", data)
	}
}

func TestUpdateWindowRoundTrips(t *testing.T) {
	path := withLoadedConfig(t, defaultConfig)
	LoadedConfig.InstanceName = "example-host"
	w, err := SetUpdateWindow(minutes(t, "23:30"), minutes(t, "01:15"), "Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	if w.TimeZone != "Europe/London" || w.Location.String() != "Europe/London" {
		t.Errorf("window = %+v", w)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "update-window:") || !strings.Contains(string(data), "start: \"23:30\"") || !strings.Contains(string(data), "time-zone: Europe/London") {
		t.Errorf("saved:\n%s", data)
	}

	cfg := defaultConfig
	if err := yamlfile.LoadFile(&cfg, path); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Verify(); err != nil {
		t.Fatal(err)
	}
	got, configured := cfg.effectiveUpdateWindow()
	if !configured || got.StartMinute != minutes(t, "23:30") || got.EndMinute != minutes(t, "01:15") || got.TimeZone != "Europe/London" {
		t.Errorf("reloaded = %+v, configured %t", got, configured)
	}

	// The host's zone is stored as no zone at all.
	if _, err := SetUpdateWindow(minutes(t, "03:00"), minutes(t, "05:00"), ""); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(path)
	if strings.Contains(string(data), "time-zone") {
		t.Errorf("an empty zone was saved:\n%s", data)
	}
	if got, _ := EffectiveUpdateWindow(); got.TimeZone != "" || got.Location != time.Local {
		t.Errorf("window = %+v", got)
	}
}

func TestSetUpdateWindowRejectsWithoutWriting(t *testing.T) {
	path := withLoadedConfig(t, defaultConfig)
	for name, test := range map[string]struct {
		start, end int
		zone       string
	}{
		"start out of range":      {1440, 300, ""},
		"end out of range":        {120, 1440, ""},
		"negative":                {-1, 300, ""},
		"too short":               {120, 179, ""},
		"empty":                   {120, 120, ""},
		"too short over midnight": {1430, 40, ""},
		"unknown zone":            {120, 300, "Mars/Olympus_Mons"},
		"Local":                   {120, 300, "Local"},
		"local":                   {120, 300, "local"},
		"path":                    {120, 300, "../../etc/passwd"},
	} {
		if _, err := SetUpdateWindow(test.start, test.end, test.zone); err == nil {
			t.Errorf("%s: accepted", name)
		} else if errors.As(err, new(*SaveError)) {
			t.Errorf("%s: reported as a save error: %v", name, err)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("a rejected window wrote the config file")
	}
	if LoadedConfig.UpdateWindow.IsSet() {
		t.Errorf("a rejected window was kept: %+v", LoadedConfig.UpdateWindow)
	}

	// Exactly an hour, also over midnight, is fine.
	for _, test := range []struct{ start, end int }{{120, 180}, {1380, 20 + 0}, {1439, 59}} {
		if _, err := SetUpdateWindow(test.start, test.end, "UTC"); err != nil {
			t.Errorf("%d-%d: %v", test.start, test.end, err)
		}
	}
}

func TestSetUpdateWindowKeepsTheOldOneWhenTheSaveFails(t *testing.T) {
	path := withLoadedConfig(t, defaultConfig)
	if _, err := SetUpdateWindow(120, 300, ""); err != nil {
		t.Fatal(err)
	}
	// A file where the directory should be.
	SetPath(filepath.Join(path, "nested", "woodhouse.yaml"))
	_, err := SetUpdateWindow(180, 360, "UTC")
	if !errors.As(err, new(*SaveError)) {
		t.Fatalf("err = %v, want a SaveError", err)
	}
	if got := LoadedConfig.UpdateWindow; got.Start != "02:00" || got.End != "05:00" {
		t.Errorf("window = %+v, want the old one", got)
	}
}

func TestEffectiveUpdateWindowFallsBack(t *testing.T) {
	// The default.
	cfg := defaultConfig
	if err := cfg.Verify(); err != nil {
		t.Fatal(err)
	}
	w, configured := cfg.effectiveUpdateWindow()
	if configured || w.StartMinute != 120 || w.EndMinute != 300 || w.Location != time.Local || w.TimeZone != "" {
		t.Errorf("default = %+v, configured %t", w, configured)
	}

	// The installer's older settings, in the host's zone.
	cfg.Installer.Updates.WindowStart, cfg.Installer.Updates.WindowEnd = "22:00", "23:30"
	w, configured = cfg.effectiveUpdateWindow()
	if !configured || w.StartMinute != 22*60 || w.EndMinute != 23*60+30 || w.Location != time.Local {
		t.Errorf("legacy = %+v, configured %t", w, configured)
	}

	// update-window wins.
	cfg.UpdateWindow = UpdateWindowConfig{Start: "04:00", End: "06:00", TimeZone: "America/New_York"}
	if err := cfg.Verify(); err != nil {
		t.Fatal(err)
	}
	w, configured = cfg.effectiveUpdateWindow()
	if !configured || w.StartMinute != 240 || w.EndMinute != 360 || w.TimeZone != "America/New_York" {
		t.Errorf("update-window = %+v, configured %t", w, configured)
	}
}

func TestVerifyRejectsABadHandWrittenUpdateWindow(t *testing.T) {
	for name, uw := range map[string]UpdateWindowConfig{
		"no start":     {End: "05:00"},
		"no end":       {Start: "02:00"},
		"only a zone":  {TimeZone: "UTC"},
		"bad time":     {Start: "2am", End: "05:00"},
		"bad end":      {Start: "02:00", End: "25:00"},
		"short":        {Start: "02:00", End: "02:30"},
		"same":         {Start: "02:00", End: "02:00"},
		"unknown zone": {Start: "02:00", End: "05:00", TimeZone: "Europe/Nowhere"},
		"Local":        {Start: "02:00", End: "05:00", TimeZone: "Local"},
	} {
		cfg := defaultConfig
		cfg.InstanceName = "example-host"
		cfg.UpdateWindow = uw
		err := cfg.Verify()
		if err == nil {
			t.Errorf("%s: Verify accepted it", name)
		} else if !strings.Contains(err.Error(), "update-window") {
			t.Errorf("%s: error does not name the setting: %v", name, err)
		}
	}

	// As loaded from a file, it is the same error startup reports.
	path := filepath.Join(t.TempDir(), "woodhouse.yaml")
	if err := os.WriteFile(path, []byte("update-window:\n  start: \"03:00\"\n  end: \"03:10\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig
	cfg.InstanceName = "example-host"
	if err := yamlfile.LoadFile(&cfg, path); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Verify(); err == nil || !strings.Contains(err.Error(), "at least 60 minutes") {
		t.Errorf("Verify = %v", err)
	}
}

func TestVerifyNormalisesUpdateWindowTimes(t *testing.T) {
	cfg := defaultConfig
	cfg.InstanceName = "example-host"
	cfg.UpdateWindow = UpdateWindowConfig{Start: "2:00", End: "5:30"}
	if err := cfg.Verify(); err != nil {
		t.Fatal(err)
	}
	if cfg.UpdateWindow.Start != "02:00" || cfg.UpdateWindow.End != "05:30" || !cfg.Changed {
		t.Errorf("window = %+v, changed %t", cfg.UpdateWindow, cfg.Changed)
	}
}

// --- Open and NextOpen.

func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func TestUpdateWindowOverMidnight(t *testing.T) {
	w, err := NewUpdateWindow(23*60+30, 1*60+30, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	at := func(day, hour, min int) time.Time { return time.Date(2030, 1, day, hour, min, 0, 0, time.UTC) }
	for _, test := range []struct {
		t    time.Time
		open bool
	}{
		{at(2, 23, 29), false}, {at(2, 23, 30), true}, {at(3, 0, 0), true}, {at(3, 1, 29), true},
		{at(3, 1, 30), false}, {at(3, 12, 0), false},
	} {
		if got := w.Open(test.t); got != test.open {
			t.Errorf("Open(%s) = %t", test.t.Format("02 15:04"), got)
		}
	}
	for _, test := range []struct{ from, want time.Time }{
		{at(2, 12, 0), at(2, 23, 30)},  // Before today's start.
		{at(2, 23, 45), at(2, 23, 45)}, // Open: now.
		{at(3, 1, 30), at(3, 23, 30)},  // Just closed: tonight.
	} {
		if got := w.NextOpen(test.from); !got.Equal(test.want) {
			t.Errorf("NextOpen(%s) = %s, want %s", test.from.Format("02 15:04"), got.Format("02 15:04"), test.want.Format("02 15:04"))
		}
	}
}

func TestUpdateWindowInAZone(t *testing.T) {
	w, err := NewUpdateWindow(2*60, 5*60, "Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	// Summer (BST, UTC+1): 02:00 is 01:00 UTC. Winter: the same.
	for _, test := range []struct {
		t    time.Time
		open bool
	}{
		{time.Date(2030, 7, 1, 0, 59, 0, 0, time.UTC), false},
		{time.Date(2030, 7, 1, 1, 0, 0, 0, time.UTC), true},
		{time.Date(2030, 7, 1, 3, 59, 0, 0, time.UTC), true},
		{time.Date(2030, 7, 1, 4, 0, 0, 0, time.UTC), false},
		{time.Date(2030, 1, 1, 1, 59, 0, 0, time.UTC), false},
		{time.Date(2030, 1, 1, 2, 0, 0, 0, time.UTC), true},
	} {
		if got := w.Open(test.t); got != test.open {
			t.Errorf("Open(%s) = %t", test.t.Format(time.RFC3339), got)
		}
	}
}

func TestUpdateWindowAcrossDaylightSavingChanges(t *testing.T) {
	london := zone(t, "Europe/London")

	// Clocks go forward at 01:00 UTC on 2030-03-31 (01:00 becomes 02:00), so a
	// day is 23 hours. The window's own start is real: 02:00 BST.
	w, _ := NewUpdateWindow(2*60, 5*60, "Europe/London")
	got := w.NextOpen(time.Date(2030, 3, 30, 12, 0, 0, 0, time.UTC))
	if want := time.Date(2030, 3, 31, 1, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("spring: NextOpen = %s, want %s", got, want)
	}
	// And the night after: back to a 24 hour day.
	got = w.NextOpen(time.Date(2030, 3, 31, 12, 0, 0, 0, time.UTC))
	if want := time.Date(2030, 4, 1, 1, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("after spring: NextOpen = %s, want %s", got, want)
	}

	// Clocks go back at 01:00 UTC on 2030-10-27 (02:00 BST becomes 01:00 GMT),
	// so the wall clock hours 01:00-02:00 happen twice. 02:00 happens once,
	// at 02:00 UTC.
	got = w.NextOpen(time.Date(2030, 10, 26, 12, 0, 0, 0, time.UTC))
	if want := time.Date(2030, 10, 27, 2, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("autumn: NextOpen = %s, want %s", got, want)
	}
	got = w.NextOpen(time.Date(2030, 10, 27, 12, 0, 0, 0, time.UTC))
	if want := time.Date(2030, 10, 28, 2, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("after autumn: NextOpen = %s, want %s", got, want)
	}

	// A window starting inside the skipped hour (01:10 does not exist on the
	// spring night): the next open time is a minute the window is open in.
	gap, _ := NewUpdateWindow(1*60+10, 3*60+10, "Europe/London")
	from := time.Date(2030, 3, 31, 0, 0, 0, 0, time.UTC).In(london)
	got = gap.NextOpen(from)
	if !gap.Open(got) || !got.After(from) || got.Sub(from) > 3*time.Hour {
		t.Errorf("gap: NextOpen = %s", got)
	}
	if prev := got.Add(-time.Minute); gap.Open(prev) {
		t.Errorf("gap: %s is open and earlier than %s", prev, got)
	}

	// Never more than a day away, however the clocks move.
	for d := 0; d < 366; d++ {
		from := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC).AddDate(0, 0, d)
		next := w.NextOpen(from)
		if !w.Open(next) || next.Before(from) || next.Sub(from) > 25*time.Hour {
			t.Fatalf("from %s: NextOpen = %s", from, next)
		}
	}
}
