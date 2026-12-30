package server

// The /mcp endpoint: yaaf's own MCP server, for setting up and testing agents from an AI
// app. Its tools call this server's API handlers in-process, as the person who connected
// the app, so roles, limits, validation and the audit log are the API's own.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"runtime/debug"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/models"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/runtime/version"
	"github.com/kimayatech/yaaf/spec"
)

// mcpTestWait is how long test_agent waits for a reply before returning the run's id.
// Clients give up on a tool call after a minute or more.
var mcpTestWait = 45 * time.Second

const (
	mcpTestPoll  = 250 * time.Millisecond
	mcpMaxAgents = 100

	mcpMaxName         = 100
	mcpMaxLine         = 500
	mcpMaxInstructions = 100_000
	mcpMaxReply        = 20_000
	mcpMaxError        = 500
	mcpMaxTools        = 50
)

// mcpCaller is who an MCP request acts for.
type mcpCaller struct {
	Principal   enterprise.Principal
	Permissions []string
}

type mcpCallerKey struct{}

// authenticateMCP identifies the caller of /mcp by a connected app's access token, an API
// key, or, while authentication is off, as the local admin. A browser session doesn't
// count. status is 0 when the caller is known.
func (s *Server) authenticateMCP(r *http.Request) (c mcpCaller, status int) {
	tok := strings.TrimSpace(r.Header.Get("X-Yaaf-API-Key"))
	if tok == "" {
		if scheme, v, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") {
			tok = strings.TrimSpace(v)
		}
	}
	if enterprise.IsAppToken(tok) {
		p, app, err := s.Governance.AuthenticateApp(tok)
		if errors.Is(err, enterprise.ErrAppGrant) {
			return c, http.StatusUnauthorized
		}
		if err != nil {
			return c, http.StatusServiceUnavailable
		}
		return mcpCaller{Principal: p, Permissions: app.Permissions}, 0
	}
	p, method, ok := s.Governance.AuthenticateMethod(r)
	want := enterprise.AuthMethodAPIKey
	if tok == "" {
		want = enterprise.AuthMethodLocal
	}
	if !ok || method != want || !s.Governance.RequireRole(p, enterprise.RoleViewer) {
		return c, http.StatusUnauthorized
	}
	p.TenantID, p.App = s.ownTenant(p), "MCP"
	return mcpCaller{Principal: p, Permissions: appPermissions}, 0
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	c, status := s.authenticateMCP(r)
	switch status {
	case 0:
	case http.StatusUnauthorized:
		if base := s.oauthBase(r); base != "" {
			challenge := fmt.Sprintf("Bearer resource_metadata=%q, scope=%q", base+"/.well-known/oauth-protected-resource"+mcpPath, strings.Join(appPermissions, " "))
			if r.Header.Get("Authorization") != "" {
				challenge += `, error="invalid_token"`
			}
			w.Header().Set("WWW-Authenticate", challenge)
		}
		writeErr(w, status, "sign in to yaaf, or send an API key")
		return
	default:
		writeErr(w, status, "could not check the token; try again")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.mcp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), mcpCallerKey{}, c)))
}

const mcpInstructions = `yaaf runs AI agents that people can embed in an app or use in Slack and Teams. Use these tools to set up a workspace and to create and test its agents.

get_setup_status shows what a workspace still needs and links to the page in Studio where a person can finish it. Model keys, tool servers, approvals of an agent's tool calls, and deleting are handled in Studio; no tool accepts a key or a server's address.

A new or changed agent is in the dev environment, where test_agent and run_eval try it. publish_agent puts a version in prod, where the agent's users get it right away.`

func (s *Server) newMCPHandler() http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "yaaf", Title: "yaaf", Version: version.Version, WebsiteURL: "https://yaaf.ai"},
		&mcp.ServerOptions{Instructions: mcpInstructions, Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}})
	s.addMCPTools(srv)
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{
		Stateless:    true, // any instance can answer any request
		JSONResponse: true,
		// Behind a proxy on the same machine the Host is a public name. Without
		// authentication, withLocalBrowserGuard has checked it.
		DisableLocalhostProtection: true,
	})
}

// mcpTool describes a tool in the terms the app directories ask about.
type mcpTool struct {
	name, title, description string
	permission               string
	readOnly, openWorld      bool
	destructive              bool
}

// toolSchema is T's schema with one type for each value. Slices and pointers would also
// allow null, and some models' APIs refuse a list of types.
func toolSchema[T any]() *jsonschema.Schema {
	sc, err := jsonschema.For[T](nil)
	if err != nil {
		panic(err) // a mistake in T, which every test of the tools would hit
	}
	var plain func(*jsonschema.Schema)
	plain = func(sc *jsonschema.Schema) {
		if sc == nil {
			return
		}
		if len(sc.Types) == 2 && slices.Contains(sc.Types, "null") {
			sc.Type, sc.Types = sc.Types[1-slices.Index(sc.Types, "null")], nil
		}
		for _, p := range sc.Properties {
			plain(p)
		}
		plain(sc.Items)
	}
	plain(sc)
	return sc
}

// addMCPTool registers a tool whose errors are written for the model to act on.
func addMCPTool[In, Out any](srv *mcp.Server, t mcpTool, h func(context.Context, mcpCaller, In) (Out, error)) {
	schemes := []map[string]any{{"type": "oauth2", "scopes": []string{t.permission}}}
	mcp.AddTool(srv, &mcp.Tool{
		Name: t.name, Title: t.title, Description: t.description,
		Annotations: &mcp.ToolAnnotations{Title: t.title, ReadOnlyHint: t.readOnly, DestructiveHint: &t.destructive, OpenWorldHint: &t.openWorld, IdempotentHint: t.readOnly},
		Meta:        mcp.Meta{"securitySchemes": schemes},
		InputSchema: toolSchema[In](), OutputSchema: toolSchema[Out](),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (_ *mcp.CallToolResult, out Out, err error) {
		var zero Out
		// The SDK runs tools on goroutines of its own, where a panic would end the process.
		defer func() {
			if v := recover(); v != nil {
				log.Printf("mcp: %s panicked: %v\n%s", t.name, v, debug.Stack())
				out, err = zero, errors.New("yaaf had a problem with this call; try again later")
			}
		}()
		c, ok := ctx.Value(mcpCallerKey{}).(mcpCaller)
		if !ok {
			return nil, zero, errors.New("not signed in")
		}
		if !slices.Contains(c.Permissions, t.permission) {
			if t.permission == enterprise.AppPermissionPublish && c.Principal.Role != enterprise.RoleAdmin {
				return nil, zero, fmt.Errorf("this connection doesn't have the %q permission, which only an admin of the workspace can give. An admin can publish the version in Studio", t.permission)
			}
			return nil, zero, fmt.Errorf("this connection doesn't have the %q permission. The person can disconnect yaaf and connect it again with it", t.permission)
		}
		out, err = h(ctx, c, in)
		return nil, out, err
	})
}

// apiReply collects a handler's response.
type apiReply struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (a *apiReply) Header() http.Header { return a.header }
func (a *apiReply) WriteHeader(status int) {
	if a.status == 0 {
		a.status = status
	}
}
func (a *apiReply) Write(b []byte) (int, error) {
	a.WriteHeader(http.StatusOK)
	return a.body.Write(b)
}

// callAPI runs an API request as c and decodes its answer into out.
func (s *Server) callAPI(ctx context.Context, c mcpCaller, method, path string, body, out any) error {
	var rd io.Reader = http.NoBody
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(enterprise.WithAppPrincipal(ctx, c.Principal), method, path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	rep := &apiReply{header: http.Header{}}
	s.mux.ServeHTTP(rep, req)
	if rep.status >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(rep.body.Bytes(), &e) != nil || e.Error == "" {
			e.Error = fmt.Sprintf("yaaf answered with status %d", rep.status)
		}
		return errors.New(e.Error)
	}
	return json.Unmarshal(rep.body.Bytes(), out)
}

// studioURL is the address of a Studio page, which people are sent to for what tools
// can't do.
func (s *Server) studioURL(path string) string {
	return strings.TrimRight(s.PublicURL, "/") + path
}

func agentPage(id, tab string) string {
	p := "/agents/" + url.PathEscape(id)
	if tab != "" {
		p += "/" + tab
	}
	return p
}

// ---------------------------------------------------------------------------
// Tools
// ---------------------------------------------------------------------------

type noInput struct{}

type setupProvider struct {
	Name      string `json:"name"`
	Connected bool   `json:"connected"`
}

type setupStatus struct {
	Workspace   string          `json:"workspace"`
	Role        enterprise.Role `json:"role" jsonschema:"the person's role in the workspace: viewer, developer or admin"`
	Permissions []string        `json:"permissions" jsonschema:"what this connection may do"`
	Providers   []setupProvider `json:"modelProviders"`
	AgentCount  int             `json:"agentCount"`
	NextStep    string          `json:"nextStep"`
	NextURL     string          `json:"nextUrl,omitempty" jsonschema:"page in Studio where the person does the next step"`
	StudioURL   string          `json:"studioUrl"`
}

type modelList struct {
	Harnesses []HarnessCatalogEntry `json:"harnesses"`
}

type agentListInput struct {
	Query string `json:"query,omitempty" jsonschema:"only agents whose name or description contains this text"`
}

type agentSummary struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Harness     string `json:"harness"`
	Model       string `json:"model"`
	DevVersion  int    `json:"devVersion,omitempty" jsonschema:"version running in dev"`
	ProdVersion int    `json:"prodVersion,omitempty" jsonschema:"version published to prod; absent when it was never published"`
	URL         string `json:"url" jsonschema:"the agent's page in Studio"`
}

type agentList struct {
	Agents []agentSummary `json:"agents"`
	Total  int            `json:"total" jsonschema:"how many agents match, also when fewer are listed"`
}

type agentInput struct {
	AgentID string `json:"agentId" jsonschema:"the agent's id, from list_agents or create_agent"`
}

type agentDetail struct {
	agentSummary
	LatestVersion int      `json:"latestVersion"`
	Instructions  string   `json:"instructions"`
	Memory        bool     `json:"memory" jsonschema:"whether it remembers facts about each user"`
	Files         bool     `json:"files" jsonschema:"whether it can work with files"`
	ToolServers   []string `json:"toolServers" jsonschema:"names of the MCP servers whose tools it uses"`
	Archived      bool     `json:"archived,omitempty"`
	Note          string   `json:"note,omitempty"`
}

type createAgentInput struct {
	Name         string `json:"name" jsonschema:"short name people will see"`
	Instructions string `json:"instructions" jsonschema:"system prompt: what the agent does, for whom, and its limits"`
	Description  string `json:"description,omitempty" jsonschema:"one line about what the agent is for"`
	Harness      string `json:"harness,omitempty" jsonschema:"harness id from list_models; left out, the first one whose model provider is connected, or demo, which gives scripted replies"`
	Model        string `json:"model,omitempty" jsonschema:"model id for the harness; left out, its default"`
	Memory       bool   `json:"memory,omitempty" jsonschema:"let the agent remember facts about each user between conversations"`
}

type testAgentInput struct {
	AgentID  string `json:"agentId" jsonschema:"the agent's id"`
	Message  string `json:"message" jsonschema:"what to say to the agent, as one of its users would"`
	ThreadID string `json:"threadId,omitempty" jsonschema:"threadId of an earlier test, to continue that conversation"`
}

type runInput struct {
	RunID string `json:"runId" jsonschema:"the run's id, from test_agent, list_runs or an eval"`
}

type runResult struct {
	RunID    string `json:"runId"`
	ThreadID string `json:"threadId"`
	AgentID  string `json:"agentId"`
	Version  int    `json:"version,omitempty"`
	Status   string `json:"status" jsonschema:"running, waiting_for_person, completed or failed"`
	Reply    string `json:"reply,omitempty" jsonschema:"what the agent answered in a test or eval, written by its model. Absent for conversations of the agent's users"`
	Error    string `json:"error,omitempty"`
	// Tools and WaitingFor hold names only: arguments can hold anything.
	Tools      []string `json:"tools,omitempty" jsonschema:"the first tools the agent called, in order"`
	WaitingFor string   `json:"waitingFor,omitempty" jsonschema:"what a person has to do in Studio before the run goes on"`
	DurationMs int64    `json:"durationMs,omitempty"`
	URL        string   `json:"url" jsonschema:"the run in Studio"`
	Next       string   `json:"next,omitempty"`
}

func (s *Server) addMCPTools(srv *mcp.Server) {
	const read, build = enterprise.AppPermissionRead, enterprise.AppPermissionBuild

	addMCPTool(srv, mcpTool{
		name: "get_setup_status", title: "Check setup", permission: read, readOnly: true,
		description: "Shows the connected yaaf workspace: the person's role, which model providers are connected, how many agents it has, and the next step to take.",
	}, s.mcpSetupStatus)
	addMCPTool(srv, mcpTool{
		name: "list_models", title: "List models", permission: read, readOnly: true,
		description: "Lists the harnesses (agent runtimes) an agent can use, with their models. ready says whether the workspace can run it now; if not, a model provider has to be connected in Studio.",
	}, func(ctx context.Context, c mcpCaller, _ noInput) (out modelList, err error) {
		return out, s.callAPI(ctx, c, http.MethodGet, "/v1/models", nil, &out)
	})
	addMCPTool(srv, mcpTool{
		name: "list_agents", title: "List agents", permission: read, readOnly: true,
		description: "Lists the workspace's agents with their model and the versions in dev and prod, most recently changed first. It returns up to 100; query narrows the list.",
	}, s.mcpListAgents)
	addMCPTool(srv, mcpTool{
		name: "get_agent", title: "Get agent", permission: read, readOnly: true,
		description: "Shows one agent: its instructions, model, tools and versions.",
	}, func(ctx context.Context, c mcpCaller, in agentInput) (agentDetail, error) {
		rec, err := s.mcpAgent(ctx, c, in.AgentID)
		if err != nil {
			return agentDetail{}, err
		}
		return s.mcpAgentDetail(rec), nil
	})
	addMCPTool(srv, mcpTool{
		name: "create_agent", title: "Create agent", permission: build,
		description: "Creates an agent in the workspace's dev environment, where it can be tested. It isn't published to prod. Each call creates another agent. Needs the developer role.",
	}, s.mcpCreateAgent)
	addMCPTool(srv, mcpTool{
		name: "test_agent", title: "Test agent", permission: build, destructive: true, openWorld: true,
		description: "Sends a message to the dev version of an agent and returns its reply. Each call is a real run: it uses the workspace's model provider, and the agent may use the tools it was given. If the reply takes longer than about 45 seconds, use get_run with the returned runId. Needs the developer role.",
	}, s.mcpTestAgent)
	addMCPTool(srv, mcpTool{
		name: "get_run", title: "Get run", permission: read, readOnly: true,
		description: "Shows the status of a run and the tools it called. For a test or an eval it also shows the agent's reply or the error; what the agent told its users is only in Studio.",
	}, func(ctx context.Context, c mcpCaller, in runInput) (runResult, error) {
		var rec RunRecord
		if !validToolID(in.RunID) {
			return runResult{}, errors.New("runId is not valid; test_agent and list_runs return it")
		}
		if err := s.callAPI(ctx, c, http.MethodGet, "/v1/runs/"+url.PathEscape(in.RunID), nil, &rec); err != nil {
			return runResult{}, err
		}
		return s.mcpRunResult(rec), nil
	})
	s.addMCPBuildTools(srv)
}

func (s *Server) mcpSetupStatus(ctx context.Context, c mcpCaller, _ noInput) (setupStatus, error) {
	var models modelList
	if err := s.callAPI(ctx, c, http.MethodGet, "/v1/models", nil, &models); err != nil {
		return setupStatus{}, err
	}
	var agents struct {
		Agents []json.RawMessage `json:"agents"`
	}
	if err := s.callAPI(ctx, c, http.MethodGet, "/v1/agents", nil, &agents); err != nil {
		return setupStatus{}, err
	}
	out := setupStatus{
		Workspace: s.workspaceRecord(c.Principal.TenantID).Name, Role: c.Principal.Role,
		Permissions: c.Permissions, Providers: []setupProvider{}, AgentCount: len(agents.Agents), StudioURL: s.studioURL("/"),
	}
	connected := false
	for _, h := range models.Harnesses {
		if h.Keyless {
			continue
		}
		connected = connected || h.Ready
		i := slices.IndexFunc(out.Providers, func(p setupProvider) bool { return p.Name == h.ProviderName })
		if i < 0 {
			out.Providers = append(out.Providers, setupProvider{Name: h.ProviderName, Connected: h.Ready})
		} else if h.Ready {
			out.Providers[i].Connected = true
		}
	}
	switch {
	case !connected && c.Principal.Role != enterprise.RoleAdmin:
		out.NextStep = "No model provider is connected. An admin of the workspace has to add a key in Studio. Until then, only the demo harness works; it gives scripted replies."
		out.NextURL = s.studioURL("/integrations?tab=models")
	case !connected:
		out.NextStep = "Connect a model provider: the person adds a key in Studio; no tool here accepts one. Until then, only the demo harness works; it gives scripted replies."
		out.NextURL = s.studioURL("/integrations?tab=models")
	case c.Principal.Role == enterprise.RoleViewer || !slices.Contains(c.Permissions, enterprise.AppPermissionBuild):
		out.NextStep = "The workspace is ready. This connection can look at agents, runs and evals. Creating and changing agents needs the developer role and the build permission."
		out.NextURL = s.studioURL("/agents")
	case out.AgentCount == 0:
		out.NextStep = "Create the first agent with create_agent, then try it with test_agent."
	default:
		out.NextStep = "The workspace is ready. Create, test and change agents here. Publishing to prod needs the admin role and the publish permission, or an admin in Studio."
		out.NextURL = s.studioURL("/agents")
	}
	return out, nil
}

func (s *Server) mcpAgentSummary(rec store.AgentRecord) agentSummary {
	sp := rec.ActiveSpec()
	return agentSummary{
		ID: rec.ID, Name: sp.Metadata.Name, Description: sp.Metadata.Description, Harness: sp.Runtime.Harness, Model: sp.Runtime.Model,
		DevVersion: rec.Environments["dev"], ProdVersion: rec.Environments["prod"], URL: s.studioURL(agentPage(rec.ID, "")),
	}
}

func (s *Server) mcpAgentDetail(rec store.AgentRecord) agentDetail {
	sp := rec.ActiveSpec()
	out := agentDetail{
		agentSummary: s.mcpAgentSummary(rec), LatestVersion: rec.LatestVersion, Instructions: sp.Instructions.System,
		Memory: sp.Tools.BuiltIn.Memory, Files: sp.Tools.BuiltIn.Workspace.Enabled, ToolServers: []string{}, Archived: rec.Archived,
	}
	if dev := rec.Environments["dev"]; dev != rec.LatestVersion {
		out.Note = fmt.Sprintf("This shows version %d, the latest, but dev runs version %d. test_agent tests dev; update_agent builds on the latest and puts the result in dev.", rec.LatestVersion, dev)
	}
	for _, m := range sp.Tools.MCPServers {
		out.ToolServers = append(out.ToolServers, m.Name)
	}
	return out
}

// validToolID accepts what can be one segment of an API path.
func validToolID(id string) bool { return tenantIDRe.MatchString(id) }

// mcpAgent loads an agent the caller can see. It checks the id, which becomes a path.
func (s *Server) mcpAgent(ctx context.Context, c mcpCaller, id string) (store.AgentRecord, error) {
	var rec store.AgentRecord
	if !validToolID(id) {
		return rec, errors.New("agentId is not valid; list_agents shows the ids")
	}
	return rec, s.callAPI(ctx, c, http.MethodGet, "/v1/agents/"+url.PathEscape(id), nil, &rec)
}

func (s *Server) mcpListAgents(ctx context.Context, c mcpCaller, in agentListInput) (agentList, error) {
	var got struct {
		Agents []store.AgentRecord `json:"agents"`
	}
	if err := s.callAPI(ctx, c, http.MethodGet, "/v1/agents", nil, &got); err != nil {
		return agentList{}, err
	}
	slices.SortFunc(got.Agents, func(a, b store.AgentRecord) int {
		if n := b.UpdatedAt.Compare(a.UpdatedAt); n != 0 {
			return n
		}
		return strings.Compare(a.ID, b.ID)
	})
	out := agentList{Agents: []agentSummary{}}
	q := strings.ToLower(strings.TrimSpace(in.Query))
	for _, rec := range got.Agents {
		if a := s.mcpAgentSummary(rec); strings.Contains(strings.ToLower(a.Name+"\n"+a.Description), q) {
			a.Description = truncateRunes(a.Description, 200)
			out.Agents = append(out.Agents, a)
		}
	}
	out.Total = len(out.Agents)
	out.Agents = out.Agents[:min(len(out.Agents), mcpMaxAgents)]
	return out, nil
}

// mcpHarness returns the harness with this id, or without one the first that is ready. The
// demo harness, which needs no key, comes last.
func (s *Server) mcpHarness(ctx context.Context, c mcpCaller, id string) (HarnessCatalogEntry, error) {
	var none HarnessCatalogEntry
	var models modelList
	if err := s.callAPI(ctx, c, http.MethodGet, "/v1/models", nil, &models); err != nil {
		return none, err
	}
	i := -1
	if id == "" {
		i = slices.IndexFunc(models.Harnesses, func(h HarnessCatalogEntry) bool { return h.Ready && !h.Keyless })
		id = spec.HarnessDemo
	}
	if i < 0 {
		i = slices.IndexFunc(models.Harnesses, func(h HarnessCatalogEntry) bool { return h.Harness == id })
	}
	if i < 0 {
		return none, fmt.Errorf("there is no harness %q; list_models shows the ones to choose from", id)
	}
	return models.Harnesses[i], nil
}

// checkModel refuses a model that belongs to a harness of another provider, unless h lists
// it too: Pi can use the same endpoint. Others may be new models that no list has yet.
func checkModel(h HarnessCatalogEntry, model string) error {
	catalog, harness := models.Current().Models, h.Harness
	if slices.Contains(h.Models, model) || slices.Contains(catalog[harness], model) {
		return nil
	}
	own, _ := dataplane.ProviderForHarness(harness)
	for _, c := range harnessLabels {
		if p, _ := dataplane.ProviderForHarness(c.harness); p.Provider != own.Provider && slices.Contains(catalog[c.harness], model) {
			return fmt.Errorf("%q is a model of the harness %q, not %q; list_models shows which go together", model, c.harness, harness)
		}
	}
	return nil
}

// harnessNote says what a person should know about an agent's harness, if anything.
func (s *Server) harnessNote(h HarnessCatalogEntry) string {
	switch {
	case h.Harness == spec.HarnessDemo:
		return "This agent uses the demo harness, which gives scripted replies. For real ones, an admin connects a model provider at " + s.studioURL("/integrations?tab=models") + " and the agent gets another harness."
	case !h.Ready:
		return "This agent can't run yet: an admin has to connect " + h.ProviderName + " at " + s.studioURL("/integrations?tab=models") + "."
	}
	return ""
}

// tooLong reports the first text that is over its limit.
func tooLong(name, description, instructions, note string) error {
	for _, f := range []struct {
		field, text string
		most        int
	}{{"name", name, mcpMaxName}, {"description", description, mcpMaxLine}, {"instructions", instructions, mcpMaxInstructions}, {"note", note, mcpMaxLine}} {
		if n := utf8.RuneCountInString(f.text); n > f.most {
			return fmt.Errorf("%s has %d characters; the most is %d", f.field, n, f.most)
		}
	}
	return nil
}

func (s *Server) mcpCreateAgent(ctx context.Context, c mcpCaller, in createAgentInput) (agentDetail, error) {
	var none agentDetail
	if strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.Instructions) == "" {
		return none, errors.New("name and instructions are required")
	}
	if err := tooLong(in.Name, in.Description, in.Instructions, ""); err != nil {
		return none, err
	}
	h, err := s.mcpHarness(ctx, c, in.Harness)
	if err != nil {
		return none, err
	}
	if in.Model == "" {
		in.Model = h.DefaultModel
	}
	if err := checkModel(h, in.Model); err != nil {
		return none, err
	}
	a := spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: strings.TrimSpace(in.Name), Description: strings.TrimSpace(in.Description)},
		Instructions: spec.InstructionsSpec{System: in.Instructions},
		Runtime:      spec.RuntimeSpec{Harness: h.Harness, Model: in.Model},
		Channels:     spec.ChannelsSpec{Web: true},
	}
	a.Tools.BuiltIn.Memory = in.Memory
	// Where the workspace runs its agents, as in Studio.
	if cl := s.workspaceRecord(c.Principal.TenantID).DefaultClusterID; cl != "local" {
		a.Runtime.ClusterID = cl
	}
	var rec store.AgentRecord
	if err := s.callAPI(ctx, c, http.MethodPost, "/v1/agents", a, &rec); err != nil {
		return none, err
	}
	out := s.mcpAgentDetail(rec)
	out.Note = s.harnessNote(h)
	return out, nil
}

// studioEndUser is the user that Studio's own test chats run as.
const studioEndUser = "studio-user"

// mcpEndUser is the user that a person's tests from an app run as. Each person has their
// own, so an app can't use an account that a colleague connected while testing, or read
// what an agent remembers about them.
func mcpEndUser(p enterprise.Principal) string { return studioEndUser + ":" + p.Subject }

// isTestRun reports whether a run is a test or an eval, not a conversation with one of the
// agent's users.
func isTestRun(rec RunRecord) bool {
	return rec.IsEval || rec.EndUserID == studioEndUser || strings.HasPrefix(rec.EndUserID, studioEndUser+":")
}

// toolLabel is a tool's or provider's name as text that is safe to show a model. The name
// comes from someone else's server, which could put sentences in it.
func toolLabel(name string) string {
	return truncateRunes(strings.Map(func(r rune) rune {
		if r < utf8.RuneSelf && (r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || strings.ContainsRune("_-.:/", r)) {
			return r
		}
		return '_'
	}, name), 128)
}

func (s *Server) mcpTestAgent(ctx context.Context, c mcpCaller, in testAgentInput) (runResult, error) {
	agent, err := s.mcpAgent(ctx, c, in.AgentID)
	if err != nil {
		return runResult{}, err
	}
	if strings.TrimSpace(in.Message) == "" {
		return runResult{}, errors.New("message is required")
	}
	if len(in.Message) > evalInputMaxLen {
		return runResult{}, fmt.Errorf("message has %d bytes; the most is %d", len(in.Message), evalInputMaxLen)
	}
	var rec RunRecord
	if err := s.callAPI(ctx, c, http.MethodPost, "/v1/agents/"+url.PathEscape(agent.ID)+"/runs", map[string]any{
		"endUserId": mcpEndUser(c.Principal), "threadId": in.ThreadID, "prompt": in.Message, "environment": "dev",
	}, &rec); err != nil {
		return runResult{}, err
	}
	s.Governance.RecordAudit(c.Principal, "agent.tested", agent.ID, map[string]any{"runId": rec.ID})
	deadline := time.After(mcpTestWait)
	tick := time.NewTicker(mcpTestPoll)
	defer tick.Stop()
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return s.mcpRunResult(rec), nil
		case <-deadline:
			return s.mcpRunResult(rec), nil
		case <-tick.C:
		}
		if cur, ok := s.getRun(rec.ID); ok {
			rec = cur
		}
		if rec.Status != "running" {
			return s.mcpRunResult(rec), nil
		}
		if n%8 == 0 { // every other second: waiting for a person can take hours
			if out := s.mcpRunResult(rec); out.WaitingFor != "" {
				return out, nil
			}
		}
	}
}

// mcpRunResult describes a run the caller may see.
func (s *Server) mcpRunResult(rec RunRecord) runResult {
	out := runResult{
		RunID: rec.ID, ThreadID: rec.ThreadID, AgentID: rec.AgentID, Version: rec.Version, Status: rec.Status,
		DurationMs: rec.DurationMs, URL: s.studioURL("/runs/" + url.PathEscape(rec.ID)),
	}
	hint := runFailureHint(rec.Harness, rec.Error)
	if isTestRun(rec) {
		out.Reply, out.Error, out.Next = truncateRunes(rec.FinalText, mcpMaxReply), truncateRunes(rec.Error, mcpMaxError), hint
	} else {
		// A reply or an error can quote what one of the agent's users wrote.
		out.Error, out.Next = hint, "One of the agent's users had this conversation. It can be read in Studio, at url."
		if hint == "" && rec.Error != "" {
			out.Error = "the run failed; Studio shows the error"
		}
	}
	waiting := map[string]string{} // call or provider -> what a person has to do
	for _, ev := range s.Store.ListRunEvents(rec.ThreadID, rec.ID) {
		str := func(k string) string { v, _ := ev.Payload[k].(string); return v }
		switch ev.Type {
		case protocol.EventToolCallStarted:
			if len(out.Tools) < mcpMaxTools {
				out.Tools = append(out.Tools, toolLabel(str("toolName")))
			}
		case protocol.EventApprovalRequired:
			waiting[str("callId")] = "approve or deny the tool call " + toolLabel(str("toolName"))
		case protocol.EventApprovalResolved:
			delete(waiting, str("callId"))
		case protocol.EventAuthRequired:
			waiting["auth:"+str("provider")] = "connect their " + toolLabel(str("provider")) + " account"
		case protocol.EventAuthResolved:
			delete(waiting, "auth:"+str("provider"))
		}
	}
	if rec.Status != "running" {
		return out
	}
	out.Next = "Call get_run with this runId in a few seconds."
	for _, k := range slices.Sorted(maps.Keys(waiting)) {
		out.Status, out.WaitingFor = "waiting_for_person", waiting[k]
		out.Next = "The person has to do this in Studio, at url. Then call get_run."
		break
	}
	return out
}
