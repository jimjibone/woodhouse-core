package installer

import (
	"context"
	"strings"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	wcat "github.com/woodhouseio/woodhouse-sign/catalogue"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// updateView is the update status of a client as reported over the API.
func (m *Manager) updateView(c *InstalledState, container *clientsapi.ContainerState) *clientsapi.ClientUpdate {
	ev := m.evaluate(c, m.cat.Snapshot())
	out := &clientsapi.ClientUpdate{
		State:            ev.state,
		AutoUpdate:       autoEnabled(c),
		DismissedVersion: c.DismissedVersion,
		InstalledRevoked: ev.revoked,
		LastError:        c.LastUpdateError,
		FailedVersion:    c.FailedVersion,
	}
	if p := c.Previous; p != nil {
		out.PreviousVersion = p.Version
		if !p.SnapshotAt.IsZero() {
			out.SnapshotAtMs = p.SnapshotAt.UnixMilli()
			out.CanRollback = c.Update == nil
		}
	}
	if op := c.Update; op != nil {
		out.State = stateUpdating
		out.TargetVersion = op.Target.Version
		if op.Err != "" {
			out.LastError = op.Err
		}
		switch {
		case op.Kind == opRollback:
			out.Phase = clientsapi.UpdatePhase_UPDATE_PHASE_ROLLING_BACK
			if c.Previous != nil {
				out.TargetVersion = c.Previous.Version
			}
		case op.Step == stepPull:
			out.Phase = clientsapi.UpdatePhase_UPDATE_PHASE_PULLING
			out.Pull = m.updatePullProgress(c.ClientID, op)
		case op.Step == stepStop:
			out.Phase = clientsapi.UpdatePhase_UPDATE_PHASE_STOPPING
		case op.Step == stepSnapshot:
			out.Phase = clientsapi.UpdatePhase_UPDATE_PHASE_SNAPSHOT
		case container.GetStatus() != clientsapi.ContainerStatus_CONTAINER_STATUS_RUNNING:
			out.Phase = clientsapi.UpdatePhase_UPDATE_PHASE_STARTING
		default:
			out.Phase = clientsapi.UpdatePhase_UPDATE_PHASE_HEALTH_CHECK
		}
		return out
	}
	if ev.cand == nil {
		return out
	}
	out.AvailableVersion = ev.cand.Version
	out.AvailableImage = ev.cand.Image
	out.AvailablePermissions = permissionsPB(ev.cand.Manifest.Permissions)
	out.AvailableCompanions = companionsPB(&ev.cand.Manifest, c.ConfigJSON, c.CompanionDevices)
	out.PermissionIncrease = ev.growth
	out.ApprovalReasons = ev.reasons
	out.NeedsDevicePaths = ev.needsPaths
	out.NeedsConfig = ev.needsConfig
	out.ConfigError = ev.configErr
	out.AvailableConfigSchemaJson = string(ev.cand.Manifest.Config)
	out.BlockedReason = ev.blocked
	if ev.state == stateScheduled {
		out.NextWindowMs = m.nextWindow(m.now()).UnixMilli()
		if ev.revoked {
			out.NextWindowMs = m.now().UnixMilli()
		}
	}
	if ev.state == stateFailed && c.Attempt != nil {
		out.LastError = c.Attempt.Err
	}
	return out
}

// updatePullProgress is the progress of the pull of an update's image.
func (m *Manager) updatePullProgress(id string, op *UpdateOp) *clientsapi.PullProgress {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.updPulls[id]; p != nil {
		done, total := p.prog.bytes()
		return &clientsapi.PullProgress{
			BytesDone:  done,
			BytesTotal: total,
			TotalKnown: p.prog.layers != nil,
			EtaMs:      p.prog.eta(m.now()).Milliseconds(),
		}
	}
	out := &clientsapi.PullProgress{}
	if len(op.Target.Layers) > 0 {
		for _, l := range op.Target.Layers {
			out.BytesTotal += l.Size
		}
		out.TotalKnown = true
	}
	return out
}

func (s *Service) Update(ctx context.Context, req *clientsapi.UpdateRequest) (*clientsapi.UpdateResponse, error) {
	ctx, cancel := detach(ctx)
	defer cancel()
	m := s.m
	id := req.GetClientId()
	c := m.installed(id)
	if c == nil {
		return nil, notInstalled(id)
	}
	if c.Update != nil {
		return nil, updating(id)
	}
	if m.holding(ctx, true) {
		return nil, errOSUpdating()
	}
	eng, info, err := m.requireEngine(ctx)
	if err != nil {
		return nil, err
	}
	snap := m.cat.Snapshot()
	if snap.Index == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "no catalogue available: %s", snap.LastError)
	}
	if snap.Expired {
		return nil, status.Errorf(codes.FailedPrecondition, "the catalogue has expired and clients cannot be updated from it: %s", snap.LastError)
	}
	entry := snap.Index.Find(id)
	if entry == nil {
		return nil, status.Errorf(codes.NotFound, "client %q is not in the catalogue", id)
	}

	var cand *wcat.ClientVersion
	if want := req.GetVersion(); want != "" {
		picked, err := pickVersion(snap.Index, entry, want)
		if err != nil {
			return nil, err
		}
		cmp, err := wcat.CompareVersions(picked.Version, c.Version)
		if err != nil || cmp <= 0 {
			return nil, status.Errorf(codes.FailedPrecondition, "%s %s is not newer than the installed %s (use Rollback to go back)", id, picked.Version, c.Version)
		}
		cand = picked
	} else if cand = newestOffered(snap.Index, entry, c); cand == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "client %q has no update available", id)
	}

	ev := m.assess(c, cand)
	if ev.blocked != "" {
		return nil, status.Errorf(codes.FailedPrecondition, "cannot update %q to %s: %s", id, cand.Version, ev.blocked)
	}
	reasons := ev.reasons
	noSnapshot := ev.snapshotRefused
	if !noSnapshot {
		if reason := m.snapshotPreflight(ctx, eng, c); reason != "" {
			reasons = append(reasons, reason)
			noSnapshot = true
		}
	}
	if len(reasons) > 0 && !req.GetAcceptPermissions() {
		return nil, status.Errorf(codes.FailedPrecondition, "the update to %s needs approval (set accept_permissions): %s", cand.Version, strings.Join(reasons, "; "))
	}

	configJSON := c.ConfigJSON
	if req.GetConfigJson() != "" {
		configJSON = req.GetConfigJson()
	}
	configJSON, err = validateConfig(&cand.Manifest, configJSON)
	if err != nil {
		return nil, fail(ctx, err)
	}
	devices := c.DevicePaths
	if !sameDeviceKinds(c.Manifest.Permissions.Devices, cand.Manifest.Permissions.Devices) || len(req.GetDevicePaths()) > 0 {
		if devices, err = resolveDevices(&cand.Manifest, req.GetDevicePaths()); err != nil {
			return nil, fail(ctx, err)
		}
	}

	companionDevices, err := mergeCompanionDevices(&cand.Manifest, c.CompanionDevices, req.GetCompanionDevices())
	if err != nil {
		return nil, fail(ctx, err)
	}
	if err := m.checkCompanions(id, &cand.Manifest, configJSON, companionDevices); err != nil {
		return nil, fail(ctx, err)
	}
	// The reasons above are judged with the current config; new settings can
	// turn on more.
	if !req.GetAcceptPermissions() {
		if growth := wcat.PermissionGrowth(onlyEnabled(c.Manifest, c.ConfigJSON), onlyEnabled(cand.Manifest, configJSON)); len(growth) > 0 {
			return nil, status.Errorf(codes.FailedPrecondition, "the update to %s needs approval (set accept_permissions): %s", cand.Version, strings.Join(growth, "; "))
		}
	}

	target := targetFor(cand, info, configJSON, devices, companionDevices)
	if err := m.beginUpdate(id, target, false, noSnapshot); err != nil {
		return nil, err
	}
	return &clientsapi.UpdateResponse{Client: m.view(ctx, m.installed(id))}, nil
}

func (s *Service) Rollback(ctx context.Context, req *clientsapi.RollbackRequest) (*clientsapi.RollbackResponse, error) {
	m := s.m
	id := req.GetClientId()
	c := m.installed(id)
	if c == nil {
		return nil, notInstalled(id)
	}
	if c.Update != nil {
		return nil, updating(id)
	}
	if c.Previous == nil || c.Previous.SnapshotAt.IsZero() {
		return nil, status.Errorf(codes.FailedPrecondition, "client %q has no previous version with a data snapshot to roll back to", id)
	}
	if m.holding(ctx, true) {
		return nil, errOSUpdating()
	}
	if _, _, err := m.requireEngine(ctx); err != nil {
		return nil, err
	}
	if err := m.beginRollback(id, false, ""); err != nil {
		return nil, err
	}
	return &clientsapi.RollbackResponse{Client: m.view(ctx, m.installed(id))}, nil
}

func (s *Service) SetAutoUpdate(ctx context.Context, req *clientsapi.SetAutoUpdateRequest) (*clientsapi.SetAutoUpdateResponse, error) {
	m := s.m
	enabled := req.GetEnabled()
	c, err := m.modify(req.GetClientId(), func(c *InstalledState) { c.AutoUpdate = &enabled })
	if err != nil {
		return nil, fail(ctx, err)
	}
	return &clientsapi.SetAutoUpdateResponse{Client: m.view(ctx, c)}, nil
}

func (s *Service) DismissUpdate(ctx context.Context, req *clientsapi.DismissUpdateRequest) (*clientsapi.DismissUpdateResponse, error) {
	m := s.m
	id := req.GetClientId()
	c := m.installed(id)
	if c == nil {
		return nil, notInstalled(id)
	}
	version := req.GetVersion()
	if version == "" {
		ev := m.evaluate(c, m.cat.Snapshot())
		if ev.cand == nil {
			return nil, status.Errorf(codes.FailedPrecondition, "client %q has no update to dismiss", id)
		}
		version = ev.cand.Version
	}
	if _, err := wcat.ParseVersion(version); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "version %q: %s", version, err)
	}
	c, err := m.modify(id, func(c *InstalledState) {
		// Never lower what is hidden.
		if cmp, err := wcat.CompareVersions(version, c.DismissedVersion); c.DismissedVersion == "" || (err == nil && cmp > 0) {
			c.DismissedVersion = version
		}
	})
	if err != nil {
		return nil, fail(ctx, err)
	}
	return &clientsapi.DismissUpdateResponse{Client: m.view(ctx, c)}, nil
}
