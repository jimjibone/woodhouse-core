package history

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-api/values"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/core"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const dayMs = 24 * hourMs

func newTestService(t *testing.T, clock *fakeClock, zones Zones) (*Service, *Store) {
	t.Helper()
	store, _ := openTestStore(t, clock)
	service := NewService(store, zones, DefaultRetention)
	service.now = clock.Now
	return service, store
}

func selectDevice(ids ...string) []*clientsapi.HistorySelector {
	return []*clientsapi.HistorySelector{{DeviceIds: ids}}
}

func querySeries(t *testing.T, service *Service, req *clientsapi.QuerySeriesRequest) *clientsapi.QuerySeriesResponse {
	t.Helper()
	res, err := service.QuerySeries(context.Background(), req)
	if err != nil {
		t.Fatalf("QuerySeries: %s", err)
	}
	return res
}

func wantCode(t *testing.T, err error, code codes.Code) {
	t.Helper()
	if status.Code(err) != code {
		t.Errorf("error = %v, want code %v", err, code)
	}
}

func TestQuerySeriesTierSelection(t *testing.T) {
	now := baseMs + 500*dayMs
	tests := []struct {
		name      string
		span      int64
		ago       int64 // Start, before now.
		maxPoints uint32
		want      clientsapi.HistoryResolution
	}{
		{"an hour is raw", hourMs, hourMs, 0, clientsapi.HistoryResolution_HISTORY_RESOLUTION_RAW},
		{"a day is minutes", dayMs, dayMs, 0, clientsapi.HistoryResolution_HISTORY_RESOLUTION_MINUTE},
		{"a week is minutes", 7 * dayMs, 7 * dayMs, 0, clientsapi.HistoryResolution_HISTORY_RESOLUTION_MINUTE},
		{"90 days is hours", 90 * dayMs, 90 * dayMs, 0, clientsapi.HistoryResolution_HISTORY_RESOLUTION_HOUR},
		{"a year is hours", 365 * dayMs, 365 * dayMs, 0, clientsapi.HistoryResolution_HISTORY_RESOLUTION_HOUR},
		{"30 days with many points is minutes", 30 * dayMs, 30 * dayMs, 10000, clientsapi.HistoryResolution_HISTORY_RESOLUTION_MINUTE},
		{"fine resolution past raw retention falls back to minutes", 2 * hourMs, 40 * dayMs, 10000, clientsapi.HistoryResolution_HISTORY_RESOLUTION_MINUTE},
		{"fine resolution past minute retention falls back to hours", 2 * hourMs, 400 * dayMs, 10000, clientsapi.HistoryResolution_HISTORY_RESOLUTION_HOUR},
		{"raw reaches back exactly to its retention", 2 * hourMs, 30 * dayMs, 10000, clientsapi.HistoryResolution_HISTORY_RESOLUTION_RAW},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clock := newClock(now)
			service, store := newTestService(t, clock, nil)
			s := newSampleSeries(t, store, "dev-a", "0")
			writeSamples(t, store, s.ID, point{now - test.ago + sec, 1})

			res := querySeries(t, service, &clientsapi.QuerySeriesRequest{
				Selectors: selectDevice("dev-a"), StartMs: now - test.ago, EndMs: now - test.ago + test.span, MaxPoints: test.maxPoints,
			})
			if res.GetResolution() != test.want {
				t.Errorf("resolution = %v, want %v", res.GetResolution(), test.want)
			}
		})
	}
}

func TestQuerySeriesRawAggregatesToMaxPoints(t *testing.T) {
	clock := newClock(baseMs + hourMs)
	service, store := newTestService(t, clock, nil)
	s := newSampleSeries(t, store, "dev-a", "0")
	var pts []point
	for i := 0; i < 360; i++ {
		pts = append(pts, point{baseMs + int64(i)*10*sec, float64(i)})
	}
	writeSamples(t, store, s.ID, pts...)

	tests := []struct {
		name      string
		maxPoints uint32
		wantRaw   bool
	}{
		{"fits, returned as they are", 1000, true},
		{"just fits", 361, true},
		// Buckets round up to a standard step: 3600s/198 -> 30s.
		{"too many, bucketed", 200, false},
		// 3600s/128 -> 30s as well, the largest raw step under a minute.
		{"bucketed just under a minute", 130, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			res := querySeries(t, service, &clientsapi.QuerySeriesRequest{
				Selectors: selectDevice("dev-a"), StartMs: baseMs, EndMs: baseMs + hourMs, MaxPoints: test.maxPoints,
			})
			if res.GetResolution() != clientsapi.HistoryResolution_HISTORY_RESOLUTION_RAW {
				t.Fatalf("resolution = %v, want raw", res.GetResolution())
			}
			n := res.GetSeries()[0].GetNumeric()
			if len(n.GetTsMs()) > int(test.maxPoints) {
				t.Errorf("%d points, more than max_points %d", len(n.GetTsMs()), test.maxPoints)
			}
			if test.wantRaw != (n.GetBucketMs() == 0) {
				t.Errorf("bucket_ms = %d, want zero only for raw samples", n.GetBucketMs())
			}
			if !test.wantRaw && n.GetBucketMs() != 30*sec {
				t.Errorf("bucket_ms = %d, want 30s", n.GetBucketMs())
			}
			if test.wantRaw {
				if len(n.GetTsMs()) != 360 {
					t.Errorf("%d points, want all 360", len(n.GetTsMs()))
				}
				if n.GetMean()[5] != 5 || n.GetMin()[5] != 5 || n.GetMax()[5] != 5 || n.GetLast()[5] != 5 {
					t.Error("a raw point's mean, min, max and last must all be the sample value")
				}
				return
			}
			var prev int64 = -1
			for i, ts := range n.GetTsMs() {
				if ts <= prev {
					t.Errorf("timestamps not ascending at %d", i)
				}
				prev = ts
				if n.GetMin()[i] > n.GetMean()[i] || n.GetMean()[i] > n.GetMax()[i] {
					t.Errorf("point %d: min %v mean %v max %v out of order", i, n.GetMin()[i], n.GetMean()[i], n.GetMax()[i])
				}
			}
			if last := n.GetLast()[len(n.GetLast())-1]; last != 359 {
				t.Errorf("last point's last = %v, want 359", last)
			}
		})
	}
}

func TestQuerySeriesCarriedInPointAndGaps(t *testing.T) {
	type sample struct {
		at int64
		v  float64
	}
	tests := []struct {
		name    string
		samples []sample
		// Runs as start and stop offsets from base. The last is still going.
		runs      [][2]int64
		wantTs    []int64
		wantMean  []float64
		wantGaps  []Gap
		queryFrom int64
	}{
		{
			name:     "value before the range is the first point at the range start",
			samples:  []sample{{-10 * min1, 5}, {5 * min1, 8}},
			wantTs:   []int64{0, 5 * min1},
			wantMean: []float64{5, 8},
		},
		{
			name:    "nothing before and nothing in range is empty",
			samples: []sample{{20 * min1, 8}},
		},
		{
			name:     "only a carried value is a single point",
			samples:  []sample{{-10 * min1, 5}},
			wantTs:   []int64{0},
			wantMean: []float64{5},
		},
		{
			name:     "a sample exactly at the start is not duplicated by the carried value",
			samples:  []sample{{-min1, 1}, {0, 2}, {min1, 3}},
			wantTs:   []int64{0, min1},
			wantMean: []float64{2, 3},
		},
		{
			name:     "a value is carried across core downtime",
			samples:  []sample{{-55 * min1, 5}, {5 * min1, 8}},
			runs:     [][2]int64{{-60 * min1, -50 * min1}, {-20 * min1, 0}},
			wantTs:   []int64{0, 5 * min1},
			wantMean: []float64{5, 8},
			wantGaps: nil, // The downtime ended before the range.
		},
		{
			name:     "downtime inside the range is reported and the carried value kept",
			samples:  []sample{{-10 * min1, 5}, {9 * min1, 8}},
			runs:     [][2]int64{{-60 * min1, 3 * min1}, {6 * min1, 0}},
			wantTs:   []int64{0, 9 * min1},
			wantMean: []float64{5, 8},
			wantGaps: []Gap{{baseMs + 3*min1, baseMs + 6*min1}},
		},
		{
			name:     "downtime across the start keeps the carried value and is clipped",
			samples:  []sample{{-10 * min1, 5}, {9 * min1, 8}},
			runs:     [][2]int64{{-60 * min1, -5 * min1}, {3 * min1, 0}},
			wantTs:   []int64{0, 9 * min1},
			wantMean: []float64{5, 8},
			wantGaps: []Gap{{baseMs - 5*min1, baseMs + 3*min1}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clock := newClock(baseMs - 2*hourMs)
			service, store := newTestService(t, clock, nil)
			ctx := context.Background()
			s := newSampleSeries(t, store, "dev-a", "0")
			for _, sm := range test.samples {
				writeSamples(t, store, s.ID, point{baseMs + sm.at, sm.v})
			}
			for i, run := range test.runs {
				clock.Set(baseMs + run[0])
				id, _ := store.StartRun(ctx, clock.Now())
				if i < len(test.runs)-1 {
					store.TouchRun(ctx, id, time.UnixMilli(baseMs+run[1]))
				}
			}
			clock.Set(baseMs + hourMs)

			res := querySeries(t, service, &clientsapi.QuerySeriesRequest{Selectors: selectDevice("dev-a"), StartMs: baseMs, EndMs: baseMs + 10*min1})
			n := res.GetSeries()[0].GetNumeric()
			if len(n.GetTsMs()) != len(test.wantTs) {
				t.Fatalf("points = %v / %v, want ts %v", n.GetTsMs(), n.GetMean(), test.wantTs)
			}
			for i := range test.wantTs {
				if n.GetTsMs()[i] != baseMs+test.wantTs[i] || n.GetMean()[i] != test.wantMean[i] {
					t.Errorf("point %d = (%d, %v), want (%d, %v)", i, n.GetTsMs()[i], n.GetMean()[i], baseMs+test.wantTs[i], test.wantMean[i])
				}
			}
			var gaps []Gap
			for _, g := range res.GetGaps() {
				gaps = append(gaps, Gap{g.GetStartMs(), g.GetEndMs()})
			}
			if len(gaps) != len(test.wantGaps) {
				t.Fatalf("gaps = %v, want %v", gaps, test.wantGaps)
			}
			for i := range gaps {
				// Reported within the range.
				want := Gap{max(test.wantGaps[i].StartMs, baseMs), min(test.wantGaps[i].EndMs, baseMs+10*min1)}
				if gaps[i] != want {
					t.Errorf("gap %d = %v, want %v", i, gaps[i], want)
				}
			}
		})
	}
}

func TestQuerySeriesStates(t *testing.T) {
	clock := newClock(baseMs + hourMs)
	service, store := newTestService(t, clock, nil)
	s := newSeries(t, store, "dev-a", "0", "motion", "motion", clientsapi.Service_MOTION, kindState, clientsapi.Unit_UNIT_UNDEFINED)
	writeStates(t, store, s.ID,
		StateChange{baseMs - 10*min1, "false"},
		StateChange{baseMs + 2*min1, "true"},
		StateChange{baseMs + 4*min1, "false"},
		StateChange{baseMs + 30*min1, "true"},
	)

	res := querySeries(t, service, &clientsapi.QuerySeriesRequest{Selectors: selectDevice("dev-a"), StartMs: baseMs, EndMs: baseMs + 10*min1})
	got := res.GetSeries()[0]
	if got.GetNumeric() != nil || got.GetInfo().GetKind() != kindState {
		t.Fatalf("series = %v", got)
	}
	st := got.GetStates()
	wantTs := []int64{baseMs, baseMs + 2*min1, baseMs + 4*min1}
	wantValues := []string{"false", "true", "false"}
	if fmt.Sprint(st.GetTsMs()) != fmt.Sprint(wantTs) || fmt.Sprint(st.GetValues()) != fmt.Sprint(wantValues) {
		t.Errorf("states = %v %v, want %v %v", st.GetTsMs(), st.GetValues(), wantTs, wantValues)
	}
}

func TestQuerySeriesCounterReportsIncrease(t *testing.T) {
	clock := newClock(baseMs + hourMs)
	service, store := newTestService(t, clock, nil)
	s := newSeries(t, store, "dev-a", "0", "power_meter", "energy", clientsapi.Service_POWER_METER, kindCounter, clientsapi.Unit_UNIT_KILOWATT_HOURS)
	writeSamples(t, store, s.ID, point{baseMs - min1, 100}, point{baseMs + min1, 103}, point{baseMs + 2*min1, 2})

	res := querySeries(t, service, &clientsapi.QuerySeriesRequest{Selectors: selectDevice("dev-a"), StartMs: baseMs, EndMs: baseMs + 10*min1})
	n := res.GetSeries()[0].GetNumeric()
	// The carried value, then +3, then a reset to 2 which counts as +2.
	if fmt.Sprint(n.GetIncrease()) != "[0 3 2]" {
		t.Errorf("increase = %v, want [0 3 2]", n.GetIncrease())
	}

	// A sample series has no increase column.
	other := newSampleSeries(t, store, "dev-b", "0")
	writeSamples(t, store, other.ID, point{baseMs + min1, 1})
	res = querySeries(t, service, &clientsapi.QuerySeriesRequest{Selectors: selectDevice("dev-b"), StartMs: baseMs, EndMs: baseMs + 10*min1})
	if got := res.GetSeries()[0].GetNumeric().GetIncrease(); len(got) != 0 {
		t.Errorf("sample series increase = %v, want none", got)
	}
}

func TestQuerySeriesFromRollupsIncludesUnrolledTail(t *testing.T) {
	clock := newClock(baseMs)
	service, store := newTestService(t, clock, nil)
	s := newSampleSeries(t, store, "dev-a", "0")
	var pts []point
	for i := int64(0); i < 180; i++ { // A sample a minute for three hours.
		pts = append(pts, point{baseMs + i*min1 + 5*sec, float64(i)})
	}
	writeSamples(t, store, s.ID, pts...)
	rollupAt(t, store, clock, baseMs+3*hourMs)

	// More arrives after the rollup ran, so it is only in the raw samples.
	writeSamples(t, store, s.ID, point{baseMs + 3*hourMs + 20*sec, 500})
	clock.Set(baseMs + 3*hourMs + 30*sec)

	tests := []struct {
		name       string
		maxPoints  uint32
		start, end int64
		want       clientsapi.HistoryResolution
	}{
		{"minutes", 100, baseMs, baseMs + 3*hourMs + min1, clientsapi.HistoryResolution_HISTORY_RESOLUTION_MINUTE},
		{"hours", 2, baseMs, baseMs + 3*hourMs + min1, clientsapi.HistoryResolution_HISTORY_RESOLUTION_HOUR},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			res := querySeries(t, service, &clientsapi.QuerySeriesRequest{
				Selectors: selectDevice("dev-a"), StartMs: test.start, EndMs: test.end, MaxPoints: test.maxPoints,
			})
			if res.GetResolution() != test.want {
				t.Fatalf("resolution = %v, want %v", res.GetResolution(), test.want)
			}
			n := res.GetSeries()[0].GetNumeric()
			if len(n.GetTsMs()) == 0 || len(n.GetTsMs()) > int(test.maxPoints)+1 {
				t.Fatalf("%d points for max_points %d", len(n.GetTsMs()), test.maxPoints)
			}
			if got := n.GetLast()[len(n.GetLast())-1]; got != 500 {
				t.Errorf("newest point's last = %v, want the unrolled sample 500", got)
			}
			if got := n.GetMax()[len(n.GetMax())-1]; got != 500 {
				t.Errorf("newest point's max = %v, want 500", got)
			}
		})
	}
}

// A live chart's start moves on every refresh. Aggregated points must not
// move with it: the same samples give the same buckets whatever the start.
func TestQuerySeriesBucketsStableAsStartMoves(t *testing.T) {
	clock := newClock(baseMs + 2*hourMs)
	service, store := newTestService(t, clock, nil)
	s := newSampleSeries(t, store, "dev-a", "0")
	var pts []point
	for i := 0; i < 3600; i++ { // One a second, varying.
		pts = append(pts, point{baseMs + int64(i)*sec, float64(i % 37)})
	}
	writeSamples(t, store, s.ID, pts...)

	byTs := func(start int64) map[int64]float64 {
		res := querySeries(t, service, &clientsapi.QuerySeriesRequest{
			Selectors: selectDevice("dev-a"), StartMs: start, EndMs: start + hourMs, MaxPoints: 500,
		})
		n := res.GetSeries()[0].GetNumeric()
		out := map[int64]float64{}
		// Skip the carried-in point and the partial first bucket.
		for i := 2; i < len(n.GetTsMs()); i++ {
			out[n.GetTsMs()[i]] = n.GetMean()[i]
		}
		return out
	}
	a := byTs(baseMs + 1234)
	b := byTs(baseMs + 5678) // As if refreshed a few seconds later.
	shared := 0
	for ts, v := range a {
		if w, ok := b[ts]; ok {
			shared++
			if v != w {
				t.Errorf("bucket %d: mean %v then %v after the start moved", ts, v, w)
			}
		}
	}
	if shared < 350 { // 10s buckets: about 360 an hour.
		t.Errorf("only %d buckets shared between the two queries, want them aligned", shared)
	}
}

func TestQuerySeriesHoursMatchTheSteps(t *testing.T) {
	// A year-long style query: one point per hour from the hour rollup, whose
	// mean is the time weighted mean of the step function.
	clock := newClock(baseMs)
	service, store := newTestService(t, clock, nil)
	s := newSampleSeries(t, store, "dev-a", "0")
	writeSamples(t, store, s.ID, point{baseMs, 10}, point{baseMs + 30*min1, 20})
	rollupAt(t, store, clock, baseMs+3*hourMs)

	res := querySeries(t, service, &clientsapi.QuerySeriesRequest{
		Selectors: selectDevice("dev-a"), StartMs: baseMs, EndMs: baseMs + 3*hourMs, MaxPoints: 5, // An hour a point (two kept back).
	})
	if res.GetResolution() != clientsapi.HistoryResolution_HISTORY_RESOLUTION_HOUR {
		t.Fatalf("resolution = %v", res.GetResolution())
	}
	n := res.GetSeries()[0].GetNumeric()
	if len(n.GetTsMs()) != 1 || n.GetTsMs()[0] != baseMs || !approx(n.GetMean()[0], 15) || n.GetMin()[0] != 10 || n.GetMax()[0] != 20 {
		t.Errorf("hours = %v mean %v min %v max %v, want one hour with mean 15", n.GetTsMs(), n.GetMean(), n.GetMin(), n.GetMax())
	}
}

func TestQuerySeriesValidation(t *testing.T) {
	clock := newClock(baseMs + hourMs)
	service, store := newTestService(t, clock, nil)
	for i := 0; i < maxQuerySeries+1; i++ {
		newSampleSeries(t, store, fmt.Sprintf("dev-%03d", i), "0")
	}
	ctx := context.Background()

	tests := []struct {
		name string
		req  *clientsapi.QuerySeriesRequest
		want codes.Code
	}{
		{"no start", &clientsapi.QuerySeriesRequest{Selectors: selectDevice("dev-000")}, codes.InvalidArgument},
		{"end before start", &clientsapi.QuerySeriesRequest{Selectors: selectDevice("dev-000"), StartMs: baseMs, EndMs: baseMs - 1}, codes.InvalidArgument},
		{"end equals start", &clientsapi.QuerySeriesRequest{Selectors: selectDevice("dev-000"), StartMs: baseMs, EndMs: baseMs}, codes.InvalidArgument},
		{"endpoint without device", &clientsapi.QuerySeriesRequest{Selectors: []*clientsapi.HistorySelector{{EndpointId: "0"}}, StartMs: baseMs}, codes.InvalidArgument},
		{"endpoint with two devices", &clientsapi.QuerySeriesRequest{Selectors: []*clientsapi.HistorySelector{{EndpointId: "0", DeviceIds: []string{"a", "b"}}}, StartMs: baseMs}, codes.InvalidArgument},
		{"zone without zones", &clientsapi.QuerySeriesRequest{Selectors: []*clientsapi.HistorySelector{{ZoneId: "z"}}, StartMs: baseMs}, codes.FailedPrecondition},
		{"everything is too much", &clientsapi.QuerySeriesRequest{StartMs: baseMs}, codes.InvalidArgument},
		{"one device is fine", &clientsapi.QuerySeriesRequest{Selectors: selectDevice("dev-000"), StartMs: baseMs}, codes.OK},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := service.QuerySeries(ctx, test.req)
			wantCode(t, err, test.want)
		})
	}
}

func TestListSeries(t *testing.T) {
	clock := newClock(baseMs + hourMs)
	service, store := newTestService(t, clock, nil)
	temp := newSampleSeries(t, store, "dev-a", "0")
	hum := newSeries(t, store, "dev-a", "1", "humidity", "humidity", clientsapi.Service_HUMIDITY, kindSample, clientsapi.Unit_UNIT_PERCENTAGE)
	motion := newSeries(t, store, "dev-b", "0", "motion", "motion", clientsapi.Service_MOTION, kindState, clientsapi.Unit_UNIT_UNDEFINED)
	writeSamples(t, store, temp.ID, point{baseMs, 1}, point{baseMs + min1, 2})
	writeSamples(t, store, hum.ID, point{baseMs + 5*min1, 40})
	writeStates(t, store, motion.ID, StateChange{baseMs + 2*min1, "true"})
	rollupAt(t, store, clock, baseMs+3*hourMs)

	tests := []struct {
		name string
		sel  *clientsapi.HistorySelector
		want []string // "device/endpoint/attribute"
	}{
		{"empty selector is everything", &clientsapi.HistorySelector{}, []string{"dev-a/0/temperature", "dev-a/1/humidity", "dev-b/0/motion"}},
		{"by device", &clientsapi.HistorySelector{DeviceIds: []string{"dev-b"}}, []string{"dev-b/0/motion"}},
		{"by device and endpoint", &clientsapi.HistorySelector{DeviceIds: []string{"dev-a"}, EndpointId: "1"}, []string{"dev-a/1/humidity"}},
		{"by service type", &clientsapi.HistorySelector{ServiceTypes: []clientsapi.Service_ServiceType{clientsapi.Service_TEMPERATURE, clientsapi.Service_MOTION}}, []string{"dev-a/0/temperature", "dev-b/0/motion"}},
		{"by service id", &clientsapi.HistorySelector{ServiceIds: []string{"humidity"}}, []string{"dev-a/1/humidity"}},
		{"by attribute id", &clientsapi.HistorySelector{Ids: []string{"motion", "humidity"}}, []string{"dev-a/1/humidity", "dev-b/0/motion"}},
		{"fields are anded", &clientsapi.HistorySelector{DeviceIds: []string{"dev-a"}, ServiceTypes: []clientsapi.Service_ServiceType{clientsapi.Service_MOTION}}, nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			res, err := service.ListSeries(context.Background(), &clientsapi.ListSeriesRequest{Selector: test.sel})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, s := range res.GetSeries() {
				k := s.GetKey()
				got = append(got, k.GetDeviceId()+"/"+k.GetEndpointId()+"/"+k.GetAttributeId())
			}
			if fmt.Sprint(got) != fmt.Sprint(test.want) {
				t.Errorf("series = %v, want %v", got, test.want)
			}
		})
	}

	// Span and unit.
	res, _ := service.ListSeries(context.Background(), &clientsapi.ListSeriesRequest{Selector: &clientsapi.HistorySelector{DeviceIds: []string{"dev-a"}, EndpointId: "0"}})
	info := res.GetSeries()[0]
	if info.GetFirstMs() != baseMs || info.GetLastMs() != baseMs+min1 || info.GetUnit() != clientsapi.Unit_UNIT_CELSIUS ||
		info.GetKind() != kindSample || info.GetServiceType() != clientsapi.Service_TEMPERATURE {
		t.Errorf("info = %v", info)
	}
}

func TestRetain(t *testing.T) {
	now := baseMs + 400*dayMs
	clock := newClock(now)
	store, _ := openTestStore(t, clock)
	ctx := context.Background()

	sample := newSampleSeries(t, store, "dev-a", "0")
	quiet := newSampleSeries(t, store, "dev-b", "0")
	state := newSeries(t, store, "dev-a", "0", "motion", "motion", clientsapi.Service_MOTION, kindState, clientsapi.Unit_UNIT_UNDEFINED)
	writeSamples(t, store, sample.ID, point{now - 40*dayMs, 1}, point{now - 31*dayMs, 2}, point{now - 29*dayMs, 3}, point{now - dayMs, 4})
	// Nothing new for a year: its one sample is still the series' value.
	writeSamples(t, store, quiet.ID, point{now - 200*dayMs, 7})
	writeStates(t, store, state.ID, StateChange{now - 300*dayMs, "true"})

	b := &Batch{}
	for i := 0; i < 5; i++ {
		b.Events = append(b.Events, EventRow{TsMs: now - int64(i)*100*dayMs, DeviceID: "dev-a", EndpointID: "0", ServiceID: "button", EventID: "press"})
		b.Actions = append(b.Actions, ActionRow{TsMs: now - int64(i)*100*dayMs, ActionID: fmt.Sprint("act-", i), DeviceID: "dev-a", EndpointID: "0", ServiceID: "on_off", Kind: actionKindWrite})
	}
	if err := store.Write(ctx, b); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"rollup_1m", "rollup_1h"} {
		for _, age := range []int64{500, 100} {
			if _, err := store.db.Exec(`INSERT INTO `+table+` VALUES (?, ?, 1, 1, 1, 1, 0, 1)`, sample.ID, now-age*dayMs); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := store.Retain(ctx, DefaultRetention); err != nil {
		t.Fatal(err)
	}

	count := func(query string, args ...any) int {
		var n int
		if err := store.db.QueryRow(query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if got := allSamples(t, store, sample); len(got) != 2 || got[0].v != 3 || got[1].v != 4 {
		t.Errorf("raw samples = %v, want the two newer than 30 days", got)
	}
	if got := allSamples(t, store, quiet); len(got) != 1 {
		t.Errorf("a series' newest sample was retained away: %v", got)
	}
	if n := count(`SELECT COUNT(*) FROM states`); n != 1 {
		t.Errorf("states = %d, want 1: kept forever by default", n)
	}
	if n := count(`SELECT COUNT(*) FROM rollup_1m`); n != 1 {
		t.Errorf("rollup_1m rows = %d, want 1 (the year old one goes)", n)
	}
	if n := count(`SELECT COUNT(*) FROM rollup_1h`); n != 2 {
		t.Errorf("rollup_1h rows = %d, want 2: kept forever by default", n)
	}
	// 0, 100, 200, 300 days old stay; 400 days old goes.
	if n := count(`SELECT COUNT(*) FROM events`); n != 4 {
		t.Errorf("events = %d, want 4", n)
	}
	if n := count(`SELECT COUNT(*) FROM actions`); n != 4 {
		t.Errorf("actions = %d, want 4", n)
	}

	// Zero keeps forever, and retention can be tightened later.
	if err := store.Retain(ctx, Retention{Events: 150 * 24 * time.Hour, States: 100 * 24 * time.Hour}); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT COUNT(*) FROM events`); n != 2 {
		t.Errorf("events after tightening = %d, want 2", n)
	}
	if n := count(`SELECT COUNT(*) FROM actions`); n != 4 {
		t.Errorf("actions with zero retention = %d, want 4", n)
	}
	// The only state is the series' value, so it stays however old.
	if n := count(`SELECT COUNT(*) FROM states`); n != 1 {
		t.Errorf("states after tightening = %d, want the newest kept", n)
	}
}

func TestRetainDeletesInBatches(t *testing.T) {
	now := baseMs + 400*dayMs
	clock := newClock(now)
	store, _ := openTestStore(t, clock)
	s := newSampleSeries(t, store, "dev-a", "0")
	var pts []point
	n := retainBatch*2 + 10
	for i := 0; i < n; i++ {
		pts = append(pts, point{now - 100*dayMs + int64(i), float64(i)})
	}
	pts = append(pts, point{now, 1})
	writeSamples(t, store, s.ID, pts...)

	if err := store.Retain(context.Background(), DefaultRetention); err != nil {
		t.Fatal(err)
	}
	if got := allSamples(t, store, s); len(got) != 1 {
		t.Errorf("%d samples left, want 1", len(got))
	}
}

// insertEvents writes events for a device, one per second from at.
func insertEvents(t *testing.T, store *Store, device, endpoint, event string, typ clientsapi.Service_ServiceType, at int64, count int) {
	t.Helper()
	b := &Batch{}
	for i := 0; i < count; i++ {
		fields, _ := proto.Marshal(&clientsapi.Event{Fields: []*clientsapi.FieldValue{values.Field("n", values.Int(int64(i)))}})
		b.Events = append(b.Events, EventRow{TsMs: at + int64(i)*sec, DeviceID: device, EndpointID: endpoint, ServiceID: "svc", ServiceType: typ, EventID: event, Fields: fields})
	}
	if err := store.Write(context.Background(), b); err != nil {
		t.Fatal(err)
	}
}

func TestQueryEventsPagination(t *testing.T) {
	clock := newClock(baseMs + hourMs)
	service, store := newTestService(t, clock, nil)
	insertEvents(t, store, "dev-a", "0", "press", clientsapi.Service_BUTTON, baseMs, 25)
	// Events sharing a time must neither be skipped nor repeated between pages.
	b := &Batch{}
	for i := 0; i < 6; i++ {
		b.Events = append(b.Events, EventRow{TsMs: baseMs + 100*sec, DeviceID: "dev-b", EndpointID: "0", ServiceID: "svc", ServiceType: clientsapi.Service_MOTION, EventID: "detected"})
	}
	if err := store.Write(context.Background(), b); err != nil {
		t.Fatal(err)
	}

	collect := func(sel *clientsapi.HistorySelector, limit uint32, start, end int64) (events []*clientsapi.HistoryEvent, pages int) {
		token := ""
		for {
			res, err := service.QueryEvents(context.Background(), &clientsapi.QueryEventsRequest{Selector: sel, StartMs: start, EndMs: end, Limit: limit, PageToken: token})
			if err != nil {
				t.Fatal(err)
			}
			pages++
			events = append(events, res.GetEvents()...)
			if res.GetNextPageToken() == "" {
				return
			}
			if len(res.GetEvents()) != int(limit) {
				t.Fatalf("page %d has %d events with a next token, want %d", pages, len(res.GetEvents()), limit)
			}
			token = res.GetNextPageToken()
			if pages > 100 {
				t.Fatal("paging does not end")
			}
		}
	}

	t.Run("all pages newest first without repeats", func(t *testing.T) {
		got, pages := collect(&clientsapi.HistorySelector{}, 10, 0, 0)
		if len(got) != 31 || pages != 4 {
			t.Fatalf("%d events in %d pages, want 31 in 4", len(got), pages)
		}
		for i := 1; i < len(got); i++ {
			if got[i].GetTsMs() > got[i-1].GetTsMs() {
				t.Fatalf("event %d is newer than event %d", i, i-1)
			}
		}
	})
	t.Run("a page that ends exactly at the end has no token", func(t *testing.T) {
		res, err := service.QueryEvents(context.Background(), &clientsapi.QueryEventsRequest{Selector: &clientsapi.HistorySelector{DeviceIds: []string{"dev-a"}}, Limit: 25})
		if err != nil || len(res.GetEvents()) != 25 || res.GetNextPageToken() != "" {
			t.Errorf("events %d, token %q, err %v", len(res.GetEvents()), res.GetNextPageToken(), err)
		}
	})
	t.Run("fields come back", func(t *testing.T) {
		res, _ := service.QueryEvents(context.Background(), &clientsapi.QueryEventsRequest{Selector: &clientsapi.HistorySelector{DeviceIds: []string{"dev-a"}}, Limit: 1})
		ev := res.GetEvents()[0]
		if ev.GetEventId() != "press" || ev.GetServiceType() != clientsapi.Service_BUTTON || len(ev.GetFields()) != 1 ||
			ev.GetFields()[0].GetId() != "n" || ev.GetFields()[0].GetValue().GetInt() != 24 {
			t.Errorf("event = %v", ev)
		}
	})
	t.Run("default and maximum limits", func(t *testing.T) {
		insertEvents(t, store, "dev-c", "0", "press", clientsapi.Service_BUTTON, baseMs, 1100)
		res, _ := service.QueryEvents(context.Background(), &clientsapi.QueryEventsRequest{Selector: &clientsapi.HistorySelector{DeviceIds: []string{"dev-c"}}})
		if len(res.GetEvents()) != 100 {
			t.Errorf("default page = %d, want 100", len(res.GetEvents()))
		}
		res, _ = service.QueryEvents(context.Background(), &clientsapi.QueryEventsRequest{Selector: &clientsapi.HistorySelector{DeviceIds: []string{"dev-c"}}, Limit: 5000})
		if len(res.GetEvents()) != 1000 {
			t.Errorf("capped page = %d, want 1000", len(res.GetEvents()))
		}
	})

	tests := []struct {
		name       string
		sel        *clientsapi.HistorySelector
		start, end int64
		want       int
	}{
		{"by device", &clientsapi.HistorySelector{DeviceIds: []string{"dev-b"}}, 0, 0, 6},
		{"by event id", &clientsapi.HistorySelector{Ids: []string{"detected"}}, 0, 0, 6},
		{"by service type", &clientsapi.HistorySelector{ServiceTypes: []clientsapi.Service_ServiceType{clientsapi.Service_BUTTON}, DeviceIds: []string{"dev-a"}}, 0, 0, 25},
		{"by endpoint", &clientsapi.HistorySelector{DeviceIds: []string{"dev-a"}, EndpointId: "9"}, 0, 0, 0},
		{"time range is inclusive", &clientsapi.HistorySelector{DeviceIds: []string{"dev-a"}}, baseMs + 5*sec, baseMs + 9*sec, 5},
		{"since", &clientsapi.HistorySelector{DeviceIds: []string{"dev-a"}}, baseMs + 20*sec, 0, 5},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, _ := collect(test.sel, 7, test.start, test.end)
			if len(got) != test.want {
				t.Errorf("events = %d, want %d", len(got), test.want)
			}
		})
	}

	t.Run("bad requests", func(t *testing.T) {
		_, err := service.QueryEvents(context.Background(), &clientsapi.QueryEventsRequest{PageToken: "not a token"})
		wantCode(t, err, codes.InvalidArgument)
		_, err = service.QueryEvents(context.Background(), &clientsapi.QueryEventsRequest{StartMs: 10, EndMs: 5})
		wantCode(t, err, codes.InvalidArgument)
	})
}

func TestQueryActionsPaginationAndOrigins(t *testing.T) {
	clock := newClock(baseMs + hourMs)
	service, store := newTestService(t, clock, nil)
	ctx := context.Background()
	rec := newTestRecorder(t, store, clock, RecorderOptions{OriginName: func(origin string) string {
		if origin == "user:alice" {
			return "Alice Example"
		}
		return ""
	}})
	rec.handleDeviceUpdate(deviceUpdate("dev-a", "0", clientsapi.Service_ON_OFF, "on_off", boolAttr("on", false, baseMs)))

	origins := []string{"user:alice", "client:reactor", "group:lounge"}
	for i := 0; i < 7; i++ {
		req := &clientsapi.ActionRequest{ActionId: fmt.Sprint("act-", i), DeviceId: "dev-a", EndpointId: "0", ServiceId: "on_off"}
		if i%2 == 0 {
			req.Action = &clientsapi.ActionRequest_Write{Write: &clientsapi.WriteAction{Values: []*clientsapi.FieldValue{values.Field("on", values.Bool(i%4 == 0))}}}
		} else {
			req.Action = &clientsapi.ActionRequest_Command{Command: &clientsapi.CommandAction{Id: "toggle"}}
		}
		rec.handleActionRequest(core.ActionRequest{Request: req, Origin: origins[i%3]})
		rec.handleActionResponse(core.ActionResponse{Response: &clientsapi.ActionResponse{ActionId: req.ActionId, Status: clientsapi.ActionResponse_COMPLETE}})
		clock.Add(sec)
	}
	rec.flush()

	var all []*clientsapi.HistoryAction
	token := ""
	for pages := 0; ; pages++ {
		res, err := service.QueryActions(ctx, &clientsapi.QueryActionsRequest{Selector: &clientsapi.HistorySelector{DeviceIds: []string{"dev-a"}}, Limit: 3, PageToken: token})
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, res.GetActions()...)
		if token = res.GetNextPageToken(); token == "" {
			if pages != 2 {
				t.Errorf("pages = %d, want 3", pages+1)
			}
			break
		}
	}
	if len(all) != 7 {
		t.Fatalf("actions = %d, want 7", len(all))
	}
	// Newest first: act-6 down to act-0.
	for i, a := range all {
		if a.GetActionId() != fmt.Sprint("act-", 6-i) {
			t.Errorf("action %d = %s, want act-%d", i, a.GetActionId(), 6-i)
		}
		if a.GetOrigin() != origins[(6-i)%3] || a.GetStatus() != clientsapi.ActionResponse_COMPLETE || a.GetDoneMs() == 0 {
			t.Errorf("action %d = %v", i, a)
		}
	}
	first := all[6]
	if first.GetOriginName() != "Alice Example" || first.GetWrite().GetValues()[0].GetId() != "on" || !first.GetWrite().GetValues()[0].GetValue().GetBool() {
		t.Errorf("write action = %v", first)
	}
	if cmd := all[5].GetCommand(); cmd.GetId() != "toggle" || all[5].GetServiceId() != "on_off" {
		t.Errorf("command action = %v", all[5])
	}

	// Filters: the service type column, and ids are ignored for actions.
	res, _ := service.QueryActions(ctx, &clientsapi.QueryActionsRequest{Selector: &clientsapi.HistorySelector{
		ServiceTypes: []clientsapi.Service_ServiceType{clientsapi.Service_ON_OFF}, Ids: []string{"ignored"},
	}})
	if len(res.GetActions()) != 7 {
		t.Errorf("by service type = %d, want 7", len(res.GetActions()))
	}
	res, _ = service.QueryActions(ctx, &clientsapi.QueryActionsRequest{Selector: &clientsapi.HistorySelector{ServiceTypes: []clientsapi.Service_ServiceType{clientsapi.Service_LIGHT}}})
	if len(res.GetActions()) != 0 {
		t.Errorf("by another service type = %d, want 0", len(res.GetActions()))
	}
}

func TestDisabledService(t *testing.T) {
	var service DisabledService
	_, err := service.QuerySeries(context.Background(), &clientsapi.QuerySeriesRequest{})
	wantCode(t, err, codes.FailedPrecondition)
	_, err = service.ListSeries(context.Background(), &clientsapi.ListSeriesRequest{})
	wantCode(t, err, codes.FailedPrecondition)
	_, err = service.QueryEvents(context.Background(), &clientsapi.QueryEventsRequest{})
	wantCode(t, err, codes.FailedPrecondition)
	_, err = service.QueryActions(context.Background(), &clientsapi.QueryActionsRequest{})
	wantCode(t, err, codes.FailedPrecondition)
}

var _ = math.MaxInt64
