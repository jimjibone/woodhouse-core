package history

import "testing"

func TestComputeBucket(t *testing.T) {
	b0, b1 := baseMs, baseMs+min1
	tests := []struct {
		name    string
		carry   *point
		pts     []point
		gaps    []Gap
		counter bool
		want    rollupRow
		wantOK  bool
	}{
		{
			name:   "no samples",
			carry:  &point{b0 - sec, 10},
			wantOK: false,
		},
		{
			name:   "carried-in value counts up to the first sample",
			carry:  &point{b0 - 5*min1, 10},
			pts:    []point{{b0 + 30*sec, 20}},
			want:   rollupRow{ts: b0, mean: 15, min: 10, max: 20, last: 20, count: 1},
			wantOK: true,
		},
		{
			name:   "no carried-in value, the bucket starts at its first sample",
			pts:    []point{{b0 + 30*sec, 20}},
			want:   rollupRow{ts: b0, mean: 20, min: 20, max: 20, last: 20, count: 1},
			wantOK: true,
		},
		{
			name:   "a sample at the bucket start leaves the carried value out of min and max",
			carry:  &point{b0 - min1, 99},
			pts:    []point{{b0, 20}, {b0 + 30*sec, 10}},
			want:   rollupRow{ts: b0, mean: 15, min: 10, max: 20, last: 10, count: 2},
			wantOK: true,
		},
		{
			name:   "unequal intervals are time weighted, not averaged by count",
			carry:  &point{b0 - min1, 0},
			pts:    []point{{b0 + 15*sec, 40}, {b0 + 20*sec, 0}},
			want:   rollupRow{ts: b0, mean: (0*15 + 40*5 + 0*40) / 60.0, min: 0, max: 40, last: 0, count: 2},
			wantOK: true,
		},
		{
			name:   "downtime is not weighted",
			carry:  &point{b0 - min1, 10},
			pts:    []point{{b0 + 30*sec, 20}},
			gaps:   []Gap{{StartMs: b0 - 10*sec, EndMs: b0 + 30*sec}},
			want:   rollupRef(b0, 20, 20, 20, 20, 1),
			wantOK: true,
		},
		{
			name:    "counter increase adds positive deltas from the carried value",
			carry:   &point{b0 - min1, 100},
			pts:     []point{{b0 + 10*sec, 110}, {b0 + 20*sec, 115}},
			counter: true,
			want:    rollupRow{ts: b0, mean: (100*10 + 110*10 + 115*40) / 60.0, min: 100, max: 115, last: 115, increase: 15, count: 2},
			wantOK:  true,
		},
		{
			name:    "counter drop is a reset, the new value is the increase",
			carry:   &point{b0 - min1, 100},
			pts:     []point{{b0 + 10*sec, 110}, {b0 + 20*sec, 5}, {b0 + 30*sec, 8}},
			counter: true,
			want:    rollupRow{ts: b0, mean: (100*10 + 110*10 + 5*10 + 8*30) / 60.0, min: 5, max: 110, last: 8, increase: 10 + 5 + 3, count: 3},
			wantOK:  true,
		},
		{
			name:    "counter with no carried value has no delta for its first sample",
			pts:     []point{{b0 + 10*sec, 50}, {b0 + 20*sec, 52}},
			counter: true,
			want:    rollupRow{ts: b0, mean: (50*10 + 52*40) / 50.0, min: 50, max: 52, last: 52, increase: 2, count: 2},
			wantOK:  true,
		},
		{
			name:   "increase is zero for a sample series",
			carry:  &point{b0 - min1, 1},
			pts:    []point{{b0 + 10*sec, 5}},
			want:   rollupRow{ts: b0, mean: (1*10 + 5*50) / 60.0, min: 1, max: 5, last: 5, count: 1},
			wantOK: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := computeBucket(b0, b1, test.carry, test.pts, test.gaps, test.counter)
			if ok != test.wantOK {
				t.Fatalf("ok = %v, want %v", ok, test.wantOK)
			}
			if ok && !rowsEqual([]rollupRow{got}, []rollupRow{test.want}) {
				t.Errorf("got %+v, want %+v", got, test.want)
			}
		})
	}
}

func rollupRef(ts int64, mean, min, max, last float64, count int64) rollupRow {
	return rollupRow{ts: ts, mean: mean, min: min, max: max, last: last, count: count}
}

func TestCombineRowsCarriesLastAcrossQuietMinutes(t *testing.T) {
	// Minute rows 0, 1 and 3 of an hour: the series held each row's last value
	// through the minutes without a row, and the carried value covers the
	// start of the hour.
	b0, b1 := baseMs, baseMs+hourMs
	carry := 5.0
	rows := []rollupRow{
		{ts: b0 + 2*min1, mean: 10, min: 10, max: 10, last: 10, count: 1},
		{ts: b0 + 3*min1, mean: 15, min: 10, max: 20, last: 20, count: 2},
	}
	got, ok := combineRows(b0, b1, minuteMs, &carry, rows, nil)
	if !ok {
		t.Fatal("no row")
	}
	// 5 for 2m, 10 for 1m, 15 for 1m, then 20 for the remaining 56m.
	want := (5*2*60.0 + 10*60 + 15*60 + 20*56*60) / 3600.0
	if !approx(got.mean, want) {
		t.Errorf("mean = %v, want %v", got.mean, want)
	}
	if got.min != 5 || got.max != 20 || got.last != 20 || got.count != 3 {
		t.Errorf("got %+v, want min 5 max 20 last 20 count 3", got)
	}
}

func TestComputeBucketCounterMatchesAcrossSplit(t *testing.T) {
	// The increase of a counter over two minutes must equal the sum over the
	// two minutes taken separately, whichever minute holds the reset.
	pts := []point{{baseMs + 10*sec, 100}, {baseMs + 50*sec, 130}, {baseMs + min1 + 10*sec, 4}, {baseMs + min1 + 40*sec, 9}}
	whole := counterIncrease(nil, pts)
	first := counterIncrease(nil, pts[:2])
	second := counterIncrease(&pts[1], pts[2:])
	if !approx(whole, first+second) {
		t.Errorf("whole %v != first %v + second %v", whole, first, second)
	}
	if !approx(whole, 30+4+5) {
		t.Errorf("increase = %v, want 39", whole)
	}
}
