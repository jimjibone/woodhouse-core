package installer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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

// snapshotPath is where a client's snapshot is kept.
func (m *Manager) snapshotPath(clientID string) string {
	return filepath.Join(m.snapshotDir, clientID+".tar")
}

func (m *Manager) removeSnapshot(clientID string) {
	for _, p := range []string{m.snapshotPath(clientID), m.snapshotPath(clientID) + ".new"} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			log.Warnf("installer: %s: remove snapshot: %s", clientID, err)
		}
	}
}

// snapshotPreflight says why a snapshot of the client's /data cannot be
// taken, or "" if it can: the data is over the limit, or the disk is short.
// An engine that does not report the size passes; the copy checks it again.
func (m *Manager) snapshotPreflight(ctx context.Context, eng engine.Engine, c *InstalledState) string {
	var size int64
	if n, ok, err := eng.VolumeSize(ctx, volumeName(m.instanceID, c.ClientID)); err != nil {
		log.Debugf("installer: %s: volume size: %s", c.ClientID, err)
	} else if ok {
		size = n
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

// dataContainer returns a container that mounts the client's data volume, to
// copy from or to: the client's own, or a temporary one made from image and
// never started. The returned func removes a temporary one.
func (m *Manager) dataContainer(ctx context.Context, eng engine.Engine, c *InstalledState, image string) (string, func(), error) {
	list, err := m.clientContainers(ctx, eng, c.ClientID)
	if err != nil {
		return "", nil, fmt.Errorf("list containers: %w", err)
	}
	for _, it := range list {
		if it.Labels[labelRole] != roleTemp {
			return it.ID, func() {}, nil
		}
	}
	name := containerName(m.instanceID, c.ClientID) + "-data"
	// A leftover of a crash.
	if err := removeContainer(ctx, eng, name); err != nil {
		return "", nil, err
	}
	id, err := eng.CreateContainer(ctx, name, engine.CreateRequest{
		Image: image,
		User:  sandboxUser,
		Labels: map[string]string{
			labelInstance: m.instanceID,
			labelClient:   c.ClientID,
			labelRole:     roleTemp,
		},
		HostConfig: engine.HostConfig{
			Mounts: []engine.Mount{{Type: "volume", Source: volumeName(m.instanceID, c.ClientID), Target: dataMount}},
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

// takeSnapshot copies the client's /data (the container is stopped) to
// <id>.tar.new. It fails with errSnapshotTooBig over the limit. The file is
// not moved into place here; see commitSnapshot.
func (m *Manager) takeSnapshot(ctx context.Context, eng engine.Engine, c *InstalledState) (err error) {
	src, cleanup, err := m.dataContainer(ctx, eng, c, c.Image)
	if err != nil {
		return err
	}
	defer cleanup()
	// "/data/." archives the directory's contents. Plain "/data" names the
	// entries "data/..." on Docker but "/..." on rootless podman when /data is
	// a volume, and the restore below needs one layout for both.
	rc, err := eng.CopyFrom(ctx, src, dataMount+"/.")
	if err != nil {
		return fmt.Errorf("copy %s out: %w", dataMount, err)
	}
	defer rc.Close()

	if err := os.MkdirAll(m.snapshotDir, 0o700); err != nil {
		return err
	}
	tmp := m.snapshotPath(c.ClientID) + ".new"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.Remove(tmp)
		}
	}()
	var r io.Reader = rc
	limit := m.upd.snapshotLimit
	if limit > 0 {
		r = io.LimitReader(rc, limit+1)
	}
	n, err := io.Copy(f, r)
	if err == nil && limit > 0 && n > limit {
		err = fmt.Errorf("%w: more than %s of data", errSnapshotTooBig, humanSize(limit))
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// restoreSnapshot gives the client a fresh data volume holding its snapshot:
// the containers are removed, the volume is replaced, and a temporary
// container that mounts it receives the archive. Doing it again is safe.
func (m *Manager) restoreSnapshot(ctx context.Context, eng engine.Engine, c *InstalledState) error {
	f, err := os.Open(m.snapshotPath(c.ClientID))
	if err != nil {
		return err
	}
	defer f.Close()

	list, err := m.clientContainers(ctx, eng, c.ClientID)
	if err != nil {
		return fmt.Errorf("list containers: %w", err)
	}
	for _, it := range list {
		if err := removeContainer(ctx, eng, it.ID); err != nil {
			return err
		}
	}
	// A leftover temporary container of the same name, which holds the volume.
	if err := removeContainer(ctx, eng, containerName(m.instanceID, c.ClientID)+"-data"); err != nil {
		return err
	}
	volume := volumeName(m.instanceID, c.ClientID)
	if err := eng.RemoveVolume(ctx, volume); err != nil && !errors.Is(err, engine.ErrNotFound) {
		return fmt.Errorf("remove volume: %w", err)
	}
	err = eng.CreateVolume(ctx, volume, map[string]string{
		labelInstance: m.instanceID,
		labelClient:   c.ClientID,
		labelRole:     roleData,
	})
	if err != nil {
		return fmt.Errorf("create volume: %w", err)
	}
	// c.Image ran last, so the engine has it.
	id, cleanup, err := m.dataContainer(ctx, eng, c, c.Image)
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
