//go:build linux && !race

package filetext

import (
	"os"
	"syscall"
)

const patience = 1

// limitProcess limits this process's memory. If the machine runs out before that, the kernel
// ends this process rather than the server.
func limitProcess(bytes uint64) error {
	_ = os.WriteFile("/proc/self/oom_score_adj", []byte("1000"), 0)
	return syscall.Setrlimit(syscall.RLIMIT_DATA, &syscall.Rlimit{Cur: bytes, Max: bytes})
}
