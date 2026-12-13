package installer

import (
	"strings"
	"testing"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/installer/engine"
	wcat "github.com/woodhouseio/woodhouse-sign/catalogue"
)

func hexID(c byte, n int) string { return strings.Repeat(string(c), n) }

func pullOf(t *testing.T, h *harness, id string) *clientsapi.PullProgress {
	t.Helper()
	st := h.list()[id].State
	if st.Status != clientsapi.ContainerStatus_CONTAINER_STATUS_PULLING {
		t.Fatalf("status = %s", st.Status)
	}
	return st.Pull
}

func TestPullProgressWithLayers(t *testing.T) {
	h := ready(t)
	h.serve(withLayers(testIndex(2), "linux/amd64", layer('a', 1000), layer('b', 3000)))
	if err := h.refresh(); err != nil {
		t.Fatal(err)
	}
	h.eng.pullEvents = []engine.PullEvent{
		{ID: hexID('a', 12), Status: "Already exists"},
		{ID: hexID('b', 12), Status: "Downloading", Current: 500, Total: 3000},
		{ID: hexID('b', 12), Status: "Downloading", Current: 1500, Total: 3000},
		{ID: hexID('9', 12), Status: "Downloading", Current: 77, Total: 99},
	}
	h.eng.pullBefore = func(i int) {
		if i == 2 {
			*h.clock = h.clock.Add(2 * time.Second)
		}
	}
	release := h.eng.gatePulls()
	if _, err := h.svc.Install(bg, &clientsapi.InstallRequest{ClientId: exampleID, AcceptPermissions: true}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "progress", func() bool {
		st := h.list()[exampleID].State
		return st.Pull != nil && st.Pull.BytesDone == 2500
	})
	p := pullOf(t, h, exampleID)
	// 1500 bytes in 2s since the first event; 1500 left.
	if p.BytesTotal != 4000 || !p.TotalKnown || p.EtaMs != 2000 {
		t.Errorf("pull = %+v", p)
	}
	if got := h.m.installed(exampleID).Layers; len(got) != 2 {
		t.Errorf("stored layers = %v", got)
	}
	release()
	h.settle()
	if st := h.list()[exampleID].State; st.Pull != nil || st.Status != clientsapi.ContainerStatus_CONTAINER_STATUS_RUNNING {
		t.Errorf("state after pull = %+v", st)
	}
}

func TestPullProgressOtherPlatform(t *testing.T) {
	h := ready(t)
	h.serve(withLayers(testIndex(2), "linux/arm64", layer('a', 1000)))
	if err := h.refresh(); err != nil {
		t.Fatal(err)
	}
	h.eng.pullEvents = []engine.PullEvent{{ID: hexID('1', 12), Status: "Downloading", Current: 10, Total: 100}}
	release := h.eng.gatePulls()
	defer release()
	if _, err := h.svc.Install(bg, &clientsapi.InstallRequest{ClientId: exampleID, AcceptPermissions: true}); err != nil {
		t.Fatal(err)
	}
	if len(h.m.installed(exampleID).Layers) != 0 {
		t.Error("layers of another platform were stored")
	}
	waitFor(t, "progress", func() bool {
		st := h.list()[exampleID].State
		return st.Pull != nil && st.Pull.BytesDone == 10
	})
	if p := pullOf(t, h, exampleID); p.BytesTotal != 100 || p.TotalKnown || p.EtaMs != 0 {
		t.Errorf("pull = %+v", p)
	}
}

func TestPullProgressWithoutLayers(t *testing.T) {
	h := ready(t)
	h.eng.pullEvents = []engine.PullEvent{
		{ID: hexID('1', 12), Status: "Downloading", Current: 100, Total: 1000},
		{ID: hexID('2', 12), Status: "Downloading", Current: 50, Total: 500},
		{ID: hexID('1', 12), Status: "Pull complete"},
		{ID: hexID('3', 12), Status: "Already exists"},
	}
	release := h.eng.gatePulls()
	defer release()
	if _, err := h.svc.Install(bg, &clientsapi.InstallRequest{ClientId: exampleID, AcceptPermissions: true}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "progress", func() bool {
		st := h.list()[exampleID].State
		return st.Pull != nil && st.Pull.BytesDone == 1050
	})
	if p := pullOf(t, h, exampleID); p.BytesTotal != 1500 || p.TotalKnown {
		t.Errorf("pull = %+v", p)
	}
}

func TestPullLayerMatching(t *testing.T) {
	tests := []struct {
		name string
		id   string
		want int64
	}{
		{"short id", hexID('b', 12), 200},
		{"longer prefix", hexID('b', 20), 200},
		{"full hex", hexID('b', 64), 200},
		{"full digest", "sha256:" + hexID('b', 64), 200},
		{"prefixed short id", "sha256:" + hexID('b', 12), 200},
		{"too short", hexID('b', 11), 0},
		{"unknown", hexID('c', 12), 0},
		{"not a prefix", hexID('b', 11) + "c", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := newPullProgress(withLayers(testIndex(1), "linux/amd64", layer('a', 100), layer('b', 200)).Clients[0].Versions[0].Layers["linux/amd64"])
			p.add(engine.PullEvent{ID: tc.id, Status: "Already exists"}, testNow)
			done, total := p.bytes()
			if done != tc.want || total != 300 {
				t.Errorf("done, total = %d, %d, want %d, 300", done, total, tc.want)
			}
		})
	}
}

func TestPullStall(t *testing.T) {
	h := ready(t)
	h.m.stallTimeout = 50 * time.Millisecond
	h.eng.gatePulls() // Never released.
	if _, err := h.svc.Install(bg, &clientsapi.InstallRequest{ClientId: exampleID, AcceptPermissions: true}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the pull to stall", func() bool {
		return h.list()[exampleID].State.Status != clientsapi.ContainerStatus_CONTAINER_STATUS_PULLING
	})
	h.settle()
	st := h.list()[exampleID].State
	if want := "pull stalled: no progress for 50ms"; st.Error != want {
		t.Errorf("error = %q, want %q", st.Error, want)
	}
	if st.Status == clientsapi.ContainerStatus_CONTAINER_STATUS_PULLING || st.Pull != nil {
		t.Errorf("state = %+v", st)
	}
	if len(h.eng.containers) != 0 || h.m.statusOf(exampleID).pulling {
		t.Errorf("containers = %v", h.eng.containers)
	}
}

func TestPullRate(t *testing.T) {
	t0 := testNow
	p := newPullProgress([]wcat.ImageLayer{{Digest: "sha256:" + hexID('a', 64), Size: 98}, {Digest: "sha256:" + hexID('b', 64), Size: 10 << 20}})
	ev := func(id byte, status string, cur int64, at time.Duration) {
		p.add(engine.PullEvent{ID: hexID(id, 12), Status: status, Current: cur, Total: 10 << 20}, t0.Add(at))
	}
	ev('a', "Pulling fs layer", 0, 0)
	ev('a', "Download complete", 0, 0)
	// Only the tiny layer is done: no ETA however long it waits.
	if eta := p.eta(t0.Add(5 * time.Second)); eta != 0 {
		t.Errorf("eta after 98 bytes = %s", eta)
	}
	// Coarse 1 MiB steps 20s apart (Docker on a slow link): the rate spans
	// them instead of dropping to nothing between steps.
	ev('b', "Downloading", 1<<20, 20*time.Second)
	ev('b', "Downloading", 2<<20, 40*time.Second)
	rate, ok := p.rate(t0.Add(50 * time.Second))
	if !ok || rate <= 0 {
		t.Fatalf("rate between steps = %v %v", rate, ok)
	}
	if eta := p.eta(t0.Add(50 * time.Second)); eta <= 0 || eta > 10*time.Minute {
		t.Errorf("eta between steps = %s", eta)
	}
}
