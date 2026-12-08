package history

import (
	"context"
	"os"
	"testing"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
)

const (
	kindSample  = clientsapi.HistorySeriesKind_HISTORY_SERIES_KIND_SAMPLE
	kindCounter = clientsapi.HistorySeriesKind_HISTORY_SERIES_KIND_COUNTER
	kindState   = clientsapi.HistorySeriesKind_HISTORY_SERIES_KIND_STATE
)

func TestOpenCreatesPrivateFileAndMigrates(t *testing.T) {
	store, path := openTestStore(t, nil)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", info.Mode().Perm())
	}
	version, err := store.metaInt(context.Background(), store.db, schemaVersionKey)
	if err != nil || version != int64(len(migrations)) {
		t.Fatalf("schema version = %d, %v, want %d", version, err, len(migrations))
	}

	// Reopening an up to date database is a no-op that keeps its data.
	newSampleSeries(t, store, "dev-a", "0")
	store.Close()
	again := reopenTestStore(t, path, nil)
	rows, err := again.FindSeries(context.Background(), SeriesFilter{}, nil)
	if err != nil || len(rows) != 1 {
		t.Fatalf("after reopen: %d series, %v", len(rows), err)
	}
}

func TestOpenRefusesNewerSchema(t *testing.T) {
	store, path := openTestStore(t, nil)
	if err := setMeta(context.Background(), store.db, schemaVersionKey, int64(len(migrations)+1)); err != nil {
		t.Fatal(err)
	}
	store.Close()
	if s, err := Open(path); err == nil {
		s.Close()
		t.Fatal("Open succeeded on a database from a newer build")
	}
}

func TestEnsureSeriesDedupes(t *testing.T) {
	store, _ := openTestStore(t, nil)
	first := newSampleSeries(t, store, "dev-a", "0")

	// The same key is the same series, and it keeps the kind it was created
	// with, because its values are in that kind's table.
	again := newSeries(t, store, "dev-a", "0", "temperature", "temperature",
		clientsapi.Service_TEMPERATURE, kindState, clientsapi.Unit_UNIT_UNDEFINED)
	if again.ID != first.ID {
		t.Errorf("id = %d, want %d", again.ID, first.ID)
	}
	if again.Kind != kindSample {
		t.Errorf("kind = %v, want sample", again.Kind)
	}
	// An update without a spec has no unit and must not erase it.
	if again.Unit != clientsapi.Unit_UNIT_CELSIUS {
		t.Errorf("unit = %v, want celsius", again.Unit)
	}

	other := newSampleSeries(t, store, "dev-a", "1")
	if other.ID == first.ID {
		t.Error("a different endpoint must be a different series")
	}
}

func TestWriteReplacesSampleAtSameTime(t *testing.T) {
	store, _ := openTestStore(t, nil)
	s := newSampleSeries(t, store, "dev-a", "0")
	writeSamples(t, store, s.ID, point{baseMs, 1}, point{baseMs, 2}, point{baseMs + sec, 3})

	pts, err := store.rawPoints(context.Background(), s.ID, 0, baseMs+hourMs)
	if err != nil {
		t.Fatal(err)
	}
	want := []point{{baseMs, 2}, {baseMs + sec, 3}}
	if len(pts) != len(want) || pts[0] != want[0] || pts[1] != want[1] {
		t.Errorf("points = %v, want %v", pts, want)
	}
}

func TestWriteActionUpdateOfUnknownActionIsNoOp(t *testing.T) {
	// A final status for an action that was never recorded (or was retained
	// away) must not fail the batch it travels with.
	store, _ := openTestStore(t, nil)
	s := newSampleSeries(t, store, "dev-a", "0")
	b := &Batch{
		Samples:       []SampleRow{{s.ID, baseMs, 1}},
		ActionUpdates: []ActionUpdate{{ActionID: "nope", Status: clientsapi.ActionResponse_COMPLETE}},
	}
	if err := store.Write(context.Background(), b); err != nil {
		t.Fatalf("Write: %s", err)
	}
	pts, _ := store.rawPoints(context.Background(), s.ID, 0, baseMs+hourMs)
	if len(pts) != 1 {
		t.Errorf("points = %v", pts)
	}
}

func TestLoadSeriesSeedsLastValues(t *testing.T) {
	store, path := openTestStore(t, nil)
	sample := newSampleSeries(t, store, "dev-a", "0")
	state := newSeries(t, store, "dev-a", "0", "motion", "motion", clientsapi.Service_MOTION, kindState, clientsapi.Unit_UNIT_UNDEFINED)
	empty := newSampleSeries(t, store, "dev-b", "0")
	writeSamples(t, store, sample.ID, point{baseMs, 1}, point{baseMs + min1, 2})
	writeStates(t, store, state.ID, StateChange{baseMs, "false"}, StateChange{baseMs + min1, "true"})
	store.Close()

	again := reopenTestStore(t, path, nil)
	loaded, err := again.LoadSeries(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byID := map[int64]SeriesLast{}
	for _, s := range loaded {
		byID[s.ID] = s
	}
	if s := byID[sample.ID]; !s.Has || s.Num != 2 || s.TsMs != baseMs+min1 {
		t.Errorf("sample seed = %+v", s)
	}
	if s := byID[state.ID]; !s.Has || s.Text != "true" {
		t.Errorf("state seed = %+v", s)
	}
	if s := byID[empty.ID]; s.Has {
		t.Errorf("empty series seeded with a value: %+v", s)
	}
}

func TestRunsAndGaps(t *testing.T) {
	clock := newClock(baseMs)
	store, _ := openTestStore(t, clock)
	ctx := context.Background()

	// Three runs. A clean stop leaves the stop time at the last heartbeat; the
	// second run never stopped cleanly, so its stop is its last heartbeat.
	run1, _ := store.StartRun(ctx, clock.Now())
	store.TouchRun(ctx, run1, clock.Now().Add(10*time.Minute))
	clock.Set(baseMs + 30*min1)
	run2, _ := store.StartRun(ctx, clock.Now())
	store.TouchRun(ctx, run2, clock.Now().Add(5*time.Minute))
	clock.Set(baseMs + 100*min1)
	run3, _ := store.StartRun(ctx, clock.Now())
	_ = run3

	tests := []struct {
		name       string
		start, end int64
		want       []Gap
	}{
		{"whole span", baseMs, baseMs + 200*min1, []Gap{{baseMs + 10*min1, baseMs + 30*min1}, {baseMs + 35*min1, baseMs + 100*min1}}},
		{"inside a run", baseMs + 2*min1, baseMs + 5*min1, nil},
		{"window starting in a gap", baseMs + 20*min1, baseMs + 32*min1, []Gap{{baseMs + 10*min1, baseMs + 30*min1}}},
		{"after the last gap", baseMs + 150*min1, baseMs + 160*min1, nil},
		{"only the second gap", baseMs + 36*min1, baseMs + 50*min1, []Gap{{baseMs + 35*min1, baseMs + 100*min1}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := store.Gaps(ctx, test.start, test.end)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(test.want) {
				t.Fatalf("gaps = %v, want %v", got, test.want)
			}
			for i := range got {
				if got[i] != test.want[i] {
					t.Errorf("gap %d = %v, want %v", i, got[i], test.want[i])
				}
			}
		})
	}
}
