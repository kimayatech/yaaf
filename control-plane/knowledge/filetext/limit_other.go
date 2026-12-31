//go:build !linux && !race

package filetext

const patience = 1

func limitProcess(uint64) error { return nil }
