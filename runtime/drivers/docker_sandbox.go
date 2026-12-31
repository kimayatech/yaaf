package drivers

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/kimayatech/yaaf/runtime/version"
)

// dockerSandbox is where containers find yaaf-sandbox, which the plain images don't have.
type dockerSandbox struct {
	mu   sync.Mutex
	args []string
	path string
}

// sandboxBin returns the docker arguments that give a container yaaf-sandbox, and its path
// there. It is the one that `make build` puts into this checkout, or else the one of this
// release's images, in a volume.
func (d *DockerDriver) sandboxBin(ctx context.Context) (args []string, path string, _ error) {
	s := &d.sandbox
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.path != "" {
		return s.args, s.path, nil
	}
	arch := runtime.GOARCH
	if out, err := exec.CommandContext(ctx, d.bin(), "version", "--format", "{{.Server.Arch}}").Output(); err == nil && len(bytes.TrimSpace(out)) > 0 {
		arch = string(bytes.TrimSpace(out))
	}
	built := "bin/yaaf-sandbox-linux-" + arch
	if _, err := os.Stat(filepath.Join(d.RepoRoot, filepath.FromSlash(built))); err == nil {
		s.path = "/yaaf/" + built
		return nil, s.path, nil
	}
	image := "ghcr.io/kimayatech/yaaf-worker-python:" + version.Version
	volume := "yaaf-sandbox-" + version.Version
	// Docker fills an empty volume with what the image has in the folder.
	out, err := exec.CommandContext(ctx, d.bin(), "run", "--rm", "--network", "none", "-v", volume+":/yaaf/bin",
		"--entrypoint", "/yaaf/bin/yaaf-sandbox", image, "tools").CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "", fmt.Errorf("the agent's sandbox needs %s in yaaf's folder, which `make build` puts there, or the image %s of this release: %w (%s)",
			built, image, err, strings.TrimSpace(string(out)))
	}
	s.args, s.path = []string{"-v", volume + ":/yaaf-bin:ro"}, "/yaaf-bin/yaaf-sandbox"
	return s.args, s.path, nil
}
