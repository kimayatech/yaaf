// Command yaaf-sandbox starts a harness worker in a sandbox that doesn't share a disk with
// the agent plane, such as a Kubernetes pod:
//
//	yaaf-sandbox node /yaaf/workers/worker-claude/dist/index.js
//
// It fetches the thread's files before the worker starts, and sends back what changed before
// it passes on that the run has completed. It has no access that the worker lacks: both use
// the run's session token.
package main

import (
	"os"

	"github.com/kimayatech/yaaf/runtime/sandbox"
)

func main() {
	if len(os.Args) < 2 {
		_, _ = os.Stderr.WriteString("usage: yaaf-sandbox <worker command> [args...]\n")
		os.Exit(2)
	}
	os.Exit(sandbox.Run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
