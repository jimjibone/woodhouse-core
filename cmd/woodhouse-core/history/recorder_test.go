package history

import (
	"context"
	"math"
	"slices"
	"testing"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-api/values"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/core"
)

// newTestRecorder returns a recorder that is driven by calling its handlers.
func newTestRecorder(t *testing.T, store *Store, clock *fakeClock, opts RecorderOptions) *Recorder {
	t.Helper()
	opts.Now = clock.Now
	rec, err := newRecorder(store, opts)
	if err != nil {
		t.Fatalf("newRecorder: %s", err)
	}
	return rec
}

func seriesByAttr(t *testing.T, store *Store, device, attribute string) SeriesRow {
	t.Helper()
	rows, err := store.FindSeries(context.Background(), SeriesFilter{DeviceIDs: []string{device}, AttributeIDs: []string{attribute}}, nil)
	if err != nil || len(rows) != 1 {
		t.Fatalf("series %s/%s: %d rows, %v", device, attribute, len(rows), err)
	}
	return rows[0]
}

func allSamples(t *testing.T, store *Store, s SeriesRow) []point {
	t.Helper()
	pts, err := store.rawPoints(context.Background(), s.ID, 0, math.MaxInt64)
	if err != nil {
		t.Fatal(err)
	}
	return pts
}

func TestRecorderKeepsChangesInTheSameMillisecond(t *testing.T) {
	clock := newClock(baseMs)
	store, _ := openTestStore(t, clock)
	rec := newTestRecorder(t, store, clock, RecorderOptions{})
	temp := func(v float64) *clientsapi.Device {
		return deviceUpdate("dev-a", "0", clientsapi.Service_TEMPERATURE, "temperature", floatAttr("temperature", v, baseMs))
	}
	motion := func(v bool) *clientsapi.Device {
		return deviceUpdate("dev-a", "0", clientsapi.Service_MOTION, "motion", boolAttr("motion", v, baseMs))
	}
	// Three changes stamped in one millisecond, e.g. by the device manager's
	// ingest time.
	rec.handleDeviceUpdate(temp(20))
	rec.handleDeviceUpdate(temp(21))
	rec.handleDeviceUpdate(temp(22))
	rec.handleDeviceUpdate(motion(true))
	rec.handleDeviceUpdate(motion(false))
	rec.flush()

	got := allSamples(t, store, seriesByAttr(t, store, "dev-a", "temperature"))
	want := []point{{baseMs, 20}, {baseMs + 1, 21}, {baseMs + 2, 22}}
	if !slices.Equal(got, want) {
		t.Errorf("samples = %v, want %v", got, want)
	}
	s := seriesByAttr(t, store, "dev-a", "motion")
	if changes, _ := store.QueryStates(context.Background(), s.ID, baseMs, baseMs+hourMs); len(changes) != 2 {
		t.Errorf("motion states = %v, want both", changes)
	}
}

func TestRecorderRecordsOnlyChanges(t *testing.T) {
	clock := newClock(baseMs + hourMs)
	store, _ := openTestStore(t, clock)
	rec := newTestRecorder(t, store, clock, RecorderOptions{})

	temp := func(v float64, at int64) *clientsapi.Device {
		return deviceUpdate("dev-a", "0", clientsapi.Service_TEMPERATURE, "temperature", floatAttr("temperature", v, at))
	}
	// The device manager sends whole merged services, so the same value comes
	// round again with each update that touches a sibling attribute.
	for _, upd := range []*clientsapi.Device{
		temp(20, baseMs),
		temp(20, baseMs+10*sec), // Same value, newer time: carried forward.
		temp(21.5, baseMs+20*sec),
		temp(21.5, baseMs+20*sec),
		temp(19, baseMs+30*sec),
	} {
		rec.handleDeviceUpdate(upd)
	}
	rec.flush()

	s := seriesByAttr(t, store, "dev-a", "temperature")
	if s.Kind != kindSample || s.Unit != clientsapi.Unit_UNIT_CELSIUS || s.ServiceType != clientsapi.Service_TEMPERATURE {
		t.Errorf("series = %+v", s)
	}
	got := allSamples(t, store, s)
	want := []point{{baseMs, 20}, {baseMs + 20*sec, 21.5}, {baseMs + 30*sec, 19}}
	if len(got) != len(want) {
		t.Fatalf("samples = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("sample %d = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestRecorderKinds(t *testing.T) {
	clock := newClock(baseMs + hourMs)
	store, _ := openTestStore(t, clock)
	rec := newTestRecorder(t, store, clock, RecorderOptions{})
	at := baseMs

	durationAttr := &clientsapi.Attribute{
		Id:    "uptime",
		Spec:  &clientsapi.Spec{Kind: &clientsapi.Spec_Duration{Duration: &clientsapi.DurationSpec{}}},
		Value: values.Duration(1500 * time.Millisecond),
		Time:  values.TimeToPb(time.UnixMilli(at)),
	}
	intAttr := &clientsapi.Attribute{
		Id:    "level",
		Spec:  &clientsapi.Spec{Kind: &clientsapi.Spec_Int{Int: &clientsapi.IntSpec{Unit: clientsapi.Unit_UNIT_PERCENTAGE}}},
		Value: values.Int(42),
		Time:  values.TimeToPb(time.UnixMilli(at)),
	}
	textAttr := &clientsapi.Attribute{
		Id:    "title",
		Spec:  &clientsapi.Spec{Kind: &clientsapi.Spec_Text{Text: &clientsapi.TextSpec{}}},
		Value: values.Text("hello"),
		Time:  values.TimeToPb(time.UnixMilli(at)),
	}
	timeAttr := &clientsapi.Attribute{
		Id:    "stamp",
		Spec:  &clientsapi.Spec{Kind: &clientsapi.Spec_Time{Time: &clientsapi.TimeSpec{}}},
		Value: values.Time(time.UnixMilli(at)),
	}
	enumAttr := &clientsapi.Attribute{
		Id:    "mode",
		Spec:  &clientsapi.Spec{Kind: &clientsapi.Spec_Enum{Enum: &clientsapi.EnumSpec{Options: []string{"auto", "manual"}}}},
		Value: values.Enum("manual"),
		Time:  values.TimeToPb(time.UnixMilli(at)),
	}
	energy := &clientsapi.Attribute{
		Id:    "energy",
		Spec:  &clientsapi.Spec{Kind: &clientsapi.Spec_Float{Float: &clientsapi.FloatSpec{Unit: clientsapi.Unit_UNIT_KILOWATT_HOURS}}},
		Value: values.Float(12.5),
		Time:  values.TimeToPb(time.UnixMilli(at)),
	}

	for _, upd := range []*clientsapi.Device{
		deviceUpdate("dev-a", "0", clientsapi.Service_GENERIC, "generic", durationAttr, intAttr, textAttr, timeAttr, enumAttr),
		deviceUpdate("dev-a", "0", clientsapi.Service_POWER_METER, "power_meter", energy, floatAttr("power", 100, at)),
		deviceUpdate("dev-a", "0", clientsapi.Service_ONLINE, "online", boolAttr("online", true, at),
			&clientsapi.Attribute{Id: "last_seen", Value: values.Time(time.UnixMilli(at))}),
		deviceUpdate("dev-a", "0", clientsapi.Service_MOTION, "motion", boolAttr("motion", true, at)),
		deviceUpdate("dev-a", "0", clientsapi.Service_CAMERA, "camera", &clientsapi.Attribute{
			Id: "image", Spec: &clientsapi.Spec{Kind: &clientsapi.Spec_Image{Image: &clientsapi.ImageSpec{}}}, Value: values.Image(),
		}),
	} {
		rec.handleDeviceUpdate(upd)
	}
	rec.flush()

	tests := []struct {
		attribute string
		wantKind  clientsapi.HistorySeriesKind
		wantUnit  clientsapi.Unit
		numeric   float64
		state     string
	}{
		{"uptime", kindSample, clientsapi.Unit_UNIT_SECONDS, 1.5, ""},
		{"level", kindSample, clientsapi.Unit_UNIT_PERCENTAGE, 42, ""},
		{"title", kindState, clientsapi.Unit_UNIT_UNDEFINED, 0, "hello"},
		{"mode", kindState, clientsapi.Unit_UNIT_UNDEFINED, 0, "manual"},
		{"energy", kindCounter, clientsapi.Unit_UNIT_KILOWATT_HOURS, 12.5, ""},
		{"power", kindSample, clientsapi.Unit_UNIT_CELSIUS, 100, ""}, // The test attribute helper's unit.
		{"online", kindState, clientsapi.Unit_UNIT_UNDEFINED, 0, "true"},
		{"motion", kindState, clientsapi.Unit_UNIT_UNDEFINED, 0, "true"},
	}
	for _, test := range tests {
		t.Run(test.attribute, func(t *testing.T) {
			s := seriesByAttr(t, store, "dev-a", test.attribute)
			if s.Kind != test.wantKind || s.Unit != test.wantUnit {
				t.Errorf("series = kind %v unit %v, want kind %v unit %v", s.Kind, s.Unit, test.wantKind, test.wantUnit)
			}
			if test.wantKind == kindState {
				changes, err := store.QueryStates(context.Background(), s.ID, baseMs, baseMs+hourMs)
				if err != nil || len(changes) != 1 || changes[0].Value != test.state {
					t.Errorf("states = %v, %v, want %q", changes, err, test.state)
				}
				return
			}
			pts := allSamples(t, store, s)
			if len(pts) != 1 || pts[0].v != test.numeric {
				t.Errorf("samples = %v, want %v", pts, test.numeric)
			}
		})
	}

	// Not recorded: the schema says none (online.last_seen) or the type has
	// no sensible series (time, image).
	for _, attribute := range []string{"last_seen", "stamp", "image"} {
		rows, err := store.FindSeries(context.Background(), SeriesFilter{AttributeIDs: []string{attribute}}, nil)
		if err != nil || len(rows) != 0 {
			t.Errorf("attribute %q was recorded: %v, %v", attribute, rows, err)
		}
	}
}

func TestRecorderTimestamps(t *testing.T) {
	now := baseMs + hourMs
	tests := []struct {
		name string
		time *clientsapi.TimeValue
		want int64
	}{
		{"bridge sample time", values.TimeToPb(time.UnixMilli(now - 5*min1)), now - 5*min1},
		{"no time is ingest time", nil, now},
		{"zero time is ingest time", &clientsapi.TimeValue{}, now},
		{"a little ahead is kept", values.TimeToPb(time.UnixMilli(now + 30*sec)), now + 30*sec},
		{"far in the future is ingest time", values.TimeToPb(time.UnixMilli(now + 2*hourMs)), now},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clock := newClock(now)
			store, _ := openTestStore(t, clock)
			rec := newTestRecorder(t, store, clock, RecorderOptions{})
			attr := floatAttr("temperature", 20, 0)
			attr.Time = test.time
			rec.handleDeviceUpdate(deviceUpdate("dev-a", "0", clientsapi.Service_TEMPERATURE, "temperature", attr))
			rec.flush()
			pts := allSamples(t, store, seriesByAttr(t, store, "dev-a", "temperature"))
			if len(pts) != 1 || pts[0].ts != test.want {
				t.Errorf("samples = %v, want ts %d", pts, test.want)
			}
		})
	}
}

func TestRecorderSurvivesOddInput(t *testing.T) {
	clock := newClock(baseMs + hourMs)
	store, _ := openTestStore(t, clock)
	rec := newTestRecorder(t, store, clock, RecorderOptions{})

	nan := floatAttr("temperature", math.NaN(), baseMs)
	inf := floatAttr("temperature", math.Inf(1), baseMs)
	unset := &clientsapi.Attribute{Id: "temperature"}
	wrongType := boolAttr("temperature", true, baseMs) // A bool where the schema says float.
	for _, upd := range []*clientsapi.Device{
		nil,
		{},
		{Id: "dev-a", Endpoints: []*clientsapi.Endpoint{nil, {Id: "0", Services: []*clientsapi.Service{nil, {Id: "temperature", Typ: clientsapi.Service_TEMPERATURE, Attrs: []*clientsapi.Attribute{nil, unset}}}}}},
		{Id: "dev-a", Events: []*clientsapi.Event{nil, {Id: ""}}},
		deviceUpdate("dev-a", "0", clientsapi.Service_TEMPERATURE, "temperature", nan),
		deviceUpdate("dev-a", "0", clientsapi.Service_TEMPERATURE, "temperature", inf),
		deviceUpdate("dev-a", "0", clientsapi.Service_UNDEFINED, "", wrongType),
		deviceUpdate("dev-a", "0", 9999, "temperature", floatAttr("temperature", 1, baseMs)),
	} {
		rec.safely(func() { rec.handleDeviceUpdate(upd) })
	}
	rec.handleActionRequest(core.ActionRequest{})
	rec.handleActionResponse(core.ActionResponse{})
	rec.handleActionResponse(core.ActionResponse{Offline: true})
	rec.safely(func() { panic("a handler panicked") })
	rec.flush()

	// The NaN and Inf must not have poisoned the batch (SQLite stores them
	// as NULL, which the column refuses).
	rows, err := store.FindSeries(context.Background(), SeriesFilter{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range rows {
		for _, p := range allSamples(t, store, s) {
			if math.IsNaN(p.v) || math.IsInf(p.v, 0) {
				t.Errorf("series %s has a non finite sample %v", s.AttributeID, p)
			}
		}
	}
}

func TestRecorderSeedsFromStoreAfterRestart(t *testing.T) {
	clock := newClock(baseMs + hourMs)
	store, _ := openTestStore(t, clock)
	temp := func(v float64, at int64) *clientsapi.Device {
		return deviceUpdate("dev-a", "0", clientsapi.Service_TEMPERATURE, "temperature", floatAttr("temperature", v, at))
	}
	motion := func(v bool, at int64) *clientsapi.Device {
		return deviceUpdate("dev-a", "0", clientsapi.Service_MOTION, "motion", boolAttr("motion", v, at))
	}

	clock.Set(baseMs)
	first := newTestRecorder(t, store, clock, RecorderOptions{})
	first.handleDeviceUpdate(temp(20, baseMs))
	first.handleDeviceUpdate(motion(true, baseMs))
	first.flush()

	// A new recorder on the same store after downtime: the bridges report
	// their full state again on reconnect, some with their cached sample time
	// from before the restart. Unchanged values write nothing (they carry
	// across the downtime); only the change does.
	restart := baseMs + 10*min1
	clock.Set(restart)
	second := newTestRecorder(t, store, clock, RecorderOptions{})
	second.handleDeviceUpdate(temp(20, baseMs))
	second.handleDeviceUpdate(motion(true, baseMs))
	second.handleDeviceUpdate(temp(20, restart+sec))
	second.handleDeviceUpdate(motion(true, restart+sec))
	second.handleDeviceUpdate(temp(22, restart+min1))
	second.flush()

	got := allSamples(t, store, seriesByAttr(t, store, "dev-a", "temperature"))
	want := []point{{baseMs, 20}, {restart + min1, 22}}
	if !slices.Equal(got, want) {
		t.Errorf("temperature samples = %v, want %v (first run, change)", got, want)
	}
	s := seriesByAttr(t, store, "dev-a", "motion")
	if changes, _ := store.QueryStates(context.Background(), s.ID, baseMs, baseMs+hourMs); len(changes) != 1 {
		t.Errorf("motion states = %v, want one (first run only)", changes)
	}

	// Two runs were recorded, so there is a gap between them.
	var runs int
	store.db.QueryRow(`SELECT COUNT(*) FROM runs`).Scan(&runs)
	if runs != 2 {
		t.Errorf("runs = %d, want 2", runs)
	}
}

func TestRecorderLateSampleDoesNotBecomeCurrent(t *testing.T) {
	clock := newClock(baseMs + hourMs)
	store, _ := openTestStore(t, clock)
	rec := newTestRecorder(t, store, clock, RecorderOptions{})
	temp := func(v float64, at int64) *clientsapi.Device {
		return deviceUpdate("dev-a", "0", clientsapi.Service_TEMPERATURE, "temperature", floatAttr("temperature", v, at))
	}
	rec.handleDeviceUpdate(temp(20, baseMs+10*sec))
	rec.handleDeviceUpdate(temp(25, baseMs)) // Reported late, stamped earlier.
	rec.handleDeviceUpdate(temp(20, baseMs+20*sec))
	rec.flush()

	// The late 25 is stored at its own time, but 20 is still the current
	// value, so the third report changes nothing.
	got := allSamples(t, store, seriesByAttr(t, store, "dev-a", "temperature"))
	want := []point{{baseMs, 25}, {baseMs + 10*sec, 20}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("samples = %v, want %v", got, want)
	}
}

func TestRecorderFlushesAtRowLimit(t *testing.T) {
	clock := newClock(baseMs + hourMs)
	store, _ := openTestStore(t, clock)
	rec := newTestRecorder(t, store, clock, RecorderOptions{FlushRows: 3})

	for i := 0; i < 5; i++ {
		rec.handleDeviceUpdate(deviceUpdate("dev-a", "0", clientsapi.Service_TEMPERATURE, "temperature", floatAttr("temperature", float64(i), baseMs+int64(i)*sec)))
	}
	// Three rows hit the limit and were written without a flush call.
	if got := len(allSamples(t, store, seriesByAttr(t, store, "dev-a", "temperature"))); got != 3 {
		t.Errorf("written before flush = %d, want 3", got)
	}
	if rec.batch.Len() != 2 {
		t.Errorf("pending = %d, want 2", rec.batch.Len())
	}
}

func TestRecorderEvents(t *testing.T) {
	clock := newClock(baseMs + hourMs)
	store, _ := openTestStore(t, clock)
	rec := newTestRecorder(t, store, clock, RecorderOptions{
		ServiceType: func(device, endpoint, service string) clientsapi.Service_ServiceType {
			if device == "dev-b" {
				return clientsapi.Service_ROTARY
			}
			return clientsapi.Service_UNDEFINED
		},
	})

	// The service type of dev-a is learned from its state update; dev-b's comes
	// from the lookup.
	rec.handleDeviceUpdate(deviceUpdate("dev-a", "1", clientsapi.Service_BUTTON, "button"))
	rec.handleDeviceUpdate(&clientsapi.Device{Id: "dev-a", Events: []*clientsapi.Event{
		{EndpointId: "1", ServiceId: "button", Id: "multi_press", Fields: []*clientsapi.FieldValue{values.Field("count", values.Int(2))}, Time: values.TimeToPb(time.UnixMilli(baseMs + 5*sec))},
		{EndpointId: "1", ServiceId: "button", Id: "press", Replayed: true}, // Replayed: recorded when it was live.
	}})
	rec.handleDeviceUpdate(&clientsapi.Device{Id: "dev-b", Events: []*clientsapi.Event{{EndpointId: "0", ServiceId: "rotary", Id: "turn"}}})
	rec.flush()

	records, next, err := store.QueryEvents(context.Background(), RecordFilter{Limit: 10}, nil)
	if err != nil || next != nil {
		t.Fatalf("QueryEvents: %v, %v", next, err)
	}
	if len(records) != 2 {
		t.Fatalf("events = %+v, want 2 (the replayed one is skipped)", records)
	}
	byDevice := map[string]EventRecord{}
	for _, r := range records {
		byDevice[r.DeviceID] = r
	}
	a := byDevice["dev-a"]
	if a.EventID != "multi_press" || a.ServiceType != clientsapi.Service_BUTTON || a.TsMs != baseMs+5*sec {
		t.Errorf("dev-a event = %+v", a)
	}
	if b := byDevice["dev-b"]; b.ServiceType != clientsapi.Service_ROTARY || b.TsMs != baseMs+hourMs {
		t.Errorf("dev-b event = %+v", b)
	}
}

func TestRecorderActions(t *testing.T) {
	clock := newClock(baseMs + hourMs)
	store, _ := openTestStore(t, clock)
	names := map[string]string{"user:alice": "Alice Example", "client:reactor": "Example Reactor"}
	rec := newTestRecorder(t, store, clock, RecorderOptions{
		OriginName: func(origin string) string { return names[origin] },
	})
	rec.handleDeviceUpdate(deviceUpdate("dev-a", "0", clientsapi.Service_ON_OFF, "on_off", boolAttr("on", false, baseMs)))

	write := func(id string) *clientsapi.ActionRequest {
		return &clientsapi.ActionRequest{
			ActionId: id, DeviceId: "dev-a", EndpointId: "0", ServiceId: "on_off",
			Action: &clientsapi.ActionRequest_Write{Write: &clientsapi.WriteAction{Values: []*clientsapi.FieldValue{values.Field("on", values.Bool(true))}}},
		}
	}
	command := &clientsapi.ActionRequest{
		ActionId: "act-3", DeviceId: "dev-a", EndpointId: "0", ServiceId: "on_off",
		Action: &clientsapi.ActionRequest_Command{Command: &clientsapi.CommandAction{Id: "toggle"}},
	}

	rec.handleActionRequest(core.ActionRequest{ClientID: "client-1", Request: write("act-1"), Origin: "user:alice"})
	clock.Add(sec)
	rec.handleActionRequest(core.ActionRequest{ClientID: "client-1", Request: write("act-2"), Origin: "group:lounge"})
	clock.Add(sec)
	// The response to this one overtakes its request.
	rec.handleActionResponse(core.ActionResponse{ClientID: "client-1", Response: &clientsapi.ActionResponse{ActionId: "act-3", Status: clientsapi.ActionResponse_ERROR, Details: "device said no"}})
	rec.handleActionRequest(core.ActionRequest{ClientID: "client-1", Request: command, Origin: "client:reactor"})

	// Progress is not recorded, the final status is.
	rec.handleActionResponse(core.ActionResponse{Response: &clientsapi.ActionResponse{ActionId: "act-1", Status: clientsapi.ActionResponse_SENT}})
	clock.Add(sec)
	rec.handleActionResponse(core.ActionResponse{Response: &clientsapi.ActionResponse{ActionId: "act-1", Status: clientsapi.ActionResponse_COMPLETE}})
	rec.flush()

	records, _, err := store.QueryActions(context.Background(), RecordFilter{Limit: 10}, nil)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]ActionRecord{}
	for _, r := range records {
		byID[r.ActionID] = r
	}
	if len(byID) != 3 {
		t.Fatalf("actions = %+v", records)
	}

	one := byID["act-1"]
	if one.Origin != "user:alice" || one.OriginName != "Alice Example" || one.Kind != actionKindWrite || one.Name != "on" ||
		one.Status != clientsapi.ActionResponse_COMPLETE || one.DoneMs != baseMs+hourMs+3*sec || one.ServiceType != clientsapi.Service_ON_OFF {
		t.Errorf("act-1 = %+v", one)
	}
	two := byID["act-2"]
	if two.Origin != "group:lounge" || two.OriginName != "" || two.Status != clientsapi.ActionResponse_UNDEFINED || two.DoneMs != 0 {
		t.Errorf("act-2 (pending) = %+v", two)
	}
	three := byID["act-3"]
	if three.Origin != "client:reactor" || three.OriginName != "Example Reactor" || three.Kind != actionKindCommand || three.Name != "toggle" ||
		three.Status != clientsapi.ActionResponse_ERROR || three.Details != "device said no" {
		t.Errorf("act-3 (early response) = %+v", three)
	}
}

func TestRecorderSweepForgetsStaleActions(t *testing.T) {
	clock := newClock(baseMs)
	store, _ := openTestStore(t, clock)
	rec := newTestRecorder(t, store, clock, RecorderOptions{})
	rec.handleActionRequest(core.ActionRequest{Request: &clientsapi.ActionRequest{ActionId: "act-1", DeviceId: "d", EndpointId: "0", ServiceId: "s"}})
	rec.handleActionResponse(core.ActionResponse{Response: &clientsapi.ActionResponse{ActionId: "orphan", Status: clientsapi.ActionResponse_COMPLETE}})
	if len(rec.openActions) != 1 || len(rec.earlyResponses) != 1 {
		t.Fatalf("open %d early %d, want 1 and 1", len(rec.openActions), len(rec.earlyResponses))
	}
	clock.Add((openActionTTL + time.Second).Milliseconds())
	rec.sweep()
	if len(rec.openActions) != 0 || len(rec.earlyResponses) != 0 {
		t.Errorf("after sweep: open %d early %d, want 0 and 0", len(rec.openActions), len(rec.earlyResponses))
	}
	rec.flush()

	// The stale action is ended as timed out.
	records, _, err := store.QueryActions(context.Background(), RecordFilter{Limit: 10}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Status != clientsapi.ActionResponse_TIMEOUT || records[0].DoneMs != clock.Now().UnixMilli() {
		t.Errorf("actions = %+v, want act-1 timed out at the sweep", records)
	}
}

func TestRecorderRejectedActions(t *testing.T) {
	clock := newClock(baseMs)
	store, _ := openTestStore(t, clock)
	rec := newTestRecorder(t, store, clock, RecorderOptions{})
	rec.handleRejectedAction(core.RejectedAction{
		ActionRequest: core.ActionRequest{
			ClientID: "client-1", Origin: "user:alice",
			Request: &clientsapi.ActionRequest{
				ActionId: "act-1", DeviceId: "dev-a", EndpointId: "0", ServiceId: "on_off",
				Action: &clientsapi.ActionRequest_Command{Command: &clientsapi.CommandAction{Id: "explode"}},
			},
		},
		Response: &clientsapi.ActionResponse{ActionId: "act-1", Status: clientsapi.ActionResponse_ERR_INVALID, Details: "unknown command"},
	})
	rec.flush()
	if len(rec.openActions) != 0 {
		t.Errorf("open actions = %d, want 0", len(rec.openActions))
	}

	records, _, err := store.QueryActions(context.Background(), RecordFilter{Limit: 10}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 {
		t.Fatalf("actions = %+v, want one", records)
	}
	r := records[0]
	if r.Origin != "user:alice" || r.Name != "explode" || r.Status != clientsapi.ActionResponse_ERR_INVALID || r.Details != "unknown command" || r.DoneMs != baseMs {
		t.Errorf("rejected action = %+v", r)
	}
}
