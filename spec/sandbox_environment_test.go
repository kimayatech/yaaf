package spec

import (
	"strings"
	"testing"
)

func TestSandboxNetworkAllows(t *testing.T) {
	n := SandboxNetwork{AllowedHosts: []string{"api.example.com", "*.Acme.dev", "db.example.com:5432", "10.0.0.7"}}
	for _, c := range []struct {
		host string
		port int
		want bool
	}{
		{"api.example.com", 443, true}, {"api.example.com", 80, true}, {"api.example.com", 22, false},
		{"evil-api.example.com", 443, false}, {"api.example.com.evil.net", 443, false},
		{"a.acme.dev", 443, true}, {"a.b.acme.dev", 443, true}, {"acme.dev", 443, false}, {".acme.dev", 443, false}, {"evilacme.dev", 443, false},
		{"db.example.com", 5432, true}, {"db.example.com", 443, false}, {"10.0.0.7", 443, true},
		{"registry.npmjs.org", 443, false},
	} {
		if got := n.Allows(c.host, c.port); got != c.want {
			t.Errorf("%s:%d: %v", c.host, c.port, got)
		}
	}
	n.PackageRegistries = true
	if !n.Allows("registry.npmjs.org", 443) || n.Allows("registry.npmjs.org", 22) || !(SandboxNetwork{Access: NetworkOpen}).Allows("anything", 1) {
		t.Error("registries or open access")
	}
}

func TestSandboxEnvironmentValidate(t *testing.T) {
	good := SandboxEnvironment{
		Name: " tools ", Image: "ghcr.io/acme/tools:1.4", Resources: SandboxResources{CPU: 0.5, MemoryMB: 512},
		Packages: SandboxPackages{NPM: []string{"typescript@5.9.2", "@scope/pkg@^1.0.0", "x@latest"}, Pip: []string{"requests==2.32.5", "uvicorn[standard]>=0.30, <1", "numpy"}},
		Network:  SandboxNetwork{AllowedHosts: []string{"example.com", "*.example.com", "localhost:8080", "[2001:db8::1]:443"}},
	}
	if err := good.Validate(); err != nil || good.Name != "tools" || good.Network.Access != NetworkLimited {
		t.Fatalf("%v %+v", err, good)
	}
	for want, change := range map[string]func(e *SandboxEnvironment){
		"name is required":   func(e *SandboxEnvironment) { e.Name = " " },
		"image":              func(e *SandboxEnvironment) { e.Image = "--privileged" },
		"cpu":                func(e *SandboxEnvironment) { e.Resources.CPU = -1 },
		"memoryMb":           func(e *SandboxEnvironment) { e.Resources.MemoryMB = 10 },
		"access":             func(e *SandboxEnvironment) { e.Network.Access = "all" },
		"is not a host name": func(e *SandboxEnvironment) { e.Network.AllowedHosts = []string{"https://example.com/x"} },
		"allowedHosts: \"*":  func(e *SandboxEnvironment) { e.Network.AllowedHosts = []string{"*"} },
		"npm":                func(e *SandboxEnvironment) { e.Packages.NPM = []string{"--registry=http://evil"} },
		"pip":                func(e *SandboxEnvironment) { e.Packages.Pip = []string{"-r /etc/passwd"} },
	} {
		e := good
		change(&e)
		if err := e.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
}
