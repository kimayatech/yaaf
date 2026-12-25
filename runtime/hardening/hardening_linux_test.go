//go:build linux

package hardening

import (
	"os"
	"syscall"
	"testing"
)

// After ProtectProcess, /proc/<pid>/environ is owned by root, so a non-root
// process of the same user (like a harness worker) cannot read it.
func TestProtectProcessMakesEnvironRootOwned(t *testing.T) {
	if err := ProtectProcess(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat("/proc/self/environ")
	if err != nil {
		t.Skip(err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Skip("no stat_t")
	}
	if st.Uid != 0 {
		t.Fatalf("/proc/self/environ owner = %d, want 0 (root)", st.Uid)
	}
}
