//go:build windows

package workspace

// oNoFollow is not available on Windows; callers Lstat before opening.
const oNoFollow = 0
