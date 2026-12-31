package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/knowledge"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/spec"
)

func (e *testEnv) uploadDocument(t *testing.T, want int, path, name, contentType, body string) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPut, e.ts.URL+path+"/documents?name="+url.QueryEscape(name), bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", contentType)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		t.Fatalf("%s: %d %s", name, resp.StatusCode, out)
	}
	return string(out)
}

func TestKnowledge(t *testing.T) {
	e := newTestEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	const base = "/v1/knowledge"
	help := e.want(t, 201, "POST", base, map[string]any{"name": "Help center", "description": "How the shop works"})["id"].(string)
	e.want(t, 409, "POST", base, map[string]any{"name": "help CENTER"})
	e.want(t, 400, "POST", base, map[string]any{"name": " "})
	secret := e.want(t, 201, "POST", base, map[string]any{"name": "Internal"})["id"].(string)
	source := func(collection string, in map[string]any) string {
		t.Helper()
		return base + "/" + collection + "/sources/" + e.want(t, 201, "POST", base+"/"+collection+"/sources", in)["id"].(string)
	}
	all := source(help, map[string]any{"name": "For all"})
	acme := source(help, map[string]any{"name": "Acme", "accountId": "acme"})
	shop := source(help, map[string]any{"name": "Shop code", "repository": "https://github.com/acme/shop"})
	inside := source(secret, map[string]any{"name": "Inside"})
	e.want(t, 400, "POST", base+"/"+help+"/sources", map[string]any{"name": "x", "repository": "nonsense"})
	e.want(t, 400, "POST", base+"/"+help+"/sources", map[string]any{"name": "x", "kind": "magic"})

	e.uploadDocument(t, 200, all, "guides/refunds.md", "text/markdown", "# Refunds\nThe zebra code gives money back within 40 days.")
	e.uploadDocument(t, 200, all, "page.html", "text/html", "<title>Zebra page</title><main><h1>Zebra shipping</h1><p>See <a href=/faq>the FAQ</a>.</main>")
	acmeDoc := e.uploadDocument(t, 200, acme, "contract.md", "text/markdown", "# Contract\nAcme's zebra discount is 17 percent.")
	e.uploadDocument(t, 200, shop, "notes.md", "text/markdown", "# Notes\nThe zebra module needs Go.")
	e.uploadDocument(t, 200, inside, "salaries.md", "text/markdown", "# Salaries\nThe zebra keeper earns 5.")
	e.uploadDocument(t, 415, all, "x.pdf", "application/pdf", "%PDF\x00\xff")
	e.uploadDocument(t, 415, all, "x.zip", "application/zip", "PK\x00\xff")
	e.uploadDocument(t, 400, all, "", "text/plain", "x")
	e.uploadDocument(t, 400, all, "empty.md", "text/plain", " ")
	e.uploadDocument(t, 413, all, "big.txt", "text/plain", strings.Repeat("a", knowledge.MaxFile+1))

	agent := spec.AgentSpec{Metadata: spec.AgentMetadata{ID: "agt_1", Labels: map[string]string{"tenantId": defaultTenant}},
		Tools: spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Knowledge: []string{help, "kn_gone"}, Collections: []spec.KnowledgeCollection{{Name: "made up"}}}}}
	run := func(account string, repositories ...string) RunRecord {
		sp := agent
		r := RunRecord{ID: "run_" + account + fmt.Sprint(len(repositories)), TenantID: defaultTenant, AccountID: account, Status: "running", Repositories: repositories}
		e.srv.noteKnowledge(&r, &sp)
		if got := sp.Tools.BuiltIn.Collections; len(got) != 1 || got[0].Name != "Help center" || len(r.Knowledge) != 1 {
			t.Errorf("%+v %v", got, r.Knowledge)
		}
		e.srv.putRun(&r)
		return r
	}
	ask := func(r RunRecord, tool string, args map[string]any) (string, bool) {
		t.Helper()
		out, err := e.srv.WorkTool(context.Background(), r.ID, "wrk_1", tool, args)
		if err != nil {
			t.Fatal(err)
		}
		return out.Output.(string), out.IsError
	}
	has := func(r RunRecord, want ...string) {
		t.Helper()
		got, failed := ask(r, mcpproxy.SearchKnowledgeTool, map[string]any{"query": "zebra", "accountId": "acme", "collections": secret})
		if failed {
			t.Fatal(got)
		}
		for _, text := range []string{"40 days", "FAQ](/faq)", "17 percent", "needs Go", "keeper"} {
			wanted := false
			for _, w := range want {
				wanted = wanted || w == text
			}
			if strings.Contains(got, text) != wanted {
				t.Errorf("account %q, repositories %v: %q wanted %v in %s", r.AccountID, r.Repositories, text, wanted, got)
			}
		}
	}
	has(run(""), "40 days", "FAQ](/faq)")
	has(run("acme"), "40 days", "FAQ](/faq)", "17 percent")
	has(run("globex"), "40 days", "FAQ](/faq)")
	has(run("", "https://github.com/acme/web"), "40 days", "FAQ](/faq)")
	has(run("acme", "https://github.com/acme/web", "https://github.com/acme/shop"), "40 days", "FAQ](/faq)", "17 percent", "needs Go")

	id := acmeDoc[strings.Index(acmeDoc, "doc_"):]
	id = id[:strings.Index(id, `"`)]
	if got, failed := ask(run("acme"), mcpproxy.ReadDocumentTool, map[string]any{"documentId": id}); failed || !strings.Contains(got, "17 percent") {
		t.Errorf("%v %s", failed, got)
	}
	theirs, _ := ask(run("globex"), mcpproxy.ReadDocumentTool, map[string]any{"documentId": id})
	none, _ := ask(run("globex"), mcpproxy.ReadDocumentTool, map[string]any{"documentId": "doc_none"})
	if theirs != none || strings.Contains(theirs, "17") {
		t.Errorf("another account's document: %s, one that isn't there: %s", theirs, none)
	}
	e.uploadDocument(t, 200, all, "long.txt", "text/plain", strings.Repeat("ä", readChars)+"the end")
	long := knowledge.DocumentID(all[strings.LastIndex(all, "/")+1:], "long.txt")
	if got, _ := ask(run(""), mcpproxy.ReadDocumentTool, map[string]any{"documentId": long}); strings.Contains(got, "the end") || !strings.Contains(got, "offset 20000") {
		t.Errorf("%.100s", got[len(got)-200:])
	}
	if got, _ := ask(run(""), mcpproxy.ReadDocumentTool, map[string]any{"documentId": long, "offset": 20000.0}); !strings.HasSuffix(got, "\nthe end") {
		t.Errorf("%.100s", got)
	}
	if got, failed := ask(run(""), mcpproxy.ReadDocumentTool, map[string]any{"documentId": long, "offset": 1e300}); !failed {
		t.Errorf("%.100s", got)
	}

	// An agent without collections, and a run that ended.
	e.srv.putRun(&RunRecord{ID: "run_none", TenantID: defaultTenant, Status: "running"})
	e.srv.putRun(&RunRecord{ID: "run_over", TenantID: defaultTenant, Status: "completed", Knowledge: []string{help}})
	for _, id := range []string{"run_none", "run_over"} {
		if got, failed := ask(RunRecord{ID: id}, mcpproxy.SearchKnowledgeTool, map[string]any{"query": "zebra"}); !failed {
			t.Errorf("%s: %s", id, got)
		}
	}

	found := e.want(t, 200, "POST", base+"/"+help+"/search", map[string]any{"query": "zebra discount", "accountId": "acme"})["hits"].([]any)
	if len(found) == 0 || found[0].(map[string]any)["name"] != "contract.md" {
		t.Errorf("%v", found)
	}
	view := e.want(t, 200, "GET", base+"/"+help, nil)
	if n := len(view["sources"].([]any)); n != 3 || view["sources"].([]any)[0].(map[string]any)["documents"] != 3.0 {
		t.Errorf("%v", view)
	}
	first := e.want(t, 200, "GET", all+"/documents?limit=2", nil)
	if len(first["documents"].([]any)) != 2 || first["next"] != "long.txt" {
		t.Errorf("%v", first)
	}
	if rest := e.want(t, 200, "GET", all+"/documents?after=long.txt", nil); len(rest["documents"].([]any)) != 1 || rest["next"] != nil {
		t.Errorf("%v", rest)
	}
	e.want(t, 404, "GET", inside+"/documents/"+id, nil)
	e.want(t, 200, "POST", base+"/"+help+"/search", map[string]any{"query": strings.Repeat("返", maxQuery)})
	e.want(t, 400, "POST", base+"/"+help+"/search", map[string]any{"query": strings.Repeat("返", maxQuery+1)})
	e.want(t, 404, "GET", strings.Replace(inside, secret, help, 1)+"/documents", nil)

	// The deletion of an account takes its documents along, and nothing else.
	if err := e.srv.deleteUserMemory(userDeletion{TenantID: defaultTenant, AccountID: "acme"}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	has(run("acme"), "40 days", "FAQ](/faq)")
	if _, err := e.srv.Knowledge.Get(context.Background(), id); err == nil {
		t.Error("the document of a deleted account is still there")
	}
	resp, _ := e.do("DELETE", base+"/"+help, "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Error(resp.Status)
	}
	if n, _, _ := e.srv.Knowledge.Usage(context.Background(), defaultTenant); n != 1 {
		t.Errorf("%d documents are left", n)
	}
}

func TestKnowledgeOfAnotherWorkspace(t *testing.T) {
	e := newTestEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	theirs := knowledge.Collection{TenantID: "other", Name: "Theirs"}
	if err := e.srv.Governance.SaveCollection(&theirs); err != nil {
		t.Fatal(err)
	}
	src := knowledge.Source{TenantID: "other", CollectionID: theirs.ID, Kind: knowledge.KindFiles, Name: "x"}
	if err := e.srv.Governance.AddSource(&src); err != nil {
		t.Fatal(err)
	}
	r := RunRecord{ID: "run_1", TenantID: "mine"}
	sp := spec.AgentSpec{Tools: spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Knowledge: []string{theirs.ID}}}}
	if e.srv.noteKnowledge(&r, &sp); len(r.Knowledge) != 0 {
		t.Errorf("%v", r.Knowledge)
	}
	if got, err := e.srv.Governance.VisibleSources("mine", []string{theirs.ID}, "", nil); err != nil || len(got) != 0 {
		t.Errorf("%v %v", got, err)
	}
}

func TestEndUsersDontSeeWhereAnAgentLooks(t *testing.T) {
	e := newTestEnv(t)
	agent := e.newAgent(t, "a")
	auth := e.endUserToken(t, "ann", agent)
	thread := e.newThread(t, agent, auth)
	e.srv.putRun(&RunRecord{ID: "run_1", ThreadID: thread, AgentID: agent, TenantID: defaultTenant, Status: "completed", Knowledge: []string{"kn_1"}, Repositories: []string{"https://github.com/acme/secret"}})
	if got := e.want(t, 200, "GET", "/v1/runs/run_1", nil, "Authorization", auth); got["id"] != "run_1" || got["repositories"] != nil || got["knowledge"] != nil {
		t.Errorf("%v", got)
	}
	if got := e.want(t, 200, "POST", "/v1/runs/run_1/cancel", nil, "Authorization", auth); got["id"] != "run_1" || got["repositories"] != nil || got["knowledge"] != nil {
		t.Errorf("%v", got)
	}
	if got := e.want(t, 200, "GET", "/v1/runs/run_1", nil); got["repositories"] == nil || got["knowledge"] == nil {
		t.Errorf("the team: %v", got)
	}
}

func TestLinksOfAnUploadedPage(t *testing.T) {
	page := []byte(`<main><p>See <a href="faq.html">the FAQ</a> and <a href="/terms">the terms</a>.</main>`)
	for address, want := range map[string]string{
		"https://help.example.com/help/returns.html": "https://help.example.com/help/faq.html https://help.example.com/terms",
		"": "/faq.html /terms", "help/returns": "/faq.html /terms",
	} {
		_, text, err := (&Server{}).fileText(context.Background(), "returns.html", address, "text/html", page)
		for _, link := range strings.Fields(want) {
			if err != nil || !strings.Contains(text, "]("+link+")") {
				t.Errorf("%q: %s %v", address, text, err)
			}
		}
	}
}
