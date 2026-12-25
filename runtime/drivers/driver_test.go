package drivers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
