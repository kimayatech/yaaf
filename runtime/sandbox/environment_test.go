package sandbox

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
)

// aloneIn makes a sandbox whose /env is a folder of the test and that has no way out.
func aloneIn(t *testing.T) string {
	t.Helper()
	oldDir, oldOut, oldTime := environmentDir, outside, closeWithin
	environmentDir, outside, closeWithin = t.TempDir(), nil, 100*time.Millisecond
	t.Setenv("PATH", os.Getenv("PATH"))
	t.Cleanup(func() { environmentDir, outside, closeWithin = oldDir, oldOut, oldTime })
	return environmentDir
}

func TestSetupIsKeptForOtherSandboxes(t *testing.T) {
	var archive []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer net" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPut {
			archive, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = w.Write(archive)
	}))
	defer srv.Close()
	dir := aloneIn(t)
	b := &box{cmd: protocol.StartRunCommand{RunID: "s", ProviderEnv: map[string]string{"D": dir}, Environment: &protocol.SandboxSetup{
		Token: "net", ArchiveURL: srv.URL,
		Script: `mkdir -p "$D/bin" && printf '#!/bin/sh\necho "{\\"type\\":\\"run.completed\\"}"\n' > "$D/bin/tool" && chmod +x "$D/bin/tool" && ln -s tool "$D/bin/other" && mkdir "$D/ro" && chmod 555 "$D/ro" && echo first line`,
	}}}
	code, out := b.run(t, "echo the worker ran")
	if code != 0 || !strings.Contains(out, "first line") || !strings.Contains(out, "run.completed") || strings.Contains(out, "the worker ran") {
		t.Fatalf("setup: %d %s", code, out)
	}

	aloneIn(t)
	b.cmd.Environment.Script = ""
	if code, out := b.run(t, "other"); code != 0 || !strings.Contains(out, "run.completed") {
		t.Errorf("a run: %d %s", code, out)
	}
	if to, err := os.Readlink(filepath.Join(environmentDir, "bin", "other")); err != nil || to != "tool" {
		t.Errorf("the link: %q %v", to, err)
	}

	b.cmd.Environment.Script = "echo went wrong; exit 3"
	if code, out := b.run(t, ""); code == 0 || !strings.Contains(out, "went wrong") || !strings.Contains(out, "exit status 3") {
		t.Errorf("a script that fails: %d %s", code, out)
	}
}

func TestSandboxMustBeClosed(t *testing.T) {
	aloneIn(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	outside = []string{ln.Addr().String()}
	b := &box{cmd: protocol.StartRunCommand{RunID: "s", Environment: &protocol.SandboxSetup{Token: "net"}}}
	if code, out := b.run(t, "echo the worker ran"); code == 0 || !strings.Contains(out, "NetworkPolicy") || strings.Contains(out, "the worker ran") {
		t.Errorf("open: %d %s", code, out)
	}
	// Without internet access, the agent plane's own port shows it.
	outside = nil
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	b.cmd.MCPProxyURL = "http://127.0.0.1:1/mcp"
	b.cmd.Environment.ClosedPort, _ = strconv.Atoi(port)
	if code, out := b.run(t, "echo the worker ran"); code == 0 || !strings.Contains(out, "NetworkPolicy") {
		t.Errorf("open to the agent plane: %d %s", code, out)
	}
	// A cluster may need a moment.
	closeWithin = 10 * time.Second
	time.AfterFunc(200*time.Millisecond, func() { ln.Close() })
	if code, out := b.run(t, done); code != 0 {
		t.Errorf("closed after a moment: %d %s", code, out)
	}
}
