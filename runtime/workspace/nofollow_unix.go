//go:build !windows

package workspace

import "syscall"

// oNoFollow makes open fail on a symlink in the last path component.
const oNoFollow = syscall.O_NOFOLLOW
