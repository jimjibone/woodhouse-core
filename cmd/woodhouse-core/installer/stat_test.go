package installer

import (
	"os"
	"syscall"
	"testing"
)

func statGID(t *testing.T, info os.FileInfo) uint32 {
	t.Helper()
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Skip("no unix stat")
	}
	return st.Gid
}
