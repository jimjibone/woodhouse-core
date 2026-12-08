package history

import (
	"context"
	"testing"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
)

func rollupAt(t *testing.T, store *Store, clock *fakeClock, ms int64) {
	t.Helper()
	clock.Set(ms)
	if err := store.Rollup(context.Background()); err != nil {
		t.Fatalf("Rollup: %s", err)
	}
}

func TestRollupMinutesAndHours(t *testing.T) {
	clock := newClock(baseMs)
	store, _ := openTestStore(t, clock)
	s := newSampleSeries(t, store, "dev-a", "0")
	writeSamples(t, store, s.ID,
		point{baseMs, 10},
		point{baseMs + 90*sec, 20},
		point{baseMs + 210*sec, 30},
	)
	rollupAt(t, store, clock, baseMs+2*hourMs)

	// Only minutes with samples have a row; a quiet minute carries forward.
	minutes := dumpRollup(t, store, "rollup_1m")
	wantMinutes := []rollupRow{
		{ts: baseMs, mean: 10, min: 10, max: 10, last: 10, count: 1},
		{ts: baseMs + min1, mean: 15, min: 10, max: 20, last: 20, count: 1},
		{ts: baseMs + 3*min1, mean: 25, min: 20, max: 30, last: 30, count: 1},
	}
	if !rowsEqual(minutes, wantMinutes) {
		t.Errorf("minutes = %+v, want %+v", minutes, wantMinutes)
	}

	// The hour is the exact time weighted mean of the step function: 10 until
	// 90s, 20 until 210s, 30 for the rest.
	hours := dumpRollup(t, store, "rollup_1h")
	wantHour := (10*90.0 + 20*120 + 30*3390) / 3600
	if len(hours) != 1 || hours[0].ts != baseMs || !approx(hours[0].mean, wantHour) ||
		hours[0].min != 10 || hours[0].max != 30 || hours[0].last != 30 || hours[0].count != 3 {
		t.Errorf("hours = %+v, want one row at base with mean %v", hours, wantHour)
	}
}

func TestRollupOnlyClosedBuckets(t *testing.T) {
	clock := newClock(baseMs)
	store, _ := openTestStore(t, clock)
	s := newSampleSeries(t, store, "dev-a", "0")
	writeSamples(t, store, s.ID, point{baseMs + 10*sec, 1}, point{baseMs + min1 + 10*sec, 2})

	// Half way through the second minute: the second minute is still open.
	rollupAt(t, store, clock, baseMs+min1+30*sec)
	if got := dumpRollup(t, store, "rollup_1m"); len(got) != 1 || got[0].ts != baseMs {
		t.Errorf("rows = %+v, want only the closed first minute", got)
	}
	wm, _ := store.Watermark(context.Background(), TierMinute)
	if wm != baseMs+min1 {
		t.Errorf("watermark = %d, want %d", wm, baseMs+min1)
	}

	// No hour is closed yet.
	if got := dumpRollup(t, store, "rollup_1h"); len(got) != 0 {
		t.Errorf("hour rows = %+v, want none", got)
	}
}

func TestRollupCounterIncrease(t *testing.T) {
	clock := newClock(baseMs)
	store, _ := openTestStore(t, clock)
	s := newSeries(t, store, "dev-a", "0", "power_meter", "energy", clientsapi.Service_POWER_METER, kindCounter, clientsapi.Unit_UNIT_KILOWATT_HOURS)
	writeSamples(t, store, s.ID,
		point{baseMs + 10*sec, 100},
		point{baseMs + 50*sec, 130},      // +30
		point{baseMs + min1 + 10*sec, 4}, // reset: +4
		point{baseMs + min1 + 40*sec, 9}, // +5
	)
	rollupAt(t, store, clock, baseMs+2*hourMs)

	minutes := dumpRollup(t, store, "rollup_1m")
	if len(minutes) != 2 || minutes[0].increase != 30 || minutes[1].increase != 9 {
		t.Fatalf("minute increases = %+v, want 30 then 9", minutes)
	}
	hours := dumpRollup(t, store, "rollup_1h")
	if len(hours) != 1 || hours[0].increase != 39 {
		t.Errorf("hour increase = %+v, want 39", hours)
	}
}

// restartScenario is a series written in two stages with a rollup between
// them, as a core that runs, stops and runs again would. Rolling up once at the
// end from scratch is the oracle.
func TestRollupWatermarkAcrossRestart(t *testing.T) {
	early := []point{
		{baseMs + 10*sec, 10}, {baseMs + 5*min1, 20}, {baseMs + 50*min1, 30},
	}
	late := []point{
		{baseMs + hourMs + 2*min1, 40}, {baseMs + hourMs + 10*min1, 50}, {baseMs + 3*hourMs + 30*min1, 60},
	}
	end := baseMs + 4*hourMs

	clock := newClock(baseMs)
	store, path := openTestStore(t, clock)
	s := newSampleSeries(t, store, "dev-a", "0")
	writeSamples(t, store, s.ID, early...)
	rollupAt(t, store, clock, baseMs+90*min1) // Hour zero closed, hour one open.
	store.Close()

	// A new process: a fresh store on the same file, new samples, later clock.
	store = reopenTestStore(t, path, clock)
	writeSamples(t, store, s.ID, late...)
	rollupAt(t, store, clock, end)

	oracleClock := newClock(baseMs)
	oracle, _ := openTestStore(t, oracleClock)
	o := newSampleSeries(t, oracle, "dev-a", "0")
	writeSamples(t, oracle, o.ID, append(append([]point{}, early...), late...)...)
	rollupAt(t, oracle, oracleClock, end)

	for _, table := range []string{"rollup_1m", "rollup_1h"} {
		got, want := dumpRollup(t, store, table), dumpRollup(t, oracle, table)
		if !rowsEqual(got, want) {
			t.Errorf("%s after restart:\n got  %+v\n want %+v", table, got, want)
		}
		if len(got) == 0 {
			t.Errorf("%s is empty", table)
		}
	}
}

func TestRollupRerollsLateSamples(t *testing.T) {
	tests := []struct {
		name string
		// Offset of the late sample from base, and whether the store is made
		// to forget that a sample was written there, leaving only the fixed
		// re-roll window to catch it.
		at           int64
		forgetDirty  bool
		wantReRolled bool
	}{
		{"inside the re-roll window", 2*hourMs + 8*min1, true, true},
		{"older, found through the dirty marker", hourMs + 20*min1, false, true},
		{"older and unmarked is outside the window", hourMs + 20*min1, true, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clock := newClock(baseMs)
			store, _ := openTestStore(t, clock)
			s := newSampleSeries(t, store, "dev-a", "0")
			writeSamples(t, store, s.ID, point{baseMs + 10*sec, 10}, point{baseMs + 2*hourMs, 20})
			rollupAt(t, store, clock, baseMs+2*hourMs+10*min1)

			before := len(dumpRollup(t, store, "rollup_1m"))
			late := baseMs + test.at
			writeSamples(t, store, s.ID, point{late, 99})
			if test.forgetDirty {
				store.dirtyMs = 0
			}
			rollupAt(t, store, clock, baseMs+2*hourMs+11*min1)

			found := false
			for _, row := range dumpRollup(t, store, "rollup_1m") {
				if row.ts == floorTo(late, minuteMs) && row.last == 99 {
					found = true
				}
			}
			if found != test.wantReRolled {
				t.Errorf("late sample in the minute rollup = %v, want %v (rows before %d)", found, test.wantReRolled, before)
			}
			if test.wantReRolled && test.at < 2*hourMs {
				// The hour it landed in is rebuilt from the minutes too.
				hour := dumpRollup(t, store, "rollup_1h")
				ok := false
				for _, row := range hour {
					if row.ts == floorTo(late, hourMs) && row.max == 99 {
						ok = true
					}
				}
				if !ok {
					t.Errorf("hour rollup was not rebuilt: %+v", hour)
				}
			}
		})
	}
}

func TestRollupDowntimeIsNotWeighted(t *testing.T) {
	clock := newClock(baseMs)
	store, _ := openTestStore(t, clock)
	ctx := context.Background()
	s := newSampleSeries(t, store, "dev-a", "0")

	// A run from base to base+10s, then the core was down until the next run
	// at base+90s.
	run1, _ := store.StartRun(ctx, clock.Now())
	store.TouchRun(ctx, run1, clock.Now().Add(10*time.Second))
	clock.Set(baseMs + 90*sec)
	store.StartRun(ctx, clock.Now())
	writeSamples(t, store, s.ID, point{baseMs - min1, 10}, point{baseMs + 90*sec, 20})

	rollupAt(t, store, clock, baseMs+3*min1)
	rows := dumpRollup(t, store, "rollup_1m")
	if len(rows) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	// The minute from base+60s: the carried 10 is not known to have held
	// through the downtime up to 90s, so it counts for nothing.
	if !approx(rows[1].mean, 20) || rows[1].min != 20 {
		t.Errorf("row = %+v, want mean 20 min 20", rows[1])
	}
}
