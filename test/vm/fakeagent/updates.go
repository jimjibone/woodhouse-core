package main

import (
	"context"
	"log"
	"sync"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The versions the pretend device runs and is offered.
const (
	oldVersion = "2027.01.0"
	newVersion = "2027.01.1"
)

type job int

const (
	jobNone job = iota
	jobCheck
	jobInstall
	jobReboot
)

// updater is a pretend OS updater. Nothing runs in the background: each call
// first moves the state on by the time since the current job began, each
// stage of a job lasting step.
//
//	check:   CHECKING -> IDLE, newVersion available
//	install: DOWNLOADING -> INSTALLING -> REBOOTING -> TRIAL -> IDLE on newVersion
//	         with holdReboot: DOWNLOADING -> INSTALLING -> IDLE, installed and
//	         waiting for Reboot
//	reboot:  REBOOTING -> TRIAL -> IDLE
type updater struct {
	step       time.Duration
	holdReboot bool

	mu        sync.Mutex
	job       job
	since     time.Time
	current   string
	available string
	installed string
	target    string
	auto      bool
	lastCheck time.Time
	result    string
}

func newUpdater(step time.Duration, holdReboot bool) *updater {
	return &updater{step: step, holdReboot: holdReboot, current: oldVersion, auto: true}
}

// stages lists the phases of the current job, in order.
func (u *updater) stages() []clientsapi.OsUpdatePhase {
	const (
		checking    = clientsapi.OsUpdatePhase_OS_UPDATE_PHASE_CHECKING
		downloading = clientsapi.OsUpdatePhase_OS_UPDATE_PHASE_DOWNLOADING
		installing  = clientsapi.OsUpdatePhase_OS_UPDATE_PHASE_INSTALLING
		rebooting   = clientsapi.OsUpdatePhase_OS_UPDATE_PHASE_REBOOTING
		trial       = clientsapi.OsUpdatePhase_OS_UPDATE_PHASE_TRIAL
	)
	switch u.job {
	case jobCheck:
		return []clientsapi.OsUpdatePhase{checking}
	case jobInstall:
		if u.holdReboot {
			return []clientsapi.OsUpdatePhase{downloading, installing}
		}
		return []clientsapi.OsUpdatePhase{downloading, installing, rebooting, trial}
	case jobReboot:
		return []clientsapi.OsUpdatePhase{rebooting, trial}
	}
	return nil
}

// advance finishes a job whose time is up and returns the phase now, with
// the percentage through it.
func (u *updater) advance() (clientsapi.OsUpdatePhase, uint32) {
	stages := u.stages()
	elapsed := time.Since(u.since)
	if i := int(elapsed / u.step); i < len(stages) {
		return stages[i], uint32(100 * (elapsed % u.step) / u.step)
	}
	switch u.job {
	case jobCheck:
		u.lastCheck = time.Now()
		switch {
		case u.current == newVersion || u.installed == newVersion:
			u.result = "up to date (" + newVersion + ")"
		default:
			u.available = newVersion
			u.result = "version " + newVersion + " is available"
		}
	case jobInstall:
		if u.holdReboot {
			u.installed, u.available = u.target, ""
			u.result = "version " + u.installed + " is installed"
			break
		}
		u.current, u.available = u.target, ""
		u.result = "updated to " + u.current
	case jobReboot:
		if u.installed != "" {
			u.current, u.installed = u.installed, ""
			u.result = "updated to " + u.current
		}
	}
	u.job, u.target = jobNone, ""
	return clientsapi.OsUpdatePhase_OS_UPDATE_PHASE_IDLE, 0
}

func (u *updater) start(j job) {
	u.job, u.since = j, time.Now()
}

func (s *server) GetUpdateStatus(context.Context, *clientsapi.GetUpdateStatusRequest) (*clientsapi.GetUpdateStatusResponse, error) {
	u := s.updates
	u.mu.Lock()
	defer u.mu.Unlock()
	phase, percent := u.advance()
	resp := &clientsapi.GetUpdateStatusResponse{
		CurrentVersion:   u.current,
		Channel:          "stable",
		Auto:             u.auto,
		Phase:            phase,
		ProgressPercent:  percent,
		TargetVersion:    u.target,
		AvailableVersion: u.available,
		InstalledVersion: u.installed,
		LastResult:       u.result,
		// Core starts no client updates while the OS is being updated.
		HoldClients: u.job == jobInstall || u.job == jobReboot,
	}
	if !u.lastCheck.IsZero() {
		resp.LastCheckMs = u.lastCheck.UnixMilli()
	}
	return resp, nil
}

func (s *server) CheckForUpdate(context.Context, *clientsapi.CheckForUpdateRequest) (*clientsapi.CheckForUpdateResponse, error) {
	u := s.updates
	u.mu.Lock()
	defer u.mu.Unlock()
	u.advance()
	if u.job == jobInstall || u.job == jobReboot {
		return nil, status.Error(codes.FailedPrecondition, "an install is running")
	}
	u.start(jobCheck)
	log.Print("update check requested")
	return &clientsapi.CheckForUpdateResponse{}, nil
}

func (s *server) InstallUpdate(context.Context, *clientsapi.InstallUpdateRequest) (*clientsapi.InstallUpdateResponse, error) {
	u := s.updates
	u.mu.Lock()
	defer u.mu.Unlock()
	u.advance()
	switch {
	case u.job == jobInstall || u.job == jobReboot:
		return nil, status.Error(codes.FailedPrecondition, "an install is already running")
	case u.available == "" && u.installed == "":
		return nil, status.Error(codes.FailedPrecondition, "there is nothing to install")
	}
	// A version already installed only needs the reboot.
	if u.installed != "" {
		u.target = u.installed
		u.start(jobReboot)
	} else {
		u.target = u.available
		u.start(jobInstall)
	}
	log.Print("update install requested")
	return &clientsapi.InstallUpdateResponse{}, nil
}

func (s *server) Reboot(context.Context, *clientsapi.RebootRequest) (*clientsapi.RebootResponse, error) {
	u := s.updates
	u.mu.Lock()
	defer u.mu.Unlock()
	u.advance()
	if u.job == jobInstall {
		return nil, status.Error(codes.FailedPrecondition, "an install is running")
	}
	u.target = u.installed
	u.start(jobReboot)
	log.Print("reboot requested")
	return &clientsapi.RebootResponse{}, nil
}

func (s *server) SetUpdatePolicy(_ context.Context, req *clientsapi.SetUpdatePolicyRequest) (*clientsapi.SetUpdatePolicyResponse, error) {
	u := s.updates
	u.mu.Lock()
	defer u.mu.Unlock()
	if req.Auto != nil {
		u.auto = req.GetAuto()
	}
	return &clientsapi.SetUpdatePolicyResponse{}, nil
}

// SetUpdateWindow takes core's window. The pretend updater installs only
// when asked, so there is nothing to keep.
func (s *server) SetUpdateWindow(_ context.Context, req *clientsapi.SetUpdateWindowRequest) (*clientsapi.SetUpdateWindowResponse, error) {
	log.Printf("update window: %v", req.GetWindow())
	return &clientsapi.SetUpdateWindowResponse{}, nil
}
