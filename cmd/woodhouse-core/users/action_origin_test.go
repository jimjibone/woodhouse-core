package users

import (
	"context"
	"testing"
	"time"

	"github.com/jimjibone/log"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-api/values"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/core"
	"github.com/jimjibone/woodhouse-core/shared/stores"
	"google.golang.org/grpc"
)

type fakeActionStream struct {
	grpc.ServerStream
	ctx       context.Context
	responses chan *clientsapi.ActionResponse
}

func (s *fakeActionStream) Context() context.Context { return s.ctx }

func (s *fakeActionStream) Send(res *clientsapi.ActionResponse) error {
	s.responses <- res
	return nil
}

func TestActionOrigin(t *testing.T) {
	tests := []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"a user", context.WithValue(context.Background(), "claims", &AccessTokenClaims{Username: "alice"}), "user:alice"},
		{"no claims", context.Background(), "user:"},
		{"nil claims", context.WithValue(context.Background(), "claims", (*AccessTokenClaims)(nil)), "user:"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := actionOrigin(test.ctx); got != test.want {
				t.Errorf("actionOrigin = %q, want %q", got, test.want)
			}
		})
	}
}

// SendAction hands the requesting user's ID to the device manager with the
// action, which is how the history record knows who did it.
func TestSendActionPassesUserOrigin(t *testing.T) {
	manager, err := core.NewDeviceManager(stores.NewMemStore())
	if err != nil {
		t.Fatalf("NewDeviceManager: %s", err)
	}
	t.Cleanup(manager.Close)
	service := &UserService{log: log.NewContext(log.DefaultLogger, "user-service", log.DebugLevel), deviceManager: manager}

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

	ctx := context.WithValue(context.Background(), "claims", &AccessTokenClaims{Username: "alice"})
	stream := &fakeActionStream{ctx: ctx, responses: make(chan *clientsapi.ActionResponse, 16)}
	done := make(chan error, 1)
	go func() {
		done <- service.SendAction(&clientsapi.ActionRequest{
			DeviceId: "dev-a", EndpointId: "0", ServiceId: "on_off",
			Action: &clientsapi.ActionRequest_Write{Write: &clientsapi.WriteAction{Values: []*clientsapi.FieldValue{values.Field("on", values.Bool(true))}}},
		}, stream)
	}()

	select {
	case req := <-requests.Sub():
		if req.Origin != "user:alice" {
			t.Errorf("origin = %q, want %q", req.Origin, "user:alice")
		}
		if req.ClientID != "client-1" || req.Request.GetActionId() == "" {
			t.Errorf("request = %+v", req)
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
