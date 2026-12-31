//go:build linux && !race

package filetext

import (
	"os"
	"strconv"
	"syscall"
)

const patience = 1

// WithLimit returns the command that has program, which calls Main, run exe with so much memory
// at most. It is for each process that exe starts too.
func WithLimit(program string, memory int64, exe string, args ...string) (string, []string) {
	if program == "" {
		return exe, args
	}
	return program, append([]string{withLimit, strconv.FormatInt(memory, 10), exe}, args...)
}

// limitProcess limits this process's memory. If the machine runs out before that, the kernel
// ends this process rather than the server.
func limitProcess(bytes uint64) error {
	_ = os.WriteFile("/proc/self/oom_score_adj", []byte("1000"), 0)
	return syscall.Setrlimit(syscall.RLIMIT_DATA, &syscall.Rlimit{Cur: bytes, Max: bytes})
}
