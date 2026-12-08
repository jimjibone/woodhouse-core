package core

import (
	"context"
	"testing"
	"time"

	"github.com/jimjibone/log"
	"github.com/jimjibone/queue/v2"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-api/values"
)

// newActionTestManager is a device manager with only what actions need, and
// short action timeouts.
func newActionTestManager(ack, final time.Duration, devices map[string]*Device) *DeviceManager {
	tracker := newActionTracker()
	tracker.ackTimeout, tracker.finalTimeout = ack, final
	return &DeviceManager{
		log:             log.NewContext(log.DefaultLogger, "test", log.DebugLevel),
		devices:         devices,
		actionRequests:  queue.NewPub[ActionRequest](),
		actionResponses: queue.NewPub[ActionResponse](),
		actions:         tracker,
	}
}

func action(id string) *clientsapi.ActionRequest {
	req := commandAction("dev-a", "1", "light", "toggle")
	req.ActionId = id
	return req
}

// finalFor waits for the final response to an action.
func finalFor(t *testing.T, sub *queue.Sub[ActionResponse], actionID string) ActionResponse {
	t.Helper()
	for {
		got := receive(t, sub, "the final response to "+actionID)
		if got.Response.GetActionId() == actionID && got.Response.GetStatus() >= clientsapi.ActionResponse_COMPLETE {
			return got
		}
	}
}

func TestActionWithNoStatusTimesOut(t *testing.T) {
	dm := newActionTestManager(50*time.Millisecond, time.Hour, nil)
	responses := dm.GetActionResponses()
	defer responses.Close()

	dm.PushActionRequest("client-a", action("act-1"), "user:alice")
	got := finalFor(t, responses, "act-1")
	if got.ClientID != "client-a" || got.Response.GetStatus() != clientsapi.ActionResponse_TIMEOUT {
		t.Errorf("final = %v, want TIMEOUT from client-a", got)
	}
}

func TestActionTimesOutAfterLastStatus(t *testing.T) {
	dm := newActionTestManager(50*time.Millisecond, 200*time.Millisecond, nil)
	responses := dm.GetActionResponses()
	defer responses.Close()

	start := time.Now()
	dm.PushActionRequest("client-a", action("act-1"), "")
	// Queued then sent: each status restarts the (longer) final timeout, so
	// the short ack timeout no longer applies.
	dm.PushActionResponse("client-a", &clientsapi.ActionResponse{ActionId: "act-1", Status: clientsapi.ActionResponse_QUEUED}, false)
	time.Sleep(100 * time.Millisecond)
	sent := time.Now()
	dm.PushActionResponse("client-a", &clientsapi.ActionResponse{ActionId: "act-1", Status: clientsapi.ActionResponse_SENT}, false)

	got := finalFor(t, responses, "act-1")
	if got.Response.GetStatus() != clientsapi.ActionResponse_TIMEOUT {
		t.Errorf("final = %v, want TIMEOUT", got)
	}
	if waited := time.Since(sent); waited < 190*time.Millisecond {
		t.Errorf("timed out %s after the last status (%s after start), want the final timeout", waited, time.Since(start))
	}
}

func TestActionFinishedByClientIsNotTimedOut(t *testing.T) {
	dm := newActionTestManager(50*time.Millisecond, 50*time.Millisecond, nil)
	responses := dm.GetActionResponses()
	defer responses.Close()

	dm.PushActionRequest("client-a", action("act-1"), "")
	dm.PushActionResponse("client-a", &clientsapi.ActionResponse{ActionId: "act-1", Status: clientsapi.ActionResponse_COMPLETE}, false)
	if got := finalFor(t, responses, "act-1"); got.Response.GetStatus() != clientsapi.ActionResponse_COMPLETE {
		t.Fatalf("final = %v", got)
	}
	select {
	case extra := <-responses.Sub():
		t.Errorf("unexpected response after the final one: %v", extra)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestActionsCanceledWhenClientGoesOffline(t *testing.T) {
	dm := newActionTestManager(time.Hour, time.Hour, nil)
	responses := dm.GetActionResponses()
	defer responses.Close()

	dm.PushActionRequest("client-a", action("act-a"), "")
	dm.PushActionRequest("client-b", action("act-b"), "")
	dm.PushActionResponse("client-a", nil, true)

	got := finalFor(t, responses, "act-a")
	if got.ClientID != "client-a" || got.Response.GetStatus() != clientsapi.ActionResponse_CANCELED {
		t.Errorf("final = %v, want CANCELED from client-a", got)
	}
	if ids := dm.actions.clientOffline("client-b"); len(ids) != 1 || ids[0] != "act-b" {
		t.Errorf("client-b's action was not still tracked: %v", ids)
	}
}

func TestRelayActionResponsesStopsWhenSenderGoes(t *testing.T) {
	dm := newActionTestManager(time.Hour, time.Hour, nil)
	sub := dm.GetActionResponses()
	defer sub.Close()

	ctx, cancel := context.WithCancel(context.Background())
	var sent []clientsapi.ActionResponse_ActionStatus
	done := make(chan error, 1)
	go func() {
		done <- dm.RelayActionResponses(ctx, sub, "act-1", func(res *clientsapi.ActionResponse) error {
			sent = append(sent, res.GetStatus())
			return nil
		})
	}()
	dm.PushActionRequest("client-a", action("act-1"), "")
	dm.PushActionResponse("client-a", &clientsapi.ActionResponse{ActionId: "other", Status: clientsapi.ActionResponse_COMPLETE}, false)
	dm.PushActionResponse("client-a", &clientsapi.ActionResponse{ActionId: "act-1", Status: clientsapi.ActionResponse_QUEUED}, false)
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Errorf("relay returned nil, want the context error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("relay did not stop when the sender went away")
	}
	if len(sent) != 1 || sent[0] != clientsapi.ActionResponse_QUEUED {
		t.Errorf("sent = %v, want only act-1's QUEUED", sent)
	}
	// The action carries on: it is still tracked.
	if ids := dm.actions.clientOffline("client-a"); len(ids) != 1 {
		t.Errorf("tracked after the sender went = %v, want act-1", ids)
	}
}

// A group whose member never answers ends with that member's timeout, once.
func TestGroupEndsOnceWhenMemberTimesOut(t *testing.T) {
	dm := newActionTestManager(50*time.Millisecond, time.Hour, map[string]*Device{
		"dev-a": {ClientID: "client-a", ID: "dev-a"},
		"dev-b": {ClientID: "client-b", ID: "dev-b"},
	})
	group := testGroup(
		&GroupMember{DeviceID: "dev-a", EndpointID: "1", ServiceID: "light"},
		&GroupMember{DeviceID: "dev-b", EndpointID: "1", ServiceID: "light"},
	)
	requests := dm.GetActionRequests()
	defer requests.Close()
	responses := dm.GetActionResponses()
	defer responses.Close()

	req := commandAction(group.GroupID, RootEndpointID, group.ServiceID, "set", values.Field("brightness", values.Int(40)))
	req.ActionId = "group-action"
	done := make(chan struct{})
	go func() {
		defer close(done)
		group.HandleRequest(req, dm)
	}()

	// dev-a completes; dev-b's client never says anything.
	for range 2 {
		member := receive(t, requests, "a member request")
		if member.ClientID == "client-a" {
			dm.PushActionResponse("client-a", &clientsapi.ActionResponse{ActionId: member.Request.GetActionId(), Status: clientsapi.ActionResponse_COMPLETE}, false)
		}
	}

	got := finalFor(t, responses, "group-action")
	if got.Response.GetStatus() != clientsapi.ActionResponse_TIMEOUT {
		t.Errorf("group final = %v, want the member's TIMEOUT", got)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("group did not finish")
	}
	// No second final status for the group.
	deadline := time.After(200 * time.Millisecond)
	for {
		select {
		case extra := <-responses.Sub():
			if extra.Response.GetActionId() == "group-action" && extra.Response.GetStatus() >= clientsapi.ActionResponse_COMPLETE {
				t.Errorf("second group final: %v", extra)
			}
			continue
		case <-deadline:
		}
		break
	}
}
