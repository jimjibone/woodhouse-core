package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
)

// SeriesFilter selects series. Every set field must match; a list matches any
// of its entries. The zero filter matches every series.
type SeriesFilter struct {
	DeviceIDs    []string
	EndpointID   string
	ServiceTypes []clientsapi.Service_ServiceType
	ServiceIDs   []string
	AttributeIDs []string
}

// SeriesInfo is a series with the span of time it has data for.
type SeriesInfo struct {
	SeriesRow
	FirstMs int64
	LastMs  int64
}

// where builds the conditions for filter, on the given column names.
type whereBuilder struct {
	conds []string
	args  []any
}

func (w *whereBuilder) in(col string, n int, add func(i int) any) {
	if n == 0 {
		return
	}
	w.conds = append(w.conds, col+" IN ("+strings.TrimSuffix(strings.Repeat("?,", n), ",")+")")
	for i := 0; i < n; i++ {
		w.args = append(w.args, add(i))
	}
}

func (w *whereBuilder) eq(col string, v any) {
	w.conds = append(w.conds, col+" = ?")
	w.args = append(w.args, v)
}

func (w *whereBuilder) clause() string {
	if len(w.conds) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(w.conds, " AND ")
}

func (f SeriesFilter) where(attrCol string) *whereBuilder {
	w := &whereBuilder{}
	w.in("device_id", len(f.DeviceIDs), func(i int) any { return f.DeviceIDs[i] })
	if f.EndpointID != "" {
		w.eq("endpoint_id", f.EndpointID)
	}
	w.in("service_type", len(f.ServiceTypes), func(i int) any { return int32(f.ServiceTypes[i]) })
	w.in("service_id", len(f.ServiceIDs), func(i int) any { return f.ServiceIDs[i] })
	w.in(attrCol, len(f.AttributeIDs), func(i int) any { return f.AttributeIDs[i] })
	return w
}

// FindSeries returns the series matching the filter, ordered by key. keep, if
// set, drops series it rejects: it is how the service applies a zone, which
// the database does not know about.
func (store *Store) FindSeries(ctx context.Context, f SeriesFilter, keep func(deviceID, endpointID string) bool) ([]SeriesRow, error) {
	w := f.where("attribute_id")
	rows, err := store.db.QueryContext(ctx, `
SELECT id, device_id, endpoint_id, service_id, attribute_id, service_type, kind, unit FROM series`+w.clause()+`
ORDER BY device_id, endpoint_id, service_id, attribute_id`, w.args...)
	if err != nil {
		return nil, fmt.Errorf("find series: %w", err)
	}
	defer rows.Close()

	var out []SeriesRow
	for rows.Next() {
		var s SeriesRow
		var typ, kind, unit int32
		if err := rows.Scan(&s.ID, &s.DeviceID, &s.EndpointID, &s.ServiceID, &s.AttributeID, &typ, &kind, &unit); err != nil {
			return nil, fmt.Errorf("find series: %w", err)
		}
		if keep != nil && !keep(s.DeviceID, s.EndpointID) {
			continue
		}
		s.ServiceType, s.Kind, s.Unit = clientsapi.Service_ServiceType(typ), clientsapi.HistorySeriesKind(kind), clientsapi.Unit(unit)
		out = append(out, s)
	}
	return out, rows.Err()
}

// SeriesSpan returns the oldest and newest time a series has data for, across
// its raw rows and rollups. Both are zero when it has none.
func (store *Store) SeriesSpan(ctx context.Context, s SeriesRow) (first, last int64, err error) {
	tables := []string{"samples", "rollup_1m", "rollup_1h"}
	if s.Kind == clientsapi.HistorySeriesKind_HISTORY_SERIES_KIND_STATE {
		tables = []string{"states"}
	}
	for _, table := range tables {
		var lo, hi sql.NullInt64
		err := store.db.QueryRowContext(ctx, `SELECT MIN(ts_ms), MAX(ts_ms) FROM `+table+` WHERE series_id = ?`, s.ID).Scan(&lo, &hi)
		if err != nil {
			return 0, 0, fmt.Errorf("series span: %w", err)
		}
		if lo.Valid && (first == 0 || lo.Int64 < first) {
			first = lo.Int64
		}
		if hi.Valid && hi.Int64 > last {
			last = hi.Int64
		}
	}
	return first, last, nil
}

// scanPoints reads the samples of a series in [from, to).
func scanPoints(ctx context.Context, stmt *sql.Stmt, id, from, to int64) ([]point, error) {
	rows, err := stmt.QueryContext(ctx, id, from, to)
	if err != nil {
		return nil, fmt.Errorf("read samples: %w", err)
	}
	defer rows.Close()
	var pts []point
	for rows.Next() {
		var p point
		if err := rows.Scan(&p.ts, &p.v); err != nil {
			return nil, fmt.Errorf("read samples: %w", err)
		}
		pts = append(pts, p)
	}
	return pts, rows.Err()
}

// scanCarry reads the newest sample of a series before ts, nil if none.
func scanCarry(ctx context.Context, stmt *sql.Stmt, id, ts int64) (*point, error) {
	var p point
	err := stmt.QueryRowContext(ctx, id, ts).Scan(&p.ts, &p.v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read carried sample: %w", err)
	}
	return &p, nil
}

// scanRollupRows reads the rollup rows of a series in [from, to).
func scanRollupRows(ctx context.Context, stmt *sql.Stmt, id, from, to int64) ([]rollupRow, error) {
	rows, err := stmt.QueryContext(ctx, id, from, to)
	if err != nil {
		return nil, fmt.Errorf("read rollup rows: %w", err)
	}
	defer rows.Close()
	var out []rollupRow
	for rows.Next() {
		var r rollupRow
		if err := rows.Scan(&r.ts, &r.mean, &r.min, &r.max, &r.last, &r.increase, &r.count); err != nil {
			return nil, fmt.Errorf("read rollup rows: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Tier is a stored resolution of numeric series.
type Tier int

const (
	TierRaw Tier = iota
	TierMinute
	TierHour
)

// Period is how long one bucket of the tier is, in milliseconds. Raw has none.
func (t Tier) Period() int64 {
	switch t {
	case TierMinute:
		return minuteMs
	case TierHour:
		return hourMs
	}
	return 0
}

func (t Tier) table() string {
	switch t {
	case TierMinute:
		return "rollup_1m"
	case TierHour:
		return "rollup_1h"
	}
	return "samples"
}

// Watermark returns the start of the first bucket of the tier that is not
// rolled up yet. Zero for raw, and for a tier that has never been rolled up.
func (store *Store) Watermark(ctx context.Context, tier Tier) (int64, error) {
	switch tier {
	case TierMinute:
		return store.metaInt(ctx, store.db, metaRollup1m)
	case TierHour:
		return store.metaInt(ctx, store.db, metaRollup1h)
	}
	return 0, nil
}

// NumericQuery asks for the numeric points of one series. The range is
// [StartMs, EndMs].
type NumericQuery struct {
	Series   SeriesRow
	Tier     Tier
	StartMs  int64
	EndMs    int64
	MaxPoint int   // Cap on the points returned.
	BucketMs int64 // Target bucket size, the span over MaxPoint.
	Gaps     []Gap // Core downtime inside the range.
}

// NumericResult is the points of a numeric series, oldest first.
type NumericResult struct {
	Rows []rollupRow
	// Raw is true when Rows are raw samples (count 1, mean = min = max).
	Raw bool
	// BucketMs is the size of the buckets Rows summarise, zero when Raw.
	BucketMs int64
}

// QueryNumeric reads a numeric series from the tier, carrying in the value in
// effect at the start and aggregating to buckets as needed to stay within
// MaxPoint. For a rolled up tier the part of the range the rollup job has not
// reached yet is aggregated from the raw samples.
func (store *Store) QueryNumeric(ctx context.Context, q NumericQuery) (NumericResult, error) {
	counter := q.Series.Kind == clientsapi.HistorySeriesKind_HISTORY_SERIES_KIND_COUNTER
	id := q.Series.ID
	endExcl := q.EndMs + 1

	// The value in effect at the start. Raw rows are kept for the shortest
	// time, so past them the carried value is the tier's last.
	carry, carryOK, err := store.carryNumeric(ctx, id, q.StartMs, q.Tier)
	if err != nil {
		return NumericResult{}, err
	}
	// The value carries across core downtime: core writes nothing when it
	// starts, so a value that did not change has no row after the gap.
	var carryPt *point
	if carryOK {
		carryPt = &carry
	}

	var rows []rollupRow
	res := NumericResult{}
	switch q.Tier {
	case TierRaw:
		pts, err := store.rawPoints(ctx, id, q.StartMs, endExcl)
		if err != nil {
			return res, err
		}
		if len(pts)+1 <= q.MaxPoint { // Room for the carried point.
			res.Raw = true
			rows = rawRows(pts, carryPt, counter)
		} else {
			res.BucketMs = max(q.BucketMs, 1)
			rows = aggregateRaw(pts, carryPt, q.StartMs, endExcl, res.BucketMs, q.Gaps, counter)
		}

	default:
		period := q.Tier.Period()
		res.BucketMs = max(q.BucketMs, period)
		wm, err := store.Watermark(ctx, q.Tier)
		if err != nil {
			return res, err
		}
		// Rows from the table up to the watermark, then the tail from raw.
		tableEnd := min(max(wm, q.StartMs), endExcl)
		stmt, err := store.db.PrepareContext(ctx, `SELECT ts_ms, mean, min, max, last, increase, count FROM `+q.Tier.table()+` WHERE series_id = ? AND ts_ms >= ? AND ts_ms < ? ORDER BY ts_ms`)
		if err != nil {
			return res, fmt.Errorf("prepare rollup query: %w", err)
		}
		rows, err = scanRollupRows(ctx, stmt, id, q.StartMs, tableEnd)
		stmt.Close()
		if err != nil {
			return res, err
		}
		if tableEnd < endExcl {
			tailFrom := tableEnd
			pts, err := store.rawPoints(ctx, id, tailFrom, endExcl)
			if err != nil {
				return res, err
			}
			var tailCarry *point
			if len(pts) > 0 {
				tailCarry, err = store.rawCarry(ctx, id, tailFrom)
				if err != nil {
					return res, err
				}
			}
			rows = append(rows, aggregateRaw(pts, tailCarry, tailFrom, endExcl, period, q.Gaps, counter)...)
		}
		if q.BucketMs > period {
			var c *float64
			if carryPt != nil {
				c = &carryPt.v
			}
			rows = rebucket(rows, c, q.StartMs, q.BucketMs, period, q.Gaps)
		}
	}

	// A line that starts at the range edge: the carried value as the first
	// point, unless the first point is already there.
	if carryPt != nil && (len(rows) == 0 || rows[0].ts > q.StartMs) {
		first := rollupRow{ts: q.StartMs, mean: carryPt.v, min: carryPt.v, max: carryPt.v, last: carryPt.v}
		rows = append([]rollupRow{first}, rows...)
	}
	res.Rows = rows
	return res, nil
}

// rawRows turns samples into rows. For a counter the increase of a sample is
// its positive delta from the one before, a drop being a reset.
func rawRows(pts []point, carry *point, counter bool) []rollupRow {
	rows := make([]rollupRow, len(pts))
	prev := carry
	for i, p := range pts {
		rows[i] = rollupRow{ts: p.ts, mean: p.v, min: p.v, max: p.v, last: p.v, count: 1}
		if counter && prev != nil {
			if d := p.v - prev.v; d >= 0 {
				rows[i].increase = d
			} else {
				rows[i].increase = p.v
			}
		}
		cur := p
		prev = &cur
	}
	return rows
}

func (store *Store) rawPoints(ctx context.Context, id, from, to int64) ([]point, error) {
	rows, err := store.db.QueryContext(ctx, `SELECT ts_ms, value FROM samples WHERE series_id = ? AND ts_ms >= ? AND ts_ms < ? ORDER BY ts_ms`, id, from, to)
	if err != nil {
		return nil, fmt.Errorf("read samples: %w", err)
	}
	defer rows.Close()
	var pts []point
	for rows.Next() {
		var p point
		if err := rows.Scan(&p.ts, &p.v); err != nil {
			return nil, fmt.Errorf("read samples: %w", err)
		}
		pts = append(pts, p)
	}
	return pts, rows.Err()
}

func (store *Store) rawCarry(ctx context.Context, id, ts int64) (*point, error) {
	var p point
	err := store.db.QueryRowContext(ctx, `SELECT ts_ms, value FROM samples WHERE series_id = ? AND ts_ms < ? ORDER BY ts_ms DESC LIMIT 1`, id, ts).Scan(&p.ts, &p.v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read carried sample: %w", err)
	}
	return &p, nil
}

// carryNumeric finds the value in effect before ts: the newest raw sample, or
// when raw rows no longer reach back, the last value of the newest row of the
// tier.
func (store *Store) carryNumeric(ctx context.Context, id, ts int64, tier Tier) (point, bool, error) {
	p, err := store.rawCarry(ctx, id, ts)
	if err != nil {
		return point{}, false, err
	}
	if p != nil {
		return *p, true, nil
	}
	if tier == TierRaw {
		return point{}, false, nil
	}
	// Fall back through the tiers: the one asked for, then the finer one.
	for _, t := range []Tier{tier, TierMinute} {
		var row point
		err := store.db.QueryRowContext(ctx, `SELECT ts_ms, last FROM `+t.table()+` WHERE series_id = ? AND ts_ms < ? ORDER BY ts_ms DESC LIMIT 1`, id, ts).Scan(&row.ts, &row.v)
		if err == nil {
			return row, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return point{}, false, fmt.Errorf("read carried rollup: %w", err)
		}
	}
	return point{}, false, nil
}

// StateChange is a recorded change of a state series.
type StateChange struct {
	TsMs  int64
	Value string
}

// maxStates caps the transitions returned for one series, so a runaway text
// attribute cannot make a response unbounded.
const maxStates = 10000

// QueryStates returns the transitions of a state series in [startMs, endMs],
// oldest first, led by the state in effect at startMs when there is one.
func (store *Store) QueryStates(ctx context.Context, id, startMs, endMs int64) ([]StateChange, error) {
	var out []StateChange

	var carry StateChange
	err := store.db.QueryRowContext(ctx, `SELECT ts_ms, value FROM states WHERE series_id = ? AND ts_ms < ? ORDER BY ts_ms DESC LIMIT 1`, id, startMs).Scan(&carry.TsMs, &carry.Value)
	switch {
	case err == nil:
		// Carried across core downtime, as for numeric series.
		out = append(out, StateChange{TsMs: startMs, Value: carry.Value})
	case errors.Is(err, sql.ErrNoRows):
	default:
		return nil, fmt.Errorf("read carried state: %w", err)
	}

	rows, err := store.db.QueryContext(ctx, `SELECT ts_ms, value FROM states WHERE series_id = ? AND ts_ms >= ? AND ts_ms <= ? ORDER BY ts_ms LIMIT ?`, id, startMs, endMs, maxStates)
	if err != nil {
		return nil, fmt.Errorf("read states: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var c StateChange
		if err := rows.Scan(&c.TsMs, &c.Value); err != nil {
			return nil, fmt.Errorf("read states: %w", err)
		}
		if len(out) > 0 && out[0].TsMs == startMs && c.TsMs == startMs {
			out[0] = c // A change exactly at the start supersedes the carried one.
			continue
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
