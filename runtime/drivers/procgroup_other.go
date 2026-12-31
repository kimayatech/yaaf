//go:build !unix

package drivers

import (
	"os/exec"
	"time"
)

// killWithChildren is the default here: only the command itself is killed.
func killWithChildren(*exec.Cmd, time.Duration) {}
