package history

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jimjibone/log"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-api/values"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/core"
	"google.golang.org/protobuf/proto"
)

const (
	// Rows are written when this many are pending or the interval passes,
	// whichever is first, in one transaction. That keeps the number of
	// commits, and so flash wear, low.
	defaultFlushInterval = 2 * time.Second
	defaultFlushRows     = 1000

	// maxPendingRows bounds the memory held while the database refuses
	// writes. Past it the oldest rows are dropped.
	maxPendingRows = 100000

	// A sample stamped further ahead than this is taken to have a wrong
	// clock and is stamped on ingest instead, as it would otherwise sit ahead
	// of every real sample after it.
	maxFutureSkew = time.Minute

	// An action that gets no final status within this is recorded as timed
	// out. The device manager already ends every action it sends (see
	// core.DefaultActionFinalTimeout, restarted by each status), so this is
	// only a backstop and is well past that. A response that arrives before
	// its request is held for a short while for the request.
	openActionTTL    = time.Hour
	earlyResponseTTL = time.Minute
)

// RecorderOptions configure a Recorder. All are optional.
type RecorderOptions struct {
	Retention Retention

	// OriginName resolves the display name of an action origin ("user:alice")
	// when the action is recorded. Nil leaves the names empty.
	OriginName func(origin string) string

	// ServiceType finds the type of a service the recorder has not seen in an
	// update, for events and actions. Nil means it stays undefined.
	ServiceType func(deviceID, endpointID, serviceID string) clientsapi.Service_ServiceType

	FlushInterval time.Duration // Zero means 2s.
	FlushRows     int           // Zero means 1000.
	Now           func() time.Time
}

// Recorder writes the device updates, events and actions of a DeviceManager to
// a Store.
//
// It lives in the core rather than as a device stream client because only the
// core sees who sent an action.
type Recorder struct {
	log        *log.Context
	store      *Store
	classifier *Classifier
	opts       RecorderOptions

	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
	runID     int64

	// Everything below belongs to the recorder's goroutine (or, in tests,
	// to the caller driving the handlers).
	series         map[seriesKey]*seriesState
	serviceTypes   map[serviceKey]clientsapi.Service_ServiceType
	batch          Batch
	openActions    map[string]time.Time
	earlyResponses map[string]earlyResponse
}

type seriesKey struct {
	device, endpoint, service, attribute string
}

type serviceKey struct {
	device, endpoint, service string
}

// seriesState is what the recorder remembers of a series so it can record only
// changes: the series row and the newest value written.
type seriesState struct {
	id          int64
	kind        clientsapi.HistorySeriesKind
	unit        clientsapi.Unit
	serviceType clientsapi.Service_ServiceType

	has    bool
	lastTs int64
	num    float64
	text   string

	// rawTs is the timestamp the newest value arrived with, before it was
	// moved to keep same-millisecond changes apart (lastTs is where it was
	// written).
	rawTs int64
}

type earlyResponse struct {
	update ActionUpdate
	at     time.Time
}

// NewRecorder starts recording the updates, events and actions of the device
// manager to the store. Close stops it.
func NewRecorder(store *Store, devices *core.DeviceManager, opts RecorderOptions) (*Recorder, error) {
	if opts.ServiceType == nil {
		opts.ServiceType = deviceServiceType(devices)
	}
	rec, err := newRecorder(store, opts)
	if err != nil {
		return nil, err
	}

	// Subscribe before the goroutines start, so nothing between this returning
	// and them being scheduled is missed. The queues are unbounded, so a slow
	// recorder never blocks the device manager.
	updates := devices.GetDeviceUpdates()
	requests := devices.GetActionRequests()
	responses := devices.GetActionResponses()
	rejected := devices.GetRejectedActions()

	ctx, cancel := context.WithCancel(context.Background())
	rec.cancel = cancel

	rec.wg.Add(2)
	go func() {
		defer rec.wg.Done()
		defer updates.Close()
		defer requests.Close()
		defer responses.Close()
		defer rejected.Close()

		flush := time.NewTicker(rec.opts.FlushInterval)
		defer flush.Stop()
		updatesCh, requestsCh, responsesCh := updates.Sub(), requests.Sub(), responses.Sub()
		rejectedCh := rejected.Sub()

		handle := func(fn func()) { rec.safely(fn) }
		for {
			select {
			case <-ctx.Done():
				// Take what is already queued, then write it.
				for drained := false; !drained; {
					select {
					case u, ok := <-updatesCh:
						if ok {
							handle(func() { rec.handleDeviceUpdate(u.Update) })
						}
					case r, ok := <-requestsCh:
						if ok {
							handle(func() { rec.handleActionRequest(r) })
						}
					case r, ok := <-responsesCh:
						if ok {
							handle(func() { rec.handleActionResponse(r) })
						}
					case r, ok := <-rejectedCh:
						if ok {
							handle(func() { rec.handleRejectedAction(r) })
						}
					default:
						drained = true
					}
				}
				rec.flush()
				return

			case u, ok := <-updatesCh:
				if !ok {
					updatesCh = nil
					continue
				}
				// Removed devices keep their history, so removals are not
				// acted on.
				handle(func() { rec.handleDeviceUpdate(u.Update) })
			case r, ok := <-requestsCh:
				if !ok {
					requestsCh = nil
					continue
				}
				handle(func() { rec.handleActionRequest(r) })
			case r, ok := <-responsesCh:
				if !ok {
					responsesCh = nil
					continue
				}
				handle(func() { rec.handleActionResponse(r) })
			case r, ok := <-rejectedCh:
				if !ok {
					rejectedCh = nil
					continue
				}
				handle(func() { rec.handleRejectedAction(r) })

			case <-flush.C:
				rec.flush()
				rec.sweep()
			}
		}
	}()
	go func() {
		defer rec.wg.Done()
		rec.runJobs(ctx)
	}()
	return rec, nil
}

// newRecorder builds a recorder and seeds its change detection from the store,
// without starting anything. It records the start of a core run.
func newRecorder(store *Store, opts RecorderOptions) (*Recorder, error) {
	if opts.FlushInterval <= 0 {
		opts.FlushInterval = defaultFlushInterval
	}
	if opts.FlushRows <= 0 {
		opts.FlushRows = defaultFlushRows
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	rec := &Recorder{
		log:            log.NewContext(log.DefaultLogger, "history-recorder", log.DebugLevel),
		store:          store,
		classifier:     NewClassifier(),
		opts:           opts,
		cancel:         func() {},
		series:         make(map[seriesKey]*seriesState),
		serviceTypes:   make(map[serviceKey]clientsapi.Service_ServiceType),
		openActions:    make(map[string]time.Time),
		earlyResponses: make(map[string]earlyResponse),
	}

	ctx := context.Background()
	seeded, err := store.LoadSeries(ctx)
	if err != nil {
		return nil, fmt.Errorf("seed history recorder: %w", err)
	}
	for _, s := range seeded {
		rec.series[seriesKey{s.DeviceID, s.EndpointID, s.ServiceID, s.AttributeID}] = &seriesState{
			id: s.ID, kind: s.Kind, unit: s.Unit, serviceType: s.ServiceType,
			has: s.Has, lastTs: s.TsMs, rawTs: s.TsMs, num: s.Num, text: s.Text,
		}
	}
	rec.runID, err = store.StartRun(ctx, rec.opts.Now())
	if err != nil {
		return nil, err
	}
	rec.log.Infof("recording history: %d series, run %d", len(seeded), rec.runID)
	return rec, nil
}

// Close stops recording, writing what is pending, and marks the end of the
// core run. It does not close the store.
func (rec *Recorder) Close() {
	rec.closeOnce.Do(func() {
		rec.cancel()
		rec.wg.Wait()
		if err := rec.store.TouchRun(context.Background(), rec.runID, rec.opts.Now()); err != nil {
			rec.log.Errorf("failed to mark the end of the run: %s", err)
		}
	})
}

// runJobs does the periodic work: moving the end of the run forward, rolling
// up and enforcing retention.
func (rec *Recorder) runJobs(ctx context.Context) {
	rollup := time.NewTicker(time.Minute)
	defer rollup.Stop()
	retain := time.NewTicker(time.Hour)
	defer retain.Stop()

	// Catch up on what a stop left undone.
	rec.rollup(ctx)
	rec.retain(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-rollup.C:
			if err := rec.store.TouchRun(ctx, rec.runID, rec.opts.Now()); err != nil && ctx.Err() == nil {
				rec.log.Errorf("failed to heartbeat the run: %s", err)
			}
			rec.rollup(ctx)
		case <-retain.C:
			rec.retain(ctx)
		}
	}
}

func (rec *Recorder) rollup(ctx context.Context) {
	if err := rec.store.Rollup(ctx); err != nil && ctx.Err() == nil {
		rec.log.Errorf("rollup failed: %s", err)
	}
}

func (rec *Recorder) retain(ctx context.Context) {
	if err := rec.store.Retain(ctx, rec.opts.Retention); err != nil && ctx.Err() == nil {
		rec.log.Errorf("retention failed: %s", err)
	}
}

// safely runs a handler, so a panic on odd input costs that input rather than
// the recorder.
func (rec *Recorder) safely(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			rec.log.Errorf("recovered from panic while recording: %v", r)
		}
	}()
	fn()
}

// timestamp is the time of an observation in milliseconds: the time the bridge
// gave, or now when it gave none or one that cannot be right.
func (rec *Recorder) timestamp(t *clientsapi.TimeValue) int64 {
	now := rec.opts.Now()
	ts := values.TimeFromPb(t)
	if ts.IsZero() || ts.UnixMilli() <= 0 || ts.After(now.Add(maxFutureSkew)) {
		return now.UnixMilli()
	}
	return ts.UnixMilli()
}

// handleDeviceUpdate records the attribute changes and events of a device
// update. The update holds the whole merged state of the services it touches,
// so most attributes are unchanged and are skipped.
func (rec *Recorder) handleDeviceUpdate(upd *clientsapi.Device) {
	if upd == nil {
		return
	}
	for _, ep := range upd.GetEndpoints() {
		for _, srv := range ep.GetServices() {
			if srv == nil {
				continue
			}
			rec.serviceTypes[serviceKey{upd.GetId(), ep.GetId(), srv.GetId()}] = srv.GetTyp()
			for _, attr := range srv.GetAttrs() {
				rec.recordAttribute(upd.GetId(), ep.GetId(), srv, attr)
			}
		}
	}
	for _, ev := range upd.GetEvents() {
		rec.recordEvent(upd.GetId(), ev)
	}
	if rec.batch.Len() >= rec.opts.FlushRows {
		rec.flush()
	}
}

func (rec *Recorder) recordAttribute(deviceID, endpointID string, srv *clientsapi.Service, attr *clientsapi.Attribute) {
	if attr == nil || !values.IsSet(attr.GetValue()) {
		return
	}
	class, ok := rec.classifier.Classify(srv.GetTyp(), attr)
	if !ok {
		return
	}
	key := seriesKey{deviceID, endpointID, srv.GetId(), attr.GetId()}
	state := rec.series[key]

	// An existing series keeps its kind: its values are in that kind's table.
	kind := class.kind
	if state != nil {
		kind = state.kind
	}
	num, text, ok := convert(kind, attr.GetValue())
	if !ok {
		return
	}
	// Unchanged, the value carries forward. This includes the values bridges
	// resend when core starts: the seeded value carries across the downtime.
	if state != nil && state.has && state.num == num && state.text == text {
		return
	}

	if state == nil || (class.unit != clientsapi.Unit_UNIT_UNDEFINED && state.unit != class.unit) || state.serviceType != srv.GetTyp() {
		row, err := rec.store.EnsureSeries(SeriesRow{
			DeviceID: deviceID, EndpointID: endpointID, ServiceID: srv.GetId(), AttributeID: attr.GetId(),
			ServiceType: srv.GetTyp(), Kind: class.kind, Unit: class.unit,
		})
		if err != nil {
			rec.log.Errorf("failed to create series %s/%s/%s/%s: %s", deviceID, endpointID, srv.GetId(), attr.GetId(), err)
			return
		}
		if state == nil {
			state = &seriesState{}
			rec.series[key] = state
			if row.Kind != kind {
				// Created by someone else with another kind.
				kind = row.Kind
				if num, text, ok = convert(kind, attr.GetValue()); !ok {
					return
				}
			}
		}
		state.id, state.kind, state.unit, state.serviceType = row.ID, row.Kind, row.Unit, row.ServiceType
	}

	ts := rec.timestamp(attr.GetTime())
	rawTs := ts
	if state.has && (ts == state.lastTs || ts == state.rawTs) {
		// Rows are keyed by (series, ms), so another change in the same
		// millisecond would replace the one before. Keep them all, in order,
		// a millisecond apart.
		ts = state.lastTs + 1
	}
	if kind == clientsapi.HistorySeriesKind_HISTORY_SERIES_KIND_STATE {
		rec.batch.States = append(rec.batch.States, StateRow{SeriesID: state.id, TsMs: ts, Value: text})
	} else {
		rec.batch.Samples = append(rec.batch.Samples, SampleRow{SeriesID: state.id, TsMs: ts, Value: num})
	}
	// A late sample is stored but does not become the value to compare
	// against: the newer one is still the current value.
	if !state.has || ts >= state.lastTs {
		state.has, state.lastTs, state.rawTs, state.num, state.text = true, ts, rawTs, num, text
	}
}

// convert reads a value for a series of the kind. Only one of num and text is
// meaningful, the other is zero.
func convert(kind clientsapi.HistorySeriesKind, v *clientsapi.Value) (num float64, text string, ok bool) {
	if kind == clientsapi.HistorySeriesKind_HISTORY_SERIES_KIND_STATE {
		text, ok = stateText(v)
		return 0, text, ok
	}
	num, ok = numeric(v)
	return num, "", ok
}

func (rec *Recorder) recordEvent(deviceID string, ev *clientsapi.Event) {
	if ev == nil || ev.GetReplayed() || ev.GetId() == "" {
		return
	}
	fields, err := proto.Marshal(&clientsapi.Event{Fields: ev.GetFields()})
	if err != nil {
		rec.log.Warnf("failed to encode event %q of device %q: %s", ev.GetId(), deviceID, err)
		fields = nil
	}
	rec.batch.Events = append(rec.batch.Events, EventRow{
		TsMs:        rec.timestamp(ev.GetTime()),
		DeviceID:    deviceID,
		EndpointID:  ev.GetEndpointId(),
		ServiceID:   ev.GetServiceId(),
		ServiceType: rec.serviceType(deviceID, ev.GetEndpointId(), ev.GetServiceId()),
		EventID:     ev.GetId(),
		Fields:      fields,
	})
}

// serviceType is the type of a service, from the updates seen or else the
// lookup in the options.
func (rec *Recorder) serviceType(deviceID, endpointID, serviceID string) clientsapi.Service_ServiceType {
	if typ, found := rec.serviceTypes[serviceKey{deviceID, endpointID, serviceID}]; found {
		return typ
	}
	if rec.opts.ServiceType != nil {
		return rec.opts.ServiceType(deviceID, endpointID, serviceID)
	}
	return clientsapi.Service_UNDEFINED
}

// handleActionRequest records an action as it is sent. Its final status is
// added by handleActionResponse.
func (rec *Recorder) handleActionRequest(req core.ActionRequest) {
	pb := req.Request
	if pb == nil || pb.GetActionId() == "" {
		return
	}
	now := rec.opts.Now()
	row := ActionRow{
		TsMs:        now.UnixMilli(),
		ActionID:    pb.GetActionId(),
		Origin:      req.Origin,
		DeviceID:    pb.GetDeviceId(),
		EndpointID:  pb.GetEndpointId(),
		ServiceID:   pb.GetServiceId(),
		ServiceType: rec.serviceType(pb.GetDeviceId(), pb.GetEndpointId(), pb.GetServiceId()),
	}
	if rec.opts.OriginName != nil && req.Origin != "" {
		row.OriginName = rec.opts.OriginName(req.Origin)
	}

	// Only the write or command is kept: the IDs are columns.
	only := &clientsapi.ActionRequest{}
	switch action := pb.GetAction().(type) {
	case *clientsapi.ActionRequest_Write:
		row.Kind = actionKindWrite
		ids := make([]string, 0, len(action.Write.GetValues()))
		for _, v := range action.Write.GetValues() {
			ids = append(ids, v.GetId())
		}
		row.Name = strings.Join(ids, ",")
		only.Action = action
	case *clientsapi.ActionRequest_Command:
		row.Kind = actionKindCommand
		row.Name = action.Command.GetId()
		only.Action = action
	}
	request, err := proto.Marshal(only)
	if err != nil {
		rec.log.Warnf("failed to encode action %q: %s", row.ActionID, err)
	}
	row.Request = request
	rec.batch.Actions = append(rec.batch.Actions, row)

	// The response may have been taken off its queue before this request
	// was taken off its own.
	if early, found := rec.earlyResponses[row.ActionID]; found {
		delete(rec.earlyResponses, row.ActionID)
		rec.batch.ActionUpdates = append(rec.batch.ActionUpdates, early.update)
		return
	}
	rec.openActions[row.ActionID] = now
}

// handleActionResponse records the final status of an action. Progress
// statuses (queued, sent) are not kept.
func (rec *Recorder) handleActionResponse(res core.ActionResponse) {
	pb := res.Response
	if pb == nil || pb.GetStatus() < clientsapi.ActionResponse_COMPLETE {
		return
	}
	now := rec.opts.Now()
	update := ActionUpdate{ActionID: pb.GetActionId(), Status: pb.GetStatus(), Details: pb.GetDetails(), DoneMs: now.UnixMilli()}
	if _, open := rec.openActions[update.ActionID]; open {
		delete(rec.openActions, update.ActionID)
		rec.batch.ActionUpdates = append(rec.batch.ActionUpdates, update)
		return
	}
	if len(rec.earlyResponses) < maxPendingRows {
		rec.earlyResponses[update.ActionID] = earlyResponse{update: update, at: now}
	}
}

// handleRejectedAction records an action refused before dispatch, with the
// final status its sender got.
func (rec *Recorder) handleRejectedAction(r core.RejectedAction) {
	rec.handleActionRequest(r.ActionRequest)
	rec.handleActionResponse(core.ActionResponse{ClientID: r.ClientID, Response: r.Response})
}

// sweep ends actions that got no final status in time, as timed out, and
// forgets responses that were never claimed, so neither map grows without
// bound.
func (rec *Recorder) sweep() {
	now := rec.opts.Now()
	for id, at := range rec.openActions {
		if now.Sub(at) > openActionTTL {
			delete(rec.openActions, id)
			rec.batch.ActionUpdates = append(rec.batch.ActionUpdates, ActionUpdate{
				ActionID: id,
				Status:   clientsapi.ActionResponse_TIMEOUT,
				Details:  "no final status received",
				DoneMs:   now.UnixMilli(),
			})
		}
	}
	for id, early := range rec.earlyResponses {
		if now.Sub(early.at) > earlyResponseTTL {
			delete(rec.earlyResponses, id)
		}
	}
}

// flush writes the pending rows in one transaction. On failure they stay
// pending and are retried with the next flush.
func (rec *Recorder) flush() {
	if rec.batch.Len() == 0 {
		return
	}
	if err := rec.store.Write(context.Background(), &rec.batch); err != nil {
		rec.log.Errorf("failed to write %d history rows: %s", rec.batch.Len(), err)
		if rec.batch.Len() > maxPendingRows {
			rec.log.Errorf("dropping %d history rows", rec.batch.Len())
			rec.batch = Batch{}
		}
		return
	}
	rec.batch = Batch{}
}

// deviceServiceType finds the type of a service in the device manager's
// current state.
func deviceServiceType(devices *core.DeviceManager) func(deviceID, endpointID, serviceID string) clientsapi.Service_ServiceType {
	return func(deviceID, endpointID, serviceID string) clientsapi.Service_ServiceType {
		dev := devices.GetDevice(deviceID)
		for _, ep := range dev.GetEndpoints() {
			if ep.GetId() != endpointID {
				continue
			}
			for _, srv := range ep.GetServices() {
				if srv.GetId() == serviceID {
					return srv.GetTyp()
				}
			}
		}
		return clientsapi.Service_UNDEFINED
	}
}

// NewOriginNamer resolves the display name of an action origin: the user's
// name, the client's name or the group's name.
func NewOriginNamer(users *core.UserManager, clients *core.ClientManager, groups *core.GroupManager) func(origin string) string {
	return func(origin string) string {
		kind, id, _ := strings.Cut(origin, ":")
		switch kind {
		case "user":
			if user := users.Find(id); user != nil {
				if user.Fullname != "" {
					return user.Fullname
				}
				return user.Username
			}
		case "client":
			if client := clients.FindClient(id); client != nil {
				return client.Name
			}
		case "group":
			if name, ok := groups.GroupName(id); ok {
				return name
			}
		}
		return ""
	}
}
