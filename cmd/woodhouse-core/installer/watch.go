package installer

import (
	"context"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// changed tells watchers that what ListInstalled would report may have
// changed. It never blocks and is cheap, so it is called wherever the state
// or status is changed, and after reconciles, which find container changes
// nothing else sees. A change that turns out not to alter the list is
// dropped by the watcher.
func (m *Manager) changed() {
	m.changeMu.Lock()
	close(m.changeCh)
	m.changeCh = make(chan struct{})
	m.changeMu.Unlock()
}

// changes returns a channel that is closed by the next change. Take it
// before reading what it guards, so no change is missed.
func (m *Manager) changes() <-chan struct{} {
	m.changeMu.Lock()
	defer m.changeMu.Unlock()
	return m.changeCh
}

func anyPulling(list []*clientsapi.InstalledClient) bool {
	for _, c := range list {
		if c.GetState().GetStatus() == clientsapi.ContainerStatus_CONTAINER_STATUS_PULLING || c.GetUpdate().GetPull() != nil {
			return true
		}
		for _, comp := range c.GetCompanions() {
			if comp.GetState().GetStatus() == clientsapi.ContainerStatus_CONTAINER_STATUS_PULLING {
				return true
			}
		}
	}
	return false
}

func sameList(a, b []*clientsapi.InstalledClient) bool {
	return proto.Equal(
		&clientsapi.ListInstalledResponse{Clients: a},
		&clientsapi.ListInstalledResponse{Clients: b},
	)
}

// WatchInstalled calls send with the installed clients: at once, then after
// each change that alters the list, and with a nil list and heartbeat true
// when nothing has been sent for the heartbeat interval. While a client is
// pulling, messages are at least watchProgress apart. A watcher that is
// behind misses intermediate lists and is sent the latest. send may block
// without holding up the manager. It returns when ctx ends or send fails.
func (m *Manager) WatchInstalled(ctx context.Context, send func(list []*clientsapi.InstalledClient, heartbeat bool) error) error {
	var last []*clientsapi.InstalledClient
	first := true
	var lastSent time.Time

	hb := time.NewTimer(m.watchHeartbeat)
	defer hb.Stop()
	resetHB := func() {
		if !hb.Stop() {
			select {
			case <-hb.C:
			default:
			}
		}
		hb.Reset(m.watchHeartbeat)
	}

	for {
		// Take the channel first: a change while the list is built is
		// seen by the next pass.
		ch := m.changes()
		list := m.listInstalled(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if first || !sameList(list, last) {
			if err := send(list, false); err != nil {
				return err
			}
			first = false
			last = list
			lastSent = time.Now()
			resetHB()
		}

		// Wait for the next change, sending heartbeats meanwhile.
	wait:
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-hb.C:
				if err := send(nil, true); err != nil {
					return err
				}
				hb.Reset(m.watchHeartbeat)
			case <-ch:
				break wait
			}
		}

		// Progress changes with every engine event: space the messages
		// out while pulling. Changes meanwhile are folded into the next
		// list.
		if anyPulling(last) {
			if wait := m.watchProgress - time.Since(lastSent); wait > 0 {
				t := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					t.Stop()
					return ctx.Err()
				case <-t.C:
				}
			}
		}
	}
}

// WatchInstalled streams the installed clients.
func (s *Service) WatchInstalled(_ *clientsapi.WatchInstalledRequest, stream clientsapi.ClientInstallService_WatchInstalledServer) error {
	err := s.m.WatchInstalled(stream.Context(), func(list []*clientsapi.InstalledClient, heartbeat bool) error {
		return stream.Send(&clientsapi.WatchInstalledResponse{Clients: list, Heartbeat: heartbeat})
	})
	if err != nil && stream.Context().Err() != nil {
		return status.FromContextError(stream.Context().Err()).Err()
	}
	return err
}
