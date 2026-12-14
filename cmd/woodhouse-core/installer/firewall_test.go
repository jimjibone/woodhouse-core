package installer

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	wcat "github.com/woodhouseio/woodhouse-sign/catalogue"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	portAID = "woodhouse-porta"
	portBID = "woodhouse-portb"
)

// fakeFirewall records the sets it is given.
type fakeFirewall struct {
	mu      sync.Mutex
	sets    [][]FirewallRule
	err     error
	refuse  func(FirewallRule) string
	failFor int // Fail this many calls first.
}

func (f *fakeFirewall) SetRules(_ context.Context, rules []FirewallRule) ([]Refused, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failFor > 0 {
		f.failFor--
		return nil, errors.New("agent not up")
	}
	if f.err != nil {
		return nil, f.err
	}
	f.sets = append(f.sets, append([]FirewallRule(nil), rules...))
	var refused []Refused
	if f.refuse != nil {
		for _, r := range rules {
			if why := f.refuse(r); why != "" {
				refused = append(refused, Refused{Rule: r, Reason: why})
			}
		}
	}
	return refused, nil
}

func (f *fakeFirewall) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sets)
}

func (f *fakeFirewall) last() []FirewallRule {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sets) == 0 {
		return nil
	}
	return f.sets[len(f.sets)-1]
}

func portManifest(id, network string, ports ...wcat.Port) wcat.ClientManifest {
	m := testManifest(id, network, ">=2.0 <3")
	m.Permissions.Ports = ports
	return m
}

// portsHarness serves two clients that both want UDP 9761 and one with a
// different port.
func portsHarness(t *testing.T) *harness {
	h := newHarness(t)
	idx := testIndex(1)
	idx.Clients = append(idx.Clients,
		wcat.Client{ID: portAID, Versions: []wcat.ClientVersion{version(portAID, "1.0.0", '1',
			portManifest(portAID, wcat.NetworkHost, wcat.Port{Protocol: "udp", Port: 9761, Description: "Replies from bridges"}, wcat.Port{Protocol: "tcp", Port: 8080, Description: "Callbacks"}))}},
	)
	// The catalogue refuses a clash, so the second client is served with
	// another port; the clash is made at install time by a stale catalogue,
	// see TestInstallRefusesPortClash.
	idx.Clients = append(idx.Clients,
		wcat.Client{ID: portBID, Versions: []wcat.ClientVersion{version(portBID, "1.0.0", '2',
			portManifest(portBID, wcat.NetworkHost, wcat.Port{Protocol: "udp", Port: 5353, Description: "Discovery"}))}},
	)
	h.serve(idx)
	if err := h.refresh(); err != nil {
		t.Fatal(err)
	}
	return h
}

func rulesString(rules []FirewallRule) string {
	var parts []string
	for _, r := range rules {
		parts = append(parts, r.ClientID+" "+r.Protocol+"/"+strconv.Itoa(r.Port))
	}
	return strings.Join(parts, ", ")
}

func TestFirewallRulesFollowInstalledClients(t *testing.T) {
	h := portsHarness(t)
	h.install(&clientsapi.InstallRequest{ClientId: portAID})
	h.install(&clientsapi.InstallRequest{ClientId: portBID})
	h.install(&clientsapi.InstallRequest{ClientId: exampleID}) // No ports.

	want := "woodhouse-porta tcp/8080, woodhouse-porta udp/9761, woodhouse-portb udp/5353"
	if got := rulesString(h.m.FirewallRules()); got != want {
		t.Fatalf("rules %q, want %q", got, want)
	}
	// Ports come out of the stored manifest, so they are in the view.
	var ports []string
	for _, p := range h.list()[portAID].Permissions.Ports {
		ports = append(ports, p.Protocol+"/"+strconv.Itoa(int(p.Port)))
	}
	if strings.Join(ports, ",") != "udp/9761,tcp/8080" {
		t.Fatalf("permissions ports %v", ports)
	}

	// A stopped client keeps its rules.
	if _, err := h.svc.StopClient(bg, &clientsapi.StopClientRequest{ClientId: portAID}); err != nil {
		t.Fatal(err)
	}
	if got := rulesString(h.m.FirewallRules()); got != want {
		t.Fatalf("stopped: rules %q, want %q", got, want)
	}

	// Uninstall removes them, keeping data or deleting it.
	if _, err := h.svc.Uninstall(bg, &clientsapi.UninstallRequest{ClientId: portAID, Data: clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_KEEP}); err != nil {
		t.Fatal(err)
	}
	if got := rulesString(h.m.FirewallRules()); got != "woodhouse-portb udp/5353" {
		t.Fatalf("after keep: %q", got)
	}
	if _, err := h.svc.Uninstall(bg, &clientsapi.UninstallRequest{ClientId: portBID, Data: clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_DELETE}); err != nil {
		t.Fatal(err)
	}
	if got := h.m.FirewallRules(); len(got) != 0 {
		t.Fatalf("after delete: %v", got)
	}

	// A reinstall brings them back.
	h.install(&clientsapi.InstallRequest{ClientId: portAID})
	if got := rulesString(h.m.FirewallRules()); got != "woodhouse-porta tcp/8080, woodhouse-porta udp/9761" {
		t.Fatalf("reinstall: %q", got)
	}
}

func TestInstallRefusesPortClash(t *testing.T) {
	h := portsHarness(t)
	h.install(&clientsapi.InstallRequest{ClientId: portAID})

	// A stale catalogue, or another source, offers a client on the same
	// protocol and port. Index validation would refuse it, so the clash is
	// forced in through the installed state of the first client instead.
	h.m.mu.Lock()
	h.m.state.Clients[portAID].Manifest.Permissions.Ports = append(h.m.state.Clients[portAID].Manifest.Permissions.Ports,
		wcat.Port{Protocol: "udp", Port: 5353, Description: "Also discovery"})
	h.m.mu.Unlock()

	_, err := h.svc.Install(bg, &clientsapi.InstallRequest{ClientId: portBID, AcceptPermissions: true})
	st, _ := status.FromError(err)
	if st.Code() != codes.FailedPrecondition {
		t.Fatalf("got %v", err)
	}
	for _, want := range []string{portAID, "UDP port 5353"} {
		if !strings.Contains(st.Message(), want) {
			t.Fatalf("message %q lacks %q", st.Message(), want)
		}
	}
	if _, ok := h.list()[portBID]; ok {
		t.Fatal("refused client was installed")
	}
	if len(h.eng.byClient(portBID)) != 0 {
		t.Fatal("refused client has a container")
	}

	// The same number on the other protocol is no clash.
	h.m.mu.Lock()
	ps := h.m.state.Clients[portAID].Manifest.Permissions.Ports
	ps[len(ps)-1].Protocol = "tcp"
	h.m.mu.Unlock()
	h.install(&clientsapi.InstallRequest{ClientId: portBID})
}

func TestFirewallPush(t *testing.T) {
	h := portsHarness(t)
	fw := &fakeFirewall{}
	h.m.firewall = fw
	h.install(&clientsapi.InstallRequest{ClientId: portAID})

	if err := h.m.pushFirewall(bg, false); err != nil {
		t.Fatal(err)
	}
	if got := rulesString(fw.last()); got != "woodhouse-porta tcp/8080, woodhouse-porta udp/9761" {
		t.Fatalf("pushed %q", got)
	}
	// Nothing changed: not pushed again, unless forced.
	if err := h.m.pushFirewall(bg, false); err != nil || fw.calls() != 1 {
		t.Fatalf("repeat: %v, %d calls", err, fw.calls())
	}
	if err := h.m.pushFirewall(bg, true); err != nil || fw.calls() != 2 {
		t.Fatalf("forced: %v, %d calls", err, fw.calls())
	}

	resp, _ := h.svc.GetFirewall(bg, &clientsapi.GetFirewallRequest{})
	if resp.Mode != clientsapi.FirewallMode_FIREWALL_MODE_OS_MANAGED || !resp.Applied || resp.LastError != "" || len(resp.Rules) != 2 {
		t.Fatalf("GetFirewall %v", resp)
	}

	// A change makes the set differ; the full set goes, not a delta.
	h.install(&clientsapi.InstallRequest{ClientId: portBID})
	resp, _ = h.svc.GetFirewall(bg, &clientsapi.GetFirewallRequest{})
	if resp.Applied {
		t.Fatal("reported applied before the new set was pushed")
	}
	if err := h.m.pushFirewall(bg, false); err != nil {
		t.Fatal(err)
	}
	if got := rulesString(fw.last()); !strings.Contains(got, "woodhouse-portb udp/5353") || !strings.Contains(got, "woodhouse-porta udp/9761") {
		t.Fatalf("full set not pushed: %q", got)
	}

	// Uninstalling pushes the set without the client's rules.
	if _, err := h.svc.Uninstall(bg, &clientsapi.UninstallRequest{ClientId: portAID, Data: clientsapi.DataOnUninstall_DATA_ON_UNINSTALL_DELETE}); err != nil {
		t.Fatal(err)
	}
	if err := h.m.pushFirewall(bg, false); err != nil {
		t.Fatal(err)
	}
	if got := rulesString(fw.last()); got != "woodhouse-portb udp/5353" {
		t.Fatalf("after uninstall: %q", got)
	}
}

func TestFirewallPushFailureAndRefusal(t *testing.T) {
	h := portsHarness(t)
	fw := &fakeFirewall{err: errors.New("agent socket: no such file")}
	h.m.firewall = fw
	// An install is not blocked by an agent that is down.
	h.install(&clientsapi.InstallRequest{ClientId: portAID})
	if err := h.m.pushFirewall(bg, false); err == nil {
		t.Fatal("no error")
	}
	resp, _ := h.svc.GetFirewall(bg, &clientsapi.GetFirewallRequest{})
	if resp.Applied || !strings.Contains(resp.LastError, "no such file") {
		t.Fatalf("GetFirewall %v", resp)
	}

	fw.mu.Lock()
	fw.err = nil
	fw.refuse = func(r FirewallRule) string {
		if r.Port == 8080 {
			return "port is used by the OS"
		}
		return ""
	}
	fw.mu.Unlock()
	if err := h.m.pushFirewall(bg, false); err != nil {
		t.Fatal(err)
	}
	resp, _ = h.svc.GetFirewall(bg, &clientsapi.GetFirewallRequest{})
	if !resp.Applied || !strings.Contains(resp.LastError, "tcp/8080 refused: port is used by the OS") {
		t.Fatalf("GetFirewall %v", resp)
	}
}

func TestFirewallLoopRetriesAndPushesAtStart(t *testing.T) {
	oldMin, oldMax, oldSync := firewallRetryMin, firewallRetryMax, firewallResync
	firewallRetryMin, firewallRetryMax, firewallResync = 5*time.Millisecond, 20*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { firewallRetryMin, firewallRetryMax, firewallResync = oldMin, oldMax, oldSync })

	h := portsHarness(t)
	h.install(&clientsapi.InstallRequest{ClientId: portAID})
	fw := &fakeFirewall{failFor: 3}
	h.m.firewall = fw

	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	go func() { h.m.firewallLoop(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	waitFor(t, "first push", func() bool { return fw.calls() >= 1 })
	if got := rulesString(fw.last()); got != "woodhouse-porta tcp/8080, woodhouse-porta udp/9761" {
		t.Fatalf("pushed %q", got)
	}
	// A change wakes the loop.
	n := fw.calls()
	h.install(&clientsapi.InstallRequest{ClientId: portBID})
	waitFor(t, "push after install", func() bool { return strings.Contains(rulesString(fw.last()), "woodhouse-portb") })
	// The resync pushes again with no change, so a restarted agent heals.
	waitFor(t, "resync", func() bool { return fw.calls() > n+2 })
}

func TestFirewallManualMode(t *testing.T) {
	h := portsHarness(t)
	h.install(&clientsapi.InstallRequest{ClientId: portAID})
	resp, err := h.svc.GetFirewall(bg, &clientsapi.GetFirewallRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Mode != clientsapi.FirewallMode_FIREWALL_MODE_MANUAL || len(resp.Rules) != 2 || resp.Applied {
		t.Fatalf("GetFirewall %v", resp)
	}
	if resp.Rules[1].ClientId != portAID || resp.Rules[1].Protocol != "udp" || resp.Rules[1].Port != 9761 || resp.Rules[1].Description != "Replies from bridges" {
		t.Fatalf("rule %v", resp.Rules[1])
	}
}
