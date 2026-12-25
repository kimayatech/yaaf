package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/control-plane/vault"
)

func TestWorkspaceLimitsSaveKeepsRetention(t *testing.T) {
	e := newTestEnv(t)
	if resp, out := e.do(http.MethodPut, "/v1/workspace", "", map[string]any{"retentionDays": 90}); resp.StatusCode != http.StatusOK {
		t.Fatalf("set retention: %d %v", resp.StatusCode, out)
	}
	// What Studio's "Limits & budget" page sends: no retentionDays at all.
	resp, out := e.do(http.MethodPut, "/v1/workspace", "", map[string]any{
		"endUserLimits":    map[string]any{"runsPerMinute": 5, "runsPerDay": 100},
		"monthlyBudgetUsd": 25.0,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save limits: %d %v", resp.StatusCode, out)
	}
	if out["retentionDays"] != 90.0 {
		t.Fatalf("limits save changed retentionDays: %v", out)
	}
	_, got := e.do(http.MethodGet, "/v1/workspace", "", nil)
	if got["retentionDays"] != 90.0 || got["monthlyBudgetUsd"] != 25.0 {
		t.Fatalf("workspace after limits save: %v", got)
	}

	// 0 is a real value (keep forever), distinct from omitting the field.
	if _, out := e.do(http.MethodPut, "/v1/workspace", "", map[string]any{"retentionDays": 0}); out["retentionDays"] != 0.0 {
		t.Fatalf("explicit 0 retention not saved: %v", out)
	}
	if resp, _ := e.do(http.MethodPut, "/v1/workspace", "", map[string]any{"retentionDays": -1}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("negative retention: got %d, want 400", resp.StatusCode)
	}
}

func TestWorkspaceDefaultRetentionReported(t *testing.T) {
	e := newTestEnv(t)
	_, got := e.do(http.MethodGet, "/v1/workspace", "", nil)
	if got["retentionDays"] != 30.0 {
		t.Fatalf("default retention: %v", got)
	}
}

func TestCreateWorkspaceKeepsBudgetAndLimits(t *testing.T) {
	e := tenantEnv(t)
	resp, out := e.do(http.MethodPost, "/v1/workspaces", "root", map[string]any{
		"name":             "Capped",
		"monthlyBudgetUsd": 12.5,
		"endUserLimits":    map[string]any{"runsPerMinute": 3},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %v", resp.StatusCode, out)
	}
	lim, _ := out["endUserLimits"].(map[string]any)
	if out["monthlyBudgetUsd"] != 12.5 || lim["runsPerMinute"] != 3.0 || out["retentionDays"] != 30.0 {
		t.Fatalf("created workspace lost settings: %v", out)
	}
	ws, ok := e.srv.Governance.WorkspaceByID("capped")
	if !ok || ws.MonthlyBudgetUSD == nil || *ws.MonthlyBudgetUSD != 12.5 || ws.EndUserLimits == nil {
		t.Fatalf("stored workspace lost settings: %+v", ws)
	}
}

func TestPutWorkspaceUnknownIsNotFound(t *testing.T) {
	e := tenantEnv(t)
	resp, _ := e.do(http.MethodPut, "/v1/workspace", "root", map[string]any{"name": "Ghost"}, WorkspaceHeader, "never-created")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("PUT /v1/workspace for an unknown workspace: got %d, want 404", resp.StatusCode)
	}
	if e.srv.workspaceExists("never-created") {
		t.Fatal("PUT created a ghost workspace")
	}
}

func TestDeleteWorkspaceWithWebhookRefused(t *testing.T) {
	e := tenantEnv(t)
	e.srv.AllowPrivateWebhooks = true
	if resp, out := e.do(http.MethodPost, "/v1/workspaces", "root", map[string]any{"name": "Hooked"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %v", resp.StatusCode, out)
	}
	resp, out := e.do(http.MethodPost, "/v1/webhooks", "root", map[string]any{"url": "http://127.0.0.1:9/hook"}, WorkspaceHeader, "hooked")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create webhook: %d %v", resp.StatusCode, out)
	}
	if resp, out := e.do(http.MethodDelete, "/v1/workspaces/hooked", "root", nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("delete workspace with a webhook: got %d %v, want 409", resp.StatusCode, out)
	}
}

func TestDeleteWorkspaceWithStaticKeyRefused(t *testing.T) {
	e := tenantEnv(t)
	// tenantEnv registers startup keys for acme; give acme a workspace record.
	if resp, out := e.do(http.MethodPost, "/v1/workspaces", "root", map[string]any{"name": "acme", "id": "acme"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %v", resp.StatusCode, out)
	}
	if resp, out := e.do(http.MethodDelete, "/v1/workspaces/acme", "root", nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("delete workspace with startup keys: got %d %v, want 409", resp.StatusCode, out)
	}
}

func TestEnforceSSORefusedWithDevVaultKey(t *testing.T) {
	e := newTestEnv(t)
	e.srv.Vault = vault.New("", "http://127.0.0.1")
	resp, out := e.do(http.MethodPut, "/v1/auth/sso", "", map[string]any{
		"enabled": true, "protocol": "oidc", "issuer": "https://idp.example.com", "clientId": "c", "enforceSso": true,
	})
	if resp.StatusCode != http.StatusConflict || !strings.Contains(out["error"].(string), "YAAF_VAULT_SECRET") {
		t.Fatalf("enforce SSO with the dev vault key: %d %v, want 409 naming YAAF_VAULT_SECRET", resp.StatusCode, out)
	}
	if e.srv.Governance.AuthEnforced() {
		t.Fatal("auth enforcement turned on anyway")
	}
}

func TestDefaultClusterAndNameConfirmed(t *testing.T) {
	e := newTestEnv(t)
	e.srv.Fleet.RegisterEmbeddedLocal("local-process")

	_, got := e.do(http.MethodGet, "/v1/workspace", "", nil)
	if got["nameConfirmed"] != nil || got["defaultClusterId"] != nil {
		t.Fatalf("a fresh workspace already looks set up: %v", got)
	}
	// Limits don't count as naming the workspace, and the flag can't be set directly.
	if _, out := e.do(http.MethodPut, "/v1/workspace", "", map[string]any{"monthlyBudgetUsd": 5.0, "nameConfirmed": true}); out["nameConfirmed"] != nil {
		t.Fatalf("saving a budget confirmed the name: %v", out)
	}
	// Keeping the starting name counts.
	if _, out := e.do(http.MethodPut, "/v1/workspace", "", map[string]any{"name": got["name"]}); out["nameConfirmed"] != true {
		t.Fatalf("saving the same name did not confirm it: %v", out)
	}
	if resp, _ := e.do(http.MethodPut, "/v1/workspace", "", map[string]any{"defaultClusterId": "nope"}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown default cluster: got %d, want 400", resp.StatusCode)
	}
	if resp, out := e.do(http.MethodPut, "/v1/workspace", "", map[string]any{"defaultClusterId": "local"}); resp.StatusCode != http.StatusOK || out["defaultClusterId"] != "local" {
		t.Fatalf("choose the embedded plane: %d %v", resp.StatusCode, out)
	}

	resp, out := e.do(http.MethodPost, "/v1/fleet/clusters", "", map[string]any{"name": "East", "clusterId": "east", "target": "docker", "mode": "guided"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("deploy cluster: %d %v", resp.StatusCode, out)
	}
	if _, out := e.do(http.MethodPut, "/v1/workspace", "", map[string]any{"defaultClusterId": "east"}); out["defaultClusterId"] != "east" {
		t.Fatalf("choose a cluster: %v", out)
	}
	if resp, _ := e.do(http.MethodDelete, "/v1/fleet/clusters/east", "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("delete cluster: %d", resp.StatusCode)
	}
	if _, got := e.do(http.MethodGet, "/v1/workspace", "", nil); got["defaultClusterId"] != nil {
		t.Fatalf("removed cluster is still the default: %v", got)
	}
}
