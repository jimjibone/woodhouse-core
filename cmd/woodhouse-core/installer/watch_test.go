package installer

import (
	"context"
	"sync"
	"testing"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/installer/engine"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type watchMsg struct {
	list      []*clientsapi.InstalledClient
	heartbeat bool
	at        time.Time
}

// watcher runs WatchInstalled and records what it sends.
type watcher struct {
	t      *testing.T
	msgs   chan watchMsg
	cancel context.CancelFunc
	done   chan error
	// block, if set, is waited on by each send, as a slow consumer.
	block chan struct{}
}

func (h *harness) watch(block chan struct{}) *watcher {
	h.t.Helper()
	ctx, cancel := context.WithCancel(bg)
	w := &watcher{t: h.t, msgs: make(chan watchMsg, 1000), cancel: cancel, done: make(chan error, 1), block: block}
	go func() {
		w.done <- h.m.WatchInstalled(ctx, func(list []*clientsapi.InstalledClient, hb bool) error {
			w.msgs <- watchMsg{list: list, heartbeat: hb, at: time.Now()}
			if w.block != nil {
				select {
				case <-w.block:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		})
	}()
	h.t.Cleanup(cancel)
	return w
}

func (w *watcher) next(d time.Duration) (watchMsg, bool) {
	select {
	case m := <-w.msgs:
		return m, true
	case <-time.After(d):
		return watchMsg{}, false
	}
}

func (w *watcher) mustNext() watchMsg {
	w.t.Helper()
	m, ok := w.next(5 * time.Second)
	if !ok {
		w.t.Fatal("timed out waiting for a watch message")
	}
	return m
}

func (w *watcher) drain() (n int) {
	for {
		select {
		case <-w.msgs:
			n++
		default:
			return n
		}
	}
}

func TestWatchInitialList(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	w := h.watch(nil)
	m := w.mustNext()
	if m.heartbeat || len(m.list) != 1 || m.list[0].ClientId != exampleID {
		t.Fatalf("first message = %+v", m)
	}
	if m.list[0].State.Status != clientsapi.ContainerStatus_CONTAINER_STATUS_RUNNING {
		t.Errorf("status = %s", m.list[0].State.Status)
	}
	// Same content as ListInstalled.
	want := h.list()[exampleID]
	if !sameList(m.list, []*clientsapi.InstalledClient{want}) {
		t.Errorf("watch list differs from ListInstalled: %v vs %v", m.list, want)
	}
}

func TestWatchEmptyInitialList(t *testing.T) {
	h := ready(t)
	m := newWatchMsg(t, h)
	if m.heartbeat || len(m.list) != 0 {
		t.Fatalf("message = %+v", m)
	}
}

func newWatchMsg(t *testing.T, h *harness) watchMsg {
	return h.watch(nil).mustNext()
}

func TestWatchSendsOnChange(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	w := h.watch(nil)
	w.mustNext()

	if _, err := h.svc.StopClient(bg, &clientsapi.StopClientRequest{ClientId: exampleID}); err != nil {
		t.Fatal(err)
	}
	var m watchMsg
	waitFor(t, "stopped list", func() bool {
		var ok bool
		m, ok = w.next(10 * time.Millisecond)
		return ok && !m.heartbeat && len(m.list) == 1 && !m.list[0].DesiredRunning &&
			m.list[0].State.Status == clientsapi.ContainerStatus_CONTAINER_STATUS_EXITED
	})

	if _, err := h.svc.StartClient(bg, &clientsapi.StartClientRequest{ClientId: exampleID}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "running list", func() bool {
		m, ok := w.next(10 * time.Millisecond)
		return ok && len(m.list) == 1 && m.list[0].State.Status == clientsapi.ContainerStatus_CONTAINER_STATUS_RUNNING
	})
	h.eng.mu.Lock()
	h.eng.containers[0].state = "exited"
	h.eng.mu.Unlock()
	if _, err := h.svc.Uninstall(bg, &clientsapi.UninstallRequest{ClientId: exampleID, Data: clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_KEEP}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "empty list", func() bool {
		m, ok := w.next(10 * time.Millisecond)
		return ok && !m.heartbeat && len(m.list) == 0
	})
}

func TestWatchSeesStatusFoundByReconcile(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	oldID := h.list()[exampleID].State.ContainerId
	w := h.watch(nil)
	w.mustNext()

	// The container is removed behind core's back; nothing notifies until
	// the next reconcile pass recreates it.
	h.eng.mu.Lock()
	h.eng.containers = nil
	h.eng.mu.Unlock()
	if m, ok := w.next(100 * time.Millisecond); ok {
		t.Fatalf("message before reconcile: %+v", m)
	}
	h.m.ReconcileAll(bg)
	m := w.mustNext()
	if m.heartbeat || len(m.list) != 1 || m.list[0].State.ContainerId == oldID || m.list[0].State.ContainerId == "" {
		t.Fatalf("message = %+v", m)
	}
}

func TestWatchUnchangedIsNotSent(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	w := h.watch(nil)
	w.mustNext()
	h.m.changed()
	h.m.changed()
	if m, ok := w.next(100 * time.Millisecond); ok {
		t.Fatalf("unchanged list was sent: %+v", m)
	}
}

func TestWatchHeartbeat(t *testing.T) {
	h := ready(t)
	h.m.watchHeartbeat = 50 * time.Millisecond
	w := h.watch(nil)
	if m := w.mustNext(); m.heartbeat {
		t.Fatal("first message is a heartbeat")
	}
	for i := 0; i < 3; i++ {
		m := w.mustNext()
		if !m.heartbeat || len(m.list) != 0 {
			t.Fatalf("message %d = %+v", i, m)
		}
	}
	// A change is sent as a list, not a heartbeat.
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	waitFor(t, "list", func() bool {
		m, ok := w.next(10 * time.Millisecond)
		return ok && !m.heartbeat && len(m.list) == 1
	})
}

func TestWatchSlowConsumerCoalescesAndDoesNotBlock(t *testing.T) {
	h := ready(t)
	h.m.watchProgress = time.Millisecond
	block := make(chan struct{})
	w := h.watch(block)
	w.mustNext() // Now stuck in send.

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.install(&clientsapi.InstallRequest{ClientId: exampleID})
		for i := 0; i < 20; i++ {
			h.m.ReconcileAll(bg)
		}
		if _, err := h.svc.StopClient(bg, &clientsapi.StopClientRequest{ClientId: exampleID}); err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the manager blocked on a slow watcher")
	}

	close(block)
	// The watcher gets the latest list, in few messages.
	var last watchMsg
	waitFor(t, "latest list", func() bool {
		for {
			m, ok := w.next(10 * time.Millisecond)
			if !ok {
				return false
			}
			last = m
			if !m.heartbeat && len(m.list) == 1 && !m.list[0].DesiredRunning &&
				m.list[0].State.Status == clientsapi.ContainerStatus_CONTAINER_STATUS_EXITED {
				return true
			}
		}
	})
	if n := w.drain(); n > 2 {
		t.Errorf("%d more messages after the latest", n)
	}
	_ = last
}

func TestWatchThrottlesPullProgress(t *testing.T) {
	h := ready(t)
	h.serve(withLayers(testIndex(2), "linux/amd64", layer('a', 100000)))
	if err := h.refresh(); err != nil {
		t.Fatal(err)
	}
	h.m.watchProgress = 200 * time.Millisecond
	w := h.watch(nil)
	w.mustNext()

	var events []engine.PullEvent
	for i := 1; i <= 50; i++ {
		events = append(events, engine.PullEvent{ID: hexID('a', 12), Status: "Downloading", Current: int64(i * 1000), Total: 100000})
	}
	h.eng.pullEvents = events
	h.eng.pullBefore = func(i int) { time.Sleep(10 * time.Millisecond) } // About 500 ms in all.
	release := h.eng.gatePulls()
	if _, err := h.svc.Install(bg, &clientsapi.InstallRequest{ClientId: exampleID, AcceptPermissions: true}); err != nil {
		t.Fatal(err)
	}
	// Let the events pass, then end the pull.
	waitFor(t, "progress", func() bool {
		st := h.list()[exampleID].State
		return st.Pull != nil && st.Pull.BytesDone == 50000
	})
	release()
	h.settle()

	var msgs []watchMsg
	waitFor(t, "running", func() bool {
		for {
			m, ok := w.next(10 * time.Millisecond)
			if !ok {
				break
			}
			msgs = append(msgs, m)
		}
		if len(msgs) == 0 {
			return false
		}
		l := msgs[len(msgs)-1].list
		return len(l) == 1 && l[0].State.Status == clientsapi.ContainerStatus_CONTAINER_STATUS_RUNNING
	})
	// Every list that shows a pull is at least the interval after the last.
	var prev watchMsg
	pullMsgs := 0
	for _, m := range msgs {
		if m.heartbeat {
			continue
		}
		if len(m.list) == 1 && m.list[0].State.Status == clientsapi.ContainerStatus_CONTAINER_STATUS_PULLING {
			pullMsgs++
			if !prev.at.IsZero() && m.at.Sub(prev.at) < 190*time.Millisecond {
				t.Errorf("pull messages %s apart", m.at.Sub(prev.at))
			}
		}
		prev = m
	}
	if pullMsgs == 0 || pullMsgs > 6 {
		t.Errorf("%d pull messages for 50 events", pullMsgs)
	}
}

func TestWatchWithoutEngine(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	h.m.dropEngine(context.DeadlineExceeded)
	h.m.opener = func(context.Context, string) (engine.Engine, engine.Info, error) {
		return nil, engine.Info{}, context.DeadlineExceeded
	}
	w := h.watch(nil)
	m := w.mustNext()
	if len(m.list) != 1 || m.list[0].State.Status != clientsapi.ContainerStatus_CONTAINER_STATUS_MISSING || m.list[0].State.Error == "" {
		t.Fatalf("message = %+v", m)
	}
}

func TestWatchEndsOnContextCancel(t *testing.T) {
	h := ready(t)
	w := h.watch(nil)
	w.mustNext()
	w.cancel()
	select {
	case err := <-w.done:
		if err != context.Canceled {
			t.Errorf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the watch did not end")
	}
}

// fakeWatchStream is a ClientInstallService_WatchInstalledServer.
type fakeWatchStream struct {
	clientsapi.ClientInstallService_WatchInstalledServer
	ctx  context.Context
	mu   sync.Mutex
	sent []*clientsapi.WatchInstalledResponse
	got  chan struct{}
}

func (f *fakeWatchStream) Context() context.Context { return f.ctx }
func (f *fakeWatchStream) Send(r *clientsapi.WatchInstalledResponse) error {
	f.mu.Lock()
	f.sent = append(f.sent, r)
	f.mu.Unlock()
	select {
	case f.got <- struct{}{}:
	default:
	}
	return nil
}

func TestServiceWatchInstalled(t *testing.T) {
	h := ready(t)
	h.install(&clientsapi.InstallRequest{ClientId: exampleID})
	ctx, cancel := context.WithCancel(bg)
	stream := &fakeWatchStream{ctx: ctx, got: make(chan struct{}, 1)}
	done := make(chan error, 1)
	go func() { done <- h.svc.WatchInstalled(&clientsapi.WatchInstalledRequest{}, stream) }()
	select {
	case <-stream.got:
	case <-time.After(5 * time.Second):
		t.Fatal("nothing sent")
	}
	cancel()
	select {
	case err := <-done:
		if status.Code(err) != codes.Canceled {
			t.Errorf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream did not end")
	}
	stream.mu.Lock()
	defer stream.mu.Unlock()
	if len(stream.sent) == 0 || stream.sent[0].Heartbeat || len(stream.sent[0].Clients) != 1 {
		t.Errorf("sent = %v", stream.sent)
	}
}

func TestDisabledServiceWatchInstalled(t *testing.T) {
	err := DisabledService{}.WatchInstalled(&clientsapi.WatchInstalledRequest{}, nil)
	if err != errDisabled {
		t.Errorf("err = %v", err)
	}
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("code = %s", status.Code(err))
	}
}
