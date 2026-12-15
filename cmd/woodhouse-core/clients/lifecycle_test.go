package clients

import (
	"testing"
	"time"

	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/core"
	"github.com/jimjibone/woodhouse-core/shared/stores"
)

func TestLifecycle(t *testing.T) {
	store := stores.NewMemStore()
	cm, err := core.NewClientManager(store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cm.Close)
	dm, err := core.NewDeviceManager(store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dm.Close)
	jwt, err := NewJWTManager(store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(jwt.Close)
	lc := NewLifecycle(cm, jwt, dm)

	for _, id := range []string{"client-1", "client-2"} {
		if err := cm.UpdateClient(&core.Client{ID: id, Paired: true}); err != nil {
			t.Fatal(err)
		}
	}
	sub := dm.GetDeviceUpdates()
	defer sub.Close()
	dm.PushDeviceUpdate("client-1", buttonDevice("dev-a"))
	dm.PushDeviceUpdate("client-2", buttonDevice("dev-b"))
	for i := 0; i < 2; i++ {
		select {
		case <-sub.Sub():
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for devices")
		}
	}

	if !lc.IsPaired("client-1") || lc.IsPaired("nobody") {
		t.Error("IsPaired wrong")
	}

	if lc.IsOnline("client-1") || lc.IsOnline("nobody") {
		t.Error("IsOnline wrong before connecting")
	}
	if err := cm.SetClientOnline("client-1", true, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !lc.IsOnline("client-1") || lc.IsOnline("client-2") {
		t.Error("IsOnline wrong while connected")
	}
	if err := cm.SetClientOnline("client-1", false, time.Now()); err != nil {
		t.Fatal(err)
	}
	if lc.IsOnline("client-1") {
		t.Error("IsOnline wrong after disconnecting")
	}

	// Revoke keeps the record and devices but ends the credentials.
	td, _ := jwt.GenerateTokens("client-1")
	if err := lc.Revoke("client-1"); err != nil {
		t.Fatal(err)
	}
	if lc.IsPaired("client-1") {
		t.Error("still paired after Revoke")
	}
	if _, err := jwt.VerifyRefreshToken(td.RefreshToken); err == nil {
		t.Error("refresh token valid after Revoke")
	}
	if cm.FindClient("client-1") == nil {
		t.Error("record removed by Revoke")
	}
	if err := lc.Revoke("nobody"); err != nil {
		t.Errorf("Revoke of unknown client: %v", err)
	}

	// RevokeAndDelete removes the record and only that client's devices.
	td2, _ := jwt.GenerateTokens("client-1")
	if err := lc.RevokeAndDelete("client-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := jwt.VerifyRefreshToken(td2.RefreshToken); err == nil {
		t.Error("refresh token valid after RevokeAndDelete")
	}
	if cm.FindClient("client-1") != nil {
		t.Error("record remains")
	}
	var left []string
	for d := range dm.GetDevices() {
		left = append(left, d.GetId())
	}
	if len(left) != 1 || left[0] != "dev-b" {
		t.Errorf("devices left = %v, want [dev-b]", left)
	}
	if err := lc.RevokeAndDelete("client-1"); err != nil {
		t.Errorf("repeat RevokeAndDelete: %v", err)
	}
}
