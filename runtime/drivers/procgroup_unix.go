//go:build unix

package drivers

import (
	"os/exec"
	"syscall"
)

// killWithChildren puts a command in a process group of its own and makes ending its
// context kill the whole group.
func killWithChildren(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
}
