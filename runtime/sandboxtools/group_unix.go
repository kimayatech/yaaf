//go:build unix

package sandboxtools

import (
	"os/exec"
	"sync"
	"syscall"
	"time"
)

var errTooLong error = syscall.E2BIG

// ownGroup gives a command a session of its own: it has no terminal to ask on, and can be
// ended with everything that it started.
func ownGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

// endGroup ends a command and what it started, and waits for the command.
func endGroup(pid int, ended <-chan error) {
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
	}
}

// groups are the commands that left something running.
type groups struct {
	mu   sync.Mutex
	pids []int
}

// add notes a command that ended, if a program that it started goes on. That program keeps
// the number of its group taken.
func (g *groups) add(pid int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	alive := g.pids[:0]
	for _, p := range append(g.pids, pid) {
		if syscall.Kill(-p, 0) == nil {
			alive = append(alive, p)
		}
	}
	g.pids = alive
}

func (g *groups) kill() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, p := range g.pids {
		_ = syscall.Kill(-p, syscall.SIGKILL)
	}
	g.pids = nil
}
