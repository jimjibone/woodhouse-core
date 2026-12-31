package installer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/woodhouseio/woodhouse-sign/sign"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func wantCode(t *testing.T, err error, code codes.Code) {
	t.Helper()
	if status.Code(err) != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
}

func TestOfficialKeyParses(t *testing.T) {
	keys, err := LoadTrustedKeys(nil)
	if err != nil || len(keys) != 1 {
		t.Fatalf("LoadTrustedKeys = %v, %v", keys, err)
	}
	if _, err := LoadTrustedKeys([]string{filepath.Join(t.TempDir(), "missing.pub")}); err == nil {
		t.Error("a missing extra key file was accepted")
	}
}

func TestCatalogueAcceptsAndCaches(t *testing.T) {
	h := newHarness(t)
	if err := h.refresh(); err != nil {
		t.Fatal(err)
	}
	snap := h.m.cat.Snapshot()
	if snap.Index == nil || snap.Index.Serial != 1 || snap.LastError != "" || snap.Expired || snap.FetchedAt.IsZero() {
		t.Fatalf("snapshot = %+v", snap)
	}
	for _, name := range []string{"beta.json", "beta.json.sig"} {
		if _, err := os.Stat(filepath.Join(h.dir, "installer", "catalogue", name)); err != nil {
			t.Errorf("cache file: %s", err)
		}
	}

	// A restarted core serves the cache before any fetch, with the serial
	// carried over.
	h.srv.Close()
	m2 := h.newManager()
	snap = m2.cat.Snapshot()
	if snap.Index == nil || snap.Index.Serial != 1 {
		t.Fatalf("cached snapshot = %+v", snap)
	}
	if got := m2.highestSerial(); got != 1 {
		t.Errorf("highest serial = %d, want 1", got)
	}
	if err := m2.cat.Refresh(context.Background()); err == nil {
		t.Error("refresh against a closed server succeeded")
	}
	snap = m2.cat.Snapshot()
	if snap.Index == nil || snap.LastError == "" {
		t.Errorf("after failed fetch: index kept %t, last error %q", snap.Index != nil, snap.LastError)
	}
}

func TestCatalogueOlderSerialIsNoChange(t *testing.T) {
	h := newHarness(t)
	h.serve(testIndex(5))
	if err := h.refresh(); err != nil {
		t.Fatal(err)
	}
	h.serve(testIndex(3))
	if err := h.refresh(); err != nil {
		t.Fatalf("older serial is an error: %s", err)
	}
	snap := h.m.cat.Snapshot()
	if snap.Index.Serial != 5 || snap.LastError != "" {
		t.Errorf("serial %d, last error %q; want 5 and none", snap.Index.Serial, snap.LastError)
	}

	// The same serial again is fine, and a higher one replaces it.
	h.serve(testIndex(5))
	if err := h.refresh(); err != nil {
		t.Fatal(err)
	}
	h.serve(testIndex(6))
	if err := h.refresh(); err != nil {
		t.Fatal(err)
	}
	if got := h.m.cat.Snapshot().Index.Serial; got != 6 {
		t.Errorf("serial = %d, want 6", got)
	}
	if got := h.m.highestSerial(); got != 6 {
		t.Errorf("persisted serial = %d, want 6", got)
	}
}

func TestCatalogueRejectsBadIndexAndKeepsCache(t *testing.T) {
	_, otherPrivText, _ := sign.GenerateKey()
	otherPriv, _ := sign.ParsePrivateKey(otherPrivText)

	tests := []struct {
		name  string
		serve func(h *harness)
		want  string
	}{
		{"bad signature", func(h *harness) { h.serveWith(otherPriv, testIndex(2)) }, "signature"},
		{"wrong channel", func(h *harness) {
			idx := testIndex(2)
			idx.Channel = "stable"
			h.serve(idx)
		}, "channel"},
		{"expired", func(h *harness) {
			idx := testIndex(2)
			idx.Issued = testNow.Add(-48 * time.Hour)
			idx.Expires = testNow.Add(-24 * time.Hour)
			h.serve(idx)
		}, "expired"},
		{"malformed", func(h *harness) {
			h.mu.Lock()
			h.body = []byte("not json")
			h.mu.Unlock()
		}, "signature"},
		{"http error", func(h *harness) { h.mu.Lock(); h.fail = 500; h.mu.Unlock() }, "500"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t)
			if err := h.refresh(); err != nil {
				t.Fatal(err)
			}
			test.serve(h)
			if err := h.refresh(); err == nil {
				t.Fatal("refresh accepted it")
			}
			snap := h.m.cat.Snapshot()
			if snap.Index == nil || snap.Index.Serial != 1 {
				t.Errorf("cached index lost: %+v", snap.Index)
			}
			if !strings.Contains(snap.LastError, test.want) {
				t.Errorf("last error %q lacks %q", snap.LastError, test.want)
			}
			resp, err := h.svc.GetCatalogue(context.Background(), &clientsapi.GetCatalogueRequest{})
			if err != nil || resp.LastError == "" || resp.Serial != 1 || len(resp.Clients) != 3 {
				t.Errorf("GetCatalogue = %+v, %v", resp, err)
			}
		})
	}
}

func TestCatalogueSizeCap(t *testing.T) {
	h := newHarness(t)
	h.mu.Lock()
	h.body = make([]byte, maxFetchSize+10)
	h.mu.Unlock()
	if err := h.refresh(); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Errorf("refresh = %v", err)
	}
}

func TestExpiredCatalogueIsListedButRefusesInstall(t *testing.T) {
	h := newHarness(t)
	if err := h.refresh(); err != nil {
		t.Fatal(err)
	}
	h.clock.set(testNow.Add(48 * time.Hour))

	resp, err := h.svc.GetCatalogue(context.Background(), &clientsapi.GetCatalogueRequest{})
	if err != nil || len(resp.Clients) != 3 || !strings.Contains(resp.LastError, "expired") {
		t.Fatalf("GetCatalogue = %+v, %v", resp, err)
	}
	_, err = h.svc.Install(context.Background(), &clientsapi.InstallRequest{ClientId: exampleID, AcceptPermissions: true})
	wantCode(t, err, codes.FailedPrecondition)

	// An expired cache still loads at startup.
	m2 := h.newManager()
	if snap := m2.cat.Snapshot(); snap.Index == nil || !snap.Expired {
		t.Errorf("expired cache snapshot = %+v", snap)
	}
}

func TestGetCatalogueContent(t *testing.T) {
	h := newHarness(t)
	if err := h.refresh(); err != nil {
		t.Fatal(err)
	}
	resp, err := h.svc.GetCatalogue(context.Background(), &clientsapi.GetCatalogueRequest{Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Channel != "beta" || resp.Serial != 1 || resp.FetchedAtMs == 0 || resp.ExpiresMs <= resp.IssuedMs {
		t.Errorf("header = %+v", resp)
	}
	var example *clientsapi.CatalogueClient
	for _, c := range resp.Clients {
		if c.Id == exampleID {
			example = c
		}
	}
	if example == nil || example.Publisher != "official" || example.Kind != "bridge" || len(example.Versions) != 4 {
		t.Fatalf("example = %+v", example)
	}
	byVersion := map[string]*clientsapi.CatalogueVersion{}
	for _, v := range example.Versions {
		byVersion[v.Version] = v
	}
	if !byVersion["0.9.0"].Revoked || byVersion["1.0.0"].Revoked {
		t.Error("revoked flags are wrong")
	}
	if v := byVersion["2.0.0"]; v.Compatible || v.IncompatibleReason == "" {
		t.Errorf("2.0.0 = %+v", v)
	}
	if v := byVersion["1.0.0"]; !v.Compatible || v.Permissions.Network != "outbound" || v.ConfigSchemaJson == "" {
		t.Errorf("1.0.0 = %+v", v)
	}
}
