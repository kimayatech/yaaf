package drivers

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

func TestScrubbedEnvUsesDataPlaneHome(t *testing.T) {
	t.Setenv("HOME", "/home/operator")
	env := buildScrubbedEnv(map[string]string{"HOME": "/data/workspaces/t/native/h/home", "CLAUDE_CONFIG_DIR": "/data/workspaces/t/native/h/home/.claude"})
	var homes []string
	for _, kv := range env {
		if strings.HasPrefix(kv, "HOME=") {
			homes = append(homes, kv)
		}
	}
	if len(homes) != 1 || homes[0] != "HOME=/data/workspaces/t/native/h/home" {
		t.Fatalf("HOME entries = %v, want only the data plane's", homes)
	}
	if env2 := buildScrubbedEnv(nil); !contains(env2, "HOME=/home/operator") {
		t.Fatalf("host HOME dropped when the data plane sets none: %v", env2)
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func TestWorkerPythonPrefersItsVirtualEnvironment(t *testing.T) {
	entry := filepath.Join(t.TempDir(), "worker.py")
	if got := workerPython(entry); got != "python3" {
		t.Fatalf("without a virtual environment got %q", got)
	}
	venv := filepath.Join(filepath.Dir(entry), ".venv", "bin", "python")
	if err := os.MkdirAll(filepath.Dir(venv), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(venv, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := workerPython(entry); got != venv {
		t.Fatalf("got %q, want %q", got, venv)
	}
}

// A worker's own programs end with the turn, and one that keeps the worker's output open
// doesn't keep the turn from ending.
func TestProcessDriverEndsWhatTheWorkerStarted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	worker := filepath.Join(dir, "worker")
	script := "#!/bin/sh\nsleep 300 &\necho $! > " + pidFile + "\nwait\n"
	if err := os.WriteFile(worker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var a spec.AgentSpec
	a.Runtime.Harness = spec.HarnessClaudeAgentSDK
	d := &ProcessDriver{NodeBin: "/bin/sh", Entrypoints: HarnessEntrypointResolver{spec.HarnessClaudeAgentSDK: worker}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- d.ExecuteTurn(ctx, protocol.StartRunCommand{RunID: "r", Agent: a, WorkspaceDir: dir}, func(protocol.CanonicalEvent) {})
	}()
	var pid int
	for deadline := time.Now().Add(5 * time.Second); pid == 0; time.Sleep(10 * time.Millisecond) {
		raw, _ := os.ReadFile(pidFile)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		if time.Now().After(deadline) {
			t.Fatal("the worker started nothing")
		}
	}
	began := time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the turn did not end")
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Fatalf("the turn took %s to end: it waited for the worker's child", took)
	}
	for deadline := time.Now().Add(2 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("process %d, started by the worker, is still running", pid)
		}
	}
}
