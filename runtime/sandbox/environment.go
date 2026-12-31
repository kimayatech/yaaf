package sandbox

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kimayatech/yaaf/protocol"
)

var (
	// The addresses that show whether a sandbox has a way out other than yaaf's proxies.
	outside = []string{"1.1.1.1:443", "8.8.8.8:53"}
	// A cluster can take a moment to apply its network policies to a new pod.
	closeWithin = 15 * time.Second
	tryOutside  = 2 * time.Second

	environmentDir = protocol.EnvironmentDir
)

// checkClosed makes sure that the cluster enforces the network policy for this sandbox.
func checkClosed(ctx context.Context, cmd protocol.StartRunCommand) error {
	outside := outside
	// A cluster without internet access closes the others for a different reason.
	if u, err := url.Parse(cmd.MCPProxyURL); err == nil && u.Host != "" && cmd.Environment.ClosedPort > 0 {
		outside = append(slices.Clone(outside), net.JoinHostPort(u.Hostname(), strconv.Itoa(cmd.Environment.ClosedPort)))
	}
	for deadline := time.Now().Add(closeWithin); ; {
		open := make(chan string, len(outside))
		for _, addr := range outside {
			go func() {
				d := net.Dialer{Timeout: tryOutside}
				conn, err := d.DialContext(ctx, "tcp", addr)
				if err != nil {
					open <- ""
					return
				}
				conn.Close()
				open <- addr
			}()
		}
		way := ""
		for range outside {
			way = max(way, <-open)
		}
		if way == "" || ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("this cluster doesn't close the sandbox's network: it reaches %s directly, so the environment's host list would mean nothing. Upgrade yaaf's Helm chart, and use a network plugin that enforces NetworkPolicy", way)
		}
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// pythonPath has Python find what the setup installed, after what the agent installed itself.
func pythonPath() string {
	var paths []string
	installed, _ := filepath.Glob(filepath.Join(environmentDir, "lib", "python3.*", "site-packages"))
	for _, dir := range installed {
		paths = append(paths, protocol.AgentInstallDir+strings.TrimPrefix(dir, environmentDir), dir)
	}
	if set := os.Getenv("PYTHONPATH"); set != "" && paths != nil {
		paths = append(paths, set)
	}
	return strings.Join(paths, ":")
}

// setUp runs the setup of the environment and sends the result to the agent plane.
func (s *session) setUp(ctx context.Context, stderr io.Writer) int {
	env := s.cmd.Environment
	fail := func(format string, args ...any) int {
		s.emit(protocol.EventRunFailed, map[string]any{"error": fmt.Sprintf(format, args...)})
		return 1
	}
	script := filepath.Join(os.TempDir(), "yaaf-setup")
	if err := os.WriteFile(script, []byte(env.Script), 0o600); err != nil {
		return fail("write the setup script: %v", err)
	}
	proc := exec.CommandContext(ctx, "sh", script)
	proc.Env = append(os.Environ(), variables(s.cmd.ProviderEnv)...)
	proc.Cancel = func() error { return proc.Process.Signal(syscall.SIGTERM) }
	proc.WaitDelay = 5 * time.Second
	r, w := io.Pipe()
	proc.Stdout, proc.Stderr = w, w
	said := make(chan struct{})
	go func() {
		defer close(said)
		br := bufio.NewReaderSize(r, 8<<10)
		for {
			line, more, err := br.ReadLine()
			if err != nil {
				return
			}
			s.emit(protocol.EventEnvironmentSetup, map[string]any{"line": string(line)})
			for more && err == nil {
				_, more, err = br.ReadLine()
			}
		}
	}()
	err := proc.Run()
	w.Close()
	<-said
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return fail("%v", err)
	}
	if err := s.transfer(ctx, func(ctx context.Context) error {
		pr, pw := io.Pipe()
		go func() { pw.CloseWithError(packAll(pw, environmentDir)) }()
		resp, err := s.archive(ctx, http.MethodPut, pr)
		pr.CloseWithError(errors.New("the agent plane stopped reading"))
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}); err != nil {
		return fail("keep what the setup installed: %v", err)
	}
	s.emit(protocol.EventRunCompleted, nil)
	return 0
}

func variables(env map[string]string) []string {
	var out []string
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

func (s *session) archive(ctx context.Context, method string, body io.Reader) (*http.Response, error) {
	return s.requestTo(ctx, method, s.cmd.Environment.ArchiveURL, s.cmd.Environment.Token, body)
}

// fetchEnvironment puts what the setup installed in its place.
func (s *session) fetchEnvironment(ctx context.Context) error {
	return s.transfer(ctx, func(ctx context.Context) error {
		if err := emptyDir(environmentDir); err != nil { // of a try that failed
			return err
		}
		resp, err := s.archive(ctx, http.MethodGet, nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		return unpackAll(resp.Body, environmentDir)
	})
}

func emptyDir(dir string) error {
	entries, err := os.ReadDir(dir)
	for _, e := range entries {
		err = errors.Join(err, os.RemoveAll(filepath.Join(dir, e.Name())))
	}
	return err
}

// packAll writes an archive of a folder, links included. Only sandboxes unpack it.
func packAll(w io.Writer, dir string) error {
	gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
	tw := tar.NewWriter(gz)
	err := filepath.Walk(dir, func(full string, fi fs.FileInfo, err error) error {
		if err != nil || full == dir {
			return err
		}
		link := ""
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			if link, err = os.Readlink(full); err != nil {
				return err
			}
		case !fi.IsDir() && !fi.Mode().IsRegular():
			return nil
		}
		hdr, err := tar.FileInfoHeader(fi, link)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, full)
		if err != nil {
			return err
		}
		if hdr.Name = filepath.ToSlash(rel); fi.IsDir() {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil || !fi.Mode().IsRegular() {
			return err
		}
		f, err := os.Open(full)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.CopyN(tw, f, fi.Size())
		return err
	})
	return errors.Join(err, tw.Close(), gz.Close())
}

func unpackAll(r io.Reader, dir string) error {
	root, err := os.OpenRoot(dir) // nothing leads out of it
	if err != nil {
		return err
	}
	defer root.Close()
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := strings.TrimSuffix(hdr.Name, "/")
		switch mode := fs.FileMode(hdr.Mode).Perm(); hdr.Typeflag {
		case tar.TypeDir:
			err = root.MkdirAll(name, mode|0o700)
		case tar.TypeSymlink:
			err = root.Symlink(hdr.Linkname, name)
		case tar.TypeReg:
			var f *os.File
			if f, err = root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode); err == nil {
				_, err = io.Copy(f, tr)
				err = errors.Join(err, f.Close())
			}
			if err == nil { // or Python would compile it again
				err = root.Chtimes(name, hdr.ModTime, hdr.ModTime)
			}
		}
		if err != nil {
			return err
		}
	}
}
