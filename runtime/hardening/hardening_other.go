//go:build !linux

package hardening

func protectProcess() error { return nil }
