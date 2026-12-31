package drivers

import (
	"context"
	"net"
	"net/url"
	"strings"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/egress"
	"github.com/kimayatech/yaaf/spec"
)

// EnvironmentDriver is a driver whose sandboxes can have an environment: an image, a size,
// and no way out but yaaf's proxies.
type EnvironmentDriver interface {
	RuntimeDriver
	// SetupEnvironment runs cmd.Environment.Script in a sandbox of its own and keeps what it
	// put in protocol.EnvironmentDir. say gets the lines that it prints.
	SetupEnvironment(ctx context.Context, cmd protocol.StartRunCommand, say func(line string)) error
}

// environmentEnv is what programs in a sandbox with an environment need to find the way
// out and the packages. The plane's own addresses are reached directly.
func environmentEnv(cmd protocol.StartRunCommand) map[string]string {
	mcp := hostPort(cmd.MCPProxyURL)
	direct := []string{"localhost", "127.0.0.1", "::1"}
	for _, addr := range []string{mcp, hostPort(cmd.ProviderEnv["ANTHROPIC_BASE_URL"])} {
		if host, _, err := net.SplitHostPort(addr); err == nil && !strings.Contains(strings.Join(direct, ","), host) {
			direct = append(direct, host)
		}
	}
	proxy, none := egress.URL(mcp, cmd.Environment.Token), strings.Join(direct, ",")
	return map[string]string{
		"HTTP_PROXY": proxy, "HTTPS_PROXY": proxy, "http_proxy": proxy, "https_proxy": proxy,
		"NO_PROXY": none, "no_proxy": none,
		"NODE_USE_ENV_PROXY": "1", // Node's fetch ignores the others without it
		// What an agent installs for itself, because /env is read-only for it.
		"PYTHONUSERBASE": protocol.AgentInstallDir, "npm_config_prefix": protocol.AgentInstallDir,
		"PIP_BREAK_SYSTEM_PACKAGES": "1", // Debian's and Ubuntu's pip refuse to install without it
		// Claude Code's own telemetry would be reported as hosts that were refused.
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
	}
}

// gitAt changes where a sandbox finds the Git proxy.
func gitAt(git *protocol.GitSetup, reach func(string) string) *protocol.GitSetup {
	if git == nil {
		return nil
	}
	own := *git
	own.URL = reach(git.URL)
	return &own
}

func hostPort(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

// SetupScript is the shell script that installs an environment's packages and then runs its
// own script. Everything goes to HOME, which is protocol.EnvironmentDir.
func SetupScript(env *spec.SandboxEnvironment) string {
	missing := "This image has no $1, which the $2 packages need. Choose another image."
	if env.Image == "" {
		missing = "yaaf's own image for this harness has no $1, which the $2 packages need."
	}
	var b strings.Builder
	b.WriteString(`set -e
export HOME=` + protocol.EnvironmentDir + ` npm_config_prefix=` + protocol.EnvironmentDir + ` PYTHONUSERBASE=` + protocol.EnvironmentDir + `
export npm_config_cache=/tmp/npm npm_config_update_notifier=false XDG_CACHE_HOME=/tmp/cache PIP_DISABLE_PIP_VERSION_CHECK=1 PIP_ROOT_USER_ACTION=ignore
export PATH="` + protocol.EnvironmentDir + `/bin:` + protocol.EnvironmentDir + `/.local/bin:$PATH"
cd "$HOME"
need() { command -v "$1" >/dev/null 2>&1 || { echo "` + missing + `"; exit 1; }; }
`)
	if len(env.Packages.NPM) > 0 {
		b.WriteString("need npm npm\nnpm install --global --no-audit --no-fund --" + quoteAll(env.Packages.NPM) + "\n")
	}
	if len(env.Packages.Pip) > 0 {
		b.WriteString("need python3 pip\npython3 -m pip install --user --no-cache-dir --" + quoteAll(env.Packages.Pip) + "\n")
	}
	if script := strings.ReplaceAll(env.SetupScript, "\r\n", "\n"); strings.TrimSpace(script) != "" {
		// A script with a line of its own for the interpreter gets that one.
		b.WriteString(`f=$(mktemp)
printf '%s\n' ` + quote(script) + ` > "$f"
case "$(head -n 1 "$f")" in
'#!'*) chmod +x "$f"; "$f" ;;
*) if command -v bash >/dev/null 2>&1; then bash -eo pipefail "$f"; else sh -e "$f"; fi ;;
esac
`)
	}
	return b.String()
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func quoteAll(list []string) string {
	var b strings.Builder
	for _, s := range list {
		b.WriteString(" " + quote(s))
	}
	return b.String()
}
