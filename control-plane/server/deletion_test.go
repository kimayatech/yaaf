package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/jobs"
	"github.com/kimayatech/yaaf/control-plane/persist"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/control-plane/work"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
)

// storage is what a server keeps its data in, and a way to search all of it.
type storage struct {
	env  *testEnv
	turn *heldDriver
	// find returns where text occurs, apart from marks of what was deleted.
	find func(text string) []string
}

func withOpenSignup(t *testing.T, e *testEnv) {
	t.Helper()
	e.srv.Governance.SetEnforceAuth(true)
	e.srv.Governance.RegisterAPIKey("root", enterprise.Principal{Subject: "root", Role: enterprise.RoleAdmin})
	openSignup(t, e, enterprise.SSOConfig{})
}

func fileStorage(t *testing.T) storage {
	dir := t.TempDir()
	st, err := store.New(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	v := vault.New("test-secret", "http://127.0.0.1")
	if err := v.AttachFile(filepath.Join(dir, "vault.json")); err != nil {
		t.Fatal(err)
	}
	dp, err := dataplane.New(dataplane.Config{DataDir: filepath.Join(dir, "plane"), RepoRoot: "../..", MemoryStore: st})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dp.Close(context.Background()) })
	p, err := persist.NewFile(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	e, d := heldServer(t, st, broker.New(), dp, v)
	e.persistIn(p)
	e.srv.Fleet.AttachState(p)
	e.srv.Jobs.AttachStore(jobs.NewPersistenceJobStore(p))
	if err := e.srv.Scheduler.UsePersistence(p); err != nil {
		t.Fatal(err)
	}
	e.srv.Channels.AttachState(p)
	return storage{env: e, turn: d, find: func(text string) (out []string) {
		err := filepath.WalkDir(dir, func(path string, f fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // removed while this looked, so not left behind
			}
			if err != nil || strings.Contains(path, enterprise.StateDeletedWorkspace) || strings.Contains(path, stateAgentDeletion) || strings.Contains(path, enterprise.StateUserDeletion) {
				return err
			}
			if strings.Contains(path, text) {
				out = append(out, path)
			}
			if f.Type().IsRegular() {
				b, err := os.ReadFile(path)
				if err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
				if bytes.Contains(b, []byte(text)) {
					out = append(out, "in "+path)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}}
}

// testDatabase is a new, migrated Postgres database.
func testDatabase(t *testing.T) *sql.DB {
	t.Helper()
	server := os.Getenv("YAAF_TEST_DATABASE_URL")
	if server == "" {
		t.Skip("set YAAF_TEST_DATABASE_URL")
	}
	admin, err := sql.Open("pgx", server)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("yaaf_server_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP DATABASE " + name + " WITH (FORCE)")
		_ = admin.Close()
	})
	u, err := url.Parse(server)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	db, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	return db
}

func postgresStorage(t *testing.T) storage {
	db := testDatabase(t)
	st := store.NewPostgresStore(db)
	dp, err := dataplane.New(dataplane.Config{DataDir: t.TempDir(), RepoRoot: "../..", ObjectStore: store.SnapshotStore{DB: db}, MemoryStore: st})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dp.Close(context.Background()) })
	v := vault.New("test-secret", "http://127.0.0.1")
	if err := v.AttachPostgres(db); err != nil {
		t.Fatal(err)
	}
	p := &persist.Postgres{DB: db}
	e, d := heldServer(t, st, broker.New(), dp, v)
	e.persistIn(p)
	e.srv.Fleet.AttachState(p)
	e.srv.Jobs.AttachStore(jobs.NewPostgresJobStore(db))
	if err := e.srv.Scheduler.UsePersistence(p); err != nil {
		t.Fatal(err)
	}
	e.srv.Channels.AttachState(p)
	return storage{env: e, turn: d, find: func(text string) (out []string) {
		rows, err := db.Query(`SELECT tablename FROM pg_tables WHERE schemaname = 'public'`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var tables []string
		for rows.Next() {
			var table string
			if err := rows.Scan(&table); err != nil {
				t.Fatal(err)
			}
			tables = append(tables, table)
		}
		if len(tables) < 10 {
			t.Fatalf("tables: %v", tables)
		}
		for _, table := range tables {
			where := ""
			if table == "control_plane_state" {
				where = " AND kind NOT IN ('" + enterprise.StateDeletedWorkspace + "', '" + stateAgentDeletion + "', '" + enterprise.StateUserDeletion + "')"
			}
			var n int
			if err := db.QueryRow(`SELECT count(*) FROM `+table+` t WHERE position($1 in t::text) > 0`+where, text).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n > 0 {
				out = append(out, fmt.Sprintf("%d rows of %s", n, table))
			}
		}
		return out
	}}
}

// customer is an organization that has used everything, with ids and texts that must be
// gone once it is deleted.
type customer struct {
	admin         person
	org, agent    string
	thread        string
	marks, tenant []string
}

func (st storage) customer(t *testing.T, name string) customer {
	t.Helper()
	e, s := st.env, st.env.srv
	c := customer{admin: e.signIn("boss@" + name + ".test")}
	c.org = c.admin.org()
	second := c.admin.must(201, "POST", "/v1/workspaces", map[string]any{"name": name + " second"}, "")["id"].(string)
	c.tenant = []string{c.admin.home, second}
	c.marks = append(c.marks, c.org)
	for _, ws := range c.tenant {
		agent := c.admin.must(201, "POST", "/v1/agents", map[string]any{
			"metadata":     map[string]any{"name": name + " agent"},
			"instructions": map[string]any{"system": "help"},
			"runtime":      map[string]any{"harness": "claude-agent-sdk", "model": "m"},
		}, ws)["id"].(string)
		tr, err := s.Store.CreateThread(agent, "user-of-"+name)
		if err != nil {
			t.Fatal(err)
		}
		c.agent, c.thread = agent, tr.ID
		c.marks = append(c.marks, ws, agent, tr.ID)
		dir := s.DataPlane.WorkspaceDir(tr.ID)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("notes of "+name), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := s.DataPlane.SaveFiles(tr.ID); err != nil {
			t.Fatal(err)
		}
		rec, _ := s.Store.GetAgent(agent)
		run := s.launchRun(tr.ID, rec.ActiveSpec(), "", "a question from "+name, "")
		st.turn.nextStart(t)
		st.turn.finish <- struct{}{}
		e.waitStatus(run.ID, "completed")
		c.marks = append(c.marks, run.ID)
		s.Governance.SaveEval(enterprise.Eval{ID: enterprise.NewEvalID(), TenantID: ws, AgentID: agent, Name: "eval of " + name, Status: "completed", CreatedAt: time.Now().UTC()})
		if _, err := s.Scheduler.Create(jobs.Schedule{TenantID: ws, AgentID: agent, EndUserID: "u", Prompt: "every day for " + name, CronExpr: "0 9 * * *", Enabled: true}); err != nil {
			t.Fatal(err)
		}
		s.newTestTrigger(t, enterprise.Trigger{TenantID: ws, AgentID: agent, EndUserID: "u", Prompt: "an event for " + name})
		if err := s.Governance.NewWork(&work.Record{TenantID: ws, AgentID: agent, EndUserID: "u", Title: "work for " + name}); err != nil {
			t.Fatal(err)
		}
		s.Jobs.Enqueue(jobs.Job{TenantID: ws, AgentID: "agt_missing", ThreadID: "none", Prompt: "a job of " + name, MaxAttempts: 1})
		if err := s.Store.PutMemory(mcpproxy.MemoryEntry{ID: "mem_" + ws, Scope: "tenant:" + ws + ":user:u", Key: "k", Value: "a memory of " + name}); err != nil {
			t.Fatal(err)
		}
		if err := s.Vault.StoreWorkspaceSecretForTenant(ws, "TOKEN_"+strings.ToUpper(name), "s3cret", ""); err != nil {
			t.Fatal(err)
		}
		if err := s.Vault.RegisterProviderFor(ws, vault.ProviderConfig{Name: "crm", ClientID: name, AuthURL: "https://crm.example.com/a", TokenURL: "https://crm.example.com/t"}); err != nil {
			t.Fatal(err)
		}
		if err := s.Vault.StoreToken("tenant:"+ws+":user:u", "github", vault.TokenRecord{AccessToken: "x"}); err != nil {
			t.Fatal(err)
		}
		c.admin.must(200, "PUT", "/v1/accounts/client-of-"+name, map[string]any{"name": "a client"}, ws)
		if _, err := s.Store.CreateUserThread(agent, store.EndUser{AccountID: "client-of-" + name, ID: "u"}, false); err != nil {
			t.Fatal(err)
		}
		if err := s.saveUserDeletion(userDeletion{TenantID: ws, AccountID: "client-of-" + name, UserID: "deleted-" + name}); err != nil {
			t.Fatal(err)
		}
		if err := s.Vault.StoreToken(mcpproxy.ScopedEndUser(ws, "client-of-"+name, "u"), "github", vault.TokenRecord{AccessToken: "x"}); err != nil {
			t.Fatal(err)
		}
		c.admin.must(201, "POST", "/v1/api-keys", map[string]any{"name": "key of " + name, "role": "developer"}, ws)
		c.admin.must(201, "POST", "/v1/webhooks", map[string]any{"url": "https://hooks.example.com/" + name}, ws)
		c.admin.must(200, "PUT", "/v1/trace-export", map[string]any{"endpoint": "https://otel.example.com/" + name, "enabled": false}, ws)
		s.noteTraceExport(stateTraceExportTry, ws, traceExport{}, nil, true)
		s.noteTraceExport(stateTraceExportDrop, ws, traceExport{}, nil, true)
		c.admin.must(201, "POST", "/v1/members", map[string]any{"email": "guest@" + name + ".test", "role": "viewer"}, ws)
		c.admin.must(201, "POST", "/v1/fleet/clusters", map[string]any{"name": name + " cluster", "target": "docker", "mode": "guided"}, ws)
		c.admin.must(200, "POST", "/v1/channels/slack/config", map[string]any{"signingSecret": "s", "botToken": "xoxb-" + name, "defaultAgentId": agent}, ws)
		c.admin.must(200, "PUT", "/v1/workspaces/"+ws, map[string]any{"name": name + " renamed"}, ws)
	}
	c.admin.must(201, "POST", "/v1/organizations/"+c.org+"/sso/domains", map[string]any{"domain": "login-" + name + ".test"}, "")
	c.admin.must(200, "PUT", "/v1/organizations/"+c.org+"/sso", map[string]any{"enabled": false, "protocol": "oidc", "issuer": "https://idp.login-" + name + ".test", "clientId": "yaaf", "clientSecret": "shh"}, "")
	c.admin.must(201, "POST", "/v1/organizations/"+c.org+"/sso/scim-token", nil, "")
	if resp, out := e.do("PUT", "/v1/organizations/"+c.org+"/limits", "root", map[string]any{"maxClusters": 9}); resp.StatusCode != 200 {
		t.Fatalf("limits: %v", out)
	}
	return c
}

func TestDeleteOrganization(t *testing.T) {
	for name, open := range map[string]func(*testing.T) storage{"files": fileStorage, "postgres": postgresStorage} {
		t.Run(name, func(t *testing.T) {
			st := open(t)
			e := st.env
			withOpenSignup(t, e)
			gone, stays := st.customer(t, "acmecorp"), st.customer(t, "otherinc")
			// Someone who also belongs to the other organization keeps that.
			stays.admin.must(201, "POST", "/v1/members", map[string]any{"email": "boss@acmecorp.test", "role": "viewer"}, "")
			gone.admin.accept()
			before := map[string]int{}
			for _, mark := range append(append([]string{}, gone.marks...), stays.marks...) {
				if before[mark] = len(st.find(mark)); before[mark] == 0 {
					t.Fatalf("%q isn't stored in the first place", mark)
				}
			}
			path := "/v1/organizations/" + gone.org + "/delete"
			orgName := func(id string) string { o, _ := e.srv.Governance.OrganizationByID(id); return o.Name }
			body := map[string]any{"name": orgName(gone.org)}

			// Who can't, and how not to.
			gone.admin.must(403, "POST", path, body, "")
			_, out := e.do("POST", "/v1/api-keys", "root", map[string]any{"name": "k", "role": "metering"})
			for _, c := range []struct {
				path, key string
				body      any
				want      int
			}{
				{path, out["secret"].(string), body, 403},
				{path, "", body, 401},
				{path, "root", map[string]any{"name": "something else"}, 400},
				{path, "root", map[string]any{}, 400},
				{"/v1/organizations/org_missing/delete", "root", body, 404},
				{"/v1/organizations/" + enterprise.DefaultOrgID + "/delete", "root", map[string]any{"name": orgName(enterprise.DefaultOrgID)}, 400},
			} {
				if resp, out := e.do("POST", c.path, c.key, c.body); resp.StatusCode != c.want {
					t.Fatalf("%s with %q %v: got %d, want %d: %v", c.path, c.key, c.body, resp.StatusCode, c.want, out)
				}
			}

			// A turn that is under way stops.
			rec, _ := e.srv.Store.GetAgent(gone.agent)
			e.srv.launchRun(gone.thread, rec.ActiveSpec(), "", "still working", "")
			st.turn.nextStart(t)

			// A schedule that another instance made a moment ago.
			other := jobs.NewScheduler(nil)
			if err := other.UsePersistence(e.srv.runPersistence()); err != nil {
				t.Fatal(err)
			}
			if _, err := other.Create(jobs.Schedule{TenantID: gone.tenant[0], AgentID: gone.agent, Prompt: "p", CronExpr: "@daily", Enabled: true}); err != nil {
				t.Fatal(err)
			}

			resp, out := e.do("POST", path, "root", body)
			if resp.StatusCode != 200 || out["workspaces"] != 2.0 || out["agents"] != 2.0 || out["clusters"] != 2.0 {
				t.Fatalf("delete: %d %v", resp.StatusCode, out)
			}
			for _, mark := range gone.marks {
				where := st.find(mark)
				if mark == gone.org && len(where) == 1 {
					continue // the operator's audit entry about the deletion
				}
				if len(where) > 0 {
					t.Errorf("%q is still in %v", mark, where)
				}
			}
			for _, text := range []string{"guest@acmecorp", "notes of acmecorp", "question from acmecorp", "job of acmecorp", "acmecorp agent",
				"memory of acmecorp", "key of acmecorp", "acmecorp cluster", "TOKEN_ACMECORP", "hooks.example.com/acmecorp", "acmecorp renamed", "login-acmecorp", "client-of-acmecorp"} {
				if where := st.find(text); len(where) > 0 {
					t.Errorf("%q is still in %v", text, where)
				}
			}
			if marks, err := e.srv.Governance.SharedState().ListState(enterprise.StateUserDeletion); err != nil || len(marks) != 2 {
				t.Errorf("marks of deleted users, of which the other organization has 2: %v %v", marks, err)
			}
			for _, mark := range stays.marks {
				if n := len(st.find(mark)); n < before[mark] {
					t.Errorf("the other organization's %q was in %d places, now in %d", mark, before[mark], n)
				}
			}
			if resp, _ := e.do("POST", path, "root", body); resp.StatusCode != 404 {
				t.Errorf("deleting it again: %d", resp.StatusCode)
			}
			// Nothing in memory either.
			for _, r := range e.srv.listRuns() {
				if r.TenantID == gone.tenant[0] || r.TenantID == gone.tenant[1] {
					t.Errorf("run %s is still listed", r.ID)
				}
			}
			audit, _ := e.srv.Governance.QueryAudit(enterprise.AuditQuery{})
			told := 0
			for _, a := range audit {
				if a.BelongsTo(gone.tenant, nil) {
					t.Errorf("audit entry %+v", a)
				}
				if a.Action == "organization.deleted" && a.ResourceID == gone.org {
					told++
				}
			}
			if told != 1 {
				t.Errorf("%d audit entries about the deletion", told)
			}

			if exports, err := e.srv.Vault.WorkspaceSecretNames("__otel:"); err != nil || len(exports) != 2 {
				t.Errorf("trace export settings, of which the other organization has 2: %v %v", exports, err)
			}
			if hooks, err := e.srv.Vault.WorkspaceSecretNames(webhookSecretName("")); err != nil || len(hooks) != 2 {
				t.Errorf("webhook secrets, of which the other organization has 2: %v %v", hooks, err)
			}

			// What a request that was already past its checks stores is swept away.
			spec := rec.ActiveSpec()
			spec.Metadata.ID, spec.Metadata.Labels = "", map[string]string{"tenantId": gone.tenant[0]}
			lateAgent, err := e.srv.Store.CreateAgent(spec)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.srv.Store.CreateThread(lateAgent.ID, "late"); err != nil {
				t.Fatal(err)
			}
			if err := e.srv.Vault.StoreWorkspaceSecretForTenant(gone.tenant[0], "LATE", "x", ""); err != nil {
				t.Fatal(err)
			}
			if _, err := e.srv.Scheduler.Create(jobs.Schedule{TenantID: gone.tenant[0], AgentID: gone.agent, Prompt: "late", CronExpr: "@daily"}); err != nil {
				t.Fatal(err)
			}
			for _, m := range e.srv.Governance.ListMembers() { // a copy of one, in the deleted workspace
				m.ID, m.TenantID, m.Email = "mem_late", gone.tenant[0], "late@acmecorp.test"
				b, _ := json.Marshal(m)
				if err := e.srv.runPersistence().SaveState(enterprise.StateMember, m.ID, b); err != nil {
					t.Fatal(err)
				}
				break
			}
			if len(st.find(gone.tenant[0])) == 0 {
				t.Fatal("nothing came in late")
			}
			if failed := e.srv.sweepDeleted(t.Context()); len(failed) > 0 {
				t.Fatalf("the sweep failed for %v", failed)
			}
			for _, text := range []string{gone.tenant[0], lateAgent.ID, "late@acmecorp"} {
				if where := st.find(text); len(where) > 0 {
					t.Errorf("%q came in late and is still in %v", text, where)
				}
			}
			if where := st.find("organization.deleted"); len(where) != 1 {
				t.Errorf("the audit entry after the sweep: %v", where)
			}

			// Late writes leave nothing, and the workspace's id can't be taken over.
			g := e.srv.Governance
			g.RecordAudit(enterprise.Principal{TenantID: gone.tenant[0], Subject: "late"}, "late", "x", nil)
			g.RecordUsage(enterprise.UsageRecord{TenantID: gone.tenant[0], RunID: "late", Model: "m"})
			g.SaveEval(enterprise.Eval{ID: "evl_late", TenantID: gone.tenant[0]})
			e.srv.putRun(&RunRecord{ID: "run_late", TenantID: gone.tenant[0], Status: "completed"})
			if where := st.find(gone.tenant[0]); len(where) > 0 {
				t.Errorf("late writes: %v", where)
			}
			if _, err := g.CreateWorkspace(enterprise.Workspace{ID: gone.tenant[1], OrgID: stays.org, Name: "x"}); err == nil {
				t.Error("the deleted workspace's id was given away")
			}
			if _, err := g.CreateWorkspace(enterprise.Workspace{ID: "ws_new", OrgID: gone.org, Name: "x"}); err == nil {
				t.Error("the deleted organization's id was given away")
			}
			g.ExpireDeleted(time.Now().Add(25*time.Hour), nil)
			if err := g.Reload(); err != nil || g.WorkspaceDeleted(gone.tenant[0]) {
				t.Errorf("the marks stay for good (%v)", err)
			}

			// The person is still a member elsewhere, and others go on.
			if role, ok := g.RoleInTenant(stays.admin.home, enterprise.Principal{Email: "boss@acmecorp.test"}); !ok || role != enterprise.RoleViewer {
				t.Errorf("their other membership: %v %v", role, ok)
			}
			if code, _ := gone.admin.do("GET", "/v1/agents", nil, gone.tenant[0]); code < 400 {
				t.Errorf("the old session still opens the workspace: %d", code)
			}
			stays.admin.must(200, "GET", "/v1/agents/"+stays.agent, nil, stays.tenant[1])
		})
	}
}

// failingObjects refuses to delete until it is told otherwise.
type failingObjects struct {
	memObjects
	works bool
}

func (o *failingObjects) DeleteObject(ctx context.Context, key string) error {
	if !o.works {
		return errors.New("bucket is down")
	}
	return o.memObjects.DeleteObject(ctx, key)
}

func TestInterruptedDeletionGoesOn(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	objects, state := &failingObjects{}, enterprise.NewMemoryPersistence()
	e, turn := heldInstance(t, st, broker.New(), objects)
	e.persistIn(state)
	withOpenSignup(t, e)
	c := storage{env: e, turn: turn}.customer(t, "acmecorp")
	org, _ := e.srv.Governance.OrganizationByID(c.org)
	del := func() int {
		resp, _ := e.do("POST", "/v1/organizations/"+c.org+"/delete", "root", map[string]any{"name": org.Name})
		return resp.StatusCode
	}
	if got := del(); got != http.StatusServiceUnavailable {
		t.Fatalf("with the bucket down: %d", got)
	}
	// Closed, but still there to go on with.
	if _, out := e.do("GET", "/v1/organizations/"+c.org, "root", nil); out["deletingAt"] == nil {
		t.Fatalf("organization: %v", out)
	}
	if err := e.srv.usageLimitError(c.tenant[0], "local"); !errors.Is(err, errOwnerDeleted) {
		t.Errorf("a new run: %v", err)
	}
	objects.works = true
	if got := del(); got != 200 {
		t.Fatalf("the second time: %d", got)
	}
	objects.m.Range(func(key, _ any) bool { t.Errorf("file %v is left", key); return true })
	for _, kind := range []string{enterprise.StateOrganization, enterprise.StateRun, "org_deletion", enterprise.StateMember} {
		if left, _ := state.ListState(kind); len(left) > 0 {
			t.Errorf("%s: %s", kind, left)
		}
	}
	entries, _ := state.LoadAudit(time.Time{}, 0)
	for _, a := range entries {
		if a.Action != "organization.deleted" && a.Action != "sso.updated" {
			t.Errorf("audit entry %+v", a)
		}
	}
}

func TestDeletedAgentLeavesNothing(t *testing.T) {
	st := fileStorage(t)
	e := st.env
	withOpenSignup(t, e)
	c := st.customer(t, "acmecorp")
	rec, _ := e.srv.Store.GetAgent(c.agent)
	run := e.srv.launchRun(c.thread, rec.ActiveSpec(), "", "still working", "")
	st.turn.nextStart(t)
	c.admin.must(200, "DELETE", "/v1/agents/"+c.agent, nil, c.tenant[1])
	c.admin.must(404, "GET", "/v1/agents/"+c.agent, nil, c.tenant[1])
	var left []string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if left = append(st.find(c.thread), st.find(run.ID)...); len(left) == 0 || onlyLedger(left) {
			break
		}
	}
	if !onlyLedger(left) {
		t.Errorf("left: %v", left)
	}
	if evals := e.srv.Governance.ListEvals("", c.agent); len(evals) > 0 {
		t.Errorf("evals: %v", evals)
	}
	if n := len(e.srv.Scheduler.List("", c.agent)); n > 0 {
		t.Errorf("%d schedules", n)
	}
	// The workspace's own records and its other data stay.
	if len(st.find("agent.deleted")) != 1 {
		t.Error("the deletion isn't in the audit log")
	}
}

// onlyLedger reports whether what is left is usage and audit entries.
func onlyLedger(where []string) bool {
	for _, w := range where {
		if !strings.HasSuffix(w, "usage.jsonl") && !strings.HasSuffix(w, "audit.jsonl") {
			return false
		}
	}
	return true
}

func TestDeletionOnAnotherInstanceStopsTurns(t *testing.T) {
	check, wait := ownerCheck, closeWait
	ownerCheck, closeWait = 100*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { ownerCheck, closeWait = check, wait })
	a, b, onA, _ := twoInstances(t)
	withOpenSignup(t, a)
	withOpenSignup(t, b)
	sp := a.tenantAgent("agt_default", defaultTenant)
	run := a.launch(sp)
	onA.nextStart(t)
	if resp, out := b.do("DELETE", "/v1/agents/agt_default", "root", nil); resp.StatusCode != 200 {
		t.Fatalf("delete: %d %v", resp.StatusCode, out)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		p := b.srv.runPersistence()
		_, listed, _ := p.GetState(enterprise.StateRun, run.ID)
		d, _, _ := b.srv.agentDeletion("agt_default")
		pending := d.DoneAt == nil
		if !listed && !pending {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("run listed: %v, deletion pending: %v", listed, pending)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if ids, err := a.srv.DataPlane.FileCopies(); err != nil {
		t.Fatal(err)
	} else if len(ids) > 0 {
		a.srv.dropFileCopies(t.Context())
		if ids, _ = a.srv.DataPlane.FileCopies(); len(ids) > 0 {
			t.Errorf("A keeps the files of %v", ids)
		}
	}
}

func TestAgentDeletedTwice(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	objects := &failingObjects{}
	e, _ := heldInstance(t, st, broker.New(), objects)
	e.persistIn(enterprise.NewMemoryPersistence())
	if err := e.srv.Scheduler.UsePersistence(e.srv.runPersistence()); err != nil {
		t.Fatal(err)
	}
	s, ctx := e.srv, t.Context()
	create := func() int {
		resp, _ := e.do("POST", "/v1/agents", "root", map[string]any{
			"metadata": map[string]any{"id": "support", "name": "support"}, "instructions": map[string]any{"system": "help"},
			"runtime": map[string]any{"harness": "claude-agent-sdk", "model": "m"},
		})
		return resp.StatusCode
	}
	if got := create(); got != 201 {
		t.Fatalf("create: %d", got)
	}
	tr, err := s.Store.CreateThread("support", "u")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s.DataPlane.WorkspaceDir(tr.ID), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.DataPlane.SaveFiles(tr.ID); err != nil {
		t.Fatal(err)
	}
	first, err := s.deleteAgent(ctx, "support", defaultTenant)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.deleteAgentData(ctx, first); err == nil {
		t.Fatal("the bucket is down")
	}
	// The second time doesn't lose the list of files.
	second, err := s.deleteAgent(ctx, "support", defaultTenant)
	if err != nil {
		t.Fatal(err)
	}
	if got := create(); got != 409 {
		t.Fatalf("create while its files are still there: %d", got)
	}
	objects.works = true
	if err := s.deleteAgentData(ctx, second); err != nil {
		t.Fatal(err)
	}
	objects.m.Range(func(key, _ any) bool { t.Errorf("file %v is left", key); return true })

	// A deletion with an old list leaves the next agent with this id alone.
	if got := create(); got != 201 {
		t.Fatalf("create again: %d", got)
	}
	if _, err := s.Scheduler.Create(jobs.Schedule{TenantID: defaultTenant, AgentID: "support", Prompt: "p", CronExpr: "@daily"}); err != nil {
		t.Fatal(err)
	}
	if err := s.deleteAgentData(ctx, first); err != nil {
		t.Fatal(err)
	}
	if _, err := s.deleteAgentIf(ctx, "support", defaultTenant, true); err != nil {
		t.Fatal(err)
	}
	s.finishDeletions(ctx)
	if _, ok := s.Store.GetAgent("support"); !ok || len(s.Scheduler.List("", "support")) != 1 {
		t.Error("the new agent lost its data")
	}
	if _, err := s.deleteAgent(ctx, "support", "someone-else"); err == nil {
		t.Error("deleted another workspace's agent")
	}
}
