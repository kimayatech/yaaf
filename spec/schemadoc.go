package spec

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// fieldDoc describes one agent-spec field for the JSON Schema and the
// reference page. Keep it in step with Validate and the workers: the schema
// test fails when spec/schema.json or docs/agent-spec.md is stale.
type fieldDoc struct {
	Desc     string
	Enum     []string
	Default  any
	Required bool
	Reserved bool // accepted and stored, but not acted on yet
}

var fieldDocs = map[string]fieldDoc{
	"apiVersion": {Desc: "Spec version.", Enum: []string{APIVersionV1Alpha1}, Default: APIVersionV1Alpha1},
	"kind":       {Desc: "Always `Agent`.", Enum: []string{KindAgent}, Default: KindAgent},

	"metadata":             {Desc: "Identity of the agent.", Required: true},
	"metadata.id":          {Desc: "Agent id. Optional on create: without one the control plane assigns an `agt_` id. Only the operator workspace may choose one (409 if it is already taken); tenant workspaces get a 400 and must omit it."},
	"metadata.name":        {Desc: "Display name.", Required: true},
	"metadata.version":     {Desc: "Set by the control plane: each publish creates the next version."},
	"metadata.description": {Desc: "Free text shown in Studio."},
	"metadata.labels":      {Desc: "Key/value labels. `tenantId` is set by the control plane for multi-workspace installs."},

	"instructions":                    {Desc: "What the agent is told."},
	"instructions.system":             {Desc: "System prompt, given to every harness in its native form."},
	"instructions.skills":             {Desc: "Reusable instruction blocks appended to the system prompt."},
	"instructions.skills.name":        {Desc: "Skill name.", Required: true},
	"instructions.skills.description": {Desc: "Short summary, used when `content` is empty."},
	"instructions.skills.content":     {Desc: "The skill's instructions."},
	"instructions.skills.source":      {Desc: "Where the skill came from (free text, for your records)."},

	"runtime":                           {Desc: "Which native harness and model run the agent.", Required: true},
	"runtime.harness":                   {Desc: "The agent harness. For Gemini, use `antigravity-sdk`, which runs Google's Antigravity SDK with a Gemini API key or Vertex AI; `google-adk` runs Gemini on yaaf's own loop. `demo` needs no model key and replies with scripted text.", Enum: []string{HarnessClaudeAgentSDK, HarnessOpenAIAgents, HarnessPi, HarnessAntigravitySDK, HarnessGoogleADK, HarnessDemo}, Required: true},
	"runtime.model":                     {Desc: "Model id for the harness's provider, e.g. `claude-sonnet-5-5`, `gpt-6.2-sol`, `gemini-4-neon`. `GET /v1/models` lists suggestions.", Required: true},
	"runtime.providerBaseUrl":           {Desc: "Send this agent's model calls to another OpenAI- or Anthropic-compatible endpoint. If it differs from the workspace's configured URL, calls go out without the workspace key."},
	"runtime.clusterId":                 {Desc: "Run on a connected BYOC cluster instead of the control plane's embedded agent plane."},
	"runtime.longRunning":               {Desc: "For work that takes minutes to hours. The run gets a new sandbox and goes on if its sandbox stops, and `sandboxTimeoutSec` counts only the time it works, not the time it waits for a person. Not on `antigravity-sdk` and `demo`, and only on the `process`, `docker`, `gke-gvisor` and `kubernetes` drivers.", Default: false},
	"runtime.sandboxEnvironment":        {Desc: "Id or name of one of the workspace's sandbox environments. It sets the image, packages, size and network of the machine the agent works in. Every harness but `demo`, on the `docker`, `gke-gvisor` and `kubernetes` drivers. One with its own image doesn't work with `google-adk` and `antigravity-sdk`."},
	"runtime.repositories":              {Desc: "Git repositories that yaaf checks out in the agent's workspace, at most 10. Every harness but `demo`, on the `docker`, `gke-gvisor` and `kubernetes` drivers."},
	"runtime.repositories.url":          {Desc: "The repository's address, such as `https://github.com/acme/shop`.", Required: true},
	"runtime.repositories.branch":       {Desc: "Branch to check out. If unset, the repository's default branch."},
	"runtime.repositories.depth":        {Desc: "How many commits of history to fetch. 0 means all."},
	"runtime.repositories.path":         {Desc: "Folder in the workspace. If unset, the repository's name."},
	"runtime.repositories.push":         {Desc: "Branches that the agent may push, such as `yaaf/*`. If unset, those that the workspace's Git access allows. An empty list means none. Others can't be named here."},
	"runtime.repositories.readOnly":     {Desc: "The agent can't push to the repository, or work with its pull requests unless `pullRequests` is set.", Default: false},
	"runtime.fallback":                  {Desc: "A second harness and model to use when the first fails.", Reserved: true},
	"runtime.fallback.harness":          {Desc: "Fallback harness.", Enum: []string{HarnessClaudeAgentSDK, HarnessOpenAIAgents, HarnessPi, HarnessAntigravitySDK, HarnessGoogleADK, HarnessDemo}, Required: true},
	"runtime.fallback.model":            {Desc: "Fallback model.", Required: true},
	"runtime.fallback.providerBaseUrl":  {Desc: "Fallback endpoint."},
	"runtime.harnessOverrides":          {Desc: "Per-harness native options, keyed by harness name. Only `antigravity-sdk` reads them today (Vertex AI settings)."},
	"runtime.repositories.pullRequests": {Desc: "With `readOnly`: the agent can't push, and still gets GitHub's tools for pull requests, if the workspace's Git access allows them. Without `readOnly` the Git access decides, and the control plane sets this in a run."},

	"tools":                               {Desc: "Tools the agent can call."},
	"tools.mcpServers":                    {Desc: "Remote MCP servers. Servers from the workspace catalog use the catalog's URL and credentials."},
	"tools.mcpServers.id":                 {Desc: "Catalog server id, when the server comes from the workspace MCP catalog."},
	"tools.mcpServers.name":               {Desc: "Server name, used to prefix its tools (`name__tool`). Must not contain `__` or `:`, or start with `workspace_` or `memory_`.", Required: true},
	"tools.mcpServers.transport":          {Desc: "Transport.", Enum: []string{"streamable-http", "managed-mcp"}, Default: "streamable-http"},
	"tools.mcpServers.url":                {Desc: "Server URL.", Required: true},
	"tools.mcpServers.auth":               {Desc: "How yaaf authenticates to the server. Credentials never reach the sandbox."},
	"tools.mcpServers.auth.type":          {Desc: "`end-user-oauth` asks each end user to connect their account; `workspace-oauth` uses the account an admin connected for the workspace, and `workspace-secret` a vault secret (both for catalog servers only).", Enum: []string{"none", "end-user-oauth", "workspace-oauth", "workspace-secret"}, Default: "none"},
	"tools.mcpServers.auth.provider":      {Desc: "OAuth provider name, for `end-user-oauth` and `workspace-oauth`."},
	"tools.mcpServers.auth.scopes":        {Desc: "OAuth scopes to request."},
	"tools.mcpServers.auth.sendIdentity":  {Desc: "Name the end user, and their customer account if they have one, in the headers of each call. Needs `workspace-secret`."},
	"tools.mcpServers.auth.secretRef":     {Desc: "Vault secret name, for `workspace-secret`. Names starting with `__` are reserved."},
	"tools.mcpServers.allowedTools":       {Desc: "Only these of the server's tools are exposed (patterns allowed)."},
	"tools.mcpServers.blockedTools":       {Desc: "These of the server's tools are never exposed."},
	"tools.builtIn":                       {Desc: "yaaf's built-in tools."},
	"tools.builtIn.memory":                {Desc: "Long-term memory per end user (`memory_store`, `memory_search`)."},
	"tools.builtIn.knowledge":             {Desc: "The ids of the [collections of documents](../docs-site/guides/knowledge.md) that the agent can search, with the tools `search_knowledge` and `read_document`."},
	"tools.builtIn.webFetch":              {Desc: "Reading web pages, with the tool `web_fetch`. yaaf fetches the page and gives the agent its text."},
	"tools.builtIn.webFetch.enabled":      {Desc: "Give the agent the tool.", Default: false},
	"tools.builtIn.webFetch.allowedHosts": {Desc: "The hosts it can read from, such as `docs.example.com`, `*.example.com` or `example.com:8443`. Empty means any public host. If the agent has a sandbox environment, that one's network rules apply too."},
	"tools.builtIn.workspace":             {Desc: "A file workspace for the run, confined to the thread's workspace directory (`claude-agent-sdk` uses its own file tools; other harnesses get yaaf's workspace tools)."},
	"tools.builtIn.workspace.enabled":     {Desc: "Give the agent file tools (read, write, edit, search), confined to the workspace directory."},
	"tools.builtIn.workspace.persistence": {Desc: "How long files live. Today the workspace is always kept per thread.", Enum: []string{"none", "thread", "user"}, Reserved: true},
	"tools.builtIn.workspace.bash":        {Desc: "Also allow shell commands. Needs a sandboxing driver (`docker`, `gke-gvisor`); on the `process` driver it is off unless `YAAF_ALLOW_PROCESS_BASH=1`. Rules call the tool `workspace:bash`, on `claude-agent-sdk` also `Bash`."},
	"tools.builtIn.delegateAgents":        {Desc: "Ids of the agents in the same workspace that this agent may call with the built-in `delegate_to_agent` MCP tool. It can't call any others."},

	"tools.appActions":             {Desc: "Functions of the app the agent is embedded in, such as opening a record. The agent calls them as `app__name` tools, and the app runs them through [`@yaaf-ai/client`](../clients/js/README.md). They're offered only in turns sent by an app that handles them, so never in Slack, Teams, schedules or evals. Tool rules apply to them as `app:name`."},
	"tools.appActions.name":        {Desc: "Action name. Letters, digits, `-` and `_`, starting with a letter; at most 48 characters, without `__`.", Required: true},
	"tools.appActions.description": {Desc: "What the action does and when to use it, for the model.", Required: true},
	"tools.appActions.inputSchema": {Desc: "JSON Schema of the arguments, with `type` `object`. Without one the action takes no arguments."},
	"tools.appActions.timeoutSec":  {Desc: "How long the agent waits for the app's answer, up to 600 seconds. The run's `sandboxTimeoutSec` still applies.", Default: DefaultAppActionTimeoutSec},

	"policies":                              {Desc: "Governance for tool calls and spend."},
	"policies.approvals":                    {Desc: "Human-in-the-loop approvals."},
	"policies.approvals.requireApprovalFor": {Desc: "Tool patterns that pause for approval. Prefer `toolRules` with action `approve`."},
	"policies.approvals.approvers":          {Desc: "Who may answer the agent's approvals. `anyone` (default): the person talking to the agent, and the workspace's team. `staff`: only the team, in Studio, with an API key or in the Slack approvals channel.", Enum: []string{"anyone", "staff"}},
	"policies.budgets":                      {Desc: "Limits per run."},
	"policies.budgets.maxTurnsPerRun":       {Desc: "Maximum model turns in one run. With `runtime.longRunning` the limit is for each sandbox, the default is 1000, and 15 counts as not set. Without it, 1000 together with a `sandboxTimeoutSec` of 28800 counts as not set.", Default: 15},
	"policies.budgets.sandboxTimeoutSec":    {Desc: "Time limit for one run's sandbox, in seconds. With `runtime.longRunning` the default is 28800 (8 hours), 120 counts as not set, and time spent waiting for a person or the app doesn't count.", Default: 120},
	"policies.checks":                       {Desc: "Commands that yaaf runs in the sandbox when the agent is finished with a task of a [piece of work](../docs-site/guides/work.md), such as the tests. If one fails, the agent gets its output and goes on. Other runs don't use them. They need the `docker`, `kubernetes` or `gke-gvisor` driver."},
	"policies.checks.name":                  {Desc: "What the check is called.", Required: true},
	"policies.checks.command":               {Desc: "A shell command. It passes if it exits with 0.", Required: true},
	"policies.checks.path":                  {Desc: "The folder in the workspace to run it in. By default the repository's folder if the agent has exactly one, or else the workspace."},
	"policies.checks.timeoutSec":            {Desc: "Seconds after which the check is stopped and counts as failed, 3600 at most. The run's `sandboxTimeoutSec` still applies.", Default: DefaultCheckTimeoutSec},
	"policies.toolRules":                    {Desc: "Rules for tool calls. Order does not matter: the most severe matching rule wins. Workspace rules and the workspace default act as a floor the agent cannot lift."},
	"policies.toolRules.id":                 {Desc: "Rule id."},
	"policies.toolRules.pattern":            {Desc: "Tool name pattern with `*` and `?`, e.g. `github__delete_*` or `github:*`.", Required: true},
	"policies.toolRules.command":            {Desc: "Limits a rule for `workspace:bash` to the commands that match, e.g. `git push`. `*` and `?` work here too, and `git push` also matches with arguments."},
	"policies.toolRules.action":             {Desc: "What happens when the rule matches.", Enum: []string{"allow", "warn", "approve", "block"}, Required: true},
	"policies.toolRules.reason":             {Desc: "Shown to the user and in the trace."},
	"policies.toolRules.scope":              {Desc: "Set by the control plane (`workspace` or `agent`). Values in a stored spec are ignored."},
	"policies.toolRules.enabled":            {Desc: "Set false to keep a rule without applying it.", Default: true},
	"policies.allowedTools":                 {Desc: "If set, only tools matching these patterns can run."},
	"policies.blockedTools":                 {Desc: "Tools matching these patterns never run."},
	"policies.defaultAction":                {Desc: "Action for tools no rule matches. The workspace default applies if it is stricter.", Enum: []string{"allow", "warn", "approve", "block"}, Default: "allow"},
	"policies.workspaceDefaultAction":       {Desc: "Set by the control plane at run time. Values in a stored spec are ignored."},

	"channels":       {Desc: "Where the agent may be reached. Channel routing is configured in Studio (Channels).", Reserved: true},
	"channels.web":   {Desc: "Web and API."},
	"channels.slack": {Desc: "Slack."},
	"channels.teams": {Desc: "Microsoft Teams."},
}

// GenerateSchema returns the agent spec's JSON Schema (draft 2020-12).
func GenerateSchema() ([]byte, error) {
	root := schemaFor(reflect.TypeOf(AgentSpec{}), "")
	root["$schema"] = "https://json-schema.org/draft/2020-12/schema"
	root["$id"] = "https://yaaf.dev/schemas/agent-spec.json"
	root["title"] = "yaaf Agent Spec"
	root["description"] = "A portable agent definition that runs on any yaaf harness. Generated from spec/schemadoc.go; do not edit by hand."
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(root); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func jsonName(f reflect.StructField) (string, bool) {
	tag := f.Tag.Get("json")
	if tag == "-" || f.Tag.Get("yaaf") == "internal" { // internal: only the control plane sets it
		return "", false
	}
	name, _, _ := strings.Cut(tag, ",")
	if name == "" {
		name = f.Name
	}
	return name, true
}

func schemaFor(t reflect.Type, path string) map[string]any {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	out := map[string]any{}
	switch t.Kind() {
	case reflect.Struct:
		out["type"] = "object"
		props := map[string]any{}
		var required []string
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name, ok := jsonName(f)
			if !ok {
				continue
			}
			p := name
			if path != "" {
				p = path + "." + name
			}
			child := schemaFor(f.Type, p)
			doc := fieldDocs[p]
			if doc.Desc != "" {
				d := doc.Desc
				if doc.Reserved {
					d += " Reserved: accepted and stored, not acted on yet."
				}
				child["description"] = d
			}
			if len(doc.Enum) > 0 {
				child["enum"] = doc.Enum
			}
			if doc.Default != nil {
				child["default"] = doc.Default
			}
			if doc.Required {
				required = append(required, name)
			}
			props[name] = child
		}
		out["properties"] = props
		if len(required) > 0 {
			sort.Strings(required)
			out["required"] = required
		}
	case reflect.Slice:
		out["type"] = "array"
		out["items"] = schemaFor(t.Elem(), path)
	case reflect.Map:
		out["type"] = "object"
		if t.Elem().Kind() != reflect.Interface {
			out["additionalProperties"] = schemaFor(t.Elem(), path+".*")
		}
	case reflect.String:
		out["type"] = "string"
	case reflect.Bool:
		out["type"] = "boolean"
	case reflect.Int, reflect.Int32, reflect.Int64:
		out["type"] = "integer"
	case reflect.Float32, reflect.Float64:
		out["type"] = "number"
	}
	return out
}

// GenerateReference returns docs/agent-spec.md.
func GenerateReference() []byte {
	var b strings.Builder
	b.WriteString("# Agent spec reference\n\n")
	b.WriteString("An agent is one JSON document. The same spec runs on every harness yaaf supports, so you can switch harness or model without rewriting the agent. ")
	b.WriteString("The JSON Schema is [`spec/schema.json`](../spec/schema.json); validate a file with `yaaf validate agent.json`.\n\n")
	b.WriteString("This page is generated from `spec/schemadoc.go` (`go run ./spec/cmd/specgen`). Do not edit it by hand.\n\n")
	b.WriteString("## Example\n\n```json\n")
	ex := AgentSpec{
		APIVersion: APIVersionV1Alpha1, Kind: KindAgent,
		Metadata:     AgentMetadata{Name: "Support copilot", Description: "Answers billing questions"},
		Instructions: InstructionsSpec{System: "You help customers with billing. Be brief."},
		Runtime:      RuntimeSpec{Harness: HarnessClaudeAgentSDK, Model: "claude-sonnet-5-5"},
		Tools: ToolsSpec{
			MCPServers: []MCPServerSpec{{Name: "github", URL: "https://api.githubcopilot.com/mcp/", Auth: MCPAuthSpec{Type: "end-user-oauth", Provider: "github", Scopes: []string{"repo"}}}},
			BuiltIn:    BuiltInToolsSpec{Memory: true},
		},
		Policies: PoliciesSpec{
			ToolRules:     []ToolPolicyRule{{Pattern: "github__delete_*", Action: PolicyActionBlock}, {Pattern: "github__create_*", Action: PolicyActionApprove}},
			DefaultAction: PolicyActionAllow,
		},
	}
	j, _ := json.MarshalIndent(ex, "", "  ")
	b.Write(j)
	b.WriteString("\n```\n\n## Fields\n\n| Field | Type | Required | Description |\n| --- | --- | --- | --- |\n")
	writeRows(&b, reflect.TypeOf(AgentSpec{}), "")
	b.WriteString("\nFields marked *reserved* are accepted and stored but not acted on yet.\n")
	return []byte(b.String())
}

func typeName(t reflect.Type) string {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Struct:
		return "object"
	case reflect.Slice:
		return typeName(t.Elem()) + "[]"
	case reflect.Map:
		return "map"
	case reflect.Bool:
		return "boolean"
	case reflect.Int, reflect.Int32, reflect.Int64:
		return "integer"
	default:
		return t.Kind().String()
	}
}

func writeRows(b *strings.Builder, t reflect.Type, path string) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name, ok := jsonName(f)
		if !ok {
			continue
		}
		p := name
		if path != "" {
			p = path + "." + name
		}
		doc := fieldDocs[p]
		desc := doc.Desc
		if len(doc.Enum) > 0 {
			vals := make([]string, len(doc.Enum))
			for i, e := range doc.Enum {
				vals[i] = "`" + e + "`"
			}
			desc += " One of " + strings.Join(vals, ", ") + "."
		}
		if doc.Default != nil {
			desc += fmt.Sprintf(" Default `%v`.", doc.Default)
		}
		if doc.Reserved {
			desc += " *Reserved.*"
		}
		req := ""
		if doc.Required {
			req = "yes"
		}
		fmt.Fprintf(b, "| `%s` | %s | %s | %s |\n", p, typeName(f.Type), req, strings.TrimSpace(desc))
		writeRows(b, f.Type, p)
	}
}
