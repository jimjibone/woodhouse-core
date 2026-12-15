package installer

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/jimjibone/log"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	localapi "github.com/jimjibone/woodhouse-api/go/v2/local"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The OS gate. OS updates come first: while the OS updater says
// hold_clients (it is installing, rebooting or trying a new version, or is
// due to install in the open window), no client update starts and a running
// client update's health check waits. Without an agent, or when it does not
// answer, nothing is held.

// HoldSource says whether the OS asks clients to wait.
type HoldSource interface {
	HoldClients(ctx context.Context) (bool, error)
}

// AgentHold asks the woodhouse-os agent.
func AgentHold(c localapi.AgentServiceClient) HoldSource { return agentHold{c} }

type agentHold struct{ c localapi.AgentServiceClient }

func (a agentHold) HoldClients(ctx context.Context) (bool, error) {
	resp, err := a.c.GetUpdateStatus(ctx, &clientsapi.GetUpdateStatusRequest{})
	if err != nil {
		return false, err
	}
	return resp.GetHoldClients(), nil
}

const (
	// gateTTL is how long an answer is used again: the health check asks
	// every second.
	gateTTL = 5 * time.Second
	// gateTimeout bounds one question to the agent.
	gateTimeout = 3 * time.Second
)

// maxHealthHold is the most a hold may freeze one health check, in total.
// A hold that lasts longer (a stuck OS update) stops counting, so a client
// update cannot wait for it for ever. It is a variable so tests can shorten
// it.
var maxHealthHold = time.Hour

// errOSUpdating is what a manual update or rollback gets while held.
func errOSUpdating() error {
	return status.Error(codes.FailedPrecondition, "The operating system is being updated. Try again when it has finished.")
}

// gate caches the agent's answer.
type gate struct {
	src HoldSource
	ttl time.Duration

	mu    sync.Mutex
	at    time.Time // When held was learned; zero if never or invalidated.
	held  bool
	gen   int // Counts invalidations, so an answer that was in flight is dropped.
	asked bool
	// logged is the last failure that was logged, so a failure that goes on
	// is logged once. It is empty after an answer.
	logged string
}

func (g *gate) invalidate() {
	g.mu.Lock()
	g.at = time.Time{}
	g.gen++
	g.mu.Unlock()
}

// holding reports whether clients must wait for the OS. An answer is used
// again for the gate's ttl, unless fresh is set. The question is asked
// before holding returns, so after the first call the answer has been tried.
func (m *Manager) holding(ctx context.Context, fresh bool) bool {
	if m.osInstallHeld() {
		return true
	}
	g := &m.gate
	if g.src == nil {
		return false
	}
	g.mu.Lock()
	if !fresh && !g.at.IsZero() && time.Since(g.at) < g.ttl {
		held := g.held
		g.mu.Unlock()
		return held
	}
	gen := g.gen
	g.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, gateTimeout)
	held, err := g.src.HoldClients(ctx)
	cancel()

	g.mu.Lock()
	defer g.mu.Unlock()
	was := g.held && g.asked
	if err != nil {
		held = false
		key := err.Error()
		if status.Code(err) == codes.Unimplemented {
			key = "unimplemented"
		}
		if key != g.logged {
			g.logged = key
			if key == "unimplemented" {
				log.Infof("installer: the OS agent does not report whether to hold client updates (update woodhouse-os); nothing is held")
			} else {
				log.Warnf("installer: cannot ask the OS agent whether to hold client updates; nothing is held: %s", err)
			}
		}
	} else {
		g.logged = ""
		if held != was {
			if held {
				log.Infof("installer: client updates are held while the operating system is being updated")
			} else {
				log.Infof("installer: client updates are no longer held")
			}
		}
	}
	if g.gen == gen {
		g.at, g.held, g.asked = time.Now(), held, true
	}
	return held
}

// osInstallHeld reports whether an OS install was accepted a moment ago; see
// BeginOSInstall.
func (m *Manager) osInstallHeld() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.osInstallHoldLocked() != nil
}

// osInstallHoldLocked is errOSUpdating while the hold after an accepted OS
// install lasts, else nil. The caller holds mu.
func (m *Manager) osInstallHoldLocked() error {
	if time.Now().Before(m.osUntil) {
		return errOSUpdating()
	}
	return nil
}

// BeginOSInstall is called by core just before it asks the OS to install an
// update. It reports the client being updated or rolled back, if any, and
// then the OS install must not start. Otherwise it holds new client updates
// for the given time and returns a function that ends the hold early (for an
// install the OS refused).
//
// Core can only tell that an OS install has started when the agent says so
// (hold_clients), which is a moment after it accepted the request. The hold
// covers that moment, and the check for a running client update and the
// start of one use the same lock, so one cannot start between the check and
// the hold. After it the agent's own answer takes over.
func (m *Manager) BeginOSInstall(hold time.Duration) (release func(), updating string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ids []string
	for id, c := range m.state.Clients {
		if c.Update != nil {
			ids = append(ids, id)
		}
	}
	if len(ids) > 0 {
		sort.Strings(ids)
		c := m.state.Clients[ids[0]]
		if c.Name != "" {
			return nil, c.Name
		}
		return nil, ids[0]
	}
	until := time.Now().Add(hold)
	m.osUntil = until
	m.gate.invalidate()
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.osUntil.Equal(until) {
			m.osUntil = time.Time{}
		}
	}, ""
}
