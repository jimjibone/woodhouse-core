package config

import (
	"fmt"
	"strings"
	"time"
)

// UpdateWindowConfig is the top-level update-window setting: the daily
// window in which automatic updates (the OS first, then clients) are
// installed. It is left out of the saved file while unset, and the window
// then comes from installer.updates.window-start and window-end, or the
// default.
type UpdateWindowConfig struct {
	// Start and End are "HH:MM". A window that ends before it starts runs
	// over midnight. At least MinUpdateWindow long.
	Start string `yaml:"start,omitempty"`
	End   string `yaml:"end,omitempty"`
	// TimeZone is an IANA name such as "Europe/London". Empty means the
	// host's zone.
	TimeZone string `yaml:"time-zone,omitempty"`
}

// MinUpdateWindow is the shortest update window.
const MinUpdateWindow = time.Hour

const maxTimeZoneLen = 64

// IsSet reports whether any part of the setting is present.
func (c UpdateWindowConfig) IsSet() bool {
	return c.Start != "" || c.End != "" || c.TimeZone != ""
}

// UpdateWindow is the effective daily update window.
type UpdateWindow struct {
	// StartMinute and EndMinute are minutes after midnight, 0-1439, in
	// Location.
	StartMinute, EndMinute int
	// TimeZone is the IANA name as configured; empty means the host's zone.
	TimeZone string
	// Location is never nil.
	Location *time.Location
}

// NewUpdateWindow validates a window. A zone of "" is the host's zone;
// "Local" is refused, as it names no zone another machine could read.
func NewUpdateWindow(start, end int, zone string) (UpdateWindow, error) {
	if start < 0 || start > 1439 {
		return UpdateWindow{}, fmt.Errorf("the start must be a minute from 0 to 1439, got %d", start)
	}
	if end < 0 || end > 1439 {
		return UpdateWindow{}, fmt.Errorf("the end must be a minute from 0 to 1439, got %d", end)
	}
	if length := time.Duration(((end-start)%1440+1440)%1440) * time.Minute; length < MinUpdateWindow {
		return UpdateWindow{}, fmt.Errorf("the window must be at least %d minutes long, counting over midnight", int(MinUpdateWindow.Minutes()))
	}
	loc := time.Local
	if zone != "" {
		if len(zone) > maxTimeZoneLen {
			return UpdateWindow{}, fmt.Errorf("the time zone name is too long")
		}
		if strings.EqualFold(zone, "local") {
			return UpdateWindow{}, fmt.Errorf("the time zone must be an IANA name such as Europe/London, not %q", zone)
		}
		var err error
		if loc, err = time.LoadLocation(zone); err != nil {
			return UpdateWindow{}, fmt.Errorf("unknown time zone %q: use an IANA name such as Europe/London", zone)
		}
	}
	return UpdateWindow{StartMinute: start, EndMinute: end, TimeZone: zone, Location: loc}, nil
}

// Open reports whether t is inside the window. It looks at the wall clock in
// the window's zone, so a daylight saving change moves the window with the
// clock instead of shifting it by an hour. A window whose start equals its
// end (only possible from the legacy installer settings) is always open.
func (w UpdateWindow) Open(t time.Time) bool {
	s, e := w.StartMinute, w.EndMinute
	if s == e {
		return true
	}
	local := t.In(w.Location)
	mod := local.Hour()*60 + local.Minute()
	if s < e {
		return mod >= s && mod < e
	}
	return mod >= s || mod < e
}

// NextOpen is when the window is next open: t if it is open now.
func (w UpdateWindow) NextOpen(t time.Time) time.Time {
	if w.Open(t) {
		return t
	}
	local := t.In(w.Location)
	day := func(add int) time.Time {
		return time.Date(local.Year(), local.Month(), local.Day()+add, w.StartMinute/60, w.StartMinute%60, 0, 0, w.Location)
	}
	start := day(0)
	if !start.After(t) {
		start = day(1)
	}
	if sl := start.In(w.Location); sl.Hour()*60+sl.Minute() == w.StartMinute && w.Open(start) {
		return start
	}
	// The start falls in a daylight saving gap (that wall clock time does
	// not exist that day), where Go picks a time on one side of it. Look
	// for the first open minute instead.
	for c := t.Truncate(time.Minute).Add(time.Minute); c.Sub(t) <= 48*time.Hour; c = c.Add(time.Minute) {
		if w.Open(c) {
			return c
		}
	}
	return start
}

// Verify normalises the setting and returns an error if it is not valid. An
// unset setting is valid.
func (c *UpdateWindowConfig) Verify() error {
	if !c.IsSet() {
		return nil
	}
	if c.Start == "" {
		return fmt.Errorf("update-window.start must be defined")
	}
	if c.End == "" {
		return fmt.Errorf("update-window.end must be defined")
	}
	w, err := c.parse()
	if err != nil {
		return fmt.Errorf("update-window: %w", err)
	}
	// Writes the times as HH:MM.
	c.Start, c.End = clockText(w.StartMinute), clockText(w.EndMinute)
	return nil
}

func (c UpdateWindowConfig) parse() (UpdateWindow, error) {
	start, err := ParseClockTime(c.Start)
	if err != nil {
		return UpdateWindow{}, fmt.Errorf("start: %w", err)
	}
	end, err := ParseClockTime(c.End)
	if err != nil {
		return UpdateWindow{}, fmt.Errorf("end: %w", err)
	}
	return NewUpdateWindow(start, end, c.TimeZone)
}

func clockText(minutes int) string { return fmt.Sprintf("%02d:%02d", minutes/60, minutes%60) }

// effectiveUpdateWindow is the window in use, and whether it was set by
// hand: the update-window setting, else the installer's older window
// settings in the host's zone, else the default.
func (c *CoreConfig) effectiveUpdateWindow() (UpdateWindow, bool) {
	if c.UpdateWindow.IsSet() {
		if w, err := c.UpdateWindow.parse(); err == nil {
			return w, true
		}
	}
	u := c.Installer.Updates
	start, end := u.WindowStart, u.WindowEnd
	if start == "" {
		start = DefaultUpdateWindowStart
	}
	if end == "" {
		end = DefaultUpdateWindowEnd
	}
	s, serr := ParseClockTime(start)
	e, eerr := ParseClockTime(end)
	if serr != nil || eerr != nil {
		s, _ = ParseClockTime(DefaultUpdateWindowStart)
		e, _ = ParseClockTime(DefaultUpdateWindowEnd)
		start, end = DefaultUpdateWindowStart, DefaultUpdateWindowEnd
	}
	configured := start != DefaultUpdateWindowStart || end != DefaultUpdateWindowEnd
	return UpdateWindow{StartMinute: s, EndMinute: e, Location: time.Local}, configured
}

// EffectiveUpdateWindow returns the window in use and whether it differs
// from the default (set by update-window or the installer's older settings).
func EffectiveUpdateWindow() (UpdateWindow, bool) {
	mu.RLock()
	defer mu.RUnlock()
	return LoadedConfig.effectiveUpdateWindow()
}

// SetUpdateWindow validates, stores and persists the update window. It
// returns the validation error from NewUpdateWindow unchanged, so a caller
// can tell it from a failure to save.
func SetUpdateWindow(start, end int, zone string) (UpdateWindow, error) {
	w, err := NewUpdateWindow(start, end, zone)
	if err != nil {
		return UpdateWindow{}, err
	}
	next := UpdateWindowConfig{Start: clockText(start), End: clockText(end), TimeZone: zone}

	mu.Lock()
	defer mu.Unlock()
	if LoadedConfig.UpdateWindow == next {
		return w, nil
	}
	previous := LoadedConfig.UpdateWindow
	LoadedConfig.UpdateWindow = next
	if err := save(); err != nil {
		// Leave the in-memory config matching what is on disk.
		LoadedConfig.UpdateWindow = previous
		return UpdateWindow{}, &SaveError{Err: err}
	}
	return w, nil
}

// SaveError is a failure to write the config file.
type SaveError struct{ Err error }

func (e *SaveError) Error() string { return e.Err.Error() }
func (e *SaveError) Unwrap() error { return e.Err }
