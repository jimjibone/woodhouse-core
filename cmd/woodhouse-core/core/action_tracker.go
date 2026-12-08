package core

import (
	"sync"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
)

const (
	// DefaultActionAckTimeout is how long a client has to give an action its
	// first status (queued, sent or final).
	DefaultActionAckTimeout = 5 * time.Second

	// DefaultActionFinalTimeout is how long an action may then go without a
	// final status. It is long because sleepy devices (battery Zigbee TRVs)
	// keep an action queued until they next wake. Each status restarts it.
	DefaultActionFinalTimeout = 10 * time.Minute
)

// actionTracker ends actions that their client never finishes. Every action
// pushed to a client is tracked until it has a final status. If its client
// says nothing in time it is ended as TIMEOUT, and if its client goes offline
// it is ended as CANCELED. The final status is published like any other
// response, so the sender, groups and the history all see it.
type actionTracker struct {
	mu      sync.Mutex
	pending map[string]*trackedAction // key=action id

	ackTimeout   time.Duration
	finalTimeout time.Duration
}

type trackedAction struct {
	clientID string
	timer    *time.Timer
	// gen is bumped whenever the timer is replaced, so a timer that fired
	// while being replaced does nothing.
	gen uint64
}

func newActionTracker() *actionTracker {
	return &actionTracker{
		pending:      make(map[string]*trackedAction),
		ackTimeout:   DefaultActionAckTimeout,
		finalTimeout: DefaultActionFinalTimeout,
	}
}

// start tracks a new action. expire is called, without the lock, if the
// action times out.
func (t *actionTracker) start(actionID, clientID string, expire func(clientID string, status clientsapi.ActionResponse_ActionStatus, details string)) {
	if actionID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if old, found := t.pending[actionID]; found {
		old.timer.Stop()
	}
	a := &trackedAction{clientID: clientID}
	t.pending[actionID] = a
	t.arm(actionID, a, t.ackTimeout, "client didn't respond", expire)
}

// arm (re)starts an action's timer. Call with the lock held.
func (t *actionTracker) arm(actionID string, a *trackedAction, after time.Duration, details string, expire func(string, clientsapi.ActionResponse_ActionStatus, string)) {
	if a.timer != nil {
		a.timer.Stop()
	}
	a.gen++
	gen := a.gen
	a.timer = time.AfterFunc(after, func() {
		t.mu.Lock()
		if cur, found := t.pending[actionID]; !found || cur != a || a.gen != gen {
			t.mu.Unlock()
			return
		}
		delete(t.pending, actionID)
		t.mu.Unlock()
		expire(a.clientID, clientsapi.ActionResponse_TIMEOUT, details)
	})
}

// update notes a status for an action: a final one stops tracking it, any
// other restarts its timer with the final timeout. It reports whether the
// action was being tracked.
func (t *actionTracker) update(actionID string, st clientsapi.ActionResponse_ActionStatus, expire func(string, clientsapi.ActionResponse_ActionStatus, string)) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	a, found := t.pending[actionID]
	if !found {
		return false
	}
	if st >= clientsapi.ActionResponse_COMPLETE {
		a.timer.Stop()
		a.gen++
		delete(t.pending, actionID)
		return true
	}
	t.arm(actionID, a, t.finalTimeout, "no final status from the client", expire)
	return true
}

// clientOffline stops tracking the actions of a client and returns their ids.
func (t *actionTracker) clientOffline(clientID string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var ids []string
	for id, a := range t.pending {
		if a.clientID != clientID {
			continue
		}
		a.timer.Stop()
		a.gen++
		delete(t.pending, id)
		ids = append(ids, id)
	}
	return ids
}

// stopAll stops every timer, for shutdown.
func (t *actionTracker) stopAll() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, a := range t.pending {
		a.timer.Stop()
		a.gen++
		delete(t.pending, id)
	}
}
