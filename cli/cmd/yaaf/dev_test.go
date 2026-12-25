package main

import (
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func TestListenAddrLastWins(t *testing.T) {
	if got := listenAddr([]string{"-addr", "127.0.0.1:8080", "-repo-root", "x", "-addr=:9000"}); got != ":9000" {
		t.Fatalf("listenAddr = %q", got)
	}
	if got := displayURL(":9000"); got != "http://127.0.0.1:9000" {
		t.Fatalf("displayURL = %q", got)
	}
	if got := displayURL("10.0.0.5:8080"); got != "http://10.0.0.5:8080" {
		t.Fatalf("displayURL = %q", got)
	}
}

// TestRunForwardingSignals starts this test binary as a child that waits for
// SIGTERM, sends SIGTERM to the parent's signal channel, and checks that the
// child received it and the parent waited for it to exit.
func TestRunForwardingSignals(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM cannot be delivered on Windows")
	}
	marker := filepath.Join(t.TempDir(), "stopped")
	cmd := exec.Command(os.Args[0], "-test.run=TestSignalChild")
	cmd.Env = append(os.Environ(), "YAAF_TEST_SIGNAL_CHILD="+marker)
	stdout, _ := cmd.StdoutPipe()
	sigs := make(chan os.Signal, 1)
	errc := make(chan error, 1)
	go func() { errc <- runForwardingSignals(cmd, sigs) }()
	// Wait until the child has installed its handler.
	buf := make([]byte, 5)
	if _, err := io.ReadFull(stdout, buf); err != nil || string(buf) != "ready" {
		t.Fatalf("child not ready: %q %v", buf, err)
	}
	sigs <- syscall.SIGTERM
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("runForwardingSignals: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("parent did not return after forwarding SIGTERM")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("child did not see SIGTERM: %v", err)
	}
}

func TestSignalChild(t *testing.T) {
	marker := os.Getenv("YAAF_TEST_SIGNAL_CHILD")
	if marker == "" {
		t.Skip("helper process for TestRunForwardingSignals")
	}
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGTERM)
	os.Stdout.WriteString("ready")
	select {
	case <-c:
		_ = os.WriteFile(marker, []byte("ok"), 0o644)
		os.Exit(0)
	case <-time.After(10 * time.Second):
		os.Exit(3)
	}
}
