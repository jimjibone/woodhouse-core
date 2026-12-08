package history

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-api/values"
)

// baseMs is the start of an hour, the origin of the test timelines. It is hour
// aligned so minute and hour buckets line up with offsets from it.
var baseMs = floorTo(1_700_000_000_000, hourMs)

const (
	sec  = int64(1000)
	min1 = minuteMs
)

// fakeClock is a settable clock in milliseconds.
type fakeClock struct{ ms atomic.Int64 }

func newClock(ms int64) *fakeClock {
	c := &fakeClock{}
	c.ms.Store(ms)
	return c
}

func (c *fakeClock) Now() time.Time { return time.UnixMilli(c.ms.Load()) }
func (c *fakeClock) Set(ms int64)   { c.ms.Store(ms) }
func (c *fakeClock) Add(ms int64)   { c.ms.Add(ms) }
func (c *fakeClock) Millis() int64  { return c.ms.Load() }

// openTestStore opens a store in a temporary directory. The path is returned
// so a test can reopen the same file.
func openTestStore(t *testing.T, clock *fakeClock) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), FileName)
	return reopenTestStore(t, path, clock), path
}

func reopenTestStore(t *testing.T, path string, clock *fakeClock) *Store {
	t.Helper()
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %s", err)
	}
	if clock != nil {
		store.now = clock.Now
	}
	t.Cleanup(func() { store.Close() })
	return store
}

// newSeries creates a series and returns its row.
func newSeries(t *testing.T, store *Store, device, endpoint, service, attribute string, typ clientsapi.Service_ServiceType, kind clientsapi.HistorySeriesKind, unit clientsapi.Unit) SeriesRow {
	t.Helper()
	row, err := store.EnsureSeries(SeriesRow{
		DeviceID: device, EndpointID: endpoint, ServiceID: service, AttributeID: attribute,
		ServiceType: typ, Kind: kind, Unit: unit,
	})
	if err != nil {
		t.Fatalf("EnsureSeries: %s", err)
	}
	return row
}

// newSampleSeries creates a temperature sample series on a device's endpoint.
func newSampleSeries(t *testing.T, store *Store, device, endpoint string) SeriesRow {
	t.Helper()
	return newSeries(t, store, device, endpoint, "temperature", "temperature",
		clientsapi.Service_TEMPERATURE, clientsapi.HistorySeriesKind_HISTORY_SERIES_KIND_SAMPLE, clientsapi.Unit_UNIT_CELSIUS)
}

func writeSamples(t *testing.T, store *Store, id int64, pts ...point) {
	t.Helper()
	b := &Batch{}
	for _, p := range pts {
		b.Samples = append(b.Samples, SampleRow{SeriesID: id, TsMs: p.ts, Value: p.v})
	}
	if err := store.Write(context.Background(), b); err != nil {
		t.Fatalf("Write: %s", err)
	}
}

func writeStates(t *testing.T, store *Store, id int64, changes ...StateChange) {
	t.Helper()
	b := &Batch{}
	for _, c := range changes {
		b.States = append(b.States, StateRow{SeriesID: id, TsMs: c.TsMs, Value: c.Value})
	}
	if err := store.Write(context.Background(), b); err != nil {
		t.Fatalf("Write: %s", err)
	}
}

// dumpRollup reads every row of a rollup table, ordered.
func dumpRollup(t *testing.T, store *Store, table string) []rollupRow {
	t.Helper()
	rows, err := store.db.Query(`SELECT series_id, ts_ms, mean, min, max, last, increase, count FROM ` + table + ` ORDER BY series_id, ts_ms`)
	if err != nil {
		t.Fatalf("dump %s: %s", table, err)
	}
	defer rows.Close()
	var out []rollupRow
	for rows.Next() {
		var id int64
		var r rollupRow
		if err := rows.Scan(&id, &r.ts, &r.mean, &r.min, &r.max, &r.last, &r.increase, &r.count); err != nil {
			t.Fatalf("dump %s: %s", table, err)
		}
		out = append(out, r)
	}
	return out
}

func approx(a, b float64) bool {
	d := a - b
	if d < 0 {
		d = -d
	}
	return d < 1e-9
}

func rowsEqual(a, b []rollupRow) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.ts != y.ts || x.count != y.count || !approx(x.mean, y.mean) || !approx(x.min, y.min) ||
			!approx(x.max, y.max) || !approx(x.last, y.last) || !approx(x.increase, y.increase) {
			return false
		}
	}
	return true
}

func floatAttr(id string, v float64, at int64) *clientsapi.Attribute {
	return &clientsapi.Attribute{
		Id:    id,
		Spec:  &clientsapi.Spec{Kind: &clientsapi.Spec_Float{Float: &clientsapi.FloatSpec{Unit: clientsapi.Unit_UNIT_CELSIUS}}},
		Value: values.Float(v),
		Time:  values.TimeToPb(time.UnixMilli(at)),
	}
}

func boolAttr(id string, v bool, at int64) *clientsapi.Attribute {
	return &clientsapi.Attribute{
		Id:    id,
		Spec:  &clientsapi.Spec{Kind: &clientsapi.Spec_Bool{Bool: &clientsapi.BoolSpec{}}},
		Value: values.Bool(v),
		Time:  values.TimeToPb(time.UnixMilli(at)),
	}
}

// deviceUpdate builds an update of one endpoint holding one service.
func deviceUpdate(device, endpoint string, typ clientsapi.Service_ServiceType, serviceID string, attrs ...*clientsapi.Attribute) *clientsapi.Device {
	return &clientsapi.Device{
		Id: device,
		Endpoints: []*clientsapi.Endpoint{{
			Id:       endpoint,
			Services: []*clientsapi.Service{{Id: serviceID, Typ: typ, Attrs: attrs}},
		}},
	}
}
