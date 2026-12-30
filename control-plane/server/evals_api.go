package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/spec"
)

const (
	maxEvalCases     = 100
	maxEvalTargets   = 4
	evalConcurrency  = 4
	evalRunTimeout   = 10 * time.Minute
	evalOutputMaxLen = 2000
	evalInputMaxLen  = 16 << 10
	evalExpectMaxLen = 1 << 10
	evalExpectMaxN   = 20
	evalRunningMax   = 3 // per tenant
	evalSaveEvery    = 2 * time.Second
)

// isEvalRun reports whether a run was started by an eval. It trusts only the
// run record's IsEval flag, which requests cannot set: an end-user id that
// merely looks like an eval's ("eval:...") does not count.
func (s *Server) isEvalRun(runID string) bool {
	rec, ok := s.getRun(runID)
	return ok && rec.IsEval
}

// evalDeadline is when a running eval must have finished; past it, the eval
// was orphaned (for example by a restart) and is reported as failed.
func evalDeadline(ev enterprise.Eval) time.Time {
	jobs := len(ev.Cases) * len(ev.Targets)
	waves := (jobs + evalConcurrency - 1) / evalConcurrency
	return ev.CreatedAt.Add(time.Duration(waves)*evalRunTimeout + 5*time.Minute)
}

const errEvalInterrupted = "the server restarted while this eval was running; start it again"

// failLostEval fails an eval whose instance stopped.
func (s *Server) failLostEval(id string) {
	ev, ok := s.Governance.GetEval(id)
	if !ok || ev.Status != "running" {
		return
	}
	now := time.Now().UTC()
	ev.Status, ev.Error, ev.CompletedAt = "failed", errEvalInterrupted, &now
	s.Governance.SaveEval(ev)
}

// expireEval marks an orphaned running eval as failed and returns it.
func (s *Server) expireEval(ev enterprise.Eval) enterprise.Eval {
	if ev.Status != "running" || time.Now().Before(evalDeadline(ev)) {
		return ev
	}
	ev.Status = "failed"
	ev.Error = errEvalInterrupted
	now := time.Now().UTC()
	ev.CompletedAt = &now
	s.Governance.SaveEval(ev)
	return ev
}

// evalRunPoll is how often an eval checks whether a run has finished.
var evalRunPoll = 200 * time.Millisecond

// handleEvals serves GET/POST /v1/evals.
func (s *Server) handleEvals(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		p, ok := s.authorize(w, r, enterprise.RoleViewer)
		if !ok {
			return
		}
		evals := s.Governance.ListEvals(s.tenantFilter(p), r.URL.Query().Get("agentId"))
		for i, ev := range evals {
			if ev.Status == "running" && time.Now().After(evalDeadline(ev)) {
				if full, ok := s.Governance.GetEval(ev.ID); ok {
					full = s.expireEval(full)
					evals[i].Status, evals[i].Error, evals[i].CompletedAt = full.Status, full.Error, full.CompletedAt
				}
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"evals": evals})
	case http.MethodPost:
		var req struct {
			AgentID string                  `json:"agentId"`
			Name    string                  `json:"name"`
			Cases   []enterprise.EvalCase   `json:"cases"`
			Targets []enterprise.EvalTarget `json:"targets"`
		}
		if !s.allowRun(w) {
			return
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		rec, p, ok := s.agentFor(w, r, req.AgentID, enterprise.RoleDeveloper)
		if !ok {
			return
		}
		if len(req.Cases) == 0 || len(req.Cases) > maxEvalCases {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("cases: give 1 to %d", maxEvalCases))
			return
		}
		for i, c := range req.Cases {
			if strings.TrimSpace(c.Input) == "" {
				writeErr(w, http.StatusBadRequest, fmt.Sprintf("cases[%d].input is required", i))
				return
			}
			if len(c.Input) > evalInputMaxLen || len(c.Name) > evalExpectMaxLen || len(c.Expect.Regex) > evalExpectMaxLen ||
				len(c.Expect.Contains) > evalExpectMaxN || len(c.Expect.NotContains) > evalExpectMaxN {
				writeErr(w, http.StatusBadRequest, fmt.Sprintf("cases[%d] is too large (input up to %d bytes; name and regex up to %d; up to %d contains/notContains)", i, evalInputMaxLen, evalExpectMaxLen, evalExpectMaxN))
				return
			}
			for _, x := range append(append([]string{}, c.Expect.Contains...), c.Expect.NotContains...) {
				if len(x) > evalExpectMaxLen {
					writeErr(w, http.StatusBadRequest, fmt.Sprintf("cases[%d].expect strings are limited to %d bytes", i, evalExpectMaxLen))
					return
				}
			}
			if c.Expect.Regex != "" {
				if _, err := regexp.Compile(c.Expect.Regex); err != nil {
					writeErr(w, http.StatusBadRequest, fmt.Sprintf("cases[%d].expect.regex: %v", i, err))
					return
				}
			}
		}
		if len(req.Targets) == 0 {
			req.Targets = []enterprise.EvalTarget{{}}
		}
		if len(req.Targets) > maxEvalTargets {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("targets: at most %d", maxEvalTargets))
			return
		}
		specs := make([]spec.AgentSpec, len(req.Targets))
		for i, t := range req.Targets {
			sp, err := evalTargetSpec(rec, t)
			if err != nil {
				writeErr(w, http.StatusBadRequest, fmt.Sprintf("targets[%d]: %v", i, err))
				return
			}
			specs[i] = sp
			if req.Targets[i].Label == "" {
				req.Targets[i].Label = fmt.Sprintf("v%d %s/%s", sp.Metadata.Version, sp.Runtime.Harness, sp.Runtime.Model)
			}
		}
		if rec.Archived {
			writeErr(w, http.StatusConflict, "agent is archived; restore it before running")
			return
		}
		// Every run is charged to the eval's tenant, whatever labels an old
		// version carries.
		for i := range specs {
			labels := map[string]string{}
			for k, v := range specs[i].Metadata.Labels {
				labels[k] = v
			}
			labels["tenantId"] = agentTenant(rec)
			specs[i].Metadata.Labels = labels
		}
		ev := enterprise.Eval{
			ID:        enterprise.NewEvalID(),
			TenantID:  agentTenant(rec),
			AgentID:   rec.ID,
			Name:      req.Name,
			Status:    "running",
			Cases:     req.Cases,
			Targets:   req.Targets,
			Results:   []enterprise.EvalResult{},
			CreatedBy: p.Subject,
			CreatedAt: time.Now().UTC(),
		}
		ev.Summary = summarizeEval(ev, specs)
		// The budget check, the slot count and saving the new eval are one step, so
		// concurrent requests, on any instance, cannot all pass the check before any
		// of them is counted.
		unlock, err := s.Broker.LockThread(r.Context(), "evals:"+ev.TenantID)
		if err != nil {
			writeErr(w, http.StatusServiceUnavailable, "try again")
			return
		}
		var clusters []string
		for _, sp := range specs {
			clusters = append(clusters, sp.Runtime.ClusterID)
		}
		if !s.allowBudget(w, ev.TenantID, clusters...) {
			unlock()
			return
		}
		if running := s.runningEvals(ev.TenantID); running >= evalRunningMax {
			unlock()
			writeErr(w, http.StatusTooManyRequests, fmt.Sprintf("%d evals are already running for this workspace; wait for one to finish", running))
			return
		}
		s.Governance.SaveEval(ev)
		unlock()
		s.Governance.RecordAudit(p, "eval.started", ev.ID, map[string]any{"agentId": rec.ID, "cases": len(ev.Cases), "targets": len(ev.Targets)})
		// If this instance dies, another one records that the eval failed.
		ctx, done := s.beginRun(context.Background(), ev.ID, ev.TenantID, ev.AgentID)
		go func() {
			defer done()
			s.runEval(ctx, ev, specs)
		}()
		writeJSON(w, http.StatusAccepted, ev)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleEvalByID serves GET /v1/evals/{id}.
func (s *Server) handleEvalByID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/evals/"), "/")
	ev, found := s.Governance.GetEval(id)
	if !found || !s.canSeeTenant(p, ev.TenantID) {
		writeErr(w, http.StatusNotFound, "eval not found")
		return
	}
	ev = s.expireEval(ev)
	writeJSON(w, http.StatusOK, ev)
}

// evalTargetSpec resolves a target to the spec it runs.
func evalTargetSpec(rec store.AgentRecord, t enterprise.EvalTarget) (spec.AgentSpec, error) {
	var sp spec.AgentSpec
	switch {
	case t.Version > 0 && t.Environment != "":
		return sp, fmt.Errorf("give version or environment, not both")
	case t.Version > 0:
		v, ok := rec.Versions[t.Version]
		if !ok {
			return sp, fmt.Errorf("version %d not found", t.Version)
		}
		sp = v
	case t.Environment != "":
		if !store.ValidEnvironment(t.Environment) {
			return sp, fmt.Errorf("unknown environment %q", t.Environment)
		}
		v, ok := rec.SpecFor(t.Environment)
		if !ok {
			return sp, fmt.Errorf("nothing is deployed to %s", t.Environment)
		}
		sp = v
	default:
		sp = rec.ActiveSpec()
	}
	if t.Harness != "" {
		sp.Runtime.Harness = t.Harness
	}
	if t.Model != "" {
		sp.Runtime.Model = t.Model
	}
	if err := sp.Validate(); err != nil {
		return sp, err
	}
	return sp, nil
}

// runningEvals counts the tenant's evals that are still running.
func (s *Server) runningEvals(tenant string) int {
	n := 0
	for _, other := range s.Governance.ListEvals(tenant, "") {
		if other.Status == "running" && time.Now().Before(evalDeadline(other)) {
			n++
		}
	}
	return n
}

// runEval runs every case on every target and stores results as they arrive.
// A panic anywhere (a worker, the feeder, grading) fails only this eval: the
// job channel is always closed and every worker has exited before the final
// state is written, so nothing writes ev concurrently.
func (s *Server) runEval(ctx context.Context, ev enterprise.Eval, specs []spec.AgentSpec) {
	type job struct{ target, kase int }
	evalID, agentID, tenant, targets, cases := ev.ID, ev.AgentID, ev.TenantID, ev.Targets, ev.Cases
	var mu sync.Mutex // guards ev and lastSave while workers run
	lastSave := time.Now()
	defer func() {
		if r := recover(); r != nil {
			log.Printf("eval %s: panic: %v", evalID, r)
			mu.Lock()
			ev.Status, ev.Error = "failed", fmt.Sprint("internal error: ", r)
			now := time.Now().UTC()
			ev.CompletedAt = &now
			ev.Summary = safeSummarize(ev, specs)
			final := ev.Clone()
			mu.Unlock()
			if s.claimOutcome(evalID) {
				s.Governance.SaveEval(final)
			}
		}
	}()

	record := func(res enterprise.EvalResult) {
		mu.Lock()
		defer mu.Unlock()
		ev.Results = append(ev.Results, res)
		// Progress saves are throttled; the final save below is complete.
		if time.Since(lastSave) >= evalSaveEvery {
			lastSave = time.Now()
			ev.Summary = summarizeEval(ev, specs)
			s.Governance.SaveEval(ev.Clone())
		}
	}

	jobs := make(chan job)
	var wg sync.WaitGroup
	for i := 0; i < evalConcurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				s.runEvalJob(evalID, agentID, j.target, j.kase, targets[j.target].Environment, specs[j.target], cases[j.kase], record)
			}
		}()
	}
	stopped := false
	func() {
		// However feeding ends, workers are released and finish before
		// anything else touches ev.
		defer func() {
			close(jobs)
			wg.Wait()
		}()
		for t := range specs {
			for c := range cases {
				if s.life.isDraining() || ctx.Err() != nil {
					stopped = true
					return
				}
				// Stop starting runs once the budget is spent; finish the rest as errors.
				if err := s.budgetError(tenant); err != nil {
					record(enterprise.EvalResult{Target: t, Case: c, Status: "error", Failures: []string{err.Error()}})
					continue
				}
				jobs <- job{t, c}
			}
		}
	}()

	final := func() enterprise.Eval {
		mu.Lock()
		defer mu.Unlock()
		sort.Slice(ev.Results, func(i, j int) bool {
			if ev.Results[i].Target != ev.Results[j].Target {
				return ev.Results[i].Target < ev.Results[j].Target
			}
			return ev.Results[i].Case < ev.Results[j].Case
		})
		ev.Summary = summarizeEval(ev, specs)
		ev.Status = "completed"
		if stopped {
			ev.Status, ev.Error = "failed", errEvalInterrupted
		}
		now := time.Now().UTC()
		ev.CompletedAt = &now
		return ev.Clone()
	}()
	if !s.claimOutcome(evalID) {
		return
	}
	if errors.Is(context.Cause(ctx), errOwnerDeleted) {
		if err := s.Governance.DeleteEval(evalID); err != nil {
			log.Printf("eval %s: deleting it with its agent: %v", evalID, err)
		}
		return
	}
	s.Governance.SaveEval(final)
}

// runEvalJob runs one case and records its result. A panic while running or
// recording becomes an error result for that case instead of crashing the
// process.
func (s *Server) runEvalJob(evalID, agentID string, target, kase int, env string, sp spec.AgentSpec, c enterprise.EvalCase, record func(enterprise.EvalResult)) {
	recorded := false
	defer func() {
		if r := recover(); r != nil {
			log.Printf("eval %s: case %d on target %d: panic: %v", evalID, kase, target, r)
			if !recorded {
				record(enterprise.EvalResult{Target: target, Case: kase, Status: "error", Failures: []string{fmt.Sprint("internal error: ", r)}})
			}
		}
	}()
	res := s.runEvalCase(evalID, agentID, target, kase, env, sp, c)
	res.Target, res.Case = target, kase
	recorded = true
	record(res)
}

// safeSummarize is summarizeEval for the panic path, where it may itself be
// what panicked.
func safeSummarize(ev enterprise.Eval, specs []spec.AgentSpec) (out []enterprise.EvalSummary) {
	defer func() {
		if recover() != nil {
			out = ev.Summary
		}
	}()
	return summarizeEval(ev, specs)
}

// runEvalCase runs one case on a fresh thread and grades the answer.
func (s *Server) runEvalCase(evalID, agentID string, target, kase int, env string, sp spec.AgentSpec, c enterprise.EvalCase) enterprise.EvalResult {
	// Each case gets its own end-user identity, so memory written by one case
	// can't change another's answer.
	tr, err := s.Store.CreateInternalThread(agentID, fmt.Sprintf("eval:%s:%d:%d", evalID, target, kase))
	if err != nil {
		return enterprise.EvalResult{Status: "error", Failures: []string{err.Error()}}
	}
	ctx, cancel := context.WithTimeout(withEnvironment(context.Background(), env), evalRunTimeout)
	defer cancel()
	run := s.launchRunCtx(ctx, tr.ID, sp, c.Input, "", true)
	var rec RunRecord
	for {
		var ok bool
		rec, ok = s.getRun(run.ID)
		if !ok || rec.Status != "running" || ctx.Err() != nil {
			break
		}
		time.Sleep(evalRunPoll)
	}
	res := enterprise.EvalResult{
		RunID:        run.ID,
		Output:       truncate(rec.FinalText, evalOutputMaxLen),
		LatencyMs:    rec.DurationMs,
		InputTokens:  rec.InputTokens,
		OutputTokens: rec.OutputTokens,
		CostUSD:      rec.CostUSD,
	}
	if res.LatencyMs == 0 {
		res.LatencyMs = rec.UpdatedAt.Sub(rec.CreatedAt).Milliseconds()
	}
	switch rec.Status {
	case "completed":
		res.Failures = gradeEval(c.Expect, rec.FinalText, res.LatencyMs)
		res.Status = "passed"
		if len(res.Failures) > 0 {
			res.Status = "failed"
		}
	case "running":
		res.Status = "error"
		res.Failures = []string{"run did not finish in time"}
	case "cancelled":
		res.Status = "error"
		res.Failures = []string{"the run was stopped"}
	default:
		res.Status = "error"
		res.Failures = []string{"run failed: " + rec.Error}
	}
	return res
}

// gradeEval checks an answer against expectations and lists what failed.
func gradeEval(x enterprise.EvalExpect, out string, latencyMs int64) []string {
	var fails []string
	lower := strings.ToLower(out)
	for _, want := range x.Contains {
		if !strings.Contains(lower, strings.ToLower(want)) {
			fails = append(fails, fmt.Sprintf("missing %q", want))
		}
	}
	for _, bad := range x.NotContains {
		if bad != "" && strings.Contains(lower, strings.ToLower(bad)) {
			fails = append(fails, fmt.Sprintf("contains %q", bad))
		}
	}
	if x.Regex != "" {
		if re, err := regexp.Compile(x.Regex); err != nil || !re.MatchString(out) {
			fails = append(fails, fmt.Sprintf("does not match /%s/", x.Regex))
		}
	}
	if x.MaxLatencyMs > 0 && latencyMs > x.MaxLatencyMs {
		fails = append(fails, fmt.Sprintf("took %dms (limit %dms)", latencyMs, x.MaxLatencyMs))
	}
	return fails
}

// summarizeEval aggregates results per target.
func summarizeEval(ev enterprise.Eval, specs []spec.AgentSpec) []enterprise.EvalSummary {
	out := make([]enterprise.EvalSummary, len(ev.Targets))
	lat := make([][]int64, len(ev.Targets))
	for i, t := range ev.Targets {
		out[i] = enterprise.EvalSummary{Target: i, Label: t.Label, Harness: specs[i].Runtime.Harness, Model: specs[i].Runtime.Model, Version: specs[i].Metadata.Version}
	}
	for _, r := range ev.Results {
		if r.Target < 0 || r.Target >= len(out) {
			continue
		}
		sm := &out[r.Target]
		switch r.Status {
		case "passed":
			sm.Passed++
		case "failed":
			sm.Failed++
		default:
			sm.Errors++
		}
		sm.InputTokens += r.InputTokens
		sm.OutputTokens += r.OutputTokens
		sm.CostUSD += r.CostUSD
		if r.Status != "error" {
			lat[r.Target] = append(lat[r.Target], r.LatencyMs)
		}
	}
	for i := range out {
		sm := &out[i]
		if n := sm.Passed + sm.Failed + sm.Errors; n > 0 {
			sm.PassRate = float64(sm.Passed) / float64(n)
		}
		if l := lat[i]; len(l) > 0 {
			sort.Slice(l, func(a, b int) bool { return l[a] < l[b] })
			var sum int64
			for _, v := range l {
				sum += v
			}
			sm.AvgLatencyMs = sum / int64(len(l))
			sm.P95LatencyMs = l[(len(l)*95+99)/100-1]
		}
	}
	return out
}
