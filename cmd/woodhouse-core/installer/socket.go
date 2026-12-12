package installer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/installer/engine"
)

// candidateSockets lists the sockets to try, best first. A configured
// socket is the only candidate.
func candidateSockets(configured, xdgRuntimeDir string, uid int) []string {
	if configured != "" {
		return []string{configured}
	}
	var list []string
	if xdgRuntimeDir != "" {
		list = append(list, filepath.Join(xdgRuntimeDir, "podman", "podman.sock"))
	}
	list = append(list,
		fmt.Sprintf("/run/user/%d/podman/podman.sock", uid),
		"/var/run/docker.sock",
	)
	return list
}

// DefaultOpener connects to the first candidate socket that answers.
func DefaultOpener(ctx context.Context, configured string) (engine.Engine, engine.Info, error) {
	var failures []string
	seen := map[string]bool{}
	for _, path := range candidateSockets(configured, os.Getenv("XDG_RUNTIME_DIR"), os.Getuid()) {
		if seen[path] {
			continue
		}
		seen[path] = true
		client, info, err := engine.Detect(ctx, path)
		if err == nil {
			return client, info, nil
		}
		failures = append(failures, fmt.Sprintf("%s: %s", path, err))
	}
	return nil, engine.Info{}, fmt.Errorf("no container engine answered: %s", strings.Join(failures, "; "))
}
