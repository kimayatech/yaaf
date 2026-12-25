// Package hardening applies process-level protections for yaaf binaries.
package hardening

// ProtectProcess stops processes running as the same user, such as harness
// workers on the process driver, from reading this process's memory and
// environment (/proc/<pid>/environ holds the vault and signing secrets).
// It is a no-op where the platform has no equivalent.
func ProtectProcess() error { return protectProcess() }
