package installer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/jimjibone/log"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/installer/engine"
)

// snapshotMinFree is the free space that must be left on the snapshot disk
// after a snapshot.
const snapshotMinFree = 64 << 20

// errSnapshotTooBig is a snapshot that went over the limit.
var errSnapshotTooBig = errors.New("snapshot too big")

// freeSpace is the bytes available to unprivileged writers on the disk of
// dir, or of its nearest existing parent.
func freeSpace(dir string) (uint64, error) {
	for {
		var st syscall.Statfs_t
		err := syscall.Statfs(dir, &st)
		if err == nil {
			return uint64(st.Bavail) * uint64(st.Bsize), nil
		}
		parent := filepath.Dir(dir)
		if !os.IsNotExist(err) || parent == dir {
			return 0, err
		}
		dir = parent
	}
}

// snapshotPath is where the snapshot of a client, or of one of its
// companions, is kept.
func (m *Manager) snapshotPath(clientID, companion string) string {
	if companion != "" {
		clientID += "--" + companion
	}
	return filepath.Join(m.snapshotDir, clientID+".tar")
}

// removeSnapshotFiles removes the client's and its companions' files ending
// in suffix. Ids cannot contain "--", so no other client's can match.
func (m *Manager) removeSnapshotFiles(clientID, suffix string) {
	paths := []string{filepath.Join(m.snapshotDir, clientID+suffix)}
	entries, err := os.ReadDir(m.snapshotDir)
	if err != nil && !os.IsNotExist(err) {
		log.Warnf("installer: %s: remove snapshot: %s", clientID, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), clientID+"--") && strings.HasSuffix(e.Name(), suffix) {
			paths = append(paths, filepath.Join(m.snapshotDir, e.Name()))
		}
	}
	for _, p := range paths {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			log.Warnf("installer: %s: remove snapshot: %s", clientID, err)
		}
	}
}

func (m *Manager) removeSnapshot(clientID string) {
	m.removeSnapshotFiles(clientID, ".tar")
	m.removeSnapshotFiles(clientID, ".tar.new")
}

// snapshotPreflight says why a snapshot of the client's and its companions'
// /data cannot be taken, or "" if it can: the data is over the limit, or the
// disk is short. An engine that does not report a size passes; the copy
// checks it again.
func (m *Manager) snapshotPreflight(ctx context.Context, eng engine.Engine, c *InstalledState) string {
	companions, err := m.companionVolumes(ctx, eng, c.ClientID)
	if err != nil {
		log.Debugf("installer: %s: %s", c.ClientID, err)
	}
	var size int64
	for _, comp := range append([]string{""}, companions...) {
		if n, ok, err := eng.VolumeSize(ctx, m.dataVolumeName(c.ClientID, comp)); err != nil {
			log.Debugf("installer: %s: volume size: %s", c.ClientID, err)
		} else if ok {
			size += n
		}
	}
	if limit := m.upd.snapshotLimit; limit > 0 && size > limit {
		return fmt.Sprintf("no snapshot possible: the client's data is %s, over the %s limit", humanSize(size), humanSize(limit))
	}
	free, err := m.freeSpace(m.snapshotDir)
	if err != nil {
		log.Debugf("installer: free space of %s: %s", m.snapshotDir, err)
		return ""
	}
	if free < uint64(size)+snapshotMinFree {
		return fmt.Sprintf("no snapshot possible: only %s free for snapshots", humanSize(int64(free)))
	}
	return ""
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// dataImage is the image to make a temporary data container from: the
// companion's if it is enabled and the engine has its image (it may have
// been enabled and never pulled), else the client's, which has run.
func dataImage(ctx context.Context, eng engine.Engine, c *InstalledState, companion string) string {
	if companion != "" {
		if comp := enabledCompanion(c, companion); comp != nil {
			if _, err := eng.InspectImage(ctx, comp.Image); err == nil {
				return comp.Image
			}
		}
	}
	return c.Image
}

// dataContainer returns a container that mounts the data volume of the
// client, or of a companion, to copy from or to: its own, or a temporary one
// that is never started. The returned func removes a temporary one.
func (m *Manager) dataContainer(ctx context.Context, eng engine.Engine, c *InstalledState, companion string) (string, func(), error) {
	list, err := m.clientContainers(ctx, eng, c.ClientID)
	if err != nil {
		return "", nil, fmt.Errorf("list containers: %w", err)
	}
	if own := withoutTemp(containersOf(list, companion)); len(own) > 0 {
		return own[0].ID, func() {}, nil
	}
	volume := m.dataVolumeName(c.ClientID, companion)
	// The temporary container is named as its volume. Remove a leftover of
	// a crash.
	if err := removeContainer(ctx, eng, volume); err != nil {
		return "", nil, err
	}
	id, err := eng.CreateContainer(ctx, volume, engine.CreateRequest{
		Image:  dataImage(ctx, eng, c, companion),
		User:   sandboxUser,
		Labels: m.labels(c.ClientID, companion, roleTemp),
		HostConfig: engine.HostConfig{
			Mounts: []engine.Mount{{Type: "volume", Source: volume, Target: dataMount}},
		},
	})
	if err != nil {
		return "", nil, fmt.Errorf("create data container: %w", err)
	}
	return id, func() {
		if err := removeContainer(context.WithoutCancel(ctx), eng, id); err != nil {
			log.Warnf("installer: %s: %s", c.ClientID, err)
		}
	}, nil
}

// takeSnapshots copies the /data of the client and of each companion volume
// (the containers are stopped) to .tar.new files, and returns the companions.
// It fails with errSnapshotTooBig if they are over the limit together. The
// files are not moved into place here.
func (m *Manager) takeSnapshots(ctx context.Context, eng engine.Engine, c *InstalledState) (companions []string, err error) {
	companions, err = m.companionVolumes(ctx, eng, c.ClientID)
	if err != nil {
		return nil, err
	}
	var used int64
	for _, comp := range append([]string{""}, companions...) {
		n, err := m.takeSnapshot(ctx, eng, c, comp, used)
		if err != nil {
			m.removeSnapshotFiles(c.ClientID, ".tar.new")
			if comp != "" {
				err = fmt.Errorf("companion %s: %w", comp, err)
			}
			return nil, err
		}
		used += n
	}
	return companions, nil
}

// takeSnapshot copies one /data aside. used is how much of the limit the
// others took.
func (m *Manager) takeSnapshot(ctx context.Context, eng engine.Engine, c *InstalledState, companion string, used int64) (n int64, err error) {
	src, cleanup, err := m.dataContainer(ctx, eng, c, companion)
	if err != nil {
		return 0, err
	}
	defer cleanup()
	// "/data/." archives the directory's contents. Plain "/data" names the
	// entries "data/..." on Docker but "/..." on rootless podman when /data is
	// a volume, and the restore below needs one layout for both.
	rc, err := eng.CopyFrom(ctx, src, dataMount+"/.")
	if err != nil {
		return 0, fmt.Errorf("copy %s out: %w", dataMount, err)
	}
	defer rc.Close()

	if err := os.MkdirAll(m.snapshotDir, 0o700); err != nil {
		return 0, err
	}
	tmp := m.snapshotPath(c.ClientID, companion) + ".new"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	defer func() {
		if err != nil {
			os.Remove(tmp)
		}
	}()
	var r io.Reader = rc
	limit := m.upd.snapshotLimit
	if limit > 0 {
		r = io.LimitReader(rc, limit-used+1)
	}
	n, err = io.Copy(f, r)
	if err == nil && limit > 0 && used+n > limit {
		err = fmt.Errorf("%w: more than %s of data", errSnapshotTooBig, humanSize(limit))
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return n, err
}

// restoreSnapshot gives the client, or a companion, a fresh data volume
// holding its snapshot: its containers are removed, the volume is replaced,
// and a temporary container that mounts it receives the archive. Doing it
// again is safe.
func (m *Manager) restoreSnapshot(ctx context.Context, eng engine.Engine, c *InstalledState, companion string) error {
	f, err := os.Open(m.snapshotPath(c.ClientID, companion))
	if err != nil {
		return err
	}
	defer f.Close()

	list, err := m.clientContainers(ctx, eng, c.ClientID)
	if err != nil {
		return fmt.Errorf("list containers: %w", err)
	}
	for _, it := range containersOf(list, companion) {
		if err := removeContainer(ctx, eng, it.ID); err != nil {
			return err
		}
	}
	volume := m.dataVolumeName(c.ClientID, companion)
	// A leftover temporary container of the same name, which holds the volume.
	if err := removeContainer(ctx, eng, volume); err != nil {
		return err
	}
	if err := eng.RemoveVolume(ctx, volume); err != nil && !errors.Is(err, engine.ErrNotFound) {
		return fmt.Errorf("remove volume: %w", err)
	}
	if err := eng.CreateVolume(ctx, volume, m.labels(c.ClientID, companion, roleData)); err != nil {
		return fmt.Errorf("create volume: %w", err)
	}
	// The images that ran last are used, so the engine has them.
	id, cleanup, err := m.dataContainer(ctx, eng, c, companion)
	if err != nil {
		return err
	}
	defer cleanup()
	// The archive holds /data's contents. Extracting at "/" would not reach
	// the volume on rootless podman; at /data it does on both engines.
	if err := eng.CopyTo(ctx, id, dataMount, f); err != nil {
		return fmt.Errorf("copy %s in: %w", dataMount, err)
	}
	return nil
}
