package spec

import (
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
)

// SandboxEnvironment describes the machine that an agent works in.
type SandboxEnvironment struct {
	ID          string `json:"id,omitempty"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Image is a container image based on glibc. yaaf adds its worker to it. Empty means
	// yaaf's own image.
	Image    string          `json:"image,omitempty"`
	Packages SandboxPackages `json:"packages,omitzero"`
	// SetupScript runs once, after the packages. What it puts in /env is kept.
	SetupScript string           `json:"setupScript,omitempty"`
	Resources   SandboxResources `json:"resources,omitzero"`
	Network     SandboxNetwork   `json:"network"`
	// Revision goes up when the setup has to run again although nothing here changed.
	Revision int `json:"revision,omitempty"`
}

type SandboxPackages struct {
	NPM []string `json:"npm,omitempty"`
	Pip []string `json:"pip,omitempty"`
}

// SandboxResources is the size of the machine. Zero leaves it to the cluster.
type SandboxResources struct {
	CPU      float64 `json:"cpu,omitempty"`
	MemoryMB int     `json:"memoryMb,omitempty"`
	DiskGB   int     `json:"diskGb,omitempty"` // for all that the sandbox writes. Kubernetes only: Docker's containers share the host's disk
}

const (
	NetworkLimited = "limited"
	NetworkOpen    = "open"
)

// SandboxNetwork says which hosts the sandbox may reach. Private addresses are out of reach,
// unless the agent plane's operator allows them and allowedHosts names the host.
type SandboxNetwork struct {
	Access            string   `json:"access,omitempty"`            // limited (default) | open
	AllowedHosts      []string `json:"allowedHosts,omitempty"`      // example.com, *.example.com, example.com:8443
	PackageRegistries bool     `json:"packageRegistries,omitempty"` // also the public ones for npm, pip, Go, Rust, Ruby and Maven
}

// RegistryHosts are the hosts that network.packageRegistries allows.
var RegistryHosts = []string{
	"registry.npmjs.org", "registry.yarnpkg.com",
	"pypi.org", "files.pythonhosted.org",
	"proxy.golang.org", "sum.golang.org",
	"index.crates.io", "static.crates.io", "crates.io",
	"rubygems.org", "index.rubygems.org",
	"repo.maven.apache.org", "repo1.maven.org",
}

// Allows reports whether the sandbox may connect to a host, given in lower case.
func (n SandboxNetwork) Allows(host string, port int) bool {
	if n.Access == NetworkOpen || n.Names(host, port) {
		return true
	}
	if n.PackageRegistries && (port == 80 || port == 443) {
		for _, h := range RegistryHosts {
			if h == host {
				return true
			}
		}
	}
	return false
}

// Names reports whether allowedHosts has a host, given in lower case.
func (n SandboxNetwork) Names(host string, port int) bool {
	for _, pattern := range n.AllowedHosts {
		want, ports, err := splitHostPattern(pattern)
		if err != nil || (ports == 0 && port != 80 && port != 443) || (ports != 0 && port != ports) {
			continue
		}
		if suffix, ok := strings.CutPrefix(want, "*"); ok && strings.HasSuffix(host, suffix) && len(host) > len(suffix) || host == want {
			return true
		}
	}
	return false
}

var hostName = regexp.MustCompile(`^(\*\.)?([a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?\.)*[a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?$`)

// splitHostPattern reads an entry of allowedHosts. Without a port, which is 0 then, it is
// for 80 and 443.
func splitHostPattern(pattern string) (host string, port int, err error) {
	host = strings.ToLower(strings.TrimSpace(pattern))
	if h, p, serr := net.SplitHostPort(host); serr == nil && !strings.Contains(host, "/") {
		host = h
		if port, err = strconv.Atoi(p); err != nil || port < 1 || port > 65535 {
			return "", 0, fmt.Errorf("%q has no valid port", pattern)
		}
	}
	host = strings.TrimSuffix(strings.Trim(host, "[]"), ".")
	if net.ParseIP(host) == nil && (len(host) > 253 || !hostName.MatchString(host)) {
		return "", 0, fmt.Errorf("%q is not a host name. Write it like example.com, *.example.com or example.com:8443, without https:// or a path", pattern)
	}
	return host, port, nil
}

func validateHosts(patterns []string) error {
	if len(patterns) > maxEnvHosts {
		return fmt.Errorf("there can be at most %d entries", maxEnvHosts)
	}
	for _, h := range patterns {
		if _, _, err := splitHostPattern(h); err != nil {
			return err
		}
	}
	return nil
}

const (
	maxSetupScript = 64 << 10
	maxEnvPackages = 100
	maxEnvHosts    = 200
)

var (
	imageRef   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/:@-]*$`)
	npmPackage = regexp.MustCompile(`^(@[a-zA-Z0-9~][a-zA-Z0-9._~-]*/)?[a-zA-Z0-9~][a-zA-Z0-9._~-]*(@[a-zA-Z0-9^~><=*][a-zA-Z0-9.^~><=*+-]*)?$`)
	pipPackage = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*(\[[a-zA-Z0-9._,-]+\])?([ ]?(==|>=|<=|~=|!=|>|<)[ ]?[a-zA-Z0-9.*+!_-]+(,[ ]?(==|>=|<=|~=|!=|>|<)[ ]?[a-zA-Z0-9.*+!_-]+)*)?$`)
)

// Validate checks an environment and fills in its defaults.
func (e *SandboxEnvironment) Validate() error {
	e.Name, e.Image = strings.TrimSpace(e.Name), strings.TrimSpace(e.Image)
	if e.Network.Access == "" {
		e.Network.Access = NetworkLimited
	}
	switch {
	case e.Name == "":
		return fmt.Errorf("name is required")
	case len(e.Name) > 100:
		return fmt.Errorf("name can have at most 100 characters")
	case e.Image != "" && (len(e.Image) > 512 || !imageRef.MatchString(e.Image)):
		return fmt.Errorf("image %q is not a container image reference such as node:22 or ghcr.io/acme/tools:1.4", e.Image)
	case len(e.SetupScript) > maxSetupScript:
		return fmt.Errorf("setupScript can have at most %d KB", maxSetupScript>>10)
	case strings.ContainsRune(e.SetupScript, 0):
		return fmt.Errorf("setupScript has a NUL character")
	case e.Resources.CPU < 0 || e.Resources.CPU > 256 || (e.Resources.CPU > 0 && e.Resources.CPU < 0.1):
		return fmt.Errorf("resources.cpu must be between 0.1 and 256")
	case e.Resources.MemoryMB < 0 || (e.Resources.MemoryMB > 0 && e.Resources.MemoryMB < 256) || e.Resources.MemoryMB > 1<<20:
		return fmt.Errorf("resources.memoryMb must be between 256 and %d", 1<<20)
	case e.Resources.DiskGB < 0 || e.Resources.DiskGB > 4096:
		return fmt.Errorf("resources.diskGb must be between 1 and 4096")
	case e.Network.Access != NetworkLimited && e.Network.Access != NetworkOpen:
		return fmt.Errorf("network.access %q must be %q or %q", e.Network.Access, NetworkLimited, NetworkOpen)
	case len(e.Packages.NPM)+len(e.Packages.Pip) > maxEnvPackages:
		return fmt.Errorf("packages can have at most %d entries", maxEnvPackages)
	}
	if err := validateHosts(e.Network.AllowedHosts); err != nil {
		return fmt.Errorf("network.allowedHosts: %w", err)
	}
	for _, p := range e.Packages.NPM {
		if !npmPackage.MatchString(p) {
			return fmt.Errorf("packages.npm: %q is not a package name such as typescript or typescript@5.9.2", p)
		}
	}
	for _, p := range e.Packages.Pip {
		if !pipPackage.MatchString(p) {
			return fmt.Errorf("packages.pip: %q is not a package name such as requests or requests==2.32.5", p)
		}
	}
	return nil
}

// NeedsSetup reports whether something has to be installed before the first run.
func (e *SandboxEnvironment) NeedsSetup() bool {
	return len(e.Packages.NPM)+len(e.Packages.Pip) > 0 || strings.TrimSpace(e.SetupScript) != ""
}
