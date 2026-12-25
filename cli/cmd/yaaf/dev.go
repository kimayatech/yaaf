package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

// runDev starts a local control plane with the embedded agent plane. It runs
// the installed yaaf-controlplane binary (next to this one, or on PATH), and
// falls back to `go run` inside a source checkout.
func runDev(extra []string) error {
	args := []string{"-addr", envOr("YAAF_ADDR", "127.0.0.1:8080")}
	root := findRepoRoot()
	if root != "" {
		args = append(args, "-repo-root", root)
		if dist := filepath.Join(root, "studio", "dist"); isDir(dist) {
			args = append(args, "-studio-dir", dist)
		}
	}
	args = append(args, extra...)

	var cmd *exec.Cmd
	if bin := findControlPlane(); bin != "" {
		cmd = exec.Command(bin, args...)
	} else if root != "" && isFile(filepath.Join(root, "go.mod")) {
		cmd = exec.Command("go", append([]string{"run", "./control-plane/cmd/yaaf-controlplane"}, args...)...)
		cmd.Dir = root
	} else {
		return fmt.Errorf("yaaf-controlplane not found: install it next to yaaf or on PATH, or run from a yaaf source checkout")
	}
	cmd.Stdout, cmd.Stderr, cmd.Stdin = os.Stdout, os.Stderr, os.Stdin
	fmt.Printf("Starting yaaf on %s (Studio and API)\n", displayURL(listenAddr(args)))
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	return runForwardingSignals(cmd, sigs)
}

// runForwardingSignals starts cmd, passes every signal received on sigs to
// it, and waits for it to exit, so that stopping `yaaf dev` (Ctrl-C, or
// SIGTERM from a supervisor) shuts the control plane down instead of
// orphaning it. A child that exits after being asked to stop is a clean exit.
func runForwardingSignals(cmd *exec.Cmd, sigs <-chan os.Signal) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	stopping := false
	for {
		select {
		case err := <-done:
			var exitErr *exec.ExitError
			if stopping && errors.As(err, &exitErr) {
				return nil
			}
			return err
		case sig := <-sigs:
			stopping = true
			if err := cmd.Process.Signal(sig); err != nil {
				// Windows cannot deliver os.Interrupt to another process.
				_ = cmd.Process.Kill()
			}
		}
	}
}

// listenAddr is the -addr the control plane will use: the last one wins.
func listenAddr(args []string) string {
	addr := ""
	for i, a := range args {
		switch {
		case (a == "-addr" || a == "--addr") && i+1 < len(args):
			addr = args[i+1]
		case strings.HasPrefix(a, "-addr="), strings.HasPrefix(a, "--addr="):
			addr = a[strings.Index(a, "=")+1:]
		}
	}
	return addr
}

func displayURL(addr string) string {
	if strings.HasPrefix(addr, ":") || strings.HasPrefix(addr, "0.0.0.0:") {
		addr = "127.0.0.1" + addr[strings.Index(addr, ":"):]
	}
	return "http://" + addr
}

func findControlPlane() string {
	name := "yaaf-controlplane"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if self, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(self), name)
		if isFile(cand) {
			return cand
		}
	}
	if p, err := exec.LookPath("yaaf-controlplane"); err == nil {
		return p
	}
	return ""
}

// findRepoRoot looks for a directory holding the built workers: YAAF_HOME,
// the current directory or a parent, or the directory above this binary.
func findRepoRoot() string {
	if h := os.Getenv("YAAF_HOME"); h != "" {
		return h
	}
	var starts []string
	if wd, err := os.Getwd(); err == nil {
		starts = append(starts, wd)
	}
	if self, err := os.Executable(); err == nil {
		starts = append(starts, filepath.Dir(filepath.Dir(self)))
	}
	for _, dir := range starts {
		for d := dir; ; d = filepath.Dir(d) {
			if isFile(filepath.Join(d, "workers", "worker-sdk", "package.json")) {
				return d
			}
			if filepath.Dir(d) == d {
				break
			}
		}
	}
	return ""
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func isDir(p string) bool  { fi, err := os.Stat(p); return err == nil && fi.IsDir() }
func isFile(p string) bool { fi, err := os.Stat(p); return err == nil && !fi.IsDir() }
