package history

import (
	"context"
	"fmt"
	"time"
)

// Retention is how long each kind of history is kept. Zero keeps it forever.
type Retention struct {
	Raw      time.Duration
	Rollup1m time.Duration
	Rollup1h time.Duration
	States   time.Duration
	Events   time.Duration
	Actions  time.Duration
}

// DefaultRetention is the plan's defaults: raw samples for 30 days, minute
// rollups for a year, hour rollups and states (which are sparse) forever,
// events and actions for a year.
var DefaultRetention = Retention{
	Raw:      30 * 24 * time.Hour,
	Rollup1m: 365 * 24 * time.Hour,
	Events:   365 * 24 * time.Hour,
	Actions:  365 * 24 * time.Hour,
}

// retainBatch is how many rows one delete removes. Small deletes keep each
// write transaction, and so the time the writer is blocked, short.
const retainBatch = 2000

// Retain deletes the history older than the retention allows.
func (store *Store) Retain(ctx context.Context, retention Retention) error {
	now := store.clock()

	// Series-keyed tables have no index on time alone, so they are cut one
	// series at a time through the primary key.
	for _, table := range []struct {
		name string
		keep time.Duration
	}{
		{"samples", retention.Raw},
		{"rollup_1m", retention.Rollup1m},
		{"rollup_1h", retention.Rollup1h},
		{"states", retention.States},
	} {
		if table.keep <= 0 {
			continue
		}
		if err := store.retainSeriesTable(ctx, table.name, now.Add(-table.keep).UnixMilli()); err != nil {
			return err
		}
	}
	for _, table := range []struct {
		name string
		keep time.Duration
	}{
		{"events", retention.Events},
		{"actions", retention.Actions},
	} {
		if table.keep <= 0 {
			continue
		}
		if err := store.retainByID(ctx, table.name, now.Add(-table.keep).UnixMilli()); err != nil {
			return err
		}
	}
	return nil
}

// retainSeriesTable deletes the rows of table older than cutoffMs. The table
// name is one of this package's own constants.
func (store *Store) retainSeriesTable(ctx context.Context, table string, cutoffMs int64) error {
	rows, err := store.db.QueryContext(ctx, `SELECT id FROM series ORDER BY id`)
	if err != nil {
		return fmt.Errorf("list series: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("list series: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()

	// The newest raw row of a series is never deleted, however old: it is the
	// value in effect, which queries carry in and a restarted recorder seeds
	// its change detection from. Rollups are summaries and need no such row.
	newest := ""
	if table == "samples" || table == "states" {
		newest = fmt.Sprintf(` AND ts_ms < (SELECT MAX(ts_ms) FROM %s WHERE series_id = ?1)`, table)
	}
	query := fmt.Sprintf(`DELETE FROM %[1]s WHERE series_id = ?1 AND ts_ms IN (SELECT ts_ms FROM %[1]s WHERE series_id = ?1 AND ts_ms < ?2%[3]s LIMIT %[2]d)`, table, retainBatch, newest)
	for _, id := range ids {
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			n, err := store.deleteBatch(ctx, query, id, cutoffMs)
			if err != nil {
				return fmt.Errorf("retain %s: %w", table, err)
			}
			if n < retainBatch {
				break
			}
		}
	}
	return nil
}

// retainByID deletes the rows of table, which has an index on time, older than
// cutoffMs.
func (store *Store) retainByID(ctx context.Context, table string, cutoffMs int64) error {
	query := fmt.Sprintf(`DELETE FROM %[1]s WHERE id IN (SELECT id FROM %[1]s WHERE ts_ms < ?1 LIMIT %[2]d)`, table, retainBatch)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := store.deleteBatch(ctx, query, cutoffMs)
		if err != nil {
			return fmt.Errorf("retain %s: %w", table, err)
		}
		if n < retainBatch {
			return nil
		}
	}
}

// deleteBatch runs one delete in its own write transaction.
func (store *Store) deleteBatch(ctx context.Context, query string, args ...any) (int64, error) {
	store.wmu.Lock()
	defer store.wmu.Unlock()

	res, err := store.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
