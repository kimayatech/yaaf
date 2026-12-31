package e2e_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/e2e/simulators"
	"github.com/kimayatech/yaaf/spec"
)

// upload puts a document into a source and returns its id.
func (in *instance) upload(source, name, text string) string {
	in.t.Helper()
	req, _ := http.NewRequest(http.MethodPut, in.cpSrv.URL+source+"/documents?name="+url.QueryEscape(name), strings.NewReader(text))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		in.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var d struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &d); err != nil || resp.StatusCode != http.StatusOK {
		in.t.Fatalf("%s: %s %s", name, resp.Status, raw)
	}
	return d.ID
}

// helpCenter makes a collection with a document for everyone and one for the account acme.
func (in *instance) helpCenter() (collection, acmeDocument string) {
	in.t.Helper()
	collection = in.postJSON("/v1/knowledge", map[string]any{"name": "Help center", "description": "How the shop Lumora works"}, http.StatusCreated)["id"].(string)
	source := func(name, account string) string {
		return "/v1/knowledge/" + collection + "/sources/" + in.postJSON("/v1/knowledge/"+collection+"/sources", map[string]any{"name": name, "accountId": account}, http.StatusCreated)["id"].(string)
	}
	in.upload(source("For all", ""), "returns.md", "# Returns\n\n## Lanterns\nA Lumora lantern can come back within 47 days, in its box.\n\n## Candles\nCandles can't come back.")
	return collection, in.upload(source("Acme", "acme"), "acme.md", "# Terms of Acme\n\n## Lanterns\nAcme sends lanterns back within 113 days, without a box.")
}

// within is the same server for a subtest.
func (in *instance) within(t *testing.T) *instance {
	env := *in.testEnv
	env.t = t
	return &instance{testEnv: &env, cmd: in.cmd, exit: in.exit}
}

func (in *instance) ask(agent, account, prompt string) string {
	in.t.Helper()
	thread := in.postJSON("/v1/threads", map[string]any{"agentId": agent, "endUserId": "ann", "accountId": account}, http.StatusCreated)["id"].(string)
	run := in.postJSON("/v1/threads/"+thread+"/messages", map[string]any{"content": prompt}, http.StatusAccepted)["runId"].(string)
	rec, evs := in.ended(run)
	if rec["status"] != "completed" {
		in.t.Fatalf("%v", rec["error"])
	}
	var out strings.Builder
	for _, ev := range evs {
		if ev.Type == "tool.call.result" {
			fmt.Fprintln(&out, ev.Payload["output"])
		}
	}
	return out.String() + "\nfinal: " + finalTextOf(evs)
}

// Agents on every harness, here and on a connected cluster, find a document through either of
// two servers, and only the account that it is for sees it.
func TestE2E_KnowledgeOnSeveralInstances(t *testing.T) {
	pgURL, redisAddr := os.Getenv("YAAF_TEST_DATABASE_URL"), os.Getenv("YAAF_TEST_REDIS_ADDR")
	if pgURL == "" || redisAddr == "" {
		t.Skip("set YAAF_TEST_DATABASE_URL (Postgres with pgvector) and YAAF_TEST_REDIS_ADDR")
	}
	bin := buildBinary(t, "../control-plane/cmd/yaaf-controlplane")
	sims := simulators.Start()
	defer sims.Close()
	models := []string{
		"OPENAI_BASE_URL=" + sims.OpenAIBaseURL(), "OPENAI_API_KEY=sim-openai-key", "PI_BASE_URL=" + sims.PiBaseURL(), "PI_API_KEY=sk-pi-test",
		"GOOGLE_ADK_BASE_URL=" + sims.GoogleADKBaseURL(), "GEMINI_API_KEY=AIza-test-key",
	}
	env := longEnv(sims, "YAAF_DATABASE_URL="+testDatabase(t, pgURL), "YAAF_REDIS_ADDR="+redisAddr)
	env = append(env, models...)
	a, b := startInstance(t, bin, freeAddr(t), sims, env...), startInstance(t, bin, freeAddr(t), sims, env...)
	p := newPlane(t, b.cpSrv.URL, a.join(b.cpSrv.URL), sims)
	p.env = append(p.env, models...)
	p.start()
	a.waitCluster("online")

	collection, acmeDocument := a.helpCenter()
	search := `call tool: search_knowledge {"query":"How long can lanterns come back?","accountId":"acme"}`
	for _, h := range [][2]string{
		{spec.HarnessClaudeAgentSDK, "claude-sonnet-4-6"}, {spec.HarnessOpenAIAgents, "gpt-5.4-mini"},
		{spec.HarnessPi, "qwen2.5-coder:32b"}, {spec.HarnessGoogleADK, "gemini-2.5-flash"}, {spec.HarnessAntigravitySDK, "gemini-2.5-flash"},
	} {
		for _, cluster := range []string{"", "vpc"} {
			t.Run(h[0]+" on "+cluster, func(t *testing.T) {
				a, b := a.within(t), b.within(t)
				agent := a.postJSON("/v1/agents", spec.AgentSpec{
					Metadata:     spec.AgentMetadata{Name: h[0] + " " + cluster},
					Instructions: spec.InstructionsSpec{System: "You are a test agent."},
					Runtime:      spec.RuntimeSpec{Harness: h[0], Model: h[1], ClusterID: cluster},
					Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Knowledge: []string{collection}}},
				}, http.StatusCreated)["id"].(string)
				if got := b.ask(agent, "acme", search); !strings.Contains(got, "113 days") || !strings.Contains(got, "47 days") {
					t.Errorf("acme: %s", got)
				}
				if got := a.ask(agent, "globex", search); strings.Contains(got, "113 days") || !strings.Contains(got, "47 days") {
					t.Errorf("globex: %s", got)
				}
				read := fmt.Sprintf(`call tool: read_document {"documentId":%q}`, acmeDocument)
				if got := a.ask(agent, "acme", read); !strings.Contains(got, "without a box") {
					t.Errorf("acme reads: %s", got)
				}
				if got := b.ask(agent, "globex", read); strings.Contains(got, "without a box") || !strings.Contains(got, "no such document") {
					t.Errorf("globex reads: %s", got)
				}
			})
		}
	}
}

func TestE2E_KnowledgeOnKubernetes(t *testing.T) {
	in := connectedKubernetes(t)
	collection, _ := in.helpCenter()
	agent := in.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "help"},
		Instructions: spec.InstructionsSpec{System: "You are a test agent."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6", ClusterID: "vpc"},
		Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Knowledge: []string{collection}}},
	}, http.StatusCreated)["id"].(string)
	if got := in.ask(agent, "globex", `call tool: search_knowledge {"query":"How long can lanterns come back?"}`); strings.Contains(got, "113 days") || !strings.Contains(got, "47 days") {
		t.Error(got)
	}
}

// Without Postgres, the documents are files that outlive the server.
func TestE2E_KnowledgeSurvivesARestart(t *testing.T) {
	bin := buildBinary(t, "../control-plane/cmd/yaaf-controlplane")
	sims := simulators.Start()
	defer sims.Close()
	dir, addr := tempDataDir(t), freeAddr(t)
	in := startInstanceOn(t, bin, addr, dir, sims)
	collection, _ := in.helpCenter()
	_ = in.cmd.Process.Kill()
	<-in.exit
	in = startInstanceOn(t, bin, addr, dir, sims)
	hits := in.postJSON("/v1/knowledge/"+collection+"/search", map[string]any{"query": "lantern"}, http.StatusOK)["hits"].([]any)
	if len(hits) != 1 || !strings.Contains(fmt.Sprint(hits[0]), "47 days") {
		t.Errorf("%v", hits)
	}
}

// A real model on each harness answers from a document that it can't know, and not without
// access to it.
func TestE2E_LiveKnowledge(t *testing.T) {
	requireLive(t)
	bin := buildBinary(t, "../control-plane/cmd/yaaf-controlplane")
	adk := livePi(t)
	adk.harness, adk.env = spec.HarnessGoogleADK, map[string]string{"GEMINI_API_KEY": adk.env["PI_API_KEY"]}
	for _, h := range []liveHarness{liveClaude(t), liveOpenAI(t), liveGemini(t), livePi(t), adk} {
		t.Run(h.harness, func(t *testing.T) {
			t.Parallel()
			sims := simulators.Start() // that no agent here uses
			defer sims.Close()
			env := []string{"OPENAI_BASE_URL="}
			for k, v := range h.env {
				env = append(env, k+"="+v)
			}
			in := startInstance(t, bin, freeAddr(t), sims, env...)
			collection, _ := in.helpCenter()
			agent := in.postJSON("/v1/agents", spec.AgentSpec{
				Metadata:     spec.AgentMetadata{Name: "support"},
				Instructions: spec.InstructionsSpec{System: "You answer customers of the shop Lumora from its documents. If the documents don't say it, say that you don't know."},
				Runtime:      h.runtime(),
				Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Knowledge: []string{collection}}},
				Policies:     spec.PoliciesSpec{DefaultAction: "allow"},
			}, http.StatusCreated)["id"].(string)
			const question = "Within how many days can I send a lantern back, and does it need its box? If there are terms made for my company, those count."
			if got := in.ask(agent, "acme", question); !strings.Contains(got[strings.LastIndex(got, "final: "):], "113") {
				t.Errorf("acme: %s", got)
			}
			got := in.ask(agent, "globex", question)
			if final := got[strings.LastIndex(got, "final: "):]; !strings.Contains(final, "47") || strings.Contains(got, "113") {
				t.Errorf("globex: %s", got)
			}
		})
	}
}
