package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/spec"
)

// Agent ids are global, so a tenant workspace may not choose one: whether
// the id is taken (by another tenant) or free, valid spec or not, the answer
// is the same 400, so it can't be used to discover other tenants' ids.
func TestCreateAgentTenantCannotChooseID(t *testing.T) {
	e := tenantEnv(t)
	body := agentBody("globex-bot")
	body["metadata"].(map[string]any)["id"] = "agt_target"
	if resp, out := e.do(http.MethodPost, "/v1/agents", "root", body); resp.StatusCode != http.StatusCreated {
		t.Fatalf("operator create with an id: %d %v", resp.StatusCode, out)
	}
	for _, id := range []string{"agt_target", "agt_missing"} {
		for _, b := range []map[string]any{{"metadata": map[string]any{"id": id}}, agentBody("probe")} {
			if b["runtime"] != nil {
				b["metadata"].(map[string]any)["id"] = id
			}
			resp, out := e.do(http.MethodPost, "/v1/agents", "acme-dev", b)
			if resp.StatusCode != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out["error"]), "metadata.id can only be set by the operator workspace") {
				t.Errorf("tenant create with id %s: %d %v, want the same 400 either way", id, resp.StatusCode, out)
			}
		}
	}
	resp, out := e.do(http.MethodPost, "/v1/agents", "acme-dev", agentBody("acme-bot"))
	if resp.StatusCode != http.StatusCreated || !strings.HasPrefix(fmt.Sprint(out["id"]), "agt_") {
		t.Fatalf("tenant create without an id: %d %v", resp.StatusCode, out)
	}
}

type failingCreateStore struct{ store.Repository }

func (failingCreateStore) CreateAgent(spec.AgentSpec) (store.AgentRecord, error) {
	return store.AgentRecord{}, errors.New(`pq: duplicate key value violates unique constraint "agents_pkey" on host db-internal-7`)
}

// A store failure is logged, not echoed: database details stay server-side.
func TestCreateAgentStoreErrorIsGeneric(t *testing.T) {
	e := newTestEnv(t)
	e.srv.Store = failingCreateStore{e.srv.Store}
	resp, out := e.do(http.MethodPost, "/v1/agents", "", agentBody("bot"))
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("got %d, want 500", resp.StatusCode)
	}
	if msg := fmt.Sprint(out["error"]); strings.Contains(msg, "pq:") || strings.Contains(msg, "db-internal") {
		t.Fatalf("store error leaked: %q", msg)
	}
}

func TestCreateAgentConcurrentSameID(t *testing.T) {
	e := newTestEnv(t)
	const n = 8
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := agentBody("racer")
			body["metadata"].(map[string]any)["id"] = "agt_race"
			resp, _ := e.do(http.MethodPost, "/v1/agents", "", body)
			codes[i] = resp.StatusCode
		}()
	}
	wg.Wait()
	created, conflicts := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflicts++
		}
	}
	if created != 1 || conflicts != n-1 {
		t.Fatalf("concurrent creates: %v (want one 201, the rest 409)", codes)
	}
}
