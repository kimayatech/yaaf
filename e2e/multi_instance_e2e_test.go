package e2e_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/kimayatech/yaaf/e2e/simulators"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// instance is a control-plane process.
type instance struct {
	*testEnv
	cmd  *exec.Cmd
	exit chan error
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// readBodyFirst reads each request's body before proxy forwards it. Without this, a
// response that starts early can be cut off: http.Transport reads the body once more after
// sending it, and if the server handling the request has closed the body by then, the
// transport takes that for a failed request and drops the connection.
func readBodyFirst(proxy http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		proxy.ServeHTTP(w, r)
	})
}

// testDatabase creates an empty database, dropped when the test ends.
func testDatabase(t *testing.T, serverURL string) string {
	t.Helper()
	admin, err := sql.Open("pgx", serverURL)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("yaaf_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE " + name + " WITH (FORCE)"); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
		_ = admin.Close()
	})
	u, err := url.Parse(serverURL)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

// buildBinary compiles one of yaaf's commands.
func buildBinary(t *testing.T, pkg string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), filepath.Base(pkg))
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", bin, pkg).CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

func startInstance(t *testing.T, bin, addr string, sims *simulators.Bundle, extra ...string) *instance {
	t.Helper()
	return startInstanceOn(t, bin, addr, tempDataDir(t), sims, extra...)
}

// startInstanceOn starts an instance on a data directory that another may have used before.
func startInstanceOn(t *testing.T, bin, addr, dataDir string, sims *simulators.Bundle, extra ...string) *instance {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	cmd := exec.Command(bin, "-addr", addr, "-data-dir", dataDir, "-repo-root", "..")
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(),
		"YAAF_VAULT_SECRET=shared-vault-secret", "YAAF_JWT_SECRET=shared-jwt-secret",
		"YAAF_ALLOW_PRIVATE_MCP_URLS=1", "YAAF_ALLOW_PRIVATE_PROBES=1", "YAAF_ALLOW_PRIVATE_PROVIDER_URLS=1",
		"OPENAI_BASE_URL=" + sims.OpenAIBaseURL(), "OPENAI_API_KEY=sim-openai-key",
	}, extra...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	in := &instance{cmd: cmd, exit: make(chan error, 1)}
	in.testEnv = &testEnv{t: t, sims: sims, cpSrv: &httptest.Server{URL: "http://" + addr}}
	go func() { in.exit <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		if t.Failed() {
			b, _ := os.ReadFile(logPath)
			t.Logf("log of %s:\n%s", addr, b)
		}
	})
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if resp, err := http.Get(in.cpSrv.URL + "/healthz"); err == nil {
			resp.Body.Close()
			return in
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not start", addr)
		}
	}
}

// Two control-plane processes share Postgres and Redis, and agents run on Vertex AI
// Agent Engine. Every callback, answer and sign-in reaches the instance that isn't
// running the turn, and then instances stop in the middle of turns.
func TestE2E_SeveralInstancesOnVertex(t *testing.T) {
	pgURL, redisAddr := os.Getenv("YAAF_TEST_DATABASE_URL"), os.Getenv("YAAF_TEST_REDIS_ADDR")
	if pgURL == "" || redisAddr == "" {
		t.Skip("set YAAF_TEST_DATABASE_URL (Postgres with pgvector) and YAAF_TEST_REDIS_ADDR")
	}
	bin := buildBinary(t, "../control-plane/cmd/yaaf-controlplane")
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	sims := simulators.Start()
	defer sims.Close()
	sims.AutoApproveAuthorize = true
	vertex := simulators.StartVertex(root)
	defer vertex.Close()
	engine := vertex.CreateEngine("projects/p/locations/us-central1")

	// The public address sends everything to B. Turns start on A.
	addrA, addrB := freeAddr(t), freeAddr(t)
	target, _ := url.Parse("http://" + addrB)
	public := httptest.NewServer(readBodyFirst(httputil.NewSingleHostReverseProxy(target)))
	defer public.Close()

	database := testDatabase(t, pgURL)
	env := []string{
		"YAAF_DATABASE_URL=" + database, "YAAF_REDIS_ADDR=" + redisAddr,
		"YAAF_DRIVER=vertex-agent-engine", "YAAF_VERTEX_AGENT_ENGINE=" + engine, "YAAF_VERTEX_ENDPOINT=" + vertex.URL,
		"YAAF_PUBLIC_URL=" + public.URL, "YAAF_INSTANCE_TIMEOUT_SECONDS=3",
	}
	b := startInstance(t, bin, addrB, sims, env...)
	a := startInstance(t, bin, addrA, sims, env...)

	b.postJSON("/v1/oauth/providers", map[string]any{
		"name": "github", "clientId": "yaaf-client-id", "clientSecret": "yaaf-client-secret",
		"authUrl": sims.OAuthAuthURL(), "tokenUrl": sims.OAuthTokenURL(), "scopes": []string{"repo:read", "issues:write"},
	}, http.StatusCreated)
	agent := b.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "on-vertex"},
		Instructions: spec.InstructionsSpec{System: "Help the user."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessOpenAIAgents, Model: "gpt-4.1"},
		Tools: spec.ToolsSpec{
			MCPServers: []spec.MCPServerSpec{{
				Name: "github", URL: sims.GitHubMCPURL(),
				Auth: spec.MCPAuthSpec{Type: "end-user-oauth", Provider: "github", Scopes: []string{"repo:read", "issues:write"}},
			}},
			BuiltIn:    spec.BuiltInToolsSpec{Memory: true, Workspace: spec.WorkspacePolicy{Enabled: true}},
			AppActions: []spec.AppActionSpec{{Name: "open_record", Description: "Open a record in the app"}},
		},
		Policies: spec.PoliciesSpec{Approvals: spec.ApprovalPolicy{RequireApprovalFor: []string{"github:create_issue"}}},
	}, http.StatusCreated)["id"].(string)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	newThread := func() (string, <-chan protocol.CanonicalEvent) {
		id := b.postJSON("/v1/threads", map[string]any{"agentId": agent, "endUserId": "carol"}, http.StatusCreated)["id"].(string)
		return id, b.openSSE(ctx, id, 0) // clients listen on B
	}
	send := func(in *instance, thread, text string) string {
		return in.postJSON("/v1/threads/"+thread+"/messages", map[string]any{"content": text}, http.StatusAccepted)["runId"].(string)
	}
	waitFor := func(events <-chan protocol.CanonicalEvent, run, typ string) protocol.CanonicalEvent {
		t.Helper()
		timeout := time.After(20 * time.Second)
		for {
			select {
			case ev := <-events:
				if ev.RunID == run && ev.Type == typ {
					return ev
				}
				if ev.RunID == run && ev.Type == protocol.EventRunFailed {
					t.Fatalf("run failed: %v", ev.Payload)
				}
			case <-timeout:
				t.Fatalf("no %s for %s", typ, run)
			}
		}
	}
	approve := func(run string, ev protocol.CanonicalEvent) {
		b.postJSON("/v1/runs/"+run+"/approvals/"+ev.Payload["callId"].(string), map[string]any{"approved": true}, http.StatusOK)
	}

	thread, events := newThread()

	// Files follow the thread from A to B and back.
	run := send(a, thread, "write file")
	if got := finalTextOf(waitForRunCompletion(t, events, run, nil)); !strings.Contains(got, "Tool completed") {
		t.Fatalf("write on A: %s", got)
	}
	for _, in := range []*instance{b, a} {
		run = send(in, thread, "read file")
		if got := finalTextOf(waitForRunCompletion(t, events, run, nil)); !strings.Contains(got, "Project Phoenix") {
			t.Fatalf("read: %s", got)
		}
	}

	// A's turn waits for a sign-in, which the user finishes on B.
	run = send(a, thread, "check github")
	resp, err := http.Get(waitFor(events, run, protocol.EventAuthRequired).Payload["connectUrl"].(string))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sign-in on B: %d", resp.StatusCode)
	}
	if got := finalTextOf(waitForRunCompletion(t, events, run, nil)); !strings.Contains(got, "yaaf-dev/yaaf") {
		t.Fatalf("after the sign-in: %s", got)
	}

	// A's turn calls the app, which answers on B. The app sent its message twice.
	inApp := map[string]any{"content": "open record", "messageId": "m1", "appActions": []string{"open_record"}}
	run = a.postJSON("/v1/threads/"+thread+"/messages", inApp, http.StatusAccepted)["runId"].(string)
	action := waitFor(events, run, protocol.EventActionRequired)
	if again := b.postJSON("/v1/threads/"+thread+"/messages", inApp, http.StatusAccepted)["runId"]; again != run {
		t.Fatalf("one message started %s and %s", run, again)
	}
	b.postJSON("/v1/runs/"+run+"/actions/"+action.Payload["callId"].(string), map[string]any{"output": "opened"}, http.StatusOK)
	if got := finalTextOf(waitForRunCompletion(t, events, run, nil)); !strings.Contains(got, "opened") {
		t.Fatalf("after the app's answer: %s", got)
	}

	// The user's own list, from Postgres.
	tok := b.postJSON("/v1/auth/end-user-token", map[string]any{"endUserId": "carol", "agentIds": []string{agent}}, http.StatusOK)["token"].(string)
	_, _, listed := doJSONWithHeaders(t, http.MethodGet, b.cpSrv.URL+"/v1/threads", map[string]string{"Authorization": "Bearer " + tok}, nil)
	if !strings.Contains(string(listed), `"id":"`+thread+`"`) || !strings.Contains(string(listed), `"firstMessage":"write file"`) {
		t.Fatalf("carol's threads: %s", listed)
	}

	// A's turn waits for an approval, given on B, while A is shutting down.
	run = send(a, thread, "create issue")
	ev := waitFor(events, run, protocol.EventApprovalRequired)
	if err := a.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	refused := false
	for deadline := time.Now().Add(5 * time.Second); !refused && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		body := map[string]any{"content": "hello"}
		other := b.postJSON("/v1/threads", map[string]any{"agentId": agent, "endUserId": "dave"}, http.StatusCreated)["id"].(string)
		code, _, _ := doJSONWithHeaders(t, http.MethodPost, a.cpSrv.URL+"/v1/threads/"+other+"/messages", nil, body)
		refused = code == http.StatusServiceUnavailable
	}
	if !refused {
		t.Fatal("A takes new turns while it shuts down")
	}
	approve(run, ev)
	if got := finalTextOf(waitForRunCompletion(t, events, run, nil)); !strings.Contains(got, "Created GitHub issue") {
		t.Fatalf("turn during shutdown: %s", got)
	}
	select {
	case err := <-a.exit:
		if err != nil {
			t.Fatalf("A: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("A did not exit after its last turn")
	}

	// A comes back, runs out of time on a shutdown, and then dies without warning.
	for _, stop := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		a = startInstance(t, bin, addrA, sims, append(env, "YAAF_SHUTDOWN_GRACE_SECONDS=1")...)
		run = send(a, thread, "create issue")
		waitFor(events, run, protocol.EventApprovalRequired)
		if err := a.cmd.Process.Signal(stop); err != nil {
			t.Fatal(err)
		}
		rec := waitRunTerminal(t, b.testEnv, run)
		if msg, _ := rec["error"].(string); rec["status"] != "failed" || !strings.Contains(msg, "send the message again") {
			t.Fatalf("%s: interrupted turn: %v", stop, rec)
		}
		failed := 0
		for deadline := time.After(3 * time.Second); ; {
			select {
			case ev := <-events:
				if ev.RunID == run && ev.Type == protocol.EventRunFailed {
					failed++
				}
				continue
			case <-deadline:
			}
			break
		}
		if failed != 1 {
			t.Fatalf("%s: clients heard %d times that the turn failed", stop, failed)
		}
		// The thread is usable again.
		run = send(b, thread, "read file")
		if got := finalTextOf(waitForRunCompletion(t, events, run, nil)); !strings.Contains(got, "Project Phoenix") {
			t.Fatalf("%s: turn after the interruption: %s", stop, got)
		}
	}

	db, err := sql.Open("pgx", database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// B deletes an organization while A runs a turn of its agent.
	a = startInstance(t, bin, addrA, sims, env...)
	call := func(path string, body any, want int) map[string]any {
		t.Helper()
		code, _, raw := doJSONWithHeaders(t, http.MethodPost, b.cpSrv.URL+path, map[string]string{"X-Yaaf-Workspace": "acme"}, body)
		var out map[string]any
		if err := json.Unmarshal([]byte(raw), &out); err != nil || code != want {
			t.Fatalf("POST %s: %d %s", path, code, raw)
		}
		return out
	}
	b.postJSON("/v1/workspaces", map[string]any{"id": "acme", "name": "Acme", "orgId": "org_acme"}, http.StatusCreated)
	if code, _, raw := doJSONWithHeaders(t, http.MethodPut, b.cpSrv.URL+"/v1/model-providers/openai", map[string]string{"X-Yaaf-Workspace": "acme"}, map[string]any{"apiKey": "sim-openai-key", "baseUrl": sims.OpenAIBaseURL(), "enabled": true}); code != http.StatusOK {
		t.Fatalf("model provider: %d %s", code, raw)
	}
	theirs := call("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "acme-agent"},
		Instructions: spec.InstructionsSpec{System: "Help the user."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessOpenAIAgents, Model: "gpt-4.1"},
		Tools: spec.ToolsSpec{
			BuiltIn: spec.BuiltInToolsSpec{Workspace: spec.WorkspacePolicy{Enabled: true}},
			MCPServers: []spec.MCPServerSpec{{
				Name: "github", URL: sims.GitHubMCPURL(),
				Auth: spec.MCPAuthSpec{Type: "end-user-oauth", Provider: "github", Scopes: []string{"repo:read"}},
			}},
		},
	}, http.StatusCreated)["id"].(string)
	theirThread := call("/v1/threads", map[string]any{"agentId": theirs, "endUserId": "erin"}, http.StatusCreated)["id"].(string)
	theirEvents := b.openSSE(ctx, theirThread, 0)
	run = send(a, theirThread, "write file")
	waitForRunCompletion(t, theirEvents, run, nil)

	// Their users connect accounts through the OAuth app they registered themselves.
	call("/v1/oauth/providers", map[string]any{
		"name": "github", "clientId": "acme-client-id", "clientSecret": "acme-client-secret",
		"authUrl": sims.OAuthAuthURL(), "tokenUrl": sims.OAuthTokenURL(),
	}, http.StatusCreated)
	frank := call("/v1/threads", map[string]any{"agentId": theirs, "endUserId": "frank"}, http.StatusCreated)["id"].(string)
	frankEvents := b.openSSE(ctx, frank, 0)
	run = send(a, frank, "check github")
	page, err := http.Get(waitFor(frankEvents, run, protocol.EventAuthRequired).Payload["connectUrl"].(string))
	if err != nil {
		t.Fatal(err)
	}
	asked, _ := io.ReadAll(page.Body)
	page.Body.Close()
	_, link, _ := strings.Cut(string(asked), `id="oauth-continue" href="`)
	link, _, _ = strings.Cut(link, `"`)
	signIn, err := http.Get(html.UnescapeString(link))
	if err != nil {
		t.Fatalf("%v, from the page %s", err, asked)
	}
	signIn.Body.Close()
	if signIn.StatusCode != http.StatusOK || signIn.Request.URL.Path != "/v1/oauth/workspaces/acme/callback" {
		t.Fatalf("connecting through acme's app ended at %s: %d", signIn.Request.URL.Path, signIn.StatusCode)
	}
	if got := finalTextOf(waitForRunCompletion(t, frankEvents, run, nil)); !strings.Contains(got, "yaaf-dev/yaaf") {
		t.Fatalf("acme's turn after connecting: %s", got)
	}

	run = send(a, theirThread, "check github")
	waitFor(theirEvents, run, protocol.EventAuthRequired) // it waits for a sign-in now
	out := call("/v1/organizations/org_acme/delete", map[string]any{"name": "org_acme"}, http.StatusOK)
	if out["agents"] != 1.0 || out["workspaces"] != 1.0 {
		t.Fatalf("deleted: %v", out)
	}
	for _, table := range []string{"agents", "threads", "canonical_events", "workspace_snapshots", "usage_metering", "audit_logs", "background_jobs", "workspace_secrets", "memory_entries", "oauth_connections", "control_plane_state"} {
		for _, text := range []string{theirs, theirThread, run, "acme-agent"} {
			var n int
			if err := db.QueryRow("SELECT count(*) FROM "+table+" t WHERE position($1 in t::text) > 0 AND position('deleted_workspace' in t::text) = 0 AND position('agent_deletion' in t::text) = 0", text).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n > 0 {
				t.Errorf("%s is still in %d rows of %s", text, n, table)
			}
		}
	}

	// Files go with their agent.
	count := func() (n int) {
		if err := db.QueryRow("SELECT count(*) FROM workspace_snapshots").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count() == 0 {
		t.Fatal("no files in Postgres")
	}
	if code, _, raw := doJSONWithHeaders(t, http.MethodDelete, b.cpSrv.URL+"/v1/agents/"+agent, nil, nil); code >= 300 {
		t.Fatalf("delete the agent: %d %s", code, raw)
	}
	if n := count(); n != 0 {
		t.Fatalf("%d threads' files left after their agent was deleted", n)
	}
}

// Two control-plane processes share Postgres and Redis, and agents run on a cluster that
// joined with a token. Its stream ends at one instance and its requests reach the other,
// whichever runs the turn, and then instances stop in the middle of turns.
func TestE2E_SeveralInstancesWithAConnectedCluster(t *testing.T) {
	pgURL, redisAddr := os.Getenv("YAAF_TEST_DATABASE_URL"), os.Getenv("YAAF_TEST_REDIS_ADDR")
	if pgURL == "" || redisAddr == "" {
		t.Skip("set YAAF_TEST_DATABASE_URL (Postgres with pgvector) and YAAF_TEST_REDIS_ADDR")
	}
	bin := buildBinary(t, "../control-plane/cmd/yaaf-controlplane")
	planeBin := buildBinary(t, "../runtime/cmd/yaaf-dataplane")
	sims := simulators.Start()
	defer sims.Close()
	sims.AutoApproveAuthorize = true

	// The address the cluster connects to: streams and other requests go to different
	// instances.
	addrA, addrB := freeAddr(t), freeAddr(t)
	var streams, requests atomic.Value
	streams.Store(addrA)
	requests.Store(addrB)
	front := httptest.NewServer(readBodyFirst(&httputil.ReverseProxy{FlushInterval: -1, ErrorLog: log.New(io.Discard, "", 0), Rewrite: func(r *httputil.ProxyRequest) {
		to := requests.Load().(string)
		if strings.HasSuffix(r.In.URL.Path, "/stream") {
			to = streams.Load().(string)
		}
		r.SetURL(&url.URL{Scheme: "http", Host: to})
	}}))
	t.Cleanup(front.Close) // after the agent plane, whose stream would keep it open

	env := []string{
		"YAAF_DATABASE_URL=" + testDatabase(t, pgURL), "YAAF_REDIS_ADDR=" + redisAddr,
		"YAAF_PUBLIC_URL=http://" + addrB, "YAAF_INSTANCE_TIMEOUT_SECONDS=3",
	}
	b := startInstance(t, bin, addrB, sims, env...)
	a := startInstance(t, bin, addrA, sims, env...)

	joined := b.postJSON("/v1/fleet/clusters", map[string]any{
		"name": "vpc", "clusterId": "vpc", "target": "kubernetes", "mode": "guided", "controlPlaneUrl": front.URL,
	}, http.StatusCreated)
	token, _ := joined["joinToken"].(string)
	planeLog, err := os.Create(filepath.Join(t.TempDir(), "plane.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer planeLog.Close()
	plane := exec.Command(planeBin, "-control-plane", front.URL, "-cluster-id", "vpc", "-data-dir", tempDataDir(t), "-repo-root", "..")
	plane.Stdout, plane.Stderr = planeLog, planeLog
	plane.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "YAAF_CLUSTER_TOKEN=" + token, "YAAF_ALLOW_PRIVATE_MCP_URLS=1",
		"OPENAI_BASE_URL=" + sims.OpenAIBaseURL(), "OPENAI_API_KEY=sim-openai-key",
	}
	if err := plane.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = plane.Process.Kill()
		_ = plane.Wait()
		if t.Failed() {
			raw, _ := os.ReadFile(planeLog.Name())
			t.Logf("log of the agent plane:\n%s", raw)
		}
	})
	waitStatus := func(in *instance, want string) {
		t.Helper()
		var got any
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			_, _, raw := doJSONWithHeaders(t, http.MethodGet, in.cpSrv.URL+"/v1/fleet/clusters", nil, nil)
			var out struct {
				Clusters []struct{ ID, Status string }
			}
			_ = json.Unmarshal(raw, &out)
			for _, c := range out.Clusters {
				if c.ID == "vpc" {
					if got = c.Status; got == want {
						return
					}
				}
			}
		}
		t.Fatalf("the cluster is %v, want %s", got, want)
	}
	waitStatus(b, "online")
	waitStatus(a, "online")

	b.postJSON("/v1/oauth/providers", map[string]any{
		"name": "github", "clientId": "yaaf-client-id", "clientSecret": "yaaf-client-secret",
		"authUrl": sims.OAuthAuthURL(), "tokenUrl": sims.OAuthTokenURL(), "scopes": []string{"repo:read", "issues:write"},
	}, http.StatusCreated)
	agent := b.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "in-the-vpc"},
		Instructions: spec.InstructionsSpec{System: "Help the user."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessOpenAIAgents, Model: "gpt-4.1", ClusterID: "vpc"},
		Tools: spec.ToolsSpec{
			MCPServers: []spec.MCPServerSpec{{
				Name: "github", URL: sims.GitHubMCPURL(),
				Auth: spec.MCPAuthSpec{Type: "end-user-oauth", Provider: "github", Scopes: []string{"repo:read", "issues:write"}},
			}},
			BuiltIn:    spec.BuiltInToolsSpec{Memory: true, Workspace: spec.WorkspacePolicy{Enabled: true}},
			AppActions: []spec.AppActionSpec{{Name: "open_record", Description: "Open a record in the app"}},
		},
		Policies: spec.PoliciesSpec{Approvals: spec.ApprovalPolicy{RequireApprovalFor: []string{"github:create_issue"}}},
	}, http.StatusCreated)["id"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	thread := b.postJSON("/v1/threads", map[string]any{"agentId": agent, "endUserId": "carol"}, http.StatusCreated)["id"].(string)
	events := b.openSSE(ctx, thread, 0)
	send := func(in *instance, text string) string {
		return in.postJSON("/v1/threads/"+thread+"/messages", map[string]any{"content": text}, http.StatusAccepted)["runId"].(string)
	}
	waitFor := func(run, typ string) protocol.CanonicalEvent {
		t.Helper()
		timeout := time.After(20 * time.Second)
		for {
			select {
			case ev := <-events:
				if ev.RunID == run && ev.Type == typ {
					return ev
				}
				if ev.RunID == run && ev.Type == protocol.EventRunFailed {
					t.Fatalf("run failed: %v", ev.Payload)
				}
			case <-timeout:
				t.Fatalf("no %s for %s", typ, run)
			}
		}
	}
	finish := func(run, want string) {
		t.Helper()
		if got := finalTextOf(waitForRunCompletion(t, events, run, nil)); !strings.Contains(got, want) {
			t.Fatalf("answer %q, want %q in it", got, want)
		}
	}
	approve := func(run string, ev protocol.CanonicalEvent) {
		b.postJSON("/v1/runs/"+run+"/approvals/"+ev.Payload["callId"].(string), map[string]any{"approved": true}, http.StatusOK)
	}

	// On B, which gets the plane's requests but doesn't have its stream, and then on A,
	// which has the stream but doesn't get the requests.
	run := send(b, "check github")
	resp, err := http.Get(waitFor(run, protocol.EventAuthRequired).Payload["connectUrl"].(string))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	finish(run, "yaaf-dev/yaaf")
	finish(send(a, "write file"), "Tool completed")
	finish(send(b, "read file"), "Project Phoenix")
	run = send(a, "create issue")
	approve(run, waitFor(run, protocol.EventApprovalRequired))
	finish(run, "Created GitHub issue")
	for _, in := range []*instance{a, b} { // the app the agent is embedded in answers on B
		run = in.postJSON("/v1/threads/"+thread+"/messages", map[string]any{"content": "open record", "appActions": []string{"open_record"}}, http.StatusAccepted)["runId"].(string)
		call := waitFor(run, protocol.EventActionRequired)
		b.postJSON("/v1/runs/"+run+"/actions/"+call.Payload["callId"].(string), map[string]any{"output": "opened"}, http.StatusOK)
		finish(run, "opened")
	}

	// The instance with the stream and the plane's open requests shuts down while B's turn
	// waits for an approval. The plane moves to B.
	requests.Store(addrA)
	run = send(b, "create issue")
	ev := waitFor(run, protocol.EventApprovalRequired)
	if err := a.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-a.exit:
		if err != nil {
			t.Fatalf("A: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("A did not exit")
	}
	streams.Store(addrB)
	requests.Store(addrB)
	approve(run, ev)
	finish(run, "Created GitHub issue")
	// This turn may start before the plane has reconnected.
	finish(send(b, "read file"), "Project Phoenix")
	waitStatus(b, "online")

	// The instance running a turn dies: the turn fails, once, and the thread goes on.
	a = startInstance(t, bin, addrA, sims, env...)
	run = send(a, "create issue")
	waitFor(run, protocol.EventApprovalRequired)
	if err := a.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if rec := waitRunTerminal(t, b.testEnv, run); rec["status"] != "failed" {
		t.Fatalf("interrupted turn: %v", rec)
	}
	finish(send(b, "read file"), "Project Phoenix")
}
