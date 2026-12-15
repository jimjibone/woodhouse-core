// Package system serves clients.SystemService by forwarding each call to
// the woodhouse-os device agent, which manages the OS. The update window is
// kept by core itself: GetUpdateWindow and SetUpdateWindow work without an
// agent, and the window is pushed to the agent (see Run). Authorization
// (admin only) happens in the gRPC interceptor before calls get here.
package system

import (
	"context"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jimjibone/log"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	localapi "github.com/jimjibone/woodhouse-api/go/v2/local"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/config"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ClientUpdates is the client installer, as far as OS installs need it.
type ClientUpdates interface {
	// BeginOSInstall is called just before an OS install is requested. It
	// names the client that is being updated or rolled back, if any, and
	// then the install must be refused. Otherwise it holds new client
	// updates for the given time and returns a function that ends the hold.
	BeginOSInstall(hold time.Duration) (release func(), updating string)
}

// windowStore keeps the update window. It is the config file, except in
// tests.
type windowStore interface {
	Get() (config.UpdateWindow, bool)
	Set(start, end int, zone string) (config.UpdateWindow, error)
}

type configWindow struct{}

func (configWindow) Get() (config.UpdateWindow, bool) { return config.EffectiveUpdateWindow() }
func (configWindow) Set(start, end int, zone string) (config.UpdateWindow, error) {
	return config.SetUpdateWindow(start, end, zone)
}

// These are variables so tests can shorten them.
var (
	// osInstallHold is how long new client updates are held after an OS
	// install was accepted, until the agent itself reports hold_clients.
	osInstallHold = time.Minute
	// windowPushTimeout bounds one call to the agent.
	windowPushTimeout = 10 * time.Second
	// windowRetryMin and windowRetryMax bound the backoff after a failed
	// push (the agent is not up yet, or restarting).
	windowRetryMin = time.Second
	windowRetryMax = 30 * time.Second
)

type Service struct {
	clientsapi.UnimplementedSystemServiceServer
	agent  localapi.AgentServiceClient
	window windowStore
	now    func() time.Time
	// kick wakes the window push after a change.
	kick chan struct{}

	mu        sync.Mutex // Guards the fields below.
	clients   ClientUpdates
	listeners []func()
}

// New returns the service. A nil agent (core not running on woodhouse-os)
// makes every call fail with UNAVAILABLE, except the update window's.
func New(agent localapi.AgentServiceClient) *Service {
	return &Service{agent: agent, window: configWindow{}, now: time.Now, kick: make(chan struct{}, 1)}
}

// SetClientUpdates connects the client installer, which InstallUpdate asks
// before starting an OS install. Without one, no check is made.
func (s *Service) SetClientUpdates(c ClientUpdates) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clients = c
}

// OnWindowChange registers f to be called after the update window was
// changed through SetUpdateWindow.
func (s *Service) OnWindowChange(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listeners = append(s.listeners, f)
}

var errNoAgent = status.Error(codes.Unavailable, "system management is only available on woodhouse-os")

func (s *Service) GetSystemInfo(ctx context.Context, req *clientsapi.GetSystemInfoRequest) (*clientsapi.GetSystemInfoResponse, error) {
	if s.agent == nil {
		return nil, errNoAgent
	}
	return s.agent.GetSystemInfo(ctx, req)
}

func (s *Service) GetUpdateReports(ctx context.Context, req *clientsapi.GetUpdateReportsRequest) (*clientsapi.GetUpdateReportsResponse, error) {
	if s.agent == nil {
		return nil, errNoAgent
	}
	return s.agent.GetUpdateReports(ctx, req)
}

func (s *Service) GetWifiStatus(ctx context.Context, req *clientsapi.GetWifiStatusRequest) (*clientsapi.GetWifiStatusResponse, error) {
	if s.agent == nil {
		return nil, errNoAgent
	}
	return s.agent.GetWifiStatus(ctx, req)
}

func (s *Service) ScanWifi(ctx context.Context, req *clientsapi.SystemScanWifiRequest) (*clientsapi.SystemScanWifiResponse, error) {
	if s.agent == nil {
		return nil, errNoAgent
	}
	return s.agent.ScanWifi(ctx, req)
}

func (s *Service) JoinWifi(ctx context.Context, req *clientsapi.SystemJoinWifiRequest) (*clientsapi.SystemJoinWifiResponse, error) {
	if s.agent == nil {
		return nil, errNoAgent
	}
	return s.agent.JoinWifi(ctx, req)
}

func (s *Service) SetSSH(ctx context.Context, req *clientsapi.SetSSHRequest) (*clientsapi.SetSSHResponse, error) {
	if s.agent == nil {
		return nil, errNoAgent
	}
	return s.agent.SetSSH(ctx, req)
}

func (s *Service) Reboot(ctx context.Context, req *clientsapi.RebootRequest) (*clientsapi.RebootResponse, error) {
	if s.agent == nil {
		return nil, errNoAgent
	}
	return s.agent.Reboot(ctx, req)
}

func (s *Service) FactoryReset(ctx context.Context, req *clientsapi.FactoryResetRequest) (*clientsapi.FactoryResetResponse, error) {
	if s.agent == nil {
		return nil, errNoAgent
	}
	return s.agent.FactoryReset(ctx, req)
}

func (s *Service) SetRemoteSupport(ctx context.Context, req *clientsapi.SetRemoteSupportRequest) (*clientsapi.SetRemoteSupportResponse, error) {
	if s.agent == nil {
		return nil, errNoAgent
	}
	return s.agent.SetRemoteSupport(ctx, req)
}

func (s *Service) GetUpdateStatus(ctx context.Context, req *clientsapi.GetUpdateStatusRequest) (*clientsapi.GetUpdateStatusResponse, error) {
	if s.agent == nil {
		return nil, errNoAgent
	}
	return s.agent.GetUpdateStatus(ctx, req)
}

func (s *Service) CheckForUpdate(ctx context.Context, req *clientsapi.CheckForUpdateRequest) (*clientsapi.CheckForUpdateResponse, error) {
	if s.agent == nil {
		return nil, errNoAgent
	}
	return s.agent.CheckForUpdate(ctx, req)
}

// InstallUpdate refuses while a client is being updated or rolled back: the
// OS install starves the machine of IO and ends with a reboot, which would
// fail the client's health check. It is the other half of the OS gate: the
// installer holds new client updates for osInstallHold from the moment the
// install is accepted (in one step with the check, so no client update
// starts in between), and from then on the agent's hold_clients does.
func (s *Service) InstallUpdate(ctx context.Context, req *clientsapi.InstallUpdateRequest) (*clientsapi.InstallUpdateResponse, error) {
	if s.agent == nil {
		return nil, errNoAgent
	}
	s.mu.Lock()
	clients := s.clients
	s.mu.Unlock()
	release := func() {}
	if clients != nil {
		var updating string
		if release, updating = clients.BeginOSInstall(osInstallHold); updating != "" {
			return nil, status.Errorf(codes.FailedPrecondition, "The client %q is being updated. Try again when it has finished.", updating)
		}
	}
	resp, err := s.agent.InstallUpdate(ctx, req)
	if err != nil {
		release()
		return nil, err
	}
	return resp, nil
}

func (s *Service) SetUpdatePolicy(ctx context.Context, req *clientsapi.SetUpdatePolicyRequest) (*clientsapi.SetUpdatePolicyResponse, error) {
	if s.agent == nil {
		return nil, errNoAgent
	}
	return s.agent.SetUpdatePolicy(ctx, req)
}

// --- The update window, kept by core.

func (s *Service) currentWindow() *clientsapi.GetUpdateWindowResponse {
	w, configured := s.window.Get()
	return &clientsapi.GetUpdateWindowResponse{
		Window:     windowPB(w),
		Configured: configured,
		NextOpenMs: w.NextOpen(s.now()).UnixMilli(),
	}
}

func windowPB(w config.UpdateWindow) *clientsapi.UpdateWindow {
	return &clientsapi.UpdateWindow{StartMinute: uint32(w.StartMinute), EndMinute: uint32(w.EndMinute), TimeZone: w.TimeZone}
}

func (s *Service) GetUpdateWindow(ctx context.Context, req *clientsapi.GetUpdateWindowRequest) (*clientsapi.GetUpdateWindowResponse, error) {
	return s.currentWindow(), nil
}

func (s *Service) SetUpdateWindow(ctx context.Context, req *clientsapi.SetUpdateWindowRequest) (*clientsapi.SetUpdateWindowResponse, error) {
	w := req.GetWindow()
	if w == nil {
		return nil, status.Error(codes.InvalidArgument, "window is required")
	}
	if !utf8.ValidString(w.GetTimeZone()) {
		return nil, status.Error(codes.InvalidArgument, "the time zone must be valid UTF-8")
	}
	// Anything beyond 1439 is invalid, but must not wrap on the way to int.
	start, end := int(min(w.GetStartMinute(), 1<<20)), int(min(w.GetEndMinute(), 1<<20))
	if _, err := config.NewUpdateWindow(start, end, w.GetTimeZone()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	before, _ := s.window.Get()
	if _, err := s.window.Set(start, end, w.GetTimeZone()); err != nil {
		if _, ok := err.(*config.SaveError); ok {
			log.Errorf("system: failed to save the update window: %s", err)
			return nil, status.Error(codes.Internal, "the update window could not be saved")
		}
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if after, _ := s.window.Get(); after.StartMinute != before.StartMinute || after.EndMinute != before.EndMinute || after.TimeZone != before.TimeZone {
		log.Infof("system: update window is now %02d:%02d-%02d:%02d %s", start/60, start%60, end/60, end%60, zoneName(after))
		s.windowChanged()
	}
	return &clientsapi.SetUpdateWindowResponse{Current: s.currentWindow()}, nil
}

func zoneName(w config.UpdateWindow) string {
	if w.TimeZone != "" {
		return w.TimeZone
	}
	return "(host time zone)"
}

// windowChanged tells the listeners and the push to the agent.
func (s *Service) windowChanged() {
	s.mu.Lock()
	listeners := append([]func(){}, s.listeners...)
	s.mu.Unlock()
	for _, f := range listeners {
		f()
	}
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// Run sends the update window to the agent when it starts and after each
// change, until ctx ends. The agent keeps it on disk, so OS updates run in
// it even when core does not. A push that fails (the agent is not up yet) is
// retried with backoff, always with the latest window, so SetUpdateWindow
// never waits for it. An agent that does not implement it (an older
// woodhouse-os) ends the pushing for good. Without an agent Run returns at
// once.
func (s *Service) Run(ctx context.Context) {
	if s.agent == nil {
		return
	}
	backoff := windowRetryMin
	for {
		// Anything that changes from here on kicks again, and the window
		// read below is at least as new.
		select {
		case <-s.kick:
		default:
		}
		err := s.pushWindow(ctx)
		wait := time.Duration(-1) // Until the next change.
		switch {
		case ctx.Err() != nil:
			return
		case err == nil:
			backoff = windowRetryMin
		case status.Code(err) == codes.Unimplemented:
			log.Warnf("system: the OS agent does not take the update window (update woodhouse-os); it keeps its own: %s", err)
			return
		default:
			log.Warnf("system: update window not sent to the OS agent (retrying in %s): %s", backoff, err)
			wait = backoff
			if backoff *= 2; backoff > windowRetryMax {
				backoff = windowRetryMax
			}
		}
		var timer *time.Timer
		var timeout <-chan time.Time
		if wait >= 0 {
			timer = time.NewTimer(wait)
			timeout = timer.C
		}
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-s.kick:
			// A new window is sent at once, whatever the backoff.
			backoff = windowRetryMin
		case <-timeout:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func (s *Service) pushWindow(ctx context.Context) error {
	w, _ := s.window.Get()
	ctx, cancel := context.WithTimeout(ctx, windowPushTimeout)
	defer cancel()
	_, err := s.agent.SetUpdateWindow(ctx, &clientsapi.SetUpdateWindowRequest{Window: windowPB(w)})
	if err == nil {
		log.Infof("system: sent the update window to the OS agent")
	}
	return err
}
