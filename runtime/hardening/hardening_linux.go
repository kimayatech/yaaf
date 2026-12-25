//go:build linux

package hardening

import "syscall"

const prSetDumpable = 4

// protectProcess clears the dumpable flag: /proc/<pid>/{environ,mem,maps}
// become owned by root and ptrace by the same user is refused. Children start
// dumpable again after execve, so workers are unaffected.
//
// Residual risk: this does not protect against workers running as root (root
// reads any /proc entry), and /proc/<pid>/cmdline stays world-readable. So no
// secret belongs on a command line: yaaf-dataplane takes its cluster token
// from YAAF_CLUSTER_TOKEN or -token-file, the docker driver passes worker env
// by name (-e NAME) rather than value, and the gke-gvisor driver keeps the
// run's session token out of the kubectl overrides (workers read it on stdin).
// On the process driver, run the data plane as a non-root user.
func protectProcess() error {
	_, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetDumpable, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}
