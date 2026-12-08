// Package history records the values of device attributes, events and actions
// in an embedded SQLite database and answers queries over them. See
// HISTORY-PLAN.md for the design.
//
// The database holds raw samples, per-minute and per-hour rollups of them,
// discrete state transitions, events, actions and a log of core runs. Raw rows
// are written in batches (see Recorder), rollups are derived from them by a
// background job (see Store.Rollup) and old rows are removed by another (see
// Store.Retain).
package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/jimjibone/log"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	_ "modernc.org/sqlite" // Pure Go driver, so cross builds do not need cgo.
)

// FileName is the database file inside the config directory. It is separate
// from the JSON and YAML config so it can be deleted, moved to other storage or
// left out of backups on its own.
const FileName = "history.sqlite"

// schemaVersionKey is the meta key holding the version of the table layout.
const schemaVersionKey = "schema_version"

// migrations bring a database up to date, one step per schema version. Entry i
// takes version i to i+1. Never edit a released step: append a new one.
var migrations = []string{
	`
CREATE TABLE series (
	id           INTEGER PRIMARY KEY,
	device_id    TEXT    NOT NULL,
	endpoint_id  TEXT    NOT NULL,
	service_id   TEXT    NOT NULL,
	attribute_id TEXT    NOT NULL,
	service_type INTEGER NOT NULL,
	kind         INTEGER NOT NULL,
	unit         INTEGER NOT NULL,
	UNIQUE (device_id, endpoint_id, service_id, attribute_id)
);
CREATE INDEX series_device ON series (device_id);

CREATE TABLE samples (
	series_id INTEGER NOT NULL,
	ts_ms     INTEGER NOT NULL,
	value     REAL    NOT NULL,
	PRIMARY KEY (series_id, ts_ms)
) WITHOUT ROWID;

CREATE TABLE states (
	series_id INTEGER NOT NULL,
	ts_ms     INTEGER NOT NULL,
	value     TEXT    NOT NULL,
	PRIMARY KEY (series_id, ts_ms)
) WITHOUT ROWID;

CREATE TABLE rollup_1m (
	series_id INTEGER NOT NULL,
	ts_ms     INTEGER NOT NULL,
	mean      REAL    NOT NULL,
	min       REAL    NOT NULL,
	max       REAL    NOT NULL,
	last      REAL    NOT NULL,
	increase  REAL    NOT NULL,
	count     INTEGER NOT NULL,
	PRIMARY KEY (series_id, ts_ms)
) WITHOUT ROWID;

CREATE TABLE rollup_1h (
	series_id INTEGER NOT NULL,
	ts_ms     INTEGER NOT NULL,
	mean      REAL    NOT NULL,
	min       REAL    NOT NULL,
	max       REAL    NOT NULL,
	last      REAL    NOT NULL,
	increase  REAL    NOT NULL,
	count     INTEGER NOT NULL,
	PRIMARY KEY (series_id, ts_ms)
) WITHOUT ROWID;

CREATE TABLE events (
	id           INTEGER PRIMARY KEY,
	ts_ms        INTEGER NOT NULL,
	device_id    TEXT    NOT NULL,
	endpoint_id  TEXT    NOT NULL,
	service_id   TEXT    NOT NULL,
	service_type INTEGER NOT NULL,
	event_id     TEXT    NOT NULL,
	fields       BLOB    NOT NULL -- Marshalled clientsapi.Event holding only the fields.
);
CREATE INDEX events_device_ts ON events (device_id, ts_ms);
CREATE INDEX events_ts ON events (ts_ms);

CREATE TABLE actions (
	id           INTEGER PRIMARY KEY,
	ts_ms        INTEGER NOT NULL,
	action_id    TEXT    NOT NULL,
	origin       TEXT    NOT NULL,
	origin_name  TEXT    NOT NULL,
	device_id    TEXT    NOT NULL,
	endpoint_id  TEXT    NOT NULL,
	service_id   TEXT    NOT NULL,
	service_type INTEGER NOT NULL,
	kind         INTEGER NOT NULL, -- 1 write, 2 command.
	name         TEXT    NOT NULL, -- Command ID or the written attribute IDs.
	request      BLOB    NOT NULL, -- Marshalled clientsapi.ActionRequest holding only the action.
	status       INTEGER NOT NULL,
	details      TEXT    NOT NULL,
	done_ms      INTEGER NOT NULL
);
CREATE INDEX actions_device_ts ON actions (device_id, ts_ms);
CREATE INDEX actions_ts ON actions (ts_ms);
CREATE INDEX actions_action_id ON actions (action_id);

CREATE TABLE runs (
	id       INTEGER PRIMARY KEY,
	start_ms INTEGER NOT NULL,
	stop_ms  INTEGER NOT NULL
);
CREATE INDEX runs_start ON runs (start_ms);
`,
}

// Action kinds as stored.
const (
	actionKindWrite   = 1
	actionKindCommand = 2
)

// Store is the history database. It is safe for concurrent use: reads run in
// parallel with each other and with the single writer.
type Store struct {
	log *log.Context
	db  *sql.DB

	// wmu serialises writers. SQLite allows only one at a time, and queuing
	// them here avoids SQLITE_BUSY between the recorder, rollups and
	// retention instead of relying on the busy timeout.
	wmu sync.Mutex

	now func() time.Time // Nil means time.Now.

	// dirtyMs is the oldest sample time written since the last rollup, so
	// that run knows how far back a late sample reaches. Zero when clean.
	// Guarded by wmu.
	dirtyMs int64

	closeOnce sync.Once
}

// Open opens or creates the database at path, migrating it to the current
// layout.
func Open(path string) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("history path: %w", err)
	}
	// Create the file owner-only: SQLite gives its -wal and -shm files the
	// mode of the database, and this is every device's history.
	f, err := os.OpenFile(abs, os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create history database: %w", err)
	}
	f.Close()

	// Pragmas in the DSN apply to every pooled connection, not just the first.
	query := url.Values{}
	query.Add("_pragma", "busy_timeout(5000)")
	query.Add("_pragma", "journal_mode(WAL)")
	query.Add("_pragma", "synchronous(NORMAL)")
	dsn := (&url.URL{Scheme: "file", Path: abs, RawQuery: query.Encode()}).String()

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open history database: %w", err)
	}
	db.SetMaxOpenConns(4)

	store := &Store{
		log: log.NewContext(log.DefaultLogger, "history", log.DebugLevel),
		db:  db,
	}
	if err := store.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return store, nil
}

// Close closes the database.
func (store *Store) Close() error {
	var err error
	store.closeOnce.Do(func() {
		store.wmu.Lock()
		defer store.wmu.Unlock()
		err = store.db.Close()
	})
	return err
}

func (store *Store) clock() time.Time {
	if store.now != nil {
		return store.now()
	}
	return time.Now()
}

func (store *Store) migrate() error {
	ctx := context.Background()
	if _, err := store.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL) WITHOUT ROWID`); err != nil {
		return fmt.Errorf("create meta table: %w", err)
	}
	version, err := store.metaInt(ctx, store.db, schemaVersionKey)
	if err != nil {
		return err
	}
	if version > int64(len(migrations)) {
		return fmt.Errorf("history database has schema version %d, this build only knows %d", version, len(migrations))
	}
	for i := int(version); i < len(migrations); i++ {
		tx, err := store.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("migrate history to version %d: %w", i+1, err)
		}
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migrate history to version %d: %w", i+1, err)
		}
		if err := setMeta(ctx, tx, schemaVersionKey, int64(i+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("migrate history to version %d: %w", i+1, err)
		}
		store.log.Infof("history database migrated to schema version %d", i+1)
	}
	return nil
}

// querier is satisfied by *sql.DB and *sql.Tx.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// metaInt reads an integer meta value, zero when unset.
func (store *Store) metaInt(ctx context.Context, q querier, key string) (int64, error) {
	var text string
	err := q.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read meta %q: %w", key, err)
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("meta %q is not a number: %w", key, err)
	}
	return n, nil
}

func setMeta(ctx context.Context, e execer, key string, value int64) error {
	_, err := e.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, strconv.FormatInt(value, 10))
	if err != nil {
		return fmt.Errorf("write meta %q: %w", key, err)
	}
	return nil
}

// SeriesRow is a recorded series.
type SeriesRow struct {
	ID          int64
	DeviceID    string
	EndpointID  string
	ServiceID   string
	AttributeID string
	ServiceType clientsapi.Service_ServiceType
	Kind        clientsapi.HistorySeriesKind
	Unit        clientsapi.Unit
}

// EnsureSeries returns the ID of the series with the row's key, creating it
// from the row when it does not exist yet. An existing series keeps its kind,
// as its values already sit in the table for that kind. The unit and service
// type follow the latest attribute spec. The returned row is what is stored.
func (store *Store) EnsureSeries(row SeriesRow) (SeriesRow, error) {
	store.wmu.Lock()
	defer store.wmu.Unlock()

	ctx := context.Background()
	_, err := store.db.ExecContext(ctx, `
INSERT INTO series (device_id, endpoint_id, service_id, attribute_id, service_type, kind, unit)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (device_id, endpoint_id, service_id, attribute_id) DO NOTHING`,
		row.DeviceID, row.EndpointID, row.ServiceID, row.AttributeID, int32(row.ServiceType), int32(row.Kind), int32(row.Unit))
	if err != nil {
		return SeriesRow{}, fmt.Errorf("create series: %w", err)
	}
	var out SeriesRow
	var typ, kind, unit int32
	err = store.db.QueryRowContext(ctx, `
SELECT id, service_type, kind, unit FROM series
WHERE device_id = ? AND endpoint_id = ? AND service_id = ? AND attribute_id = ?`,
		row.DeviceID, row.EndpointID, row.ServiceID, row.AttributeID).Scan(&out.ID, &typ, &kind, &unit)
	if err != nil {
		return SeriesRow{}, fmt.Errorf("read series: %w", err)
	}
	out.DeviceID, out.EndpointID, out.ServiceID, out.AttributeID = row.DeviceID, row.EndpointID, row.ServiceID, row.AttributeID
	out.ServiceType, out.Kind, out.Unit = clientsapi.Service_ServiceType(typ), clientsapi.HistorySeriesKind(kind), clientsapi.Unit(unit)

	// An update without a spec has no unit, which says nothing about it.
	newUnit := row.Unit
	if newUnit == clientsapi.Unit_UNIT_UNDEFINED {
		newUnit = out.Unit
	}
	if out.Unit != newUnit || out.ServiceType != row.ServiceType {
		if _, err := store.db.ExecContext(ctx, `UPDATE series SET unit = ?, service_type = ? WHERE id = ?`, int32(newUnit), int32(row.ServiceType), out.ID); err != nil {
			return SeriesRow{}, fmt.Errorf("update series: %w", err)
		}
		out.Unit, out.ServiceType = newUnit, row.ServiceType
	}
	return out, nil
}

// SeriesLast is a series with its newest recorded value, used to seed the
// recorder's change detection.
type SeriesLast struct {
	SeriesRow
	Has  bool
	TsMs int64
	Num  float64 // Samples and counters.
	Text string  // States.
}

// LoadSeries returns every series with its newest recorded value.
func (store *Store) LoadSeries(ctx context.Context) ([]SeriesLast, error) {
	rows, err := store.db.QueryContext(ctx, `SELECT id, device_id, endpoint_id, service_id, attribute_id, service_type, kind, unit FROM series ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("load series: %w", err)
	}
	var out []SeriesLast
	for rows.Next() {
		var s SeriesLast
		var typ, kind, unit int32
		if err := rows.Scan(&s.ID, &s.DeviceID, &s.EndpointID, &s.ServiceID, &s.AttributeID, &typ, &kind, &unit); err != nil {
			rows.Close()
			return nil, fmt.Errorf("load series: %w", err)
		}
		s.ServiceType, s.Kind, s.Unit = clientsapi.Service_ServiceType(typ), clientsapi.HistorySeriesKind(kind), clientsapi.Unit(unit)
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("load series: %w", err)
	}
	rows.Close()

	for i := range out {
		s := &out[i]
		var err error
		switch s.Kind {
		case clientsapi.HistorySeriesKind_HISTORY_SERIES_KIND_STATE:
			err = store.db.QueryRowContext(ctx, `SELECT ts_ms, value FROM states WHERE series_id = ? ORDER BY ts_ms DESC LIMIT 1`, s.ID).Scan(&s.TsMs, &s.Text)
		default:
			err = store.db.QueryRowContext(ctx, `SELECT ts_ms, value FROM samples WHERE series_id = ? ORDER BY ts_ms DESC LIMIT 1`, s.ID).Scan(&s.TsMs, &s.Num)
		}
		switch {
		case err == nil:
			s.Has = true
		case errors.Is(err, sql.ErrNoRows):
		default:
			return nil, fmt.Errorf("load last value of series %d: %w", s.ID, err)
		}
	}
	return out, nil
}

// Row types of a Batch.
type (
	SampleRow struct {
		SeriesID int64
		TsMs     int64
		Value    float64
	}
	StateRow struct {
		SeriesID int64
		TsMs     int64
		Value    string
	}
	EventRow struct {
		TsMs        int64
		DeviceID    string
		EndpointID  string
		ServiceID   string
		ServiceType clientsapi.Service_ServiceType
		EventID     string
		Fields      []byte
	}
	ActionRow struct {
		TsMs        int64
		ActionID    string
		Origin      string
		OriginName  string
		DeviceID    string
		EndpointID  string
		ServiceID   string
		ServiceType clientsapi.Service_ServiceType
		Kind        int
		Name        string
		Request     []byte
	}
	// ActionUpdate sets the final status of an action already inserted, in
	// this batch or an earlier one.
	ActionUpdate struct {
		ActionID string
		Status   clientsapi.ActionResponse_ActionStatus
		Details  string
		DoneMs   int64
	}
)

// Batch is a set of rows written in one transaction.
type Batch struct {
	Samples       []SampleRow
	States        []StateRow
	Events        []EventRow
	Actions       []ActionRow
	ActionUpdates []ActionUpdate
}

// Len is the number of rows in the batch.
func (b *Batch) Len() int {
	return len(b.Samples) + len(b.States) + len(b.Events) + len(b.Actions) + len(b.ActionUpdates)
}

// Write inserts the batch in a single transaction. A sample or state at the
// time of an existing one replaces it. Inserts come before action updates, so
// an update may name an action inserted in the same batch.
func (store *Store) Write(ctx context.Context, b *Batch) error {
	if b.Len() == 0 {
		return nil
	}
	store.wmu.Lock()
	defer store.wmu.Unlock()

	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin history batch: %w", err)
	}
	defer tx.Rollback()

	if len(b.Samples) > 0 {
		stmt, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO samples (series_id, ts_ms, value) VALUES (?, ?, ?)`)
		if err != nil {
			return fmt.Errorf("prepare samples insert: %w", err)
		}
		for _, row := range b.Samples {
			if _, err := stmt.ExecContext(ctx, row.SeriesID, row.TsMs, row.Value); err != nil {
				stmt.Close()
				return fmt.Errorf("insert sample: %w", err)
			}
		}
		stmt.Close()
	}
	if len(b.States) > 0 {
		stmt, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO states (series_id, ts_ms, value) VALUES (?, ?, ?)`)
		if err != nil {
			return fmt.Errorf("prepare states insert: %w", err)
		}
		for _, row := range b.States {
			if _, err := stmt.ExecContext(ctx, row.SeriesID, row.TsMs, row.Value); err != nil {
				stmt.Close()
				return fmt.Errorf("insert state: %w", err)
			}
		}
		stmt.Close()
	}
	if len(b.Events) > 0 {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO events (ts_ms, device_id, endpoint_id, service_id, service_type, event_id, fields) VALUES (?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return fmt.Errorf("prepare events insert: %w", err)
		}
		for _, row := range b.Events {
			if _, err := stmt.ExecContext(ctx, row.TsMs, row.DeviceID, row.EndpointID, row.ServiceID, int32(row.ServiceType), row.EventID, nonNil(row.Fields)); err != nil {
				stmt.Close()
				return fmt.Errorf("insert event: %w", err)
			}
		}
		stmt.Close()
	}
	if len(b.Actions) > 0 {
		stmt, err := tx.PrepareContext(ctx, `
INSERT INTO actions (ts_ms, action_id, origin, origin_name, device_id, endpoint_id, service_id, service_type, kind, name, request, status, details, done_ms)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, '', 0)`)
		if err != nil {
			return fmt.Errorf("prepare actions insert: %w", err)
		}
		for _, row := range b.Actions {
			if _, err := stmt.ExecContext(ctx, row.TsMs, row.ActionID, row.Origin, row.OriginName, row.DeviceID, row.EndpointID, row.ServiceID, int32(row.ServiceType), row.Kind, row.Name, nonNil(row.Request)); err != nil {
				stmt.Close()
				return fmt.Errorf("insert action: %w", err)
			}
		}
		stmt.Close()
	}
	if len(b.ActionUpdates) > 0 {
		// Action IDs are random, so the newest row with the ID is the one.
		stmt, err := tx.PrepareContext(ctx, `
UPDATE actions SET status = ?, details = ?, done_ms = ?
WHERE id = (SELECT id FROM actions WHERE action_id = ? ORDER BY id DESC LIMIT 1)`)
		if err != nil {
			return fmt.Errorf("prepare actions update: %w", err)
		}
		for _, row := range b.ActionUpdates {
			if _, err := stmt.ExecContext(ctx, int32(row.Status), row.Details, row.DoneMs, row.ActionID); err != nil {
				stmt.Close()
				return fmt.Errorf("update action: %w", err)
			}
		}
		stmt.Close()
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit history batch: %w", err)
	}
	for _, row := range b.Samples {
		if store.dirtyMs == 0 || row.TsMs < store.dirtyMs {
			store.dirtyMs = row.TsMs
		}
	}
	return nil
}

// nonNil makes an empty blob an empty blob rather than NULL, which the
// columns refuse and which would fail the whole batch. A marshalled message
// with nothing set is empty.
func nonNil(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}

// StartRun records the start of a core run and returns its ID. Until
// TouchRun moves it, the run is taken to have stopped as it started.
func (store *Store) StartRun(ctx context.Context, now time.Time) (int64, error) {
	store.wmu.Lock()
	defer store.wmu.Unlock()

	ms := now.UnixMilli()
	res, err := store.db.ExecContext(ctx, `INSERT INTO runs (start_ms, stop_ms) VALUES (?, ?)`, ms, ms)
	if err != nil {
		return 0, fmt.Errorf("start run: %w", err)
	}
	return res.LastInsertId()
}

// TouchRun moves the stop time of a run forward. It is called every minute
// and on a clean shutdown, so a crash leaves the stop within a minute of the
// truth.
func (store *Store) TouchRun(ctx context.Context, id int64, now time.Time) error {
	store.wmu.Lock()
	defer store.wmu.Unlock()

	if _, err := store.db.ExecContext(ctx, `UPDATE runs SET stop_ms = MAX(stop_ms, ?) WHERE id = ?`, now.UnixMilli(), id); err != nil {
		return fmt.Errorf("touch run: %w", err)
	}
	return nil
}

// Gap is a period when the core was not running.
type Gap struct {
	StartMs int64
	EndMs   int64
}

// Gaps returns the periods between runs that overlap [startMs, endMs].
func (store *Store) Gaps(ctx context.Context, startMs, endMs int64) ([]Gap, error) {
	return queryGaps(ctx, store.db, startMs, endMs)
}

func queryGaps(ctx context.Context, q querier, startMs, endMs int64) ([]Gap, error) {
	// The runs either side of the window are needed too: the gap after the
	// one before may reach in, and the one after may end the gap the window
	// is inside.
	rows, err := q.QueryContext(ctx, `
SELECT start_ms, stop_ms FROM runs
WHERE start_ms >= COALESCE((SELECT MAX(start_ms) FROM runs WHERE start_ms < ?1), 0)
  AND start_ms <= COALESCE((SELECT MIN(start_ms) FROM runs WHERE start_ms > ?2), ?2)
ORDER BY start_ms`, startMs, endMs)
	if err != nil {
		return nil, fmt.Errorf("query runs: %w", err)
	}
	defer rows.Close()

	var gaps []Gap
	var prevStop int64
	first := true
	for rows.Next() {
		var start, stop int64
		if err := rows.Scan(&start, &stop); err != nil {
			return nil, fmt.Errorf("query runs: %w", err)
		}
		if !first && start > prevStop {
			gap := Gap{StartMs: prevStop, EndMs: start}
			if gap.EndMs > startMs && gap.StartMs < endMs {
				gaps = append(gaps, gap)
			}
		}
		first = false
		prevStop = max(prevStop, stop)
	}
	return gaps, rows.Err()
}
