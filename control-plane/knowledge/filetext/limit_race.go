//go:build race

package filetext

// The race detector needs more memory than the limit, and several times as long.
const patience = 10

func limitProcess(uint64) error { return nil }
