// Command yaaf-sandbox starts a harness worker in a sandbox:
//
//	yaaf-sandbox node /yaaf/workers/worker-claude/dist/index.js
//
// In a sandbox that doesn't share a disk with the agent plane, such as a Kubernetes pod, it
// fetches the thread's files before the worker starts, and sends back what changed before it
// passes on that the run has completed. For harnesses that have no shell of their own it
// serves one, with file tools. It has no access that the worker lacks: both use the run's
// session token.
//
//	yaaf-sandbox tools
//
// says whether it has those tools: versions that don't fail.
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
	if len(os.Args) == 2 && os.Args[1] == "tools" {
		_, _ = os.Stdout.WriteString("ok\n")
		return
	}
	os.Exit(sandbox.Run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
