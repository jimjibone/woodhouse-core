package history

import (
	"context"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
)

// Cursor marks a position in the newest-first order of events or actions: the
// last row of the previous page. Rows are ordered by time then ID.
type Cursor struct {
	TsMs int64
	ID   int64
}

// Token encodes the cursor as an opaque page token.
func (c Cursor) Token() string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(c.TsMs, 10) + ":" + strconv.FormatInt(c.ID, 10)))
}

// ParseToken decodes a page token. The empty token is the start: no cursor.
func ParseToken(token string) (*Cursor, error) {
	if token == "" {
		return nil, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil, fmt.Errorf("invalid page token")
	}
	ts, id, found := strings.Cut(string(raw), ":")
	if !found {
		return nil, fmt.Errorf("invalid page token")
	}
	c := &Cursor{}
	if c.TsMs, err = strconv.ParseInt(ts, 10, 64); err != nil {
		return nil, fmt.Errorf("invalid page token")
	}
	if c.ID, err = strconv.ParseInt(id, 10, 64); err != nil {
		return nil, fmt.Errorf("invalid page token")
	}
	return c, nil
}

// RecordFilter selects events or actions. As for SeriesFilter, set fields
// must all match and a list matches any entry.
type RecordFilter struct {
	DeviceIDs    []string
	EndpointID   string
	ServiceTypes []clientsapi.Service_ServiceType
	ServiceIDs   []string
	EventIDs     []string // Events only.
	StartMs      int64    // Zero for no lower bound.
	EndMs        int64    // Zero for no upper bound.
	Limit        int
	After        *Cursor
}

func (f RecordFilter) where(events bool) *whereBuilder {
	w := SeriesFilter{DeviceIDs: f.DeviceIDs, EndpointID: f.EndpointID, ServiceTypes: f.ServiceTypes, ServiceIDs: f.ServiceIDs}.where("")
	if events {
		w.in("event_id", len(f.EventIDs), func(i int) any { return f.EventIDs[i] })
	}
	if f.StartMs > 0 {
		w.conds = append(w.conds, "ts_ms >= ?")
		w.args = append(w.args, f.StartMs)
	}
	if f.EndMs > 0 {
		w.conds = append(w.conds, "ts_ms <= ?")
		w.args = append(w.args, f.EndMs)
	}
	if f.After != nil {
		w.conds = append(w.conds, "(ts_ms < ? OR (ts_ms = ? AND id < ?))")
		w.args = append(w.args, f.After.TsMs, f.After.TsMs, f.After.ID)
	}
	return w
}

// EventRecord is a stored event.
type EventRecord struct {
	ID int64
	EventRow
}

// ActionRecord is a stored action.
type ActionRecord struct {
	ID int64
	ActionRow
	Status  clientsapi.ActionResponse_ActionStatus
	Details string
	DoneMs  int64
}

// QueryEvents returns up to f.Limit events, newest first, and the cursor of
// the page's last row when there are more. keep, if set, drops events it
// rejects (the service uses it for zone membership); rows it drops do not
// count towards the limit.
func (store *Store) QueryEvents(ctx context.Context, f RecordFilter, keep func(deviceID, endpointID string) bool) ([]EventRecord, *Cursor, error) {
	const cols = `id, ts_ms, device_id, endpoint_id, service_id, service_type, event_id, fields`
	return queryPage(ctx, store, "events", cols, f, true, keep, func(rows rowScanner) (rec EventRecord, cur Cursor, err error) {
		var typ int32
		err = rows.Scan(&rec.ID, &rec.TsMs, &rec.DeviceID, &rec.EndpointID, &rec.ServiceID, &typ, &rec.EventID, &rec.Fields)
		rec.ServiceType = clientsapi.Service_ServiceType(typ)
		return rec, Cursor{TsMs: rec.TsMs, ID: rec.ID}, err
	}, func(rec EventRecord) (string, string) { return rec.DeviceID, rec.EndpointID })
}

// QueryActions is QueryEvents for actions.
func (store *Store) QueryActions(ctx context.Context, f RecordFilter, keep func(deviceID, endpointID string) bool) ([]ActionRecord, *Cursor, error) {
	const cols = `id, ts_ms, action_id, origin, origin_name, device_id, endpoint_id, service_id, service_type, kind, name, request, status, details, done_ms`
	return queryPage(ctx, store, "actions", cols, f, false, keep, func(rows rowScanner) (rec ActionRecord, cur Cursor, err error) {
		var typ, status int32
		err = rows.Scan(&rec.ID, &rec.TsMs, &rec.ActionID, &rec.Origin, &rec.OriginName, &rec.DeviceID, &rec.EndpointID, &rec.ServiceID, &typ, &rec.Kind, &rec.Name, &rec.Request, &status, &rec.Details, &rec.DoneMs)
		rec.ServiceType = clientsapi.Service_ServiceType(typ)
		rec.Status = clientsapi.ActionResponse_ActionStatus(status)
		return rec, Cursor{TsMs: rec.TsMs, ID: rec.ID}, err
	}, func(rec ActionRecord) (string, string) { return rec.DeviceID, rec.EndpointID })
}

type rowScanner interface {
	Scan(dest ...any) error
}

// minScanBatch is how many rows are read at a time when a keep filter may drop
// some of them.
const minScanBatch = 100

// queryPage reads newest-first batches of table until it has a page of
// f.Limit rows that keep accepts, and learns whether a further one exists by
// reading one past it.
func queryPage[T any](
	ctx context.Context, store *Store, table, cols string, f RecordFilter, events bool,
	keep func(deviceID, endpointID string) bool,
	scan func(rowScanner) (T, Cursor, error),
	where func(T) (deviceID, endpointID string),
) ([]T, *Cursor, error) {
	if f.Limit <= 0 {
		f.Limit = 100
	}
	batch := max(f.Limit+1, minScanBatch)

	var out []T
	var lastKept Cursor
	for {
		w := f.where(events)
		args := append(w.args, batch)
		rows, err := store.db.QueryContext(ctx, `SELECT `+cols+` FROM `+table+w.clause()+` ORDER BY ts_ms DESC, id DESC LIMIT ?`, args...)
		if err != nil {
			return nil, nil, fmt.Errorf("query %s: %w", table, err)
		}
		n := 0
		var last Cursor
		for rows.Next() {
			n++
			rec, cur, err := scan(rows)
			if err != nil {
				rows.Close()
				return nil, nil, fmt.Errorf("read %s: %w", table, err)
			}
			last = cur
			if keep != nil {
				if dev, ep := where(rec); !keep(dev, ep) {
					continue
				}
			}
			if len(out) == f.Limit {
				// One past the page: there is a next page, starting after
				// the last row kept.
				rows.Close()
				return out, &lastKept, nil
			}
			out = append(out, rec)
			lastKept = cur
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, nil, fmt.Errorf("query %s: %w", table, err)
		}
		if n < batch {
			return out, nil, nil
		}
		f.After = &last
	}
}
