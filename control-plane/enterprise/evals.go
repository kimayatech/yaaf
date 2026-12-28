package enterprise

import (
	"encoding/json"
	"log"
	"sort"
	"time"
)

// StateEval is the persistence kind for eval runs.
const StateEval = "eval"

// maxEvalsInMemory bounds the evals a replica keeps when no shared store is attached.
const maxEvalsInMemory = 200

// EvalExpect is what a case's final answer must satisfy. Empty checks pass.
type EvalExpect struct {
	Contains     []string `json:"contains,omitempty"`     // each must appear (case-insensitive)
	NotContains  []string `json:"notContains,omitempty"`  // none may appear (case-insensitive)
	Regex        string   `json:"regex,omitempty"`        // must match
	MaxLatencyMs int64    `json:"maxLatencyMs,omitempty"` // run must finish within
}

// EvalCase is one prompt and its expectations.
type EvalCase struct {
	Name   string     `json:"name,omitempty"`
	Input  string     `json:"input"`
	Expect EvalExpect `json:"expect"`
}

// EvalTarget is one configuration to run every case against: a version or
// environment of the agent, optionally on another harness or model.
type EvalTarget struct {
	Label       string `json:"label,omitempty"`
	Version     int    `json:"version,omitempty"`
	Environment string `json:"environment,omitempty"`
	Harness     string `json:"harness,omitempty"`
	Model       string `json:"model,omitempty"`
}

// EvalResult is one case on one target.
type EvalResult struct {
	Target       int      `json:"target"`
	Case         int      `json:"case"`
	RunID        string   `json:"runId,omitempty"`
	Status       string   `json:"status"` // passed | failed | error
	Failures     []string `json:"failures,omitempty"`
	Output       string   `json:"output,omitempty"`
	LatencyMs    int64    `json:"latencyMs"`
	InputTokens  int64    `json:"inputTokens"`
	OutputTokens int64    `json:"outputTokens"`
	CostUSD      float64  `json:"costUsd"`
}

// EvalSummary aggregates one target's results.
type EvalSummary struct {
	Target       int     `json:"target"`
	Label        string  `json:"label"`
	Harness      string  `json:"harness"`
	Model        string  `json:"model"`
	Version      int     `json:"version"`
	Passed       int     `json:"passed"`
	Failed       int     `json:"failed"`
	Errors       int     `json:"errors"`
	PassRate     float64 `json:"passRate"`
	AvgLatencyMs int64   `json:"avgLatencyMs"`
	P95LatencyMs int64   `json:"p95LatencyMs"`
	InputTokens  int64   `json:"inputTokens"`
	OutputTokens int64   `json:"outputTokens"`
	CostUSD      float64 `json:"costUsd"`
}

// Eval is a test set run against one or more targets.
type Eval struct {
	ID          string        `json:"id"`
	TenantID    string        `json:"tenantId"`
	AgentID     string        `json:"agentId"`
	Name        string        `json:"name,omitempty"`
	Status      string        `json:"status"` // running | completed | failed
	Error       string        `json:"error,omitempty"`
	Cases       []EvalCase    `json:"cases"`
	Targets     []EvalTarget  `json:"targets"`
	Results     []EvalResult  `json:"results"`
	Summary     []EvalSummary `json:"summary"`
	CreatedBy   string        `json:"createdBy,omitempty"`
	CreatedAt   time.Time     `json:"createdAt"`
	CompletedAt *time.Time    `json:"completedAt,omitempty"`
}

// Clone returns a deep copy, so a stored eval never shares slices with one
// the eval runner is still appending to (or an HTTP reader is encoding).
func (e Eval) Clone() Eval {
	out := e
	out.Cases = make([]EvalCase, len(e.Cases))
	for i, c := range e.Cases {
		c.Expect.Contains = append([]string(nil), c.Expect.Contains...)
		c.Expect.NotContains = append([]string(nil), c.Expect.NotContains...)
		out.Cases[i] = c
	}
	out.Targets = append([]EvalTarget(nil), e.Targets...)
	out.Results = make([]EvalResult, len(e.Results))
	for i, r := range e.Results {
		r.Failures = append([]string(nil), r.Failures...)
		out.Results[i] = r
	}
	out.Summary = append([]EvalSummary(nil), e.Summary...)
	if e.CompletedAt != nil {
		t := *e.CompletedAt
		out.CompletedAt = &t
	}
	return out
}

// NewEvalID returns an id for a new eval.
func NewEvalID() string { return newGovID("evl") }

// SaveEval stores an eval (create or update).
func (g *Governance) SaveEval(e Eval) {
	e = e.Clone()
	g.mu.Lock()
	if _, deleted := g.deletedWorkspaces[e.TenantID]; deleted {
		g.mu.Unlock()
		return
	}
	if g.evals == nil {
		g.evals = make(map[string]Eval)
	}
	g.evals[e.ID] = e
	if len(g.evals) > maxEvalsInMemory {
		var oldest string
		for id, v := range g.evals {
			if v.Status != "running" && (oldest == "" || v.CreatedAt.Before(g.evals[oldest].CreatedAt)) {
				oldest = id
			}
		}
		if oldest != "" {
			delete(g.evals, oldest)
		}
	}
	g.mu.Unlock()
	g.persistState(StateEval, e.ID, e)
}

// GetEval returns an eval by id, reading through to the shared store.
func (g *Governance) GetEval(id string) (Eval, bool) {
	g.mu.RLock()
	e, ok := g.evals[id]
	p := g.persist
	g.mu.RUnlock()
	if p != nil {
		if b, found, err := p.GetState(StateEval, id); err == nil && found {
			var stored Eval
			if json.Unmarshal(b, &stored) == nil {
				return stored, true
			}
		}
	}
	return e.Clone(), ok
}

// ListEvals returns a tenant's evals ("" for all), newest first, without
// per-case results.
func (g *Governance) ListEvals(tenant, agentID string) []Eval {
	all := map[string]Eval{}
	g.mu.RLock()
	for k, v := range g.evals {
		v.Results, v.Cases = nil, nil // dropped below; the rest is copied
		v.Targets = append([]EvalTarget(nil), v.Targets...)
		v.Summary = append([]EvalSummary(nil), v.Summary...)
		all[k] = v
	}
	p := g.persist
	g.mu.RUnlock()
	if p != nil {
		raw, err := p.ListState(StateEval)
		if err != nil {
			log.Printf("governance: listing evals: %v", err)
		}
		for id, b := range raw {
			var e Eval
			if json.Unmarshal(b, &e) == nil && e.ID != "" {
				all[id] = e
			}
		}
	}
	out := make([]Eval, 0, len(all))
	for _, e := range all {
		if (tenant == "" || e.TenantID == tenant) && (agentID == "" || e.AgentID == agentID) {
			e.Results = nil
			e.Cases = nil
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}
