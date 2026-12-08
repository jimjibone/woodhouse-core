package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
)

// Meta keys of the rollup watermarks. A watermark is the start of the first
// bucket not yet rolled up, so every bucket before it is done.
const (
	metaRollup1m = "rollup_1m_watermark"
	metaRollup1h = "rollup_1h_watermark"
)

const (
	// rerollMs is how far behind the watermark each run starts again. Bridges
	// report samples stamped slightly in the past, which land in minutes that
	// were already rolled up. Rolling a bucket again is idempotent.
	rerollMs = 5 * minuteMs

	// maxLateMs bounds how far back a late sample is chased. A sample older
	// than this behind the watermark is only picked up by a full rebuild.
	maxLateMs = 7 * 24 * hourMs

	// Work is done in transactions of this much time, so catching up after
	// a long stop does not hold the writer for long.
	minuteChunkMs = 24 * hourMs
	hourChunkMs   = 7 * 24 * hourMs
)

// Rollup brings rollup_1m and rollup_1h up to date with the raw samples: every
// closed minute since the watermark, then every closed hour from the minutes.
// It is run every minute, and is safe to run at any time and after any stop:
// the watermarks are written in the same transaction as the rows they cover.
func (store *Store) Rollup(ctx context.Context) error {
	store.wmu.Lock()
	defer store.wmu.Unlock()

	now := store.clock().UnixMilli()
	closedEnd := floorTo(now, minuteMs)

	wm1m, err := store.metaInt(ctx, store.db, metaRollup1m)
	if err != nil {
		return err
	}
	wm1h, err := store.metaInt(ctx, store.db, metaRollup1h)
	if err != nil {
		return err
	}

	// Where to start the minutes: just behind the watermark, or earlier if a
	// late sample was written there since the last run.
	dirty := store.dirtyMs
	store.dirtyMs = 0
	from := int64(0)
	if wm1m == 0 {
		var first sql.NullInt64
		if err := store.db.QueryRowContext(ctx, `SELECT MIN(ts_ms) FROM samples`).Scan(&first); err != nil {
			return fmt.Errorf("find first sample: %w", err)
		}
		if !first.Valid {
			return nil // Nothing recorded yet.
		}
		from = floorTo(first.Int64, minuteMs)
	} else {
		from = wm1m - rerollMs
		if dirty > 0 && dirty < from {
			from = max(dirty, wm1m-maxLateMs)
		}
		from = floorTo(from, minuteMs)
	}

	minuteDone := wm1m
	for chunk := from; chunk < closedEnd; chunk += minuteChunkMs {
		end := min(chunk+minuteChunkMs, closedEnd)
		if err := store.rollupMinutes(ctx, chunk, end); err != nil {
			// Try the late samples again next time.
			if dirty > 0 && (store.dirtyMs == 0 || dirty < store.dirtyMs) {
				store.dirtyMs = dirty
			}
			return err
		}
		minuteDone = end
	}
	if minuteDone == 0 {
		return nil
	}

	// Hours that the closed minutes now cover completely.
	hTo := floorTo(minuteDone, hourMs)
	hFrom := int64(0)
	if wm1h == 0 {
		var first sql.NullInt64
		if err := store.db.QueryRowContext(ctx, `SELECT MIN(ts_ms) FROM rollup_1m`).Scan(&first); err != nil {
			return fmt.Errorf("find first minute rollup: %w", err)
		}
		if !first.Valid {
			return nil
		}
		hFrom = floorTo(first.Int64, hourMs)
	} else {
		hFrom = min(wm1h, floorTo(from, hourMs))
	}
	for chunk := hFrom; chunk < hTo; chunk += hourChunkMs {
		end := min(chunk+hourChunkMs, hTo)
		if err := store.rollupHours(ctx, chunk, end); err != nil {
			return err
		}
	}
	return nil
}

// numericSeries lists the IDs of the series that are rolled up, with whether
// each is a counter.
func numericSeries(ctx context.Context, q querier) (ids []int64, counter map[int64]bool, err error) {
	rows, err := q.QueryContext(ctx, `SELECT id, kind FROM series WHERE kind IN (?, ?) ORDER BY id`,
		int32(clientsapi.HistorySeriesKind_HISTORY_SERIES_KIND_SAMPLE), int32(clientsapi.HistorySeriesKind_HISTORY_SERIES_KIND_COUNTER))
	if err != nil {
		return nil, nil, fmt.Errorf("list numeric series: %w", err)
	}
	defer rows.Close()
	counter = make(map[int64]bool)
	for rows.Next() {
		var id int64
		var kind int32
		if err := rows.Scan(&id, &kind); err != nil {
			return nil, nil, fmt.Errorf("list numeric series: %w", err)
		}
		ids = append(ids, id)
		counter[id] = clientsapi.HistorySeriesKind(kind) == clientsapi.HistorySeriesKind_HISTORY_SERIES_KIND_COUNTER
	}
	return ids, counter, rows.Err()
}

// rollupMinutes rolls up the raw samples of [from, to), both minute aligned,
// into rollup_1m and advances the watermark to to. The caller holds wmu.
func (store *Store) rollupMinutes(ctx context.Context, from, to int64) error {
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin minute rollup: %w", err)
	}
	defer tx.Rollback()

	ids, counter, err := numericSeries(ctx, tx)
	if err != nil {
		return err
	}
	gaps, err := queryGaps(ctx, tx, from, to)
	if err != nil {
		return err
	}

	carryStmt, err := tx.PrepareContext(ctx, `SELECT ts_ms, value FROM samples WHERE series_id = ? AND ts_ms < ? ORDER BY ts_ms DESC LIMIT 1`)
	if err != nil {
		return fmt.Errorf("prepare carry query: %w", err)
	}
	defer carryStmt.Close()
	rangeStmt, err := tx.PrepareContext(ctx, `SELECT ts_ms, value FROM samples WHERE series_id = ? AND ts_ms >= ? AND ts_ms < ? ORDER BY ts_ms`)
	if err != nil {
		return fmt.Errorf("prepare range query: %w", err)
	}
	defer rangeStmt.Close()
	delStmt, err := tx.PrepareContext(ctx, `DELETE FROM rollup_1m WHERE series_id = ? AND ts_ms >= ? AND ts_ms < ?`)
	if err != nil {
		return fmt.Errorf("prepare rollup delete: %w", err)
	}
	defer delStmt.Close()
	insStmt, err := tx.PrepareContext(ctx, `INSERT INTO rollup_1m (series_id, ts_ms, mean, min, max, last, increase, count) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("prepare rollup insert: %w", err)
	}
	defer insStmt.Close()

	for _, id := range ids {
		pts, err := scanPoints(ctx, rangeStmt, id, from, to)
		if err != nil {
			return err
		}
		if len(pts) == 0 {
			continue // Nothing here, or the raw rows were already retained away.
		}
		carry, err := scanCarry(ctx, carryStmt, id, from)
		if err != nil {
			return err
		}
		rows := aggregateRaw(pts, carry, from, to, minuteMs, gaps, counter[id])

		// Rolling a minute again replaces what was there.
		if _, err := delStmt.ExecContext(ctx, id, from, to); err != nil {
			return fmt.Errorf("clear minute rollup: %w", err)
		}
		if err := insertRollupRows(ctx, insStmt, id, rows); err != nil {
			return err
		}
	}
	if err := setMeta(ctx, tx, metaRollup1m, to); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit minute rollup: %w", err)
	}
	return nil
}

// rollupHours rolls up the minute rows of [from, to), both hour aligned, into
// rollup_1h and advances the watermark to to. The caller holds wmu.
func (store *Store) rollupHours(ctx context.Context, from, to int64) error {
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin hour rollup: %w", err)
	}
	defer tx.Rollback()

	ids, _, err := numericSeries(ctx, tx)
	if err != nil {
		return err
	}
	gaps, err := queryGaps(ctx, tx, from, to)
	if err != nil {
		return err
	}

	carryStmt, err := tx.PrepareContext(ctx, `SELECT last FROM rollup_1m WHERE series_id = ? AND ts_ms < ? ORDER BY ts_ms DESC LIMIT 1`)
	if err != nil {
		return fmt.Errorf("prepare carry query: %w", err)
	}
	defer carryStmt.Close()
	rangeStmt, err := tx.PrepareContext(ctx, `SELECT ts_ms, mean, min, max, last, increase, count FROM rollup_1m WHERE series_id = ? AND ts_ms >= ? AND ts_ms < ? ORDER BY ts_ms`)
	if err != nil {
		return fmt.Errorf("prepare range query: %w", err)
	}
	defer rangeStmt.Close()
	delStmt, err := tx.PrepareContext(ctx, `DELETE FROM rollup_1h WHERE series_id = ? AND ts_ms >= ? AND ts_ms < ?`)
	if err != nil {
		return fmt.Errorf("prepare rollup delete: %w", err)
	}
	defer delStmt.Close()
	insStmt, err := tx.PrepareContext(ctx, `INSERT INTO rollup_1h (series_id, ts_ms, mean, min, max, last, increase, count) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("prepare rollup insert: %w", err)
	}
	defer insStmt.Close()

	for _, id := range ids {
		minutes, err := scanRollupRows(ctx, rangeStmt, id, from, to)
		if err != nil {
			return err
		}
		if len(minutes) == 0 {
			continue
		}
		var carry *float64
		var last float64
		switch err := carryStmt.QueryRowContext(ctx, id, from).Scan(&last); {
		case err == nil:
			carry = &last
		case errors.Is(err, sql.ErrNoRows):
		default:
			return fmt.Errorf("read carried minute: %w", err)
		}
		rows := rebucket(minutes, carry, from, hourMs, minuteMs, gaps)

		if _, err := delStmt.ExecContext(ctx, id, from, to); err != nil {
			return fmt.Errorf("clear hour rollup: %w", err)
		}
		if err := insertRollupRows(ctx, insStmt, id, rows); err != nil {
			return err
		}
	}
	if err := setMeta(ctx, tx, metaRollup1h, to); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit hour rollup: %w", err)
	}
	return nil
}

func insertRollupRows(ctx context.Context, stmt *sql.Stmt, id int64, rows []rollupRow) error {
	for _, r := range rows {
		if _, err := stmt.ExecContext(ctx, id, r.ts, r.mean, r.min, r.max, r.last, r.increase, r.count); err != nil {
			return fmt.Errorf("insert rollup row: %w", err)
		}
	}
	return nil
}
