//go:build !unix

package sandboxtools

import (
	"errors"
	"os"
	"os/exec"
)

var errTooLong = errors.New("argument list too long")

func ownGroup(*exec.Cmd) {}

func endGroup(pid int, ended <-chan error) {
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
	<-ended
}

type groups struct{}

func (*groups) add(int) {}
func (*groups) kill()   {}
