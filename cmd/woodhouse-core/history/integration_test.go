package history

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-api/values"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/core"
	"github.com/jimjibone/woodhouse-core/shared/stores"
)

// newTestDeviceManager returns a real device manager, closed with the test.
func newTestDeviceManager(t *testing.T) *core.DeviceManager {
	t.Helper()
	dm, err := core.NewDeviceManager(stores.NewMemStore())
	if err != nil {
		t.Fatalf("NewDeviceManager: %s", err)
	}
	t.Cleanup(dm.Close)
	return dm
}

// eventually polls until check passes.
func eventually(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// thermometer is a full state update of a device with a temperature service on
// each of the given endpoints.
func thermometer(id string, value float64, endpoints ...string) *clientsapi.Device {
	dev := &clientsapi.Device{Id: id, FullState: true, Typ: clientsapi.Device_DEVICE}
	for _, ep := range endpoints {
		dev.Endpoints = append(dev.Endpoints, &clientsapi.Endpoint{Id: ep, Services: []*clientsapi.Service{{
			Id: "temperature", Typ: clientsapi.Service_TEMPERATURE,
			Events: []*clientsapi.EventSpec{{Id: "spike"}}, // The device manager drops undeclared events.
			Attrs: []*clientsapi.Attribute{{
				Id:    "temperature",
				Spec:  &clientsapi.Spec{Kind: &clientsapi.Spec_Float{Float: &clientsapi.FloatSpec{Unit: clientsapi.Unit_UNIT_CELSIUS}}},
				Value: values.Float(value),
			}},
		}}})
	}
	return dev
}

func TestRecorderOnDeviceManager(t *testing.T) {
	dm := newTestDeviceManager(t)
	store, _ := openTestStore(t, nil)
	rec, err := NewRecorder(store, dm, RecorderOptions{
		FlushInterval: 10 * time.Millisecond,
		OriginName:    func(origin string) string { return "name of " + origin },
	})
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			rec.Close()
		}
	}()

	// State: the device manager stamps the ingest time and publishes the merged
	// service.
	dm.PushDeviceUpdate("client-1", thermometer("dev-a", 20, "0"))
	dm.PushDeviceUpdate("client-1", thermometer("dev-a", 20, "0")) // No change.
	dm.PushDeviceUpdate("client-1", thermometer("dev-a", 21, "0"))

	// Events: stamped on ingest, without a bridge time.
	dm.PushDeviceUpdate("client-1", &clientsapi.Device{Id: "dev-a", Events: []*clientsapi.Event{{EndpointId: "0", ServiceId: "temperature", Id: "spike"}}})
	dm.PushDeviceUpdate("client-1", &clientsapi.Device{Id: "dev-a", Events: []*clientsapi.Event{{EndpointId: "0", ServiceId: "temperature", Id: "spike"}}})

	// Actions and their final status, as the user service pushes them. The
	// device manager applies updates asynchronously, while actions are
	// published at once; for real, an action is only sent after
	// ValidateAction has found its service, so wait for the device first.
	eventually(t, "the device in the device manager", func() bool { return dm.GetDevice("dev-a") != nil })
	req := &clientsapi.ActionRequest{
		ActionId: "act-1", DeviceId: "dev-a", EndpointId: "0", ServiceId: "temperature",
		Action: &clientsapi.ActionRequest_Command{Command: &clientsapi.CommandAction{Id: "calibrate"}},
	}
	dm.PushActionRequest("client-1", req, "user:alice")
	dm.PushActionResponse("client-1", &clientsapi.ActionResponse{ActionId: "act-1", Status: clientsapi.ActionResponse_SENT}, false)
	dm.PushActionResponse("client-1", &clientsapi.ActionResponse{ActionId: "act-1", Status: clientsapi.ActionResponse_COMPLETE}, false)

	eventually(t, "samples, events and the action", func() bool {
		rows, _ := store.FindSeries(context.Background(), SeriesFilter{}, nil)
		if len(rows) != 1 {
			return false
		}
		pts := allSamples(t, store, rows[0])
		events, _, _ := store.QueryEvents(context.Background(), RecordFilter{Limit: 10}, nil)
		actions, _, _ := store.QueryActions(context.Background(), RecordFilter{Limit: 10}, nil)
		return len(pts) == 2 && len(events) == 2 && len(actions) == 1 && actions[0].Status == clientsapi.ActionResponse_COMPLETE
	})

	actions, _, _ := store.QueryActions(context.Background(), RecordFilter{Limit: 10}, nil)
	if a := actions[0]; a.Origin != "user:alice" || a.OriginName != "name of user:alice" || a.ServiceType != clientsapi.Service_TEMPERATURE || a.Name != "calibrate" {
		t.Errorf("action = %+v", a)
	}
	events, _, _ := store.QueryEvents(context.Background(), RecordFilter{Limit: 10}, nil)
	if e := events[0]; e.ServiceType != clientsapi.Service_TEMPERATURE || e.EventID != "spike" || e.TsMs == 0 {
		t.Errorf("event = %+v", e)
	}

	// A stop writes what is pending and marks the end of the run, and stopping
	// twice is fine.
	dm.PushDeviceUpdate("client-1", thermometer("dev-a", 22, "0"))
	eventually(t, "the update to reach the recorder", func() bool {
		dev := dm.GetDevice("dev-a")
		return dev.GetEndpoints()[0].GetServices()[0].GetAttrs()[0].GetValue().GetFloat() == 22
	})
	rec.Close()
	rec.Close()
	closed = true
	rows, _ := store.FindSeries(context.Background(), SeriesFilter{}, nil)
	if got := len(allSamples(t, store, rows[0])); got != 3 {
		t.Errorf("samples after close = %d, want 3 (the last one flushed on close)", got)
	}
	var start, stop int64
	store.db.QueryRow(`SELECT start_ms, stop_ms FROM runs`).Scan(&start, &stop)
	if stop < start {
		t.Errorf("run = %d..%d", start, stop)
	}
}

func TestRecorderKeepsHistoryOfRemovedDevices(t *testing.T) {
	dm := newTestDeviceManager(t)
	store, _ := openTestStore(t, nil)
	rec, err := NewRecorder(store, dm, RecorderOptions{FlushInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer rec.Close()

	dm.PushDeviceUpdate("client-1", thermometer("dev-a", 20, "0"))
	eventually(t, "the sample", func() bool {
		rows, _ := store.FindSeries(context.Background(), SeriesFilter{}, nil)
		return len(rows) == 1 && len(allSamples(t, store, rows[0])) == 1
	})
	dm.RemoveClientDevice("client-1", "dev-a")
	eventually(t, "the removal", func() bool { return dm.GetDevice("dev-a") == nil })

	rows, _ := store.FindSeries(context.Background(), SeriesFilter{DeviceIDs: []string{"dev-a"}}, nil)
	if len(rows) != 1 || len(allSamples(t, store, rows[0])) != 1 {
		t.Errorf("history of the removed device is gone: %v", rows)
	}
}

// pushDevices adds devices with temperature services on the given endpoints to
// the device manager and waits for them.
func pushDevices(t *testing.T, dm *core.DeviceManager, devices map[string][]string) {
	t.Helper()
	for id, endpoints := range devices {
		dm.PushDeviceUpdate("client-1", thermometer(id, 20, endpoints...))
	}
	for id := range devices {
		eventually(t, "device "+id, func() bool { return dm.GetDevice(id) != nil })
	}
}

func seriesKeys(res *clientsapi.ListSeriesResponse) []string {
	var keys []string
	for _, s := range res.GetSeries() {
		k := s.GetKey()
		keys = append(keys, k.GetDeviceId()+"/"+k.GetEndpointId())
	}
	slices.Sort(keys)
	return keys
}

func TestZoneSelectorUsesCurrentMembershipAndEndpointOverrides(t *testing.T) {
	clock := newClock(baseMs + hourMs)
	dm := newTestDeviceManager(t)
	pushDevices(t, dm, map[string][]string{"dev-1": {"0"}, "dev-2": {"1", "2"}, "dev-3": {"1", "2"}, "dev-4": {"0"}})

	zones, err := core.NewZoneManager(stores.NewMemStore(), dm)
	if err != nil {
		t.Fatal(err)
	}
	defer zones.Close()
	// Lounge holds devices 1 and 2, and borrows dev-3's first endpoint. Hall
	// takes dev-2's second endpoint out of the lounge.
	if err := zones.AddZone(core.NewZone("lounge", "Lounge", "", []string{"dev-1", "dev-2"}, core.EndpointRef{DeviceID: "dev-3", EndpointID: "1"})); err != nil {
		t.Fatal(err)
	}
	if err := zones.AddZone(core.NewZone("hall", "Hall", "", nil, core.EndpointRef{DeviceID: "dev-2", EndpointID: "2"})); err != nil {
		t.Fatal(err)
	}

	service, store := newTestService(t, clock, zones)
	for id, endpoints := range map[string][]string{"dev-1": {"0"}, "dev-2": {"1", "2"}, "dev-3": {"1", "2"}, "dev-4": {"0"}} {
		for _, ep := range endpoints {
			s := newSampleSeries(t, store, id, ep)
			writeSamples(t, store, s.ID, point{baseMs, 20})
			insertEvents(t, store, id, ep, "spike", clientsapi.Service_TEMPERATURE, baseMs, 1)
		}
	}

	tests := []struct {
		name string
		sel  *clientsapi.HistorySelector
		want []string
	}{
		{"lounge: its devices minus the moved endpoint, plus the borrowed one", &clientsapi.HistorySelector{ZoneId: "lounge"}, []string{"dev-1/0", "dev-2/1", "dev-3/1"}},
		{"hall: only the endpoint moved into it", &clientsapi.HistorySelector{ZoneId: "hall"}, []string{"dev-2/2"}},
		{"zone and device", &clientsapi.HistorySelector{ZoneId: "lounge", DeviceIds: []string{"dev-2", "dev-4"}}, []string{"dev-2/1"}},
		{"zone and a device outside it", &clientsapi.HistorySelector{ZoneId: "hall", DeviceIds: []string{"dev-4"}}, nil},
		{"zone and service type", &clientsapi.HistorySelector{ZoneId: "lounge", ServiceTypes: []clientsapi.Service_ServiceType{clientsapi.Service_MOTION}}, nil},
		{"unzoned devices are in no zone", &clientsapi.HistorySelector{DeviceIds: []string{"dev-4"}}, []string{"dev-4/0"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			res, err := service.ListSeries(context.Background(), &clientsapi.ListSeriesRequest{Selector: test.sel})
			if err != nil {
				t.Fatal(err)
			}
			if got := seriesKeys(res); fmt.Sprint(got) != fmt.Sprint(test.want) {
				t.Errorf("series = %v, want %v", got, test.want)
			}

			// Events and series queries select the same endpoints.
			events, err := service.QueryEvents(context.Background(), &clientsapi.QueryEventsRequest{Selector: test.sel, Limit: 100})
			if err != nil {
				t.Fatal(err)
			}
			var eventKeys []string
			for _, e := range events.GetEvents() {
				eventKeys = append(eventKeys, e.GetDeviceId()+"/"+e.GetEndpointId())
			}
			slices.Sort(eventKeys)
			if fmt.Sprint(eventKeys) != fmt.Sprint(test.want) {
				t.Errorf("events = %v, want %v", eventKeys, test.want)
			}
			q, err := service.QuerySeries(context.Background(), &clientsapi.QuerySeriesRequest{Selectors: []*clientsapi.HistorySelector{test.sel}, StartMs: baseMs, EndMs: baseMs + 10*min1})
			if err != nil {
				t.Fatal(err)
			}
			if len(q.GetSeries()) != len(test.want) {
				t.Errorf("QuerySeries returned %d series, want %d", len(q.GetSeries()), len(test.want))
			}
		})
	}

	t.Run("unknown zone", func(t *testing.T) {
		_, err := service.ListSeries(context.Background(), &clientsapi.ListSeriesRequest{Selector: &clientsapi.HistorySelector{ZoneId: "nowhere"}})
		wantCode(t, err, 5) // NotFound.
	})

	t.Run("membership is resolved at query time", func(t *testing.T) {
		// Move dev-4 into the hall after its history was recorded: its past
		// readings now count as the hall's.
		if err := zones.SetZoneDevices("hall", []string{"dev-4"}); err != nil {
			t.Fatal(err)
		}
		res, err := service.ListSeries(context.Background(), &clientsapi.ListSeriesRequest{Selector: &clientsapi.HistorySelector{ZoneId: "hall"}})
		if err != nil {
			t.Fatal(err)
		}
		if got := seriesKeys(res); fmt.Sprint(got) != "[dev-2/2 dev-4/0]" {
			t.Errorf("series = %v, want [dev-2/2 dev-4/0]", got)
		}
	})
}
