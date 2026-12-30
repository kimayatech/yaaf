//go:build unix

package drivers

import (
	"os/exec"
	"syscall"
	"time"
)

// killWithChildren puts a command in a process group of its own and makes ending its
// context kill the whole group. With grace, the group is asked to end first and has that
// long to do so.
func killWithChildren(cmd *exec.Cmd, grace time.Duration) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if grace > 0 && syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) == nil {
			for end := time.Now().Add(grace); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
				if syscall.Kill(-cmd.Process.Pid, 0) != nil {
					return nil // all gone
				}
			}
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
}
