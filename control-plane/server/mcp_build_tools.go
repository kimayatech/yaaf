package server

// The MCP tools for changing, evaluating, extending, embedding and publishing agents.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/spec"
)

const (
	mcpMaxRuns         = 50
	mcpMaxEvalFailures = 20
	mcpMaxEvalOutput   = 600
	mcpMaxToolServers  = 100
	mcpMaxServerTools  = 100
)

type updateAgentInput struct {
	AgentID           string   `json:"agentId" jsonschema:"the agent's id"`
	BasedOn           int      `json:"basedOnVersion" jsonschema:"latestVersion from get_agent. The change is refused if someone saved a newer version since"`
	Name              string   `json:"name,omitempty" jsonschema:"new name"`
	Description       *string  `json:"description,omitempty" jsonschema:"new one-line description"`
	Instructions      string   `json:"instructions,omitempty" jsonschema:"the complete new instructions; they replace the old ones"`
	Harness           string   `json:"harness,omitempty" jsonschema:"harness id from list_models"`
	Model             string   `json:"model,omitempty" jsonschema:"model id; left out when the harness changes, the new harness's default"`
	Memory            *bool    `json:"memory,omitempty" jsonschema:"whether the agent remembers facts about each user"`
	AddToolServers    []string `json:"addToolServers,omitempty" jsonschema:"names of tool servers from list_tool_servers to give the agent"`
	RemoveToolServers []string `json:"removeToolServers,omitempty" jsonschema:"names of tool servers to take away from the agent"`
	Note              string   `json:"note,omitempty" jsonschema:"one line on what changed, for the version history"`
}

type listRunsInput struct {
	AgentID string `json:"agentId,omitempty" jsonschema:"only this agent's runs"`
	Status  string `json:"status,omitempty" jsonschema:"only runs that are running, completed or failed"`
	Limit   int    `json:"limit,omitempty" jsonschema:"how many to return, newest first; 20 when left out, at most 50"`
}

type runSummary struct {
	RunID      string    `json:"runId"`
	AgentID    string    `json:"agentId"`
	Version    int       `json:"version,omitempty"`
	Status     string    `json:"status" jsonschema:"running, completed or failed"`
	Error      string    `json:"error,omitempty"`
	Model      string    `json:"model"`
	Eval       bool      `json:"eval,omitempty" jsonschema:"started by an eval"`
	CostUSD    float64   `json:"costUsd"`
	DurationMs int64     `json:"durationMs"`
	CreatedAt  time.Time `json:"createdAt" jsonschema:"when it started"`
	URL        string    `json:"url"`
}

type runList struct {
	Runs  []runSummary `json:"runs"`
	Total int          `json:"total" jsonschema:"how many runs match, also when fewer are listed"`
}

type evalCaseInput struct {
	Name         string   `json:"name,omitempty" jsonschema:"short label for the case"`
	Input        string   `json:"input" jsonschema:"the message to send to the agent"`
	Contains     []string `json:"contains,omitempty" jsonschema:"texts the reply must contain; case is ignored"`
	NotContains  []string `json:"notContains,omitempty" jsonschema:"texts the reply must not contain; case is ignored"`
	Regex        string   `json:"regex,omitempty" jsonschema:"RE2 pattern the reply must match"`
	MaxLatencyMs int64    `json:"maxLatencyMs,omitempty" jsonschema:"longest time the run may take"`
}

type evalTargetInput struct {
	Environment string `json:"environment,omitempty" jsonschema:"dev or prod"`
	Version     int    `json:"version,omitempty" jsonschema:"a version number, instead of an environment"`
	Harness     string `json:"harness,omitempty" jsonschema:"try this harness instead of the agent's"`
	Model       string `json:"model,omitempty" jsonschema:"try this model instead of the agent's"`
}

type runEvalInput struct {
	AgentID string            `json:"agentId" jsonschema:"the agent's id"`
	Name    string            `json:"name,omitempty" jsonschema:"name for the eval"`
	Cases   []evalCaseInput   `json:"cases" jsonschema:"1 to 100 test messages with what each reply must satisfy"`
	Targets []evalTargetInput `json:"targets,omitempty" jsonschema:"up to 4 versions or environments to compare; left out, dev"`
}

type evalInput struct {
	EvalID string `json:"evalId" jsonschema:"the eval's id, from run_eval"`
}

type evalTargetResult struct {
	Label        string  `json:"label"`
	Passed       int     `json:"passed"`
	Failed       int     `json:"failed"`
	Errors       int     `json:"errors" jsonschema:"cases whose run failed"`
	AvgLatencyMs int64   `json:"avgLatencyMs"`
	CostUSD      float64 `json:"costUsd"`
}

type evalFailure struct {
	Target   string   `json:"target"`
	Case     string   `json:"case"`
	RunID    string   `json:"runId,omitempty"`
	Failures []string `json:"failures" jsonschema:"what was wrong"`
	Reply    string   `json:"reply,omitempty" jsonschema:"the start of the agent's reply, written by its model"`
}

type evalOutput struct {
	EvalID   string             `json:"evalId"`
	AgentID  string             `json:"agentId"`
	Name     string             `json:"name,omitempty"`
	Status   string             `json:"status" jsonschema:"running, completed or failed"`
	Error    string             `json:"error,omitempty"`
	Done     int                `json:"done" jsonschema:"results so far"`
	Total    int                `json:"total" jsonschema:"cases times targets"`
	Targets  []evalTargetResult `json:"targets"`
	Failures []evalFailure      `json:"failures" jsonschema:"the first cases that didn't pass"`
	URL      string             `json:"url"`
	Next     string             `json:"next,omitempty"`
}

type toolServer struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Host        string   `json:"host" jsonschema:"where it runs"`
	Enabled     bool     `json:"enabled"`
	SignIn      string   `json:"signIn" jsonschema:"none, workspace-secret (a stored key), workspace-oauth (one account an admin connected for the workspace) or end-user-oauth (each user connects their account)"`
	AllAgents   bool     `json:"allAgents" jsonschema:"every agent in the workspace may use it; if not, an admin chooses which"`
	Tools       []string `json:"tools" jsonschema:"names of the tools found on the server, up to 100"`
	Status      string   `json:"status,omitempty" jsonschema:"healthy, error or untested"`
	Error       string   `json:"error,omitempty"`
}

type toolServerList struct {
	Servers []toolServer `json:"servers"`
	URL     string       `json:"url" jsonschema:"page in Studio where an admin manages them"`
}

type embedCode struct {
	Ready      bool   `json:"ready" jsonschema:"whether a version is in prod, which is what people on the site talk to"`
	ServerCode string `json:"serverCode" jsonschema:"TypeScript for the site's backend: makes a token for the signed-in user. The API key must stay there"`
	PageCode   string `json:"pageCode" jsonschema:"HTML for the page"`
	Next       string `json:"next"`
	DocsURL    string `json:"docsUrl"`
}

type publishAgentInput struct {
	AgentID string `json:"agentId" jsonschema:"the agent's id"`
	Version int    `json:"version" jsonschema:"the version to put in prod; devVersion after testing it, or an older version to go back"`
	Note    string `json:"note,omitempty" jsonschema:"one line for the deployment history"`
}

type publishResult struct {
	AgentID         string   `json:"agentId"`
	ProdVersion     int      `json:"prodVersion"`
	PreviousVersion int      `json:"previousVersion,omitempty" jsonschema:"what prod ran before; publish it again to go back. Absent when the version was already in prod"`
	URL             string   `json:"url"`
	Warnings        []string `json:"warnings,omitempty" jsonschema:"other agents that this one can't call in prod, and why"`
}

func (s *Server) addMCPBuildTools(srv *mcp.Server) {
	const read, build, publish = enterprise.AppPermissionRead, enterprise.AppPermissionBuild, enterprise.AppPermissionPublish

	addMCPTool(srv, mcpTool{
		name: "update_agent", title: "Update agent", permission: build, destructive: true,
		description: "Changes an agent's name, description, instructions, harness, model, memory or tool servers. This saves a new version and puts it in dev; prod and earlier versions stay as they are. Only the fields that are given change. basedOnVersion comes from get_agent. Needs the developer role.",
	}, s.mcpUpdateAgent)
	addMCPTool(srv, mcpTool{
		name: "list_runs", title: "List runs", permission: read, readOnly: true,
		description: "Lists recent runs with their start time, status, error, cost and duration, newest first. These are tests, evals and conversations with the agents' users. It leaves out what was said.",
	}, s.mcpListRuns)
	addMCPTool(srv, mcpTool{
		name: "run_eval", title: "Run eval", permission: build, destructive: true, openWorld: true,
		description: "Sends a set of test messages to an agent and checks each reply, to test a change or compare versions and models. Each call starts another eval. Every case on every target is a real run that uses the model provider, and the agent may use its tools; calls that need approval are denied. If it takes longer than about 45 seconds, use get_eval. Needs the developer role.",
	}, s.mcpRunEval)
	addMCPTool(srv, mcpTool{
		name: "get_eval", title: "Get eval", permission: read, readOnly: true,
		description: "Shows an eval's progress, its pass counts for each target and the cases that failed.",
	}, func(ctx context.Context, c mcpCaller, in evalInput) (evalOutput, error) {
		if !validToolID(in.EvalID) {
			return evalOutput{}, errors.New("evalId is not valid; run_eval returns it")
		}
		var ev enterprise.Eval
		if err := s.callAPI(ctx, c, http.MethodGet, "/v1/evals/"+in.EvalID, nil, &ev); err != nil {
			return evalOutput{}, err
		}
		return s.mcpEvalOutput(ev), nil
	})
	// There is no tool to add a server: it would let an app send the workspace's data to any
	// address. An admin adds servers in Studio, and update_agent picks from those.
	addMCPTool(srv, mcpTool{
		name: "list_tool_servers", title: "List tool servers", permission: read, readOnly: true,
		description: "Lists the MCP servers that an admin added to the workspace in Studio, their tools, and whether every agent may use them. update_agent gives one of these to an agent. New servers are added in Studio.",
	}, func(ctx context.Context, c mcpCaller, _ noInput) (toolServerList, error) {
		out := toolServerList{Servers: []toolServer{}, URL: s.studioURL(toolServersPage)}
		recs, err := s.mcpToolServers(ctx, c)
		for _, rec := range recs[:min(len(recs), mcpMaxToolServers)] {
			out.Servers = append(out.Servers, mcpToolServer(rec))
		}
		return out, err
	})
	addMCPTool(srv, mcpTool{
		name: "get_embed_code", title: "Get embed code", permission: read, readOnly: true,
		description: "Returns the code that puts an agent's chat on a website: a backend part that makes a token for the signed-in user, and a part for the page.",
	}, s.mcpEmbedCode)
	addMCPTool(srv, mcpTool{
		name: "publish_agent", title: "Publish to prod", permission: publish, destructive: true, openWorld: true,
		description: "Puts a version of an agent in prod, where it answers the people who use it on websites and in Slack or Teams right away. It is for a version that has been tested and that the person decided to publish. To go back, publish the previous version. Needs the admin role.",
	}, s.mcpPublishAgent)
}

func (s *Server) mcpUpdateAgent(ctx context.Context, c mcpCaller, in updateAgentInput) (agentDetail, error) {
	var none agentDetail
	rec, err := s.mcpAgent(ctx, c, in.AgentID)
	if err != nil {
		return none, err
	}
	if in.BasedOn != rec.LatestVersion {
		return none, fmt.Errorf("the agent's latest version is %d, not %d; read it with get_agent and make the change to that", rec.LatestVersion, in.BasedOn)
	}
	if rec.Archived {
		return none, errors.New("the agent is archived; restore it in Studio before changing it")
	}
	if in.Name == "" && in.Description == nil && in.Instructions == "" && in.Harness == "" && in.Model == "" && in.Memory == nil && len(in.AddToolServers)+len(in.RemoveToolServers) == 0 {
		return none, errors.New("nothing to change; give at least one of name, description, instructions, harness, model, memory, addToolServers or removeToolServers")
	}
	for field, v := range map[string]string{"name": in.Name, "instructions": in.Instructions} {
		if v != "" && strings.TrimSpace(v) == "" {
			return none, fmt.Errorf("%s can't be blank; leave it out to keep it as it is", field)
		}
	}
	description := ""
	if in.Description != nil {
		description = *in.Description
	}
	if err := tooLong(in.Name, description, in.Instructions, in.Note); err != nil {
		return none, err
	}
	a, note := rec.ActiveSpec(), ""
	if v := strings.TrimSpace(in.Name); v != "" {
		a.Metadata.Name = v
	}
	if in.Description != nil {
		a.Metadata.Description = strings.TrimSpace(*in.Description)
	}
	if strings.TrimSpace(in.Instructions) != "" {
		a.Instructions.System = in.Instructions
	}
	if in.Memory != nil {
		a.Tools.BuiltIn.Memory = *in.Memory
	}
	if in.Harness != "" && in.Harness != a.Runtime.Harness {
		h, err := s.mcpHarness(ctx, c, in.Harness)
		if err != nil {
			return none, err
		}
		// The old provider's address and options mean nothing to another harness.
		a.Runtime.Harness, a.Runtime.Model, a.Runtime.ProviderBaseURL = h.Harness, h.DefaultModel, ""
		note = s.harnessNote(h)
	}
	if in.Model != "" {
		h := HarnessCatalogEntry{Harness: a.Runtime.Harness}
		if h.Harness != "" {
			if h, err = s.mcpHarness(ctx, c, h.Harness); err != nil {
				return none, err
			}
		}
		if err := checkModel(h, in.Model); err != nil {
			return none, err
		}
		a.Runtime.Model = in.Model
	}
	if a.Tools.MCPServers, err = s.mcpChangeToolServers(ctx, c, rec.ID, a.Tools.MCPServers, in.AddToolServers, in.RemoveToolServers); err != nil {
		return none, err
	}
	var saved store.AgentRecord
	if err := s.callAPI(ctx, c, http.MethodPut, "/v1/agents/"+rec.ID+"?"+url.Values{"basedOn": {fmt.Sprint(in.BasedOn)}, "note": {in.Note}}.Encode(), a, &saved); err != nil {
		return none, err
	}
	out := s.mcpAgentDetail(saved)
	if out.Note == "" {
		out.Note = note
	}
	return out, nil
}

// mcpChangeToolServers returns an agent's tool servers with some added from the catalog
// and some removed.
func (s *Server) mcpChangeToolServers(ctx context.Context, c mcpCaller, agentID string, have []spec.MCPServerSpec, add, remove []string) ([]spec.MCPServerSpec, error) {
	have = slices.Clone(have)
	for _, name := range remove {
		n := len(have)
		have = slices.DeleteFunc(have, func(m spec.MCPServerSpec) bool {
			return strings.EqualFold(m.Name, name) || (m.ID != "" && m.ID == name)
		})
		if len(have) == n {
			return nil, fmt.Errorf("the agent has no tool server %q", name)
		}
	}
	if len(add) == 0 {
		return have, nil
	}
	catalog, err := s.mcpToolServers(ctx, c)
	if err != nil {
		return nil, err
	}
	for _, name := range add {
		i := slices.IndexFunc(catalog, func(r enterprise.MCPServerRecord) bool { return r.ID == name || strings.EqualFold(r.Name, name) })
		if i < 0 {
			return nil, fmt.Errorf("the workspace has no tool server %q; list_tool_servers shows those it has, and an admin adds others at %s", name, s.studioURL(toolServersPage))
		}
		r := catalog[i]
		if !r.AllowsAgent(agentID) {
			return nil, fmt.Errorf("this agent may not use %q yet. An admin turns the server on or adds the agent to it at %s", r.Name, s.studioURL(toolServersPage))
		}
		srv := spec.MCPServerSpec{ID: r.ID, Name: r.Name, Transport: r.Transport, URL: r.URL, Auth: r.Auth}
		// One with this name may point at a server that was removed from the catalog.
		if i := slices.IndexFunc(have, func(m spec.MCPServerSpec) bool { return m.ID == r.ID || strings.EqualFold(m.Name, r.Name) }); i >= 0 {
			srv.AllowedTools, srv.BlockedTools = have[i].AllowedTools, have[i].BlockedTools
			have[i] = srv
			continue
		}
		have = append(have, srv)
	}
	return have, nil
}

func (s *Server) mcpListRuns(ctx context.Context, c mcpCaller, in listRunsInput) (runList, error) {
	if in.Limit <= 0 {
		in.Limit = 20
	}
	if in.AgentID != "" {
		if _, err := s.mcpAgent(ctx, c, in.AgentID); err != nil {
			return runList{}, err
		}
	}
	q := url.Values{"limit": {fmt.Sprint(min(in.Limit, mcpMaxRuns))}, "agentId": {in.AgentID}, "status": {in.Status}}
	var got struct {
		Runs  []RunRecord `json:"runs"`
		Total int         `json:"total"`
	}
	if err := s.callAPI(ctx, c, http.MethodGet, "/v1/runs?"+q.Encode(), nil, &got); err != nil {
		return runList{}, err
	}
	out := runList{Runs: []runSummary{}, Total: got.Total}
	for _, r := range got.Runs {
		// Errors can quote what someone wrote.
		if r.Error != "" {
			if r.Error = runFailureHint(r.Harness, r.Error); r.Error == "" {
				r.Error = "the run failed; its page in Studio shows why"
				if isTestRun(r) {
					r.Error = "get_run shows the error"
				}
			}
		}
		out.Runs = append(out.Runs, runSummary{
			RunID: r.ID, AgentID: r.AgentID, Version: r.Version, Status: r.Status, Error: r.Error, Model: r.Model, Eval: r.IsEval,
			CostUSD: r.CostUSD, DurationMs: r.DurationMs, CreatedAt: r.CreatedAt, URL: s.studioURL("/runs/" + url.PathEscape(r.ID)),
		})
	}
	return out, nil
}

func (s *Server) mcpRunEval(ctx context.Context, c mcpCaller, in runEvalInput) (evalOutput, error) {
	agent, err := s.mcpAgent(ctx, c, in.AgentID)
	if err != nil {
		return evalOutput{}, err
	}
	cases, targets := []enterprise.EvalCase{}, []enterprise.EvalTarget{}
	for i, k := range in.Cases {
		if k.MaxLatencyMs < 0 {
			return evalOutput{}, fmt.Errorf("cases[%d].maxLatencyMs can't be below 0", i)
		}
		cases = append(cases, enterprise.EvalCase{Name: k.Name, Input: k.Input, Expect: enterprise.EvalExpect{
			Contains: k.Contains, NotContains: k.NotContains, Regex: k.Regex, MaxLatencyMs: k.MaxLatencyMs,
		}})
	}
	for i, t := range in.Targets {
		if t.Version < 0 {
			return evalOutput{}, fmt.Errorf("targets[%d].version can't be below 0", i)
		}
		if t.Version == 0 && t.Environment == "" {
			t.Environment = "dev"
		}
		targets = append(targets, enterprise.EvalTarget{Version: t.Version, Environment: t.Environment, Harness: t.Harness, Model: t.Model})
	}
	if len(targets) == 0 {
		targets = append(targets, enterprise.EvalTarget{Environment: "dev"})
	}
	var ev enterprise.Eval
	if err := s.callAPI(ctx, c, http.MethodPost, "/v1/evals", map[string]any{"agentId": agent.ID, "name": in.Name, "cases": cases, "targets": targets}, &ev); err != nil {
		// The tool's cases have no expect: its fields are the case's own.
		return evalOutput{}, errors.New(strings.NewReplacer("].expect.", "].", "].expect strings", "] strings").Replace(err.Error()))
	}
	deadline := time.After(mcpTestWait)
	tick := time.NewTicker(mcpTestPoll)
	defer tick.Stop()
	for ev.Status == "running" {
		select {
		case <-ctx.Done():
			return s.mcpEvalOutput(ev), nil
		case <-deadline:
			return s.mcpEvalOutput(ev), nil
		case <-tick.C:
		}
		if cur, ok := s.Governance.GetEval(ev.ID); ok {
			ev = cur
		}
	}
	return s.mcpEvalOutput(ev), nil
}

func (s *Server) mcpEvalOutput(ev enterprise.Eval) evalOutput {
	out := evalOutput{
		EvalID: ev.ID, AgentID: ev.AgentID, Name: ev.Name, Status: ev.Status, Error: ev.Error, Done: len(ev.Results), Total: len(ev.Cases) * len(ev.Targets),
		Targets: []evalTargetResult{}, Failures: []evalFailure{}, URL: s.studioURL(agentPage(ev.AgentID, "evals")),
	}
	labels := map[int]string{}
	for _, t := range ev.Summary {
		labels[t.Target] = t.Label
		out.Targets = append(out.Targets, evalTargetResult{Label: t.Label, Passed: t.Passed, Failed: t.Failed, Errors: t.Errors, AvgLatencyMs: t.AvgLatencyMs, CostUSD: t.CostUSD})
	}
	for _, r := range ev.Results {
		if r.Status == "passed" || len(out.Failures) >= mcpMaxEvalFailures {
			continue
		}
		f := evalFailure{Target: labels[r.Target], RunID: r.RunID, Failures: []string{}, Reply: truncateRunes(r.Output, mcpMaxEvalOutput)}
		if r.Case >= 0 && r.Case < len(ev.Cases) {
			if f.Case = truncateRunes(ev.Cases[r.Case].Name, 80); f.Case == "" {
				f.Case = truncateRunes(ev.Cases[r.Case].Input, 80)
			}
		}
		for _, why := range r.Failures[:min(len(r.Failures), 5)] {
			f.Failures = append(f.Failures, truncateRunes(why, 300))
		}
		out.Failures = append(out.Failures, f)
	}
	if ev.Status == "running" {
		out.Next = "Call get_eval with this evalId in a few seconds."
	}
	return out
}

func truncateRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

const toolServersPage = "/integrations?tab=mcp"

func (s *Server) mcpToolServers(ctx context.Context, c mcpCaller) ([]enterprise.MCPServerRecord, error) {
	var got struct {
		Servers []enterprise.MCPServerRecord `json:"servers"`
	}
	err := s.callAPI(ctx, c, http.MethodGet, "/v1/mcp-servers", nil, &got)
	return got.Servers, err
}

func mcpToolServer(r enterprise.MCPServerRecord) toolServer {
	out := toolServer{
		Name: r.Name, Description: truncateRunes(r.Description, mcpMaxLine), Host: appHost(r.URL), Enabled: r.Enabled, SignIn: r.Auth.Type,
		AllAgents: r.EffectiveAccessMode() == enterprise.MCPAccessAll, Tools: []string{}, Status: r.LastStatus,
	}
	if out.SignIn == "" {
		out.SignIn = "none"
	}
	if r.LastError != "" {
		// The address can hold a key, and the rest can be the server's own words.
		out.Error = "yaaf could not list its tools; an admin can see why in Studio"
	}
	for _, t := range r.DiscoveredTools[:min(len(r.DiscoveredTools), mcpMaxServerTools)] {
		out.Tools = append(out.Tools, toolLabel(t.Name))
	}
	return out
}

func (s *Server) mcpEmbedCode(ctx context.Context, c mcpCaller, in agentInput) (embedCode, error) {
	rec, err := s.mcpAgent(ctx, c, in.AgentID)
	if err != nil {
		return embedCode{}, err
	}
	base := s.studioURL("")
	out := embedCode{
		Ready: rec.Environments["prod"] > 0 && !rec.Archived,
		ServerCode: fmt.Sprintf(`// On your server, behind your own sign-in. YAAF_API_KEY has the developer role and never leaves it.
const { token } = await fetch(%q, {
  method: "POST",
  headers: { "Content-Type": "application/json", "X-Yaaf-API-Key": process.env.YAAF_API_KEY! },
  body: JSON.stringify({ endUserId: user.id, agentIds: [%q] }), // user.id from your session, not from the request
}).then((r) => (r.ok ? r.json() : Promise.reject(new Error("yaaf answered " + r.status))));`, base+"/v1/auth/end-user-token", rec.ID),
		PageCode: fmt.Sprintf(`<script
  src="%s/yaaf-widget.js"
  data-yaaf-auto="true"
  data-base-url="%s"
  data-agent-id="%s"
  data-token="THE_TOKEN_FROM_YOUR_SERVER"
></script>`, base, base, rec.ID),
		Next:    "The person creates an API key with the developer role at " + s.studioURL("/developers") + " and sets it as YAAF_API_KEY on their server; no tool here accepts it. A token lasts an hour, so the server makes a new one for each page load.",
		DocsURL: "https://yaaf.ai/docs/guides/embed/",
	}
	if rec.Archived {
		out.Next = "The agent is archived, so the chat won't answer until someone restores it in Studio. " + out.Next
	} else if !out.Ready {
		out.Next = "Nothing is in prod yet, so the chat won't answer until a version is published. " + out.Next
	}
	return out, nil
}

func (s *Server) mcpPublishAgent(ctx context.Context, c mcpCaller, in publishAgentInput) (publishResult, error) {
	before, err := s.mcpAgent(ctx, c, in.AgentID)
	if err != nil {
		return publishResult{}, err
	}
	if before.Archived {
		return publishResult{}, errors.New("the agent is archived; restore it in Studio before publishing")
	}
	if err := tooLong("", "", "", in.Note); err != nil {
		return publishResult{}, err
	}
	// A repeated call must not record another deployment or lose the version to go back to.
	if in.Version > 0 && in.Version == before.Environments["prod"] {
		return publishResult{AgentID: before.ID, ProdVersion: in.Version, URL: s.studioURL(agentPage(before.ID, "deploy")), Warnings: s.prodWarnings(before.Versions[in.Version])}, nil
	}
	var rec struct {
		store.AgentRecord
		Warnings []string `json:"warnings"`
	}
	if err := s.callAPI(ctx, c, http.MethodPost, "/v1/agents/"+before.ID+"/promote", map[string]any{
		"environment": "prod", "version": in.Version, "note": in.Note,
	}, &rec); err != nil {
		return publishResult{}, err
	}
	return publishResult{AgentID: rec.ID, ProdVersion: rec.Environments["prod"], PreviousVersion: before.Environments["prod"], URL: s.studioURL(agentPage(rec.ID, "deploy")), Warnings: rec.Warnings}, nil
}
