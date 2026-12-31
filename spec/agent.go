package spec

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	APIVersionV1Alpha1 = "yaaf.dev/v1alpha1"
	KindAgent          = "Agent"

	HarnessClaudeAgentSDK = "claude-agent-sdk"
	HarnessOpenAIAgents   = "openai-agents-sdk"
	HarnessPi             = "pi"
	HarnessGoogleADK      = "google-adk"
	HarnessAntigravitySDK = "antigravity-sdk"
	// HarnessDemo is a built-in, keyless harness that replies with scripted
	// text so yaaf can be tried before any model provider is configured.
	HarnessDemo = "demo"
)

// SupportedHarnesses lists the native agent harnesses wrapped by yaaf (TS & Python workers).
var SupportedHarnesses = map[string]bool{
	HarnessClaudeAgentSDK: true,
	HarnessOpenAIAgents:   true,
	HarnessPi:             true,
	HarnessGoogleADK:      true,
	HarnessAntigravitySDK: true,
	HarnessDemo:           true,
}

type AgentSpec struct {
	APIVersion   string           `json:"apiVersion"`
	Kind         string           `json:"kind"`
	Metadata     AgentMetadata    `json:"metadata"`
	Instructions InstructionsSpec `json:"instructions"`
	Runtime      RuntimeSpec      `json:"runtime"`
	Tools        ToolsSpec        `json:"tools"`
	Policies     PoliciesSpec     `json:"policies"`
	Channels     ChannelsSpec     `json:"channels"`
}

type AgentMetadata struct {
	ID          string            `json:"id,omitempty"`
	Name        string            `json:"name"`
	Version     int               `json:"version,omitempty"`
	Description string            `json:"description,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
}

type InstructionsSpec struct {
	System string     `json:"system"`
	Skills []SkillRef `json:"skills,omitempty"`
}

type SkillRef struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Content     string `json:"content,omitempty"`
	Source      string `json:"source,omitempty"`
}

type HarnessBinding struct {
	Harness         string `json:"harness"`
	Model           string `json:"model"`
	ProviderBaseURL string `json:"providerBaseUrl,omitempty"`
}

type RuntimeSpec struct {
	Harness         string `json:"harness"`
	Model           string `json:"model"`
	ProviderBaseURL string `json:"providerBaseUrl,omitempty"`
	ClusterID       string `json:"clusterId,omitempty"` // optional BYOC Data Plane cluster target
	LongRunning     bool   `json:"longRunning,omitempty"`
	// SandboxEnvironment is the id or the name of the workspace's sandbox environment that
	// the agent works in.
	SandboxEnvironment string `json:"sandboxEnvironment,omitempty"`
	// Repositories are the Git repositories that the agent works in.
	Repositories     []Repository              `json:"repositories,omitempty"`
	Fallback         *HarnessBinding           `json:"fallback,omitempty"`
	HarnessOverrides map[string]map[string]any `json:"harnessOverrides,omitempty"`
}

type ToolsSpec struct {
	MCPServers []MCPServerSpec  `json:"mcpServers,omitempty"`
	BuiltIn    BuiltInToolsSpec `json:"builtIn"`
	AppActions []AppActionSpec  `json:"appActions,omitempty"`
}

// AppActionSpec is a function of the app the agent is embedded in. The agent calls it
// as the tool "app__<name>" and the app runs it, through @yaaf-ai/client.
type AppActionSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema,omitempty"`
	TimeoutSec  int            `json:"timeoutSec,omitempty"`
}

// AppServerName is the server part of an app action's tool name.
const AppServerName = "app"

const (
	// DefaultAppActionTimeoutSec is how long the agent waits for the app's answer.
	DefaultAppActionTimeoutSec = 60
	maxAppActionTimeoutSec     = 600
	maxAppActions              = 64
	// Tool names are limited to 64 characters, and the Claude harness puts
	// "mcp__yaaf__" before "app__<name>".
	maxAppActionName = 48
)

var appActionName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]*$`)

func validateAppActions(t ToolsSpec) error {
	if len(t.AppActions) == 0 {
		return nil
	}
	if len(t.AppActions) > maxAppActions {
		return fmt.Errorf("appActions: at most %d are allowed", maxAppActions)
	}
	for _, srv := range t.MCPServers {
		if strings.EqualFold(strings.TrimSpace(srv.Name), AppServerName) {
			return fmt.Errorf("mcpServers[%s]: an agent with appActions can't have an MCP server named %q. Rename the server", srv.Name, AppServerName)
		}
	}
	seen := map[string]bool{}
	for i, a := range t.AppActions {
		key := strings.ToLower(a.Name)
		switch {
		case !appActionName.MatchString(a.Name) || strings.Contains(a.Name, "__") || len(a.Name) > maxAppActionName:
			return fmt.Errorf("appActions[%d].name %q must start with a letter, have only letters, digits, - and _ (no \"__\"), and be at most %d characters", i, a.Name, maxAppActionName)
		case seen[key]:
			return fmt.Errorf("appActions[%d].name %q is used twice", i, a.Name)
		case strings.TrimSpace(a.Description) == "":
			return fmt.Errorf("appActions[%s].description is required: the model reads it to decide when to call the action", a.Name)
		case a.TimeoutSec < 0 || a.TimeoutSec > maxAppActionTimeoutSec:
			return fmt.Errorf("appActions[%s].timeoutSec must be between 1 and %d", a.Name, maxAppActionTimeoutSec)
		}
		if typ, ok := a.InputSchema["type"]; len(a.InputSchema) > 0 && (!ok || typ != "object") {
			return fmt.Errorf("appActions[%s].inputSchema must be a JSON Schema with \"type\": \"object\"", a.Name)
		}
		seen[key] = true
	}
	return nil
}

type MCPServerSpec struct {
	ID           string      `json:"id,omitempty"` // optional workspace catalog MCP server ID
	Name         string      `json:"name"`
	Transport    string      `json:"transport,omitempty"` // streamable-http | managed-mcp
	URL          string      `json:"url"`
	Auth         MCPAuthSpec `json:"auth"`
	AllowedTools []string    `json:"allowedTools,omitempty"`
	BlockedTools []string    `json:"blockedTools,omitempty"`
}

type MCPAuthSpec struct {
	Type      string   `json:"type"` // none | end-user-oauth | workspace-oauth | workspace-secret
	Provider  string   `json:"provider,omitempty"`
	Scopes    []string `json:"scopes,omitempty"`
	SecretRef string   `json:"secretRef,omitempty"`
	// SendIdentity names the end user and their account in the headers of each call.
	SendIdentity bool `json:"sendIdentity,omitempty"`
}

// ErrSendIdentity is why sendIdentity is refused with other kinds of auth.
var ErrSendIdentity = errors.New("auth.sendIdentity needs auth.type workspace-secret: without the secret, the server can't tell yaaf's calls from anyone else's")

// CheckIdentity refuses sendIdentity where the server couldn't trust it.
func (a MCPAuthSpec) CheckIdentity() error {
	if a.SendIdentity && a.Type != "workspace-secret" {
		return ErrSendIdentity
	}
	return nil
}

type BuiltInToolsSpec struct {
	Memory         bool            `json:"memory"`
	Workspace      WorkspacePolicy `json:"workspace"`
	DelegateAgents []string        `json:"delegateAgents,omitempty"` // opt-in allowlist of agent IDs this agent may delegate to
	WebFetch       WebFetchPolicy  `json:"webFetch,omitzero"`
	// Knowledge names the collections of documents that the agent can search.
	Knowledge []string `json:"knowledge,omitempty"`
	// Collections describes them to the agent. The control plane sets it for each run.
	Collections []KnowledgeCollection `json:"collections,omitempty" yaaf:"internal"`
	// TaskAgents are those that the lead agent of a piece of work can give tasks to. The
	// control plane sets them for each run; what an agent's own spec says has no effect.
	TaskAgents []TaskAgent `json:"taskAgents,omitempty" yaaf:"internal"`
}

type KnowledgeCollection struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

const maxCollections = 20 // of one agent

type TaskAgent struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// WebFetchPolicy lets an agent read web pages. The network rules of its sandbox environment
// apply too, if it has one.
type WebFetchPolicy struct {
	Enabled      bool     `json:"enabled"`
	AllowedHosts []string `json:"allowedHosts,omitempty"` // as in SandboxNetwork. Empty means any
}

// Network returns AllowedHosts as rules.
func (w WebFetchPolicy) Network() SandboxNetwork {
	if len(w.AllowedHosts) == 0 {
		return SandboxNetwork{Access: NetworkOpen}
	}
	return SandboxNetwork{Access: NetworkLimited, AllowedHosts: w.AllowedHosts}
}

type WorkspacePolicy struct {
	Enabled     bool   `json:"enabled"`
	Persistence string `json:"persistence,omitempty"` // none | thread | user
	Bash        bool   `json:"bash,omitempty"`
}

// Check is a command that shows whether an agent did a task of a piece of work right.
type Check struct {
	Name    string `json:"name"`
	Command string `json:"command"`
	// Path is the folder in the workspace. Empty means the repository's, if there is exactly
	// one, or else the workspace itself.
	Path       string `json:"path,omitempty"`
	TimeoutSec int    `json:"timeoutSec,omitempty"`
}

const (
	maxChecks              = 10
	maxCheckCommand        = 8 << 10
	DefaultCheckTimeoutSec = 600
	maxCheckTimeoutSec     = 3600
)

// ValidateChecks refuses checks that couldn't run.
func ValidateChecks(checks []Check) error {
	if len(checks) > maxChecks {
		return fmt.Errorf("policies.checks can have at most %d checks", maxChecks)
	}
	names := map[string]bool{}
	for _, c := range checks {
		switch {
		case strings.TrimSpace(c.Name) == "" || len(c.Name) > 100:
			return errors.New("every check in policies.checks needs a name of at most 100 characters")
		case names[c.Name]:
			return fmt.Errorf("two checks in policies.checks have the name %q", c.Name)
		case strings.TrimSpace(c.Command) == "" || len(c.Command) > maxCheckCommand:
			return fmt.Errorf("the check %q needs a command of at most %d KB", c.Name, maxCheckCommand>>10)
		case c.Path != "" && !filepath.IsLocal(c.Path):
			return fmt.Errorf("the path of the check %q must be a folder in the workspace, such as shop/web", c.Name)
		case c.TimeoutSec < 0 || c.TimeoutSec > maxCheckTimeoutSec:
			return fmt.Errorf("timeoutSec of the check %q must be between 1 and %d", c.Name, maxCheckTimeoutSec)
		}
		names[c.Name] = true
	}
	return nil
}

type PoliciesSpec struct {
	Approvals     ApprovalPolicy   `json:"approvals"`
	Budgets       BudgetPolicy     `json:"budgets"`
	ToolRules     []ToolPolicyRule `json:"toolRules,omitempty"`
	AllowedTools  []string         `json:"allowedTools,omitempty"`
	BlockedTools  []string         `json:"blockedTools,omitempty"`
	DefaultAction string           `json:"defaultAction,omitempty"` // allow | warn | approve | block
	// Checks run in the sandbox after a turn for a task of a piece of work. If one fails, the
	// agent goes on. In other runs they do nothing.
	Checks []Check `json:"checks,omitempty"`
	// WorkspaceDefaultAction is set by the control plane at run time from
	// workspace governance. It is a floor: agent allow rules cannot drop
	// below it. Values in a stored agent spec are ignored.
	WorkspaceDefaultAction string `json:"workspaceDefaultAction,omitempty"`
}

// IsReservedSecretRef reports vault names that hold platform credentials
// (model-provider keys "__llm:*", cluster credentials "__cluster:*"). They are
// never usable as MCP server secrets.
func IsReservedSecretRef(ref string) bool {
	return strings.HasPrefix(strings.TrimSpace(ref), "__")
}

// ValidMCPServerName rejects names that would make tool names ambiguous
// ("server__tool", "server:tool") or collide with built-in tool prefixes.
func ValidMCPServerName(name string) error {
	n := strings.TrimSpace(name)
	l := strings.ToLower(n)
	switch {
	case n == "":
		return fmt.Errorf("name is required")
	case strings.Contains(n, "__"), strings.Contains(n, ":"):
		return fmt.Errorf("MCP server name %q must not contain \"__\" or \":\" (they separate server and tool names). Rename the server, e.g. to %q", n, strings.NewReplacer("__", "-", ":", "-").Replace(n))
	case strings.HasPrefix(l, "workspace_"), strings.HasPrefix(l, "memory_"), strings.HasPrefix(l, "delegate_"), l == "workspace", l == "memory", l == "delegate", l == "yaaf":
		return fmt.Errorf("MCP server name %q is reserved for yaaf's built-in tools (workspace, memory, delegate). Rename the server, e.g. to %q", n, "mcp-"+n)
	}
	return nil
}

type ApprovalPolicy struct {
	RequireApprovalFor []string `json:"requireApprovalFor,omitempty"`
	// Approvers says who may answer this agent's approvals. "" or "anyone": whoever
	// talks to the agent, and the workspace's team. "staff": only the workspace's team,
	// in Studio, with an API key or in the workspace's approvals channel in Slack. The
	// agent's own user is then told that the call waits for the team.
	Approvers string `json:"approvers,omitempty"`
}

// The values of ApprovalPolicy.Approvers.
const (
	ApproversAnyone = "anyone"
	ApproversStaff  = "staff"
)

// StaffApprovals reports whether only the workspace's team may answer the agent's approvals.
func (a AgentSpec) StaffApprovals() bool { return a.Policies.Approvals.Approvers == ApproversStaff }

type BudgetPolicy struct {
	MaxTurnsPerRun    int `json:"maxTurnsPerRun,omitempty"`
	SandboxTimeoutSec int `json:"sandboxTimeoutSec,omitempty"`
}

type ChannelsSpec struct {
	Web   bool `json:"web"`
	Slack bool `json:"slack"`
	Teams bool `json:"teams"`
}

// ApplyDefaults fills safe defaults for omitted fields.
func (a *AgentSpec) ApplyDefaults() {
	if a.APIVersion == "" {
		a.APIVersion = APIVersionV1Alpha1
	}
	if a.Kind == "" {
		a.Kind = KindAgent
	}
	turns, timeout := 15, 120
	if a.Runtime.LongRunning {
		turns, timeout = 1000, 8*60*60
	}
	// The defaults are saved with an agent, and stay when its setting changes.
	if b := &a.Policies.Budgets; a.Runtime.LongRunning {
		if b.MaxTurnsPerRun == 15 {
			b.MaxTurnsPerRun = 0
		}
		if b.SandboxTimeoutSec == 120 {
			b.SandboxTimeoutSec = 0
		}
	} else if b.MaxTurnsPerRun == 1000 && b.SandboxTimeoutSec == 8*60*60 {
		b.MaxTurnsPerRun, b.SandboxTimeoutSec = 0, 0
	}
	if a.Policies.Budgets.MaxTurnsPerRun <= 0 {
		a.Policies.Budgets.MaxTurnsPerRun = turns
	}
	if a.Policies.Budgets.SandboxTimeoutSec <= 0 {
		a.Policies.Budgets.SandboxTimeoutSec = timeout
	}
	if a.Tools.BuiltIn.Workspace.Enabled && a.Tools.BuiltIn.Workspace.Persistence == "" {
		a.Tools.BuiltIn.Workspace.Persistence = "thread"
	}
	for i := range a.Tools.MCPServers {
		if a.Tools.MCPServers[i].Transport == "" {
			a.Tools.MCPServers[i].Transport = "streamable-http"
		}
		if a.Tools.MCPServers[i].Auth.Type == "" {
			a.Tools.MCPServers[i].Auth.Type = "none"
		}
	}
}

// PythonHarness reports whether a harness's worker is in Python and not in Node.
func PythonHarness(harness string) bool {
	return harness == HarnessGoogleADK || harness == HarnessAntigravitySDK
}

// Validate verifies the portable AgentSpec is well-formed.
func (a *AgentSpec) Validate() error {
	a.ApplyDefaults()
	if strings.TrimSpace(a.Metadata.Name) == "" {
		return fmt.Errorf("metadata.name is required")
	}
	if !SupportedHarnesses[a.Runtime.Harness] {
		return fmt.Errorf("unsupported runtime.harness %q (supported: claude-agent-sdk, openai-agents-sdk, pi, google-adk, antigravity-sdk, demo)", a.Runtime.Harness)
	}
	if strings.TrimSpace(a.Runtime.Model) == "" {
		return fmt.Errorf("runtime.model is required")
	}
	if a.Runtime.LongRunning && (a.Runtime.Harness == HarnessDemo || a.Runtime.Harness == HarnessAntigravitySDK) {
		return fmt.Errorf("runtime.longRunning doesn't work with the %s harness", a.Runtime.Harness)
	}
	a.Runtime.SandboxEnvironment = strings.TrimSpace(a.Runtime.SandboxEnvironment)
	if a.Runtime.SandboxEnvironment != "" && a.Runtime.Harness == HarnessDemo {
		return fmt.Errorf("runtime.sandboxEnvironment doesn't work with the %s harness, which has no sandbox", HarnessDemo)
	}
	if len(a.Runtime.Repositories) > 0 {
		if a.Runtime.Harness == HarnessDemo {
			return fmt.Errorf("runtime.repositories doesn't work with the %s harness, which has no sandbox", HarnessDemo)
		}
		// On a copy, because it fills in the folders.
		if err := ValidateRepositories(slices.Clone(a.Runtime.Repositories)); err != nil {
			return fmt.Errorf("runtime.repositories: %w", err)
		}
	}
	if a.Runtime.Fallback != nil {
		if !SupportedHarnesses[a.Runtime.Fallback.Harness] {
			return fmt.Errorf("unsupported runtime.fallback.harness %q", a.Runtime.Fallback.Harness)
		}
		if strings.TrimSpace(a.Runtime.Fallback.Model) == "" {
			return fmt.Errorf("runtime.fallback.model is required")
		}
	}
	for _, srv := range a.Tools.MCPServers {
		if err := ValidMCPServerName(srv.Name); err != nil {
			return fmt.Errorf("mcpServers[]: %w", err)
		}
		if srv.Auth.Type == "workspace-secret" && IsReservedSecretRef(srv.Auth.SecretRef) {
			return fmt.Errorf("mcpServers[%s].auth.secretRef %q is reserved", srv.Name, srv.Auth.SecretRef)
		}
		if strings.TrimSpace(srv.URL) == "" {
			return fmt.Errorf("mcpServers[%s].url is required", srv.Name)
		}
		switch srv.Auth.Type {
		case "none", "workspace-secret":
		case "end-user-oauth", "workspace-oauth":
			if strings.TrimSpace(srv.Auth.Provider) == "" {
				return fmt.Errorf("mcpServers[%s].auth.provider is required for %s", srv.Name, srv.Auth.Type)
			}
		default:
			return fmt.Errorf("mcpServers[%s].auth.type %q is invalid", srv.Name, srv.Auth.Type)
		}
		if err := srv.Auth.CheckIdentity(); err != nil {
			return fmt.Errorf("mcpServers[%s]: %w", srv.Name, err)
		}
	}
	if err := validateHosts(a.Tools.BuiltIn.WebFetch.AllowedHosts); err != nil {
		return fmt.Errorf("tools.builtIn.webFetch.allowedHosts: %w", err)
	}
	if len(a.Tools.BuiltIn.Knowledge) > maxCollections {
		return fmt.Errorf("tools.builtIn.knowledge can name at most %d collections", maxCollections)
	}
	for i, id := range a.Tools.BuiltIn.Knowledge {
		if strings.TrimSpace(id) == "" || slices.Contains(a.Tools.BuiltIn.Knowledge[:i], id) {
			return errors.New("tools.builtIn.knowledge needs the id of each collection, once")
		}
	}
	if err := validateAppActions(a.Tools); err != nil {
		return err
	}
	if err := ValidateToolRules(a.Policies.ToolRules); err != nil {
		return err
	}
	if err := ValidateChecks(a.Policies.Checks); err != nil {
		return err
	}
	switch a.Policies.Approvals.Approvers {
	case "", ApproversAnyone, ApproversStaff:
	default:
		return fmt.Errorf("policies.approvals.approvers %q is invalid: use anyone or staff", a.Policies.Approvals.Approvers)
	}
	if a.Policies.DefaultAction != "" && !ValidPolicyAction(a.Policies.DefaultAction) {
		return fmt.Errorf("policies.defaultAction %q is invalid", a.Policies.DefaultAction)
	}
	return nil
}

// RequiresApproval returns true if the given tool name resolves to an approval policy decision.
func (a *AgentSpec) RequiresApproval(toolName string) bool {
	return EvaluateToolPolicy(toolName, nil, *a, a.Policies.DefaultAction).Action == PolicyActionApprove
}
