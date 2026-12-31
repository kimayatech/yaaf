package protocol

import (
	"time"

	"github.com/kimayatech/yaaf/spec"
)

// Worker command types (Control/Data Plane -> Harness Worker over NDJSON / gRPC).
const (
	CmdStartRun         = "start_run"
	CmdApprovalDecision = "approval_decision"
	CmdAuthCompleted    = "auth_completed"
	CmdCancelRun        = "cancel_run"
)

// Canonical event types (Harness Worker -> Data Plane -> Control Plane -> Clients).
const (
	EventRunStarted       = "run.started"
	EventHandoffApplied   = "handoff.applied"
	EventMessageDelta     = "message.delta"
	EventMessageCompleted = "message.completed"
	EventReasoningDelta   = "reasoning.delta"
	EventToolCallStarted  = "tool.call.started"
	EventToolCallResult   = "tool.call.result"
	EventApprovalRequired = "interrupt.approval_required"
	EventApprovalResolved = "interrupt.approval_resolved"
	EventAuthRequired     = "interrupt.auth_required"
	// The agent called an action of the app it is embedded in (spec tools.appActions).
	EventActionRequired  = "interrupt.action_required"
	EventActionResolved  = "interrupt.action_resolved"
	EventAuthResolved    = "interrupt.auth_resolved"
	EventPolicyWarning   = "policy.warning"
	EventPolicyBlocked   = "policy.blocked"
	EventArtifactCreated = "artifact.created"
	EventSubagentSpawned = "subagent.spawned"
	EventSubagentEvent   = "subagent.event"
	EventUsageMetrics    = "usage.metrics"
	// A long-running run goes on in a new sandbox after its last one stopped.
	EventRunResumed = "run.resumed"
	// The user sent a message to a long-running run while it was working.
	EventUserMessage  = "message.user"
	EventRunCompleted = "run.completed"
	// The packages and setup script of the agent's sandbox environment are being installed.
	EventEnvironmentSetup = "environment.setup"
	// EventRepositoryCheckedOut and EventRepositoryPushed name a repository and a commit.
	EventRepositoryCheckedOut = "repository.checked_out"
	EventRepositoryPushed     = "repository.pushed"
	// EventPullRequestOpened has the address of a pull request that the agent opened.
	EventPullRequestOpened = "repository.pull_request_opened"
	// EventCheckCompleted has the result of one of the agent's checks.
	EventCheckCompleted = "check.completed"
	EventRunFailed      = "run.failed"
	EventRunCancelled   = "run.cancelled"
)

// WorkerCommand is sent from the Go Data Plane to a polyglot harness worker shim.
type WorkerCommand struct {
	Type             string               `json:"type"`
	StartRun         *StartRunCommand     `json:"startRun,omitempty"`
	ApprovalDecision *ApprovalDecisionCmd `json:"approvalDecision,omitempty"`
	AuthCompleted    *AuthCompletedCmd    `json:"authCompleted,omitempty"`
	CancelRun        *CancelRunCmd        `json:"cancelRun,omitempty"`
}

type CanonicalMessage struct {
	Role    string `json:"role"` // user | assistant | tool
	Content string `json:"content"`
	Harness string `json:"harness,omitempty"`
	Model   string `json:"model,omitempty"`
}

type HandoffContext struct {
	FromHarness string             `json:"fromHarness,omitempty"`
	Summary     string             `json:"summary,omitempty"`
	Messages    []CanonicalMessage `json:"messages,omitempty"`
	// Total is how many messages the thread has. Messages may hold only the latest.
	Total int `json:"total,omitempty"`
}

type StartRunCommand struct {
	RunID             string            `json:"runId"`
	ThreadID          string            `json:"threadId"`
	EndUserID         string            `json:"endUserId"`
	Agent             spec.AgentSpec    `json:"agent"`
	Prompt            string            `json:"prompt"`
	Handoff           *HandoffContext   `json:"handoff,omitempty"`
	NativeStatePath   string            `json:"nativeStatePath,omitempty"`
	WorkspaceDir      string            `json:"workspaceDir"`
	MCPProxyURL       string            `json:"mcpProxyUrl"`
	SessionToken      string            `json:"sessionToken"`
	RequiredApprovals []string          `json:"requiredApprovals,omitempty"`
	ProviderEnv       map[string]string `json:"providerEnv,omitempty"`
	// FilesURL is where a sandbox that doesn't share a disk with the agent plane gets the
	// thread's files, and sends back what changed. yaaf-sandbox does that, not the worker.
	FilesURL string `json:"filesUrl,omitempty"`
	// CheckpointSec, if set, is how often a long-running run's files are saved meanwhile.
	// Restarted says that the run lost its last sandbox.
	Restarted     bool `json:"restarted,omitempty"`
	CheckpointSec int  `json:"checkpointSec,omitempty"`
	// MessagesURL is where a long-running run gets the messages that the user sends it.
	MessagesURL string `json:"messagesUrl,omitempty"`
	// Environment is set for a sandbox with an environment.
	Environment *SandboxSetup `json:"environment,omitempty"`
	// Git is set for a run with repositories.
	Git *GitSetup `json:"git,omitempty"`
	// SandboxTools has yaaf-sandbox add a shell and file tools to the ones that the worker
	// finds at MCPProxyURL. They are for harnesses without their own.
	SandboxTools bool `json:"sandboxTools,omitempty"`
}

// AuthorizePath is where a sandbox asks about a tool call that it makes itself, beside the
// MCP proxy. It posts a ToolCheck and gets a Verdict, which can take as long as a person
// needs to approve the call.
const AuthorizePath = "/authorize"

// ToolCheck is a tool call to apply the agent's rules to. Tools are the names of the tool:
// its own first, then what rules can call it as well.
type ToolCheck struct {
	Tools []string       `json:"tools"`
	Args  map[string]any `json:"args"`
}

// Verdict says whether a tool call may be made. Message tells the model why not. Args, if
// set, are what the person who approved the call changed the arguments to.
type Verdict struct {
	Allowed bool           `json:"allowed"`
	Message string         `json:"message,omitempty"`
	Args    map[string]any `json:"args,omitempty"`
}

// GitSetup is what yaaf-sandbox has to know to check out a run's repositories.
type GitSetup struct {
	// URL is where the sandbox reaches the agent plane's Git proxy, with a slash at the end.
	// Token only opens that, for the run's repositories.
	URL          string            `json:"url"`
	Token        string            `json:"token"`
	Repositories []spec.Repository `json:"repositories"`
	// Name and Email are the author of the agent's commits.
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
}

// SandboxSetup is what the driver and yaaf-sandbox have to know about the sandbox's
// environment. yaaf's worker doesn't use it.
type SandboxSetup struct {
	Image     string                `json:"image,omitempty"`
	Resources spec.SandboxResources `json:"resources,omitzero"`
	// Token unlocks the way out, and the environment's archive. It gives no access to
	// models or tools.
	Token string `json:"token"`
	// Script, if set, is the setup to run in place of the worker.
	Script string `json:"script,omitempty"`
	// Dir is the folder on the agent plane with the result of the setup. A sandbox with a
	// disk of its own gets it from ArchiveURL, and sends it there after the setup.
	Dir        string `json:"dir,omitempty"`
	ArchiveURL string `json:"archiveUrl,omitempty"`
	// ClosedPort is one on the agent plane, beside its proxies, that the sandbox can only
	// reach if the cluster doesn't enforce the network policy.
	ClosedPort int `json:"closedPort,omitempty"`
}

// EnvironmentDir is where a sandbox has the result of its environment's setup.
const EnvironmentDir = "/env"

// ThreadVolumeVar is the variable that tells a sandbox that the thread's files are on a
// volume, which lasts. It names a folder there for yaaf's own use.
const ThreadVolumeVar = "YAAF_THREAD_VOLUME"

// EnvironmentVars are the variables that a sandbox with an environment has for the agent's
// programs: the way out, and where to install. On Kubernetes they come with the worker's own.
var EnvironmentVars = []string{
	"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "NO_PROXY", "no_proxy", "NODE_USE_ENV_PROXY",
	"PYTHONUSERBASE", "npm_config_prefix", "PIP_BREAK_SYSTEM_PACKAGES", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC",
}

// WorkerPathVar is the variable with the PATH of a sandbox from before its environment's
// folders were added, in which yaaf-sandbox finds the worker's interpreter.
const WorkerPathVar = "YAAF_WORKER_PATH"

// AgentInstallDir is where pip and npm put what an agent installs during a turn in a sandbox
// with an environment. It is gone after the turn.
const AgentInstallDir = "/tmp/.local"

// KeepAlive is how often the sandbox of a long-running run sends at least an empty line.
const KeepAlive = 30 * time.Second

// UserMessage is one that the user sent to a run while it was working.
type UserMessage struct {
	N    int    `json:"n"` // 1 for the run's first
	ID   string `json:"id"`
	Text string `json:"text"`
}

type ApprovalDecisionCmd struct {
	CallID   string `json:"callId"`
	Approved bool   `json:"approved"`
	Reason   string `json:"reason,omitempty"`
}

type AuthCompletedCmd struct {
	Provider string `json:"provider"`
}

type CancelRunCmd struct {
	Reason string `json:"reason,omitempty"`
}

// ActionResult is what the app answered when the agent called one of its actions.
type ActionResult struct {
	Output  any  `json:"output,omitempty"`
	IsError bool `json:"isError,omitempty"`
}

// CanonicalEvent is emitted by workers and persisted/streamed by the Control Plane.
type CanonicalEvent struct {
	ID        string         `json:"id,omitempty"`
	Seq       int64          `json:"seq,omitempty"`
	RunID     string         `json:"runId"`
	ThreadID  string         `json:"threadId"`
	AgentID   string         `json:"agentId,omitempty"`
	Harness   string         `json:"harness,omitempty"`
	Model     string         `json:"model,omitempty"`
	Type      string         `json:"type"`
	Timestamp time.Time      `json:"timestamp"`
	Payload   map[string]any `json:"payload,omitempty"`
}

// CannotRunIn is the error for an image that yaaf's worker doesn't start in.
func CannotRunIn(image string) string {
	return "yaaf can't run in the image " + image + ". It has to be a Linux image with a shell and glibc, such as Debian or Ubuntu, for this machine's processor. Alpine doesn't work"
}
