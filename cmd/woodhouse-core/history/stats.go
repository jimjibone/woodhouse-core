package history

import "sort"

// Period lengths in milliseconds.
const (
	minuteMs = 60 * 1000
	hourMs   = 60 * minuteMs
)

// point is one raw sample.
type point struct {
	ts int64
	v  float64
}

// rollupRow is the summary of one bucket of a series: a row of rollup_1m or
// rollup_1h, or a bucket aggregated on the fly.
type rollupRow struct {
	ts       int64 // Start of the bucket.
	mean     float64
	min      float64
	max      float64
	last     float64
	increase float64
	count    int64
}

// gapOverlap is the length of [a0, a1) inside the gaps.
func gapOverlap(a0, a1 int64, gaps []Gap) int64 {
	var total int64
	for _, g := range gaps {
		lo, hi := max(a0, g.StartMs), min(a1, g.EndMs)
		if hi > lo {
			total += hi - lo
		}
	}
	return total
}

// accumulator builds the time-weighted mean of a step function. Each segment
// holds one value for a length of time, less the time the core was down: the
// value is not known to have held through a gap.
type accumulator struct {
	gaps  []Gap
	sumW  float64
	sumWV float64
}

// add weights value v over [from, to).
func (a *accumulator) add(from, to int64, v float64) {
	if to <= from {
		return
	}
	w := to - from - gapOverlap(from, to, a.gaps)
	if w <= 0 {
		return
	}
	a.sumW += float64(w)
	a.sumWV += float64(w) * v
}

// coveredIn reports whether any time in [from, to) is outside the gaps.
func (a *accumulator) coveredIn(from, to int64) bool {
	return to > from && to-from-gapOverlap(from, to, a.gaps) > 0
}

// computeBucket summarises the raw samples pts, all in [b0, b1) and in time
// order, of one bucket. carry is the sample in effect before b0, nil when
// there is none. It reports false when the bucket holds no samples: only
// buckets with raw rows are stored, a quiet series carries its value forward.
//
// mean is the time-weighted mean, the carried value counting from b0 up to the
// first sample (step interpolation). min, max and last include the carried
// value when it was in effect for some of the bucket. increase, for counters,
// is the sum of the positive deltas between consecutive samples, the carried
// one first; a drop is a reset, so the new value is the increase.
func computeBucket(b0, b1 int64, carry *point, pts []point, gaps []Gap, counter bool) (rollupRow, bool) {
	if len(pts) == 0 {
		return rollupRow{}, false
	}
	row := rollupRow{ts: b0, count: int64(len(pts)), min: pts[0].v, max: pts[0].v, last: pts[len(pts)-1].v}
	acc := accumulator{gaps: gaps}
	if carry != nil {
		acc.add(b0, pts[0].ts, carry.v)
		if acc.coveredIn(b0, pts[0].ts) {
			row.min, row.max = min(row.min, carry.v), max(row.max, carry.v)
		}
	}
	for i, p := range pts {
		end := b1
		if i+1 < len(pts) {
			end = pts[i+1].ts
		}
		acc.add(p.ts, end, p.v)
		row.min, row.max = min(row.min, p.v), max(row.max, p.v)
	}
	if acc.sumW > 0 {
		row.mean = acc.sumWV / acc.sumW
	} else {
		// Every moment of the bucket was in a gap, e.g. a lone sample at its
		// edge. The plain mean is the best that is left.
		var sum float64
		for _, p := range pts {
			sum += p.v
		}
		row.mean = sum / float64(len(pts))
	}
	if counter {
		row.increase = counterIncrease(carry, pts)
	}
	return row, true
}

// counterIncrease sums the positive deltas of a counter, a drop counting as a
// reset to zero.
func counterIncrease(carry *point, pts []point) float64 {
	var inc float64
	prev, have := 0.0, false
	if carry != nil {
		prev, have = carry.v, true
	}
	for _, p := range pts {
		if have {
			if d := p.v - prev; d >= 0 {
				inc += d
			} else {
				inc += p.v
			}
		}
		prev, have = p.v, true
	}
	return inc
}

// aggregateRaw summarises the samples pts (time order, all in [from, to)) into
// buckets of period milliseconds. Buckets are aligned to multiples of period
// (not to from), so the same samples land in the same buckets whatever range
// is queried; the first bucket is cut to start at from. carry is the sample
// in effect before from. Buckets with no samples are skipped.
func aggregateRaw(pts []point, carry *point, from, to, period int64, gaps []Gap, counter bool) []rollupRow {
	var rows []rollupRow
	for i := 0; i < len(pts); {
		b0 := floorTo(pts[i].ts, period)
		b1 := b0 + period
		b0 = max(b0, from)
		j := i
		for j < len(pts) && pts[j].ts < b1 {
			j++
		}
		if row, ok := computeBucket(b0, min(b1, to), carry, pts[i:j], gaps, counter); ok {
			rows = append(rows, row)
		}
		last := pts[j-1]
		carry = &last
		i = j
	}
	return rows
}

// combineRows summarises rollup rows, in time order and all inside [b0, b1),
// into one bucket. period is the length each row covers. carry is the value
// in effect before b0, from the previous row's last, nil when there is none.
// Time not covered by a row holds the previous row's last value.
//
// This is how an hour is built from minutes, and how rows are re-bucketed to
// the size a query asks for. increase and count add up.
func combineRows(b0, b1, period int64, carry *float64, rows []rollupRow, gaps []Gap) (rollupRow, bool) {
	if len(rows) == 0 {
		return rollupRow{}, false
	}
	out := rollupRow{ts: b0, min: rows[0].min, max: rows[0].max, last: rows[len(rows)-1].last}
	acc := accumulator{gaps: gaps}
	if carry != nil {
		acc.add(b0, rows[0].ts, *carry)
		if acc.coveredIn(b0, rows[0].ts) {
			out.min, out.max = min(out.min, *carry), max(out.max, *carry)
		}
	}
	for i, r := range rows {
		rowEnd := min(r.ts+period, b1)
		acc.add(r.ts, rowEnd, r.mean)
		out.min, out.max = min(out.min, r.min), max(out.max, r.max)
		out.increase += r.increase
		out.count += r.count

		// Past this row's own time the series held its last value.
		next := b1
		if i+1 < len(rows) {
			next = rows[i+1].ts
		}
		acc.add(rowEnd, next, r.last)
	}
	if acc.sumW > 0 {
		out.mean = acc.sumWV / acc.sumW
	} else {
		var sum float64
		for _, r := range rows {
			sum += r.mean
		}
		out.mean = sum / float64(len(rows))
	}
	return out, true
}

// rebucket merges rollup rows (time order) into buckets of size milliseconds
// aligned to multiples of size (see aggregateRaw), the first cut to start at
// start. carry is the value in effect before start. Buckets with no rows are
// skipped. A bucket holds the rows that start inside it.
func rebucket(rows []rollupRow, carry *float64, start, size, period int64, gaps []Gap) []rollupRow {
	var out []rollupRow
	for i := 0; i < len(rows); {
		b0 := floorTo(rows[i].ts, size)
		b1 := b0 + size
		b0 = max(b0, start)
		j := i
		for j < len(rows) && rows[j].ts < b1 {
			j++
		}
		if row, ok := combineRows(b0, b1, period, carry, rows[i:j], gaps); ok {
			out = append(out, row)
		}
		last := rows[j-1].last
		carry = &last
		i = j
	}
	return out
}

// floorTo rounds ms down to a multiple of unit.
func floorTo(ms, unit int64) int64 {
	r := ms % unit
	if r < 0 {
		r += unit
	}
	return ms - r
}

// sortGaps orders gaps by start.
func sortGaps(gaps []Gap) {
	sort.Slice(gaps, func(i, j int) bool { return gaps[i].StartMs < gaps[j].StartMs })
}
