package sandboxtools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultTimeout = 2 * time.Minute
	maxTimeout     = 10 * time.Minute
	// maxOutput is how much of a command's output the model gets, in bytes.
	maxOutput = 30_000
)

// maxWritten is how much a command may print before it is stopped: it goes to the disk.
var maxWritten int64 = 64 << 20

// Env is the environment for commands: environ without what is there for the worker, which
// is everything named in providerEnv and whatever holds the run's token.
func Env(environ []string, providerEnv map[string]string, token string) []string {
	var out []string
	for _, kv := range environ {
		name, value, _ := strings.Cut(kv, "=")
		if _, ours := providerEnv[name]; ours && name != "HOME" && name != "PATH" && name != "USERPROFILE" && !strings.HasPrefix(name, "XDG_") {
			continue
		}
		if token != "" && strings.Contains(value, token) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func (b *Box) bash(ctx context.Context, args map[string]any) (string, bool, error) {
	command, err := str(args, "command", true)
	if err != nil {
		return "", false, err
	}
	if strings.TrimSpace(command) == "" {
		return "", false, errors.New("command is empty")
	}
	seconds, err := num(args, "timeoutSec", int(defaultTimeout.Seconds()))
	if err != nil {
		return "", false, err
	}
	return b.run(ctx, command, min(time.Duration(seconds)*time.Second, maxTimeout),
		fmt.Sprintf("Give it a longer timeoutSec, of %d at most, or leave it running with &", int(maxTimeout.Seconds())))
}

// Check runs a command in dir as the shell tool does, but in its own time limit. passed is
// false if it failed, or if it couldn't run.
func (b *Box) Check(ctx context.Context, dir, command string, timeout time.Duration) (output string, passed bool) {
	b.mu.Lock()
	b.cwd = dir
	b.mu.Unlock()
	output, failed, err := b.run(ctx, command, timeout, "Raise the check's timeoutSec if it needs longer")
	if err != nil {
		return "[" + err.Error() + "]", false
	}
	return output, !failed
}

// run runs a command in the folder of the last one. tooLong is what helps if it is stopped.
func (b *Box) run(ctx context.Context, command string, timeout time.Duration, tooLong string) (string, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ctx.Err() != nil {
		return "", false, ctx.Err()
	}
	// Files, not pipes: a program left running keeps its output open, and a pipe would
	// make this wait for it.
	out, err := scratch()
	if err != nil {
		return "", false, err
	}
	defer out.Close()
	where, err := scratch()
	if err != nil {
		return "", false, err
	}
	defer where.Close()

	if info, err := os.Stat(b.cwd); err != nil || !info.IsDir() {
		b.cwd = b.dir // the last command's folder is gone
	}
	shell := "bash"
	if _, err := exec.LookPath(shell); err != nil {
		shell = "sh"
	}
	cmd := exec.Command(shell, "-c", "trap 'pwd -P >&3' EXIT\n"+command)
	cmd.Dir, cmd.Env = b.cwd, append(b.env[:len(b.env):len(b.env)], "PWD="+b.cwd)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.ExtraFiles = []*os.File{where}
	ownGroup(cmd)
	if err := cmd.Start(); err != nil {
		if errors.Is(err, errTooLong) {
			return "", false, errors.New("the command is too long. Write a file with " + Write + " first and use that")
		}
		return "", false, fmt.Errorf("start %s: %w", shell, err)
	}

	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait(); close(ended) }()
	limit := time.NewTimer(timeout)
	defer limit.Stop()
	look := time.NewTicker(250 * time.Millisecond)
	defer look.Stop()
	stopped := ""
	for stopped == "" {
		select {
		case err = <-ended:
			stopped = "no"
		case <-ctx.Done():
			stopped = "the run was stopped"
		case <-limit.C:
			stopped = fmt.Sprintf("stopped after %g seconds. %s", timeout.Seconds(), tooLong)
		case <-look.C:
			if info, err := out.Stat(); err == nil && info.Size() > maxWritten {
				stopped = fmt.Sprintf("stopped after it printed %d MB. Send its output to a file", maxWritten>>20)
			}
		}
	}
	if stopped != "no" {
		endGroup(cmd.Process.Pid, ended)
	} else {
		b.groups.add(cmd.Process.Pid)
	}

	if dir, _ := io.ReadAll(io.NewSectionReader(where, 0, 8<<10)); len(dir) > 1 {
		if dir := strings.TrimSuffix(string(dir), "\n"); filepath.IsAbs(dir) {
			b.cwd = dir
		}
	}
	text, readErr := ends(out)
	if readErr != nil {
		return "", false, readErr
	}
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	if stopped != "no" {
		return text + "[" + stopped + "]", true, nil
	}
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit) && exit.ExitCode() >= 0:
		return fmt.Sprintf("%s[exit code %d]", text, exit.ExitCode()), true, nil
	case err != nil:
		return text + "[" + err.Error() + "]", true, nil // such as "signal: killed"
	case text == "":
		return "[no output]", false, nil
	}
	return text, false, nil
}

// scratch returns a file that is gone when it is closed.
func scratch() (*os.File, error) {
	f, err := os.CreateTemp("", "yaaf-*")
	if err == nil {
		_ = os.Remove(f.Name())
	}
	return f, err
}

// ends returns a file's text without the middle, if it is long.
func ends(f *os.File) (string, error) {
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	part := func(from, n int64) (string, error) {
		b, err := io.ReadAll(io.NewSectionReader(f, from, n))
		return string(b), err
	}
	size := info.Size()
	if size <= maxOutput {
		return part(0, size)
	}
	head, err := part(0, maxOutput/2)
	if err != nil {
		return "", err
	}
	tail, err := part(size-maxOutput/2, maxOutput/2)
	return fmt.Sprintf("%s\n[%d characters left out here]\n%s", head, size-maxOutput, tail), err
}
