package installer

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jimjibone/log"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	localapi "github.com/jimjibone/woodhouse-api/go/v2/local"
	wcat "github.com/woodhouseio/woodhouse-sign/catalogue"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// FirewallRule is one inbound port that an installed client needs open on
// the local network.
type FirewallRule struct {
	ClientID    string
	Protocol    string
	Port        int
	Description string
}

// Refused is a rule the firewall applier did not apply.
type Refused struct {
	Rule   FirewallRule
	Reason string
}

// FirewallApplier applies the complete set of client firewall rules to the
// host. Core itself is unprivileged, so on woodhouse-os the applier is the
// agent. Without an applier (a self-managed core) the user applies the rules
// by hand.
type FirewallApplier interface {
	// SetRules replaces every client rule on the host with rules. It is
	// idempotent. Rules the host refuses (a port the OS itself uses) are
	// returned; the others are applied.
	SetRules(ctx context.Context, rules []FirewallRule) ([]Refused, error)
}

// These are variables so tests can shorten them.
var (
	// firewallPushTimeout bounds one call to the applier.
	firewallPushTimeout = 10 * time.Second
	// firewallRetryMin and firewallRetryMax bound the backoff after a failed
	// push (the agent is not up yet, or restarting).
	firewallRetryMin = time.Second
	firewallRetryMax = 30 * time.Second
	// firewallResync is how often the set is pushed again even if nothing
	// changed: the agent forgets it on restart, and the OS firewall empties
	// the chain when it reloads.
	firewallResync = time.Minute
)

// firewallState is what is known about the applier, guarded by Manager.mu.
type firewallState struct {
	applied bool
	lastErr string
	lastSet []FirewallRule // The last set the applier accepted.
	refused []Refused
}

// FirewallRules is the desired rule set: every port of every installed
// client, running or stopped, ordered by client then protocol then port.
func (m *Manager) FirewallRules() []FirewallRule {
	m.mu.Lock()
	defer m.mu.Unlock()
	return rulesFor(m.state.Clients)
}

func rulesFor(clients map[string]*InstalledState) []FirewallRule {
	rules := []FirewallRule{}
	for id, c := range clients {
		if c.Manifest.Permissions.Network != wcat.NetworkHost {
			continue
		}
		for _, p := range c.Manifest.Permissions.Ports {
			rules = append(rules, FirewallRule{ClientID: id, Protocol: p.Protocol, Port: p.Port, Description: p.Description})
		}
	}
	sort.Slice(rules, func(i, j int) bool {
		a, b := rules[i], rules[j]
		if a.ClientID != b.ClientID {
			return a.ClientID < b.ClientID
		}
		if a.Protocol != b.Protocol {
			return a.Protocol < b.Protocol
		}
		return a.Port < b.Port
	})
	return rules
}

func sameRules(a, b []FirewallRule) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// portClash returns the installed client holding a protocol and port that
// manifest also declares, or "" if there is none. The caller holds mu.
func (m *Manager) portClashLocked(manifest *wcat.ClientManifest) (holder string, port wcat.Port) {
	for _, p := range manifest.Permissions.Ports {
		for id, c := range m.state.Clients {
			if id == manifest.ID {
				continue
			}
			for _, q := range c.Manifest.Permissions.Ports {
				if q.Key() == p.Key() {
					return id, p
				}
			}
		}
	}
	return "", wcat.Port{}
}

// firewallKick asks the firewall worker to look at the desired set again.
func (m *Manager) firewallKick() {
	select {
	case m.fwKick <- struct{}{}:
	default:
	}
}

// pushFirewall pushes the desired set to the applier if it differs from the
// last accepted set, or always with force. It records the outcome.
func (m *Manager) pushFirewall(ctx context.Context, force bool) error {
	if m.firewall == nil {
		return nil
	}
	rules := m.FirewallRules()
	m.mu.Lock()
	if !force && m.fw.applied && sameRules(m.fw.lastSet, rules) {
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, firewallPushTimeout)
	defer cancel()
	refused, err := m.firewall.SetRules(ctx, rules)

	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		m.fw.applied = false
		m.fw.lastErr = err.Error()
		m.changed()
		return err
	}
	m.fw.applied = true
	m.fw.lastSet = rules
	m.fw.refused = refused
	m.fw.lastErr = ""
	if len(refused) > 0 {
		var parts []string
		for _, r := range refused {
			parts = append(parts, fmt.Sprintf("%s %s/%d refused: %s", r.Rule.ClientID, r.Rule.Protocol, r.Rule.Port, r.Reason))
			log.Warnf("installer: firewall: %s %s/%d refused: %s", r.Rule.ClientID, r.Rule.Protocol, r.Rule.Port, r.Reason)
		}
		m.fw.lastErr = strings.Join(parts, "; ")
	}
	m.changed()
	return nil
}

// firewallLoop pushes the desired set at start, after every change, and
// periodically, retrying with backoff while the applier does not answer. It
// never blocks installs: a client installed while the agent is down gets its
// ports as soon as the agent is back.
func (m *Manager) firewallLoop(ctx context.Context) {
	if m.firewall == nil {
		return
	}
	resync := time.NewTimer(firewallResync)
	defer resync.Stop()
	backoff := firewallRetryMin
	force := true
	for {
		err := m.pushFirewall(ctx, force)
		wait := firewallResync
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			log.Warnf("installer: firewall rules not applied (retrying in %s): %s", backoff, err)
			wait = backoff
			if backoff *= 2; backoff > firewallRetryMax {
				backoff = firewallRetryMax
			}
			force = true
		default:
			backoff = firewallRetryMin
			force = false
		}
		if !resync.Stop() {
			select {
			case <-resync.C:
			default:
			}
		}
		resync.Reset(wait)
		select {
		case <-ctx.Done():
			return
		case <-m.fwKick:
		case <-resync.C:
			// The agent may have restarted since: push even if unchanged.
			force = true
		}
	}
}

// GetFirewall reports the desired rules and who applies them.
func (s *Service) GetFirewall(_ context.Context, _ *clientsapi.GetFirewallRequest) (*clientsapi.GetFirewallResponse, error) {
	m := s.m
	resp := &clientsapi.GetFirewallResponse{Mode: clientsapi.FirewallMode_FIREWALL_MODE_MANUAL}
	for _, r := range m.FirewallRules() {
		resp.Rules = append(resp.Rules, &clientsapi.ClientFirewallRule{ClientId: r.ClientID, Protocol: r.Protocol, Port: uint32(r.Port), Description: r.Description})
	}
	if m.firewall != nil {
		resp.Mode = clientsapi.FirewallMode_FIREWALL_MODE_OS_MANAGED
		m.mu.Lock()
		resp.Applied = m.fw.applied && sameRules(m.fw.lastSet, m.rulesLocked())
		resp.LastError = m.fw.lastErr
		m.mu.Unlock()
	}
	return resp, nil
}

func (m *Manager) rulesLocked() []FirewallRule { return rulesFor(m.state.Clients) }

func (DisabledService) GetFirewall(context.Context, *clientsapi.GetFirewallRequest) (*clientsapi.GetFirewallResponse, error) {
	return nil, errDisabled
}

// AgentFirewall applies rules through the woodhouse-os agent.
func AgentFirewall(c localapi.AgentServiceClient) FirewallApplier { return agentFirewall{c} }

type agentFirewall struct{ c localapi.AgentServiceClient }

func (a agentFirewall) SetRules(ctx context.Context, rules []FirewallRule) ([]Refused, error) {
	req := &clientsapi.SetClientFirewallRulesRequest{}
	for _, r := range rules {
		req.Rules = append(req.Rules, &clientsapi.ClientFirewallRule{ClientId: r.ClientID, Protocol: r.Protocol, Port: uint32(r.Port), Description: r.Description})
	}
	resp, err := a.c.SetClientFirewallRules(ctx, req)
	if err != nil {
		if st, ok := status.FromError(err); ok && st.Code() == codes.Unimplemented {
			return nil, fmt.Errorf("the agent does not support client firewall rules (update woodhouse-os): %w", err)
		}
		return nil, err
	}
	var out []Refused
	for _, r := range resp.GetRefused() {
		rule := r.GetRule()
		out = append(out, Refused{
			Rule:   FirewallRule{ClientID: rule.GetClientId(), Protocol: rule.GetProtocol(), Port: int(rule.GetPort()), Description: rule.GetDescription()},
			Reason: r.GetReason(),
		})
	}
	return out, nil
}
