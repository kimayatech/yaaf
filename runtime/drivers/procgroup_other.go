//go:build !unix

package drivers

import "os/exec"

// killWithChildren is the default here: only the command itself is killed.
func killWithChildren(*exec.Cmd) {}
