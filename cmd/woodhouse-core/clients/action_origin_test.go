package clients

import (
	"context"
	"testing"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-api/values"
	"google.golang.org/grpc"
)

type fakeActionStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *fakeActionStream) Context() context.Context { return s.ctx }

func (s *fakeActionStream) Send(*clientsapi.ActionResponse) error { return nil }

func TestActionOrigin(t *testing.T) {
	tests := []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"a client", context.WithValue(context.Background(), "claims", &AccessTokenClaims{ClientID: "reactor"}), "client:reactor"},
		{"no claims", context.Background(), "client:"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := actionOrigin(test.ctx); got != test.want {
				t.Errorf("actionOrigin = %q, want %q", got, test.want)
			}
		})
	}
}

// SendAction hands the calling client's ID to the device manager with the
// action, so a reactor's actions are told apart from a user's in the history.
func TestSendActionPassesClientOrigin(t *testing.T) {
	service, manager := newTestClientService(t)
	manager.PushDeviceUpdate("client-1", &clientsapi.Device{
		Id: "dev-a", FullState: true, Typ: clientsapi.Device_DEVICE,
		Endpoints: []*clientsapi.Endpoint{{Id: "0", Services: []*clientsapi.Service{{
			Id: "on_off", Typ: clientsapi.Service_ON_OFF,
			Attrs: []*clientsapi.Attribute{{
				Id: "on", Perms: clientsapi.Permissions_PERM_READWRITE,
				Spec: &clientsapi.Spec{Kind: &clientsapi.Spec_Bool{Bool: &clientsapi.BoolSpec{}}}, Value: values.Bool(false),
			}},
		}}}},
	})
	deadline := time.Now().Add(5 * time.Second)
	for manager.GetDevice("dev-a") == nil {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the device")
		}
		time.Sleep(5 * time.Millisecond)
	}

	requests := manager.GetActionRequests()
	defer requests.Close()

	ctx := context.WithValue(context.Background(), "claims", &AccessTokenClaims{ClientID: "reactor"})
	done := make(chan error, 1)
	go func() {
		done <- service.SendAction(&clientsapi.ActionRequest{
			DeviceId: "dev-a", EndpointId: "0", ServiceId: "on_off",
			Action: &clientsapi.ActionRequest_Write{Write: &clientsapi.WriteAction{Values: []*clientsapi.FieldValue{values.Field("on", values.Bool(true))}}},
		}, &fakeActionStream{ctx: ctx})
	}()

	select {
	case req := <-requests.Sub():
		if req.Origin != "client:reactor" {
			t.Errorf("origin = %q, want %q", req.Origin, "client:reactor")
		}
		manager.PushActionResponse("client-1", &clientsapi.ActionResponse{ActionId: req.Request.GetActionId(), Status: clientsapi.ActionResponse_COMPLETE}, false)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the action request")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("SendAction: %s", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SendAction did not finish")
	}
}
