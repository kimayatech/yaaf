//go:build !linux && !race

package filetext

const patience = 1

func limitProcess(uint64) error { return nil }

func WithLimit(_ string, _ int64, exe string, args ...string) (string, []string) { return exe, args }
