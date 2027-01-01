package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/jobs"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/spec"
)

// BundleStep is one thing that applying a bundle does, or would do.
type BundleStep struct {
	Kind   string `json:"kind"` // toolServer, agent, schedule, trigger
	Name   string `json:"name"`
	Action string `json:"action"` // create, update, unchanged
	ID     string `json:"id,omitempty"`
	// Changes names the fields an update changes, such as instructions.system.
	Changes []string `json:"changes,omitempty"`
	// Detail says what else to know about the step.
	Detail string `json:"detail,omitempty"`
	// Facts are what a person should see before they agree to a step that creates or
	// updates something. They come from the bundle as it is applied, with its answers
	// and defaults filled in.
	Facts *BundleStepFacts `json:"facts,omitempty"`
}

// BundleStepFacts says where a tool server is and what is sent to it, when a schedule
// runs, and what an agent's tools do without a rule.
type BundleStepFacts struct {
	// A tool server's address and sign-in. SecretRef names the workspace secret that is
	// sent to the address.
	URL       string `json:"url,omitempty"`
	AuthType  string `json:"authType,omitempty"`
	Provider  string `json:"provider,omitempty"`
	SecretRef string `json:"secretRef,omitempty"`
	// SendIdentity says each call also carries the end user's id and account id.
	SendIdentity bool `json:"sendIdentity,omitempty"`
	// A schedule's time, in UTC. Enabled is set for a new schedule only: an existing
	// one keeps the state the workspace gave it.
	Cron    string `json:"cron,omitempty"`
	Enabled *bool  `json:"enabled,omitempty"`
	// An agent's action for a tool call no rule matches, and the tool servers written
	// into its own spec, which the workspace's catalog doesn't list.
	DefaultAction string `json:"defaultAction,omitempty"`
	// AllowRules are the patterns of the agent's rules that let tools run without
	// approval. One that matches everything undoes a default of approve or block.
	AllowRules     []string          `json:"allowRules,omitempty"`
	OwnToolServers []BundleStepFacts `json:"ownToolServers,omitempty"`
	Name           string            `json:"name,omitempty"`
	// What starts a trigger's runs: webhook or github, and for GitHub the events and
	// repositories that count and whether the agent works in the event's repository.
	// RunsPerDay is the most runs it starts in a day. Enabled is set as for a schedule.
	Source       string   `json:"source,omitempty"`
	Events       []string `json:"events,omitempty"`
	Repositories []string `json:"repositories,omitempty"`
	Checkout     bool     `json:"checkout,omitempty"`
	RunsPerDay   int      `json:"runsPerDay,omitempty"`
	// Work says an event starts a piece of work, which several agents can share.
	Work bool `json:"work,omitempty"`
	// Environment is the agent's environment a trigger's runs use. Bots says events
	// that other apps caused count too.
	Environment string `json:"environment,omitempty"`
	Bots        bool   `json:"bots,omitempty"`
}

func toolServerFacts(name, url string, auth spec.MCPAuthSpec) BundleStepFacts {
	f := BundleStepFacts{Name: name, URL: url, AuthType: auth.Type, Provider: auth.Provider, SecretRef: auth.SecretRef, SendIdentity: auth.SendIdentity}
	if f.AuthType == "" {
		f.AuthType = "none"
	}
	return f
}

// facts describes a step that creates or updates a part of the bundle.
func (a *bundleApply) facts(kind, name, action string) *BundleStepFacts {
	if action != "create" && action != "update" {
		return nil
	}
	switch kind {
	case "toolServer":
		for _, t := range a.b.ToolServers {
			if t.Name == name {
				want := wantedToolServer(t)
				f := toolServerFacts("", want.URL, want.Auth)
				return &f
			}
		}
	case "schedule":
		for _, bs := range a.b.Schedules {
			if bs.Name == name {
				f := BundleStepFacts{Cron: bs.Cron}
				if action == "create" {
					on := bs.Enabled == nil || *bs.Enabled
					f.Enabled = &on
				}
				return &f
			}
		}
	case "trigger":
		for _, bt := range a.b.Triggers {
			if bt.Name == name {
				t, _ := bt.Trigger(a.tenant, "")
				f := BundleStepFacts{Source: t.Source, RunsPerDay: t.RunsPerDay, Work: t.Work != nil}
				// For a new trigger, or when the bundle names one. An existing trigger
				// otherwise keeps the environment it has.
				if action == "create" || bt.Environment != "" {
					f.Environment = t.Environment
				}
				if t.GitHub != nil {
					f.Events, f.Repositories, f.Checkout, f.Bots = t.GitHub.Events, t.GitHub.Repositories, t.GitHub.Checkout, t.GitHub.Bots
				}
				if action == "create" {
					on := t.Enabled
					f.Enabled = &on
				}
				return &f
			}
		}
	case "agent":
		for _, ba := range a.b.Agents {
			if ba.Name == name {
				f := BundleStepFacts{DefaultAction: strings.ToLower(strings.TrimSpace(ba.Spec.Policies.DefaultAction))}
				if f.DefaultAction == "" {
					f.DefaultAction = spec.PolicyActionAllow
				}
				for _, r := range ba.Spec.Policies.ToolRules {
					on := r.Enabled == nil || *r.Enabled
					if act := strings.ToLower(strings.TrimSpace(r.Action)); on && (act == spec.PolicyActionAllow || act == spec.PolicyActionWarn) {
						pattern := r.Pattern
						if cmd := strings.TrimSpace(r.Command); cmd != "" {
							pattern += " (" + cmd + ")"
						}
						f.AllowRules = append(f.AllowRules, pattern)
					}
				}
				for _, m := range ba.Spec.Tools.MCPServers {
					f.OwnToolServers = append(f.OwnToolServers, toolServerFacts(m.Name, m.URL, m.Auth))
				}
				return &f
			}
		}
	}
	return nil
}

// BundleNeed is something the workspace has to set up before the bundle's agents can use a
// tool server: an OAuth app, a connected account or a secret.
type BundleNeed struct {
	Kind       string `json:"kind"` // oauthApp, account, secret
	Name       string `json:"name"`
	ToolServer string `json:"toolServer"`
}

type bundleApplyRequest struct {
	Bundle  enterprise.Bundle `json:"bundle"`
	Answers map[string]string `json:"answers,omitempty"`
	// Runtime is the harness and model for agents whose spec names neither.
	Runtime *bundleRuntime `json:"runtime,omitempty"`
	// DryRun answers with the steps and changes nothing.
	DryRun bool `json:"dryRun,omitempty"`
}

type bundleRuntime struct {
	Harness string `json:"harness"`
	Model   string `json:"model"`
}

type bundleApplyResult struct {
	Name    string       `json:"name"`
	Version string       `json:"version"`
	Applied bool         `json:"applied"`
	Steps   []BundleStep `json:"steps"`
	Needs   []BundleNeed `json:"needs,omitempty"`
	// Previous is the version this workspace had applied before, if any.
	Previous string `json:"previous,omitempty"`
	// Incomplete says the last apply of this bundle stopped halfway, and Attempted names
	// the version it was writing.
	Incomplete bool   `json:"incomplete,omitempty"`
	Attempted  string `json:"attempted,omitempty"`
}

// inner makes a request to this server's own API on behalf of the caller of r, so that a
// bundle's parts go through the same checks as when they are made one by one.
func (s *Server) inner(r *http.Request, method, path string, body any) (int, []byte) {
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := r.Clone(r.Context())
	req.Method = method
	u := *r.URL
	u.Path, u.RawPath, u.RawQuery = path, "", ""
	if i := strings.IndexByte(path, '?'); i >= 0 {
		u.Path, u.RawQuery = path[:i], path[i+1:]
	}
	req.URL = &u
	req.RequestURI = ""
	req.Body = io.NopCloser(bytes.NewReader(raw))
	req.ContentLength = int64(len(raw))
	req.Header = r.Header.Clone()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Del("Content-Length")
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

// innerErr is the error an inner request answered with.
func innerErr(what string, code int, body []byte) error {
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	if e.Error == "" {
		e.Error = strings.TrimSpace(string(body))
	}
	return &bundleStepError{code: code, msg: what + ": " + e.Error}
}

type bundleStepError struct {
	code int
	msg  string
}

func (e *bundleStepError) Error() string { return e.msg }

func specHash(a spec.AgentSpec) string {
	a.Metadata.Labels = nil // the server sets the workspace's label
	raw, _ := json.Marshal(a)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// sameSpec says whether a stored spec is the one that saving want would store.
func sameSpec(stored, want spec.AgentSpec) bool {
	want.ApplyDefaults()
	stored.Metadata.ID, want.Metadata.ID = "", ""
	stored.Metadata.Version, want.Metadata.Version = 0, 0
	return specHash(stored) == specHash(want)
}

// specChanges names the fields that differ between two specs, by their path in the JSON.
func specChanges(was, now spec.AgentSpec) []string {
	flat := func(a spec.AgentSpec) map[string]any {
		a.Metadata.Labels = nil
		raw, _ := json.Marshal(a)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		return m
	}
	var out []string
	var walk func(path string, a, b any, depth int)
	walk = func(path string, a, b any, depth int) {
		am, aok := a.(map[string]any)
		bm, bok := b.(map[string]any)
		if aok && bok && depth < 3 {
			keys := map[string]bool{}
			for k := range am {
				keys[k] = true
			}
			for k := range bm {
				keys[k] = true
			}
			for k := range keys {
				sub := k
				if path != "" {
					sub = path + "." + k
				}
				walk(sub, am[k], bm[k], depth+1)
			}
			return
		}
		x, _ := json.Marshal(a)
		y, _ := json.Marshal(b)
		if !bytes.Equal(x, y) {
			out = append(out, path)
		}
	}
	walk("", flat(was), flat(now), 0)
	slices.Sort(out)
	if len(out) > 12 {
		out = append(out[:12], "…")
	}
	return out
}

// POST /v1/bundles/apply creates or updates everything a bundle describes, in dev.
// GET /v1/bundles lists what the workspace has applied.
func (s *Server) handleBundles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	all, err := s.Governance.AppliedBundles(s.ownTenant(p))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"bundles": all})
}

// POST /v1/setup-assistant {"harness","model"} makes sure the workspace has the agent that
// Studio's setup assistant talks to, on that harness and model, and answers with its id.
// The agent's only tools are in-app actions, so it acts through the person's own browser.
func (s *Server) handleSetupAssistant(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	tenant := s.ownTenant(p)
	var req bundleRuntime
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	want := enterprise.SetupAssistantSpec(req.Harness, strings.TrimSpace(req.Model))
	if err := want.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	unlock, err := s.Broker.LockThread(r.Context(), "setup-assistant:"+tenant)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "try again in a moment")
		return
	}
	defer unlock()
	var found *store.AgentRecord
	for _, rec := range s.Store.ListAgents() {
		if rec.Archived || agentTenant(rec) != tenant {
			continue
		}
		if rec.Versions[rec.LatestVersion].Metadata.Labels[enterprise.SetupAssistantLabel] == "true" {
			found = &rec
			break
		}
	}
	code, body := http.StatusOK, []byte(nil)
	switch {
	case found == nil:
		code, body = s.inner(r, http.MethodPost, "/v1/agents", want)
		if code == http.StatusCreated {
			code = http.StatusOK
		}
	case !sameSpec(found.Versions[found.LatestVersion], want):
		// Another harness or model, or instructions from a newer server.
		want.Metadata.ID = ""
		code, body = s.inner(r, http.MethodPut, "/v1/agents/"+found.ID, want)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"agentId": found.ID, "version": found.LatestVersion})
		return
	}
	if code != http.StatusOK {
		err := innerErr("setup assistant", code, body)
		writeErr(w, code, err.Error())
		return
	}
	var rec store.AgentRecord
	if err := json.Unmarshal(body, &rec); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agentId": rec.ID, "version": rec.LatestVersion})
}

// GET /v1/bundle-templates lists the bundles that come with yaaf.
func (s *Server) handleBundleTemplates(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if _, ok := s.authorize(w, r, enterprise.RoleViewer); !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"templates": enterprise.BundleTemplates()})
}

func (s *Server) handleBundleApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	tenant := s.ownTenant(p)
	var req bundleApplyRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if err := req.Bundle.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	b, err := req.Bundle.Fill(req.Answers)
	var missing *enterprise.MissingAnswersError
	if errors.As(err, &missing) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "missingAnswers": missing.Keys})
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Again with the answers in: two names can become one, and an answer can leave a
	// field empty.
	if err := b.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, "with the answers filled in: "+err.Error())
		return
	}
	// One apply of a bundle at a time in a workspace: two would each create the agents.
	unlock, err := s.Broker.LockThread(r.Context(), "bundle:"+tenant+"/"+b.Name)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "another change to this bundle is under way; try again")
		return
	}
	defer unlock()

	prev, had, err := s.Governance.AppliedBundle(tenant, b.Name)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	res := bundleApplyResult{Name: b.Name, Version: b.Version, Steps: []BundleStep{}}
	if had {
		res.Previous, res.Incomplete, res.Attempted = prev.Version, prev.Incomplete, prev.Attempted
	}
	if rt := req.Runtime; rt != nil {
		for i := range b.Agents {
			if sp := &b.Agents[i].Spec; sp.Runtime.Harness == "" && sp.Runtime.Model == "" {
				sp.Runtime.Harness, sp.Runtime.Model = rt.Harness, rt.Model
			}
		}
	}
	a := &bundleApply{s: s, r: r, p: p, tenant: tenant, b: b, prev: prev, dry: req.DryRun, res: &res, answers: req.Answers}
	if err := a.run(); err != nil {
		var step *bundleStepError
		code := http.StatusBadRequest
		if errors.As(err, &step) && step.code >= 400 {
			code = step.code
		}
		// What was made before the failure stays, and is recorded, so that the next apply
		// goes on from there instead of making it again.
		out := map[string]any{"error": err.Error(), "steps": res.Steps}
		switch {
		case req.DryRun:
		case a.changed:
			a.incomplete = true
			if saveErr := a.record(req.Answers); saveErr != nil {
				a.unrecorded(out, err.Error(), saveErr)
			}
		case a.opened && !had:
			// Nothing was made: the record that was opened for this apply goes again.
			_ = s.Governance.ForgetAppliedBundle(tenant, b.Name)
		case a.opened:
			// Nothing was made: the record is as it was before this apply.
			_ = s.Governance.SaveAppliedBundle(prev)
		}
		writeJSON(w, code, out)
		return
	}
	if !req.DryRun {
		if err := a.record(req.Answers); err != nil {
			out := map[string]any{"steps": res.Steps}
			a.unrecorded(out, "the bundle was applied", err)
			writeJSON(w, http.StatusInternalServerError, out)
			return
		}
		res.Applied = true
		s.Governance.RecordAudit(p, "bundle.applied", b.Name, map[string]any{"version": b.Version, "previous": res.Previous})
	}
	writeJSON(w, http.StatusOK, res)
}

// bundleApply is one apply, or dry run, of a bundle.
type bundleApply struct {
	s      *Server
	r      *http.Request
	p      enterprise.Principal
	tenant string
	b      enterprise.Bundle
	prev   enterprise.AppliedBundle
	dry    bool
	res    *bundleApplyResult

	servers   map[string]enterprise.MCPServerRecord // the catalog's record, by the bundle's name for it
	agents    map[string]enterprise.AppliedAgent
	schedules map[string]string
	triggers  map[string]string
	changed   bool
	// incomplete says the apply stopped halfway: the record keeps what was made, under
	// the version that was there before.
	incomplete bool
	// stale are schedules that a changed one replaced and that are still to delete.
	stale []string
	// answers are the ones this apply was given, for the record.
	answers map[string]string
	// opened says the record was saved once before anything was made.
	opened bool
	// saved is the record as the last save that worked wrote it.
	saved enterprise.AppliedBundle
}

// unrecorded fills the answer for an apply whose record could not be saved. The record
// is saved as the apply goes, so most of what it made is on record. What the last save
// that worked doesn't hold is named, in the error text too, for callers that show
// only that.
func (a *bundleApply) unrecorded(out map[string]any, what string, saveErr error) {
	agents, schedules, stale := map[string]enterprise.AppliedAgent{}, map[string]string{}, []string{}
	made := map[string]string{}
	var ids []string
	for _, name := range slices.Sorted(maps.Keys(a.agents)) {
		if got := a.agents[name]; a.saved.Agents[name].ID != got.ID {
			agents[name] = got
			ids = append(ids, "agent "+name+" "+got.ID)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(a.schedules)) {
		if id := a.schedules[name]; a.saved.Schedules[name] != id {
			schedules[name] = id
			ids = append(ids, "schedule "+name+" "+id)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(a.triggers)) {
		if id := a.triggers[name]; a.saved.Triggers[name] != id {
			made[name] = id
			ids = append(ids, "trigger "+name+" "+id)
		}
	}
	for _, id := range a.stale {
		if !slices.Contains(a.saved.StaleSchedules, id) {
			stale = append(stale, id)
			ids = append(ids, "replaced schedule "+id)
		}
	}
	if len(ids) == 0 {
		out["error"] = fmt.Sprintf("%s, but its record could not be saved (%v). Everything it made is on record from earlier in the apply: apply again to finish", what, saveErr)
		return
	}
	out["error"] = fmt.Sprintf("%s. Its record could not be saved (%v), and these are not on record, so the next apply would make them again. Delete them by hand first: %s", what, saveErr, strings.Join(ids, ", "))
	out["made"] = map[string]any{"agents": agents, "schedules": schedules, "staleSchedules": stale, "triggers": made}
}

func (a *bundleApply) step(kind, name, action, id, detail string, changes ...string) {
	a.res.Steps = append(a.res.Steps, BundleStep{Kind: kind, Name: name, Action: action, ID: id, Detail: detail, Changes: changes, Facts: a.facts(kind, name, action)})
	if action != "unchanged" && !a.dry {
		a.changed = true
	}
}

func (a *bundleApply) run() error {
	a.servers = map[string]enterprise.MCPServerRecord{}
	a.agents = map[string]enterprise.AppliedAgent{}
	a.schedules = map[string]string{}
	a.triggers = map[string]string{}
	// The scheduler's list is this instance's copy. Another instance may have applied
	// the bundle a moment ago, so it is read again before anything is decided from it.
	// The same goes for the catalog of tool servers.
	if err := a.s.Scheduler.Refresh(); err != nil {
		return &bundleStepError{code: http.StatusServiceUnavailable, msg: "reading the workspace's schedules: " + err.Error()}
	}
	if err := a.s.Governance.Reload(); err != nil {
		return &bundleStepError{code: http.StatusServiceUnavailable, msg: "reading the workspace's tool servers: " + err.Error()}
	}
	a.stale = slices.Clone(a.prev.StaleSchedules)
	a.saved = a.prev
	if err := a.check(); err != nil {
		return err
	}
	// The record is saved once before anything is made: a store that can't save stops
	// the apply here, and not after it has made what nothing would then remember.
	if !a.dry {
		for name, was := range a.prev.Agents {
			a.agents[name] = was
		}
		for name, id := range a.prev.Schedules {
			a.schedules[name] = id
		}
		for name, id := range a.prev.Triggers {
			a.triggers[name] = id
		}
		if err := a.recordProgress(); err != nil {
			a.agents, a.schedules, a.triggers = map[string]enterprise.AppliedAgent{}, map[string]string{}, map[string]string{}
			return &bundleStepError{code: http.StatusServiceUnavailable, msg: err.Error()}
		}
		a.opened = true
	}
	if err := a.toolServers(); err != nil {
		return err
	}
	if err := a.applyAgents(); err != nil {
		return err
	}
	if err := a.applySchedules(); err != nil {
		return err
	}
	return a.applyTriggers()
}

// check refuses a bundle whose agents or schedules the single calls would refuse, before
// anything is made. A dry run that passes should mean the apply goes through.
func (a *bundleApply) check() error {
	s := a.s
	for _, ba := range a.b.Agents {
		sp := ba.Spec
		if sp.Metadata.Name == "" {
			sp.Metadata.Name = ba.Name
		}
		// The checks below take the workspace from this label, as the agent endpoints
		// set it. What a bundle wrote there is never used.
		sp.Metadata.Labels = maps.Clone(sp.Metadata.Labels)
		if sp.Metadata.Labels == nil {
			sp.Metadata.Labels = map[string]string{}
		}
		sp.Metadata.Labels["tenantId"] = a.tenant
		if strings.TrimSpace(sp.Metadata.ID) != "" {
			return fmt.Errorf("agent %s: leave metadata.id out; a bundle's agents get their ids when they are made", ba.Name)
		}
		if sp.Runtime.Harness == "" && sp.Runtime.Model == "" {
			return fmt.Errorf("agent %s: its spec names no harness and model; give them in the spec, or as runtime beside the bundle", ba.Name)
		}
		if err := sp.Validate(); err != nil {
			return fmt.Errorf("agent %s: %w", ba.Name, err)
		}
		if err := s.checkSandboxEnvironment(sp); err != nil {
			return fmt.Errorf("agent %s: %w", ba.Name, err)
		}
		if err := s.checkRepositories(a.tenant, sp.Runtime.Repositories); err != nil {
			return fmt.Errorf("agent %s: %w", ba.Name, err)
		}
	}
	added := 0
	has := map[string]bool{}
	for _, sc := range s.Scheduler.List(a.tenant, "") {
		// What an earlier apply replaced and still has to delete goes before
		// anything is made, so it doesn't count.
		if !slices.Contains(a.stale, sc.ID) {
			has[sc.ID] = true
		}
	}
	for _, bs := range a.b.Schedules {
		// Every schedule, also one that only changes: the changed one replaces the old.
		if err := s.checkScheduleInterval(a.tenant, bs.Cron); err != nil {
			return fmt.Errorf("schedule %s: %w", bs.Name, err)
		}
		// One the last apply made and someone has since deleted is made again.
		if id, ok := a.prev.Schedules[bs.Name]; !ok || !has[id] {
			added++
		}
	}
	if most := s.MaxSchedulesPerWorkspace; added > 0 && most > 0 && a.tenant != defaultTenant && len(has)+added > most {
		return fmt.Errorf("the bundle adds %d schedules, and the workspace can have %d in all; delete some first", added, most)
	}
	if err := a.checkTriggers(); err != nil {
		return err
	}
	// Tool servers the catalog doesn't have yet get the checks that adding one runs.
	catalog := s.Governance.ListMCPServersForTenant(a.tenant)
	for _, t := range a.b.ToolServers {
		want := wantedToolServer(t)
		if i := slices.IndexFunc(catalog, func(c enterprise.MCPServerRecord) bool { return strings.EqualFold(c.Name, t.Name) }); i >= 0 {
			// Refused here, before anything is made, and not when the servers are added.
			if strings.TrimRight(catalog[i].URL, "/") != strings.TrimRight(want.URL, "/") {
				return toolServerNameTaken(t.Name, catalog[i].URL)
			}
			// The bundle's agents count on the server knowing which user a call is for.
			// One that is there without it would answer for anyone.
			if want.Auth.SendIdentity && !catalog[i].Auth.SendIdentity {
				return fmt.Errorf("tool server %s: the workspace has it already, without sendIdentity. This bundle needs each call to carry the user's id, so that the server answers for that user only. Turn sendIdentity on for it under Integrations, then apply again", t.Name)
			}
			continue
		}
		if err := validateTenantEndpointURL(want.URL, false, s.isOperator(a.p) || s.AllowPrivateProbes); err != nil {
			return fmt.Errorf("tool server %s: url: %w", t.Name, err)
		}
		if _, err := enterprise.CheckMCPServer(want); err != nil {
			return fmt.Errorf("tool server %s: %w", t.Name, err)
		}
	}
	return nil
}

// toolServers puts the bundle's tool servers into the workspace's catalog. One that is
// there under the same name is used as it is, if it has the same address.
func (a *bundleApply) toolServers() error {
	s := a.s
	catalog := s.Governance.ListMCPServersForTenant(a.tenant)
	isAdmin := s.Governance.RequireRole(a.p, enterprise.RoleAdmin)
	providers := []string{}
	if s.Vault != nil {
		if list, err := s.Vault.ListProvidersFor(a.tenant); err == nil {
			for _, pr := range list {
				providers = append(providers, pr.Name)
			}
		}
	}
	for _, t := range a.b.ToolServers {
		want := wantedToolServer(t)
		// The catalog tells names apart without regard to case, so the lookup does too.
		i := slices.IndexFunc(catalog, func(c enterprise.MCPServerRecord) bool { return strings.EqualFold(c.Name, t.Name) })
		switch {
		case i >= 0 && strings.TrimRight(catalog[i].URL, "/") != strings.TrimRight(want.URL, "/"):
			return toolServerNameTaken(t.Name, catalog[i].URL)
		case i >= 0:
			a.servers[t.Name] = catalog[i]
			a.step("toolServer", t.Name, "unchanged", catalog[i].ID, "")
		case !isAdmin:
			return &bundleStepError{code: http.StatusForbidden, msg: fmt.Sprintf("tool server %s: adding a tool server to the workspace needs the admin role", t.Name)}
		case a.dry:
			a.servers[t.Name] = want
			a.step("toolServer", t.Name, "create", "", "")
		default:
			code, body := s.inner(a.r, http.MethodPost, "/v1/mcp-servers", map[string]any{
				"name": want.Name, "description": want.Description, "url": want.URL, "auth": want.Auth,
			})
			if code != http.StatusCreated {
				return innerErr("tool server "+t.Name, code, body)
			}
			var made enterprise.MCPServerRecord
			if err := json.Unmarshal(body, &made); err != nil {
				return err
			}
			a.servers[t.Name] = made
			a.step("toolServer", t.Name, "create", made.ID, "")
		}
		a.needs(t.Name, a.servers[t.Name].Auth, providers)
	}
	return nil
}

// toolServerNameTaken refuses a bundle's tool server whose name the catalog has at
// another address.
func toolServerNameTaken(name, url string) error {
	return &bundleStepError{code: http.StatusBadRequest, msg: fmt.Sprintf("tool server %s: the workspace already has a tool server of that name at another address (%s). Rename that one under Integrations, or give the bundle's server another name", name, url)}
}

// wantedToolServer is the catalog record a bundle's tool server asks for.
func wantedToolServer(t enterprise.BundleToolServer) enterprise.MCPServerRecord {
	want := enterprise.MCPServerRecord{Name: t.Name, Description: t.Description, URL: t.URL}
	if t.Auth != nil {
		want.Auth = *t.Auth
	}
	if t.Gallery != "" {
		for _, g := range enterprise.MCPGallery() {
			if g.Key == t.Gallery {
				want.URL, want.Auth = g.URL, g.Auth
				if want.Description == "" {
					want.Description = g.Description
				}
			}
		}
	}
	if want.Auth.Type == "" {
		want.Auth.Type = "none"
	}
	return want
}

// needs notes what the workspace still has to set up for a tool server's sign-in.
func (a *bundleApply) needs(name string, auth spec.MCPAuthSpec, providers []string) {
	s := a.s
	need := func(kind, what string) {
		a.res.Needs = append(a.res.Needs, BundleNeed{Kind: kind, Name: what, ToolServer: name})
	}
	switch auth.Type {
	case "workspace-oauth", "end-user-oauth":
		if !slices.Contains(providers, auth.Provider) {
			need("oauthApp", auth.Provider)
			return
		}
		if auth.Type == "workspace-oauth" && s.Vault != nil {
			if _, _, err := s.Vault.ConnectionAccessToken(a.r.Context(), a.tenant, auth.Provider); err != nil {
				need("account", auth.Provider)
			}
		}
	case "workspace-secret":
		if s.Vault == nil {
			return
		}
		if _, ok, err := s.Vault.GetWorkspaceSecretForTenant(a.r.Context(), a.tenant, auth.SecretRef); err == nil && !ok {
			need("secret", auth.SecretRef)
		}
	}
}

// desired is the spec the bundle wants an agent to have. ids names the agents that exist.
func (a *bundleApply) desired(ba enterprise.BundleAgent, ids map[string]string) spec.AgentSpec {
	sp := ba.Spec
	if sp.Metadata.Name == "" {
		sp.Metadata.Name = ba.Name
	}
	sp.Tools.MCPServers = slices.Clone(sp.Tools.MCPServers)
	sp.Tools.BuiltIn.DelegateAgents = slices.Clone(sp.Tools.BuiltIn.DelegateAgents)
	for _, name := range ba.ToolServers {
		rec := a.servers[name]
		if slices.ContainsFunc(sp.Tools.MCPServers, func(m spec.MCPServerSpec) bool { return m.Name == rec.Name }) {
			continue
		}
		sp.Tools.MCPServers = append(sp.Tools.MCPServers, spec.MCPServerSpec{ID: rec.ID, Name: rec.Name, URL: rec.URL, Auth: rec.Auth})
	}
	for _, d := range ba.Delegates {
		if id := ids[d]; id != "" {
			sp.Tools.BuiltIn.DelegateAgents = append(sp.Tools.BuiltIn.DelegateAgents, id)
		}
	}
	return sp
}

func (a *bundleApply) applyAgents() error {
	s := a.s
	ids := map[string]string{}
	existing := map[string]store.AgentRecord{}
	for _, ba := range a.b.Agents {
		if was, ok := a.prev.Agents[ba.Name]; ok {
			if rec, ok := s.Store.GetAgent(was.ID); ok && agentTenant(rec) == a.tenant && !rec.Archived {
				ids[ba.Name], existing[ba.Name] = was.ID, rec
				a.agents[ba.Name] = was
			}
		}
	}
	if !s.Governance.RequireRole(a.p, enterprise.RoleAdmin) {
		for _, ba := range a.b.Agents {
			for _, name := range ba.ToolServers {
				if srv := a.servers[name]; srv.AccessMode != enterprise.MCPAccessAll && (ids[ba.Name] == "" || !slices.Contains(srv.AllowedAgentIDs, ids[ba.Name])) {
					return &bundleStepError{code: http.StatusForbidden, msg: fmt.Sprintf("agent %s: letting an agent use tool server %s needs the admin role", ba.Name, name)}
				}
			}
		}
	}
	// New agents first, so that every agent has an id for the others to name.
	created := map[string]string{} // the hash each was created with
	planned := map[string]bool{}   // a dry run's new agents
	for _, ba := range a.b.Agents {
		if ids[ba.Name] != "" {
			continue
		}
		if a.dry {
			a.step("agent", ba.Name, "create", "", "")
			planned[ba.Name] = true
			continue
		}
		sp := a.desired(ba, ids)
		code, body := s.inner(a.r, http.MethodPost, "/v1/agents", sp)
		if code != http.StatusCreated {
			return innerErr("agent "+ba.Name, code, body)
		}
		var rec store.AgentRecord
		if err := json.Unmarshal(body, &rec); err != nil {
			return err
		}
		ids[ba.Name] = rec.ID
		created[ba.Name] = specHash(sp)
		a.agents[ba.Name] = enterprise.AppliedAgent{ID: rec.ID, Version: rec.LatestVersion, SpecHash: created[ba.Name], Spec: &sp}
		a.step("agent", ba.Name, "create", rec.ID, "")
		// Each new part is recorded as it is made, so a later failure can't orphan it.
		if err := a.recordProgress(); err != nil {
			return err
		}
	}
	for _, ba := range a.b.Agents {
		id := ids[ba.Name]
		if planned[ba.Name] {
			a.grants(ba, "")
			continue
		}
		with := ids
		if len(planned) > 0 {
			// A dry run's new agents have no ids yet. They stand in the others' delegates
			// under a made-up one, so that an agent that gains a delegate shows as an update.
			with = maps.Clone(ids)
			for name := range planned {
				with[name] = "new:" + name
			}
		}
		sp := a.desired(ba, with)
		hash := specHash(sp)
		was, old := a.prev.Agents[ba.Name]
		rec, isOld := existing[ba.Name]
		switch {
		case created[ba.Name] == hash:
		case created[ba.Name] != "" || !old || !isOld || was.SpecHash != hash:
			detail := ""
			var changes []string
			if isOld && was.Spec != nil {
				changes = specChanges(*was.Spec, sp)
			}
			if isOld && rec.LatestVersion != was.Version {
				detail = fmt.Sprintf("the agent was changed after the bundle wrote version %d; the bundle's version goes on top, and the changes stay in the history", was.Version)
			}
			if a.dry {
				a.step("agent", ba.Name, "update", id, detail, changes...)
				break
			}
			code, body := s.inner(a.r, http.MethodPut, "/v1/agents/"+id, sp)
			if code != http.StatusOK {
				return innerErr("agent "+ba.Name, code, body)
			}
			var updated store.AgentRecord
			if err := json.Unmarshal(body, &updated); err != nil {
				return err
			}
			a.agents[ba.Name] = enterprise.AppliedAgent{ID: id, Version: updated.LatestVersion, SpecHash: hash, Spec: &sp}
			a.changed = true
			if err := a.recordProgress(); err != nil {
				return err
			}
			if created[ba.Name] == "" {
				a.step("agent", ba.Name, "update", id, detail, changes...)
			}
		default:
			a.step("agent", ba.Name, "unchanged", id, "")
		}
		if err := a.grants(ba, id); err != nil {
			return err
		}
	}
	a.evals()
	return nil
}

// grants lets an agent use the bundle's tool servers that it names. The catalog lets an
// agent use a server only once the agent is named there. Each one that is missing is a
// step, so that an apply that stopped before it is not taken for finished.
func (a *bundleApply) grants(ba enterprise.BundleAgent, id string) error {
	for _, name := range ba.ToolServers {
		srv := a.servers[name]
		if srv.AccessMode == enterprise.MCPAccessAll || (id != "" && slices.Contains(srv.AllowedAgentIDs, id)) {
			continue
		}
		label := ba.Name + " uses " + name
		if a.dry {
			a.step("access", label, "create", "", "")
			continue
		}
		code, body := a.s.inner(a.r, http.MethodPost, "/v1/mcp-servers/"+srv.ID+"/grant", map[string]any{"agentId": id})
		if code != http.StatusOK {
			return innerErr(fmt.Sprintf("letting agent %s use tool server %s", ba.Name, name), code, body)
		}
		a.step("access", label, "create", srv.ID, "")
	}
	return nil
}

// evals reports whether the eval cases kept with the bundle change.
func (a *bundleApply) evals() {
	if len(a.b.Evals) == 0 && len(a.prev.Evals) == 0 {
		return
	}
	was, _ := json.Marshal(a.prev.Evals)
	now, _ := json.Marshal(a.b.Evals)
	action := "update"
	switch {
	case len(a.prev.Evals) == 0:
		action = "create"
	case bytes.Equal(was, now):
		action = "unchanged"
	}
	a.step("evals", fmt.Sprintf("%d sets", len(a.b.Evals)), action, "", "")
}

func (a *bundleApply) applySchedules() error {
	s := a.s
	current := map[string]jobs.Schedule{}
	for _, sc := range s.Scheduler.List(a.tenant, "") {
		current[sc.ID] = sc
	}
	// What an earlier apply replaced and could not delete goes first.
	left := []string{}
	for _, id := range a.stale {
		old, ok := current[id]
		if !ok {
			continue
		}
		if a.dry {
			a.step("schedule", old.Name+" (replaced)", "delete", id, "an earlier apply replaced it and could not delete it")
			left = append(left, id)
			continue
		}
		if err := s.Scheduler.Delete(id); err != nil {
			a.stale = append(left, a.stale[slices.Index(a.stale, id):]...)
			return fmt.Errorf("schedule %s: an earlier apply replaced it, and it still can't be deleted: %w", id, err)
		}
		a.step("schedule", old.Name+" (replaced)", "delete", id, "an earlier apply replaced it and could not delete it")
	}
	a.stale = left
	for _, bs := range a.b.Schedules {
		agentID := a.agents[bs.Agent].ID
		enabled := bs.Enabled == nil || *bs.Enabled
		if old, ok := current[a.prev.Schedules[bs.Name]]; ok {
			// Whether a schedule runs is the workspace's choice once it exists.
			kept := ""
			if old.Enabled != enabled {
				kept = "stays switched off; a bundle doesn't change this once the schedule exists"
				if old.Enabled {
					kept = "stays switched on; a bundle doesn't change this once the schedule exists"
				}
			}
			if old.AgentID == agentID && old.CronExpr == bs.Cron && old.Prompt == bs.Prompt {
				a.schedules[bs.Name] = old.ID
				a.step("schedule", bs.Name, "unchanged", old.ID, kept)
				continue
			}
			var changes []string
			if old.AgentID != agentID {
				changes = append(changes, "agent")
			}
			if old.CronExpr != bs.Cron {
				changes = append(changes, "cron")
			}
			if old.Prompt != bs.Prompt {
				changes = append(changes, "prompt")
			}
			// A schedule can't be edited in place: the changed one replaces it.
			if a.dry {
				a.step("schedule", bs.Name, "update", old.ID, kept, changes...)
				continue
			}
			// The new one is made before the old one goes, so a failure loses nothing.
			// It is made here and not through the endpoint, whose limit on the number
			// of schedules would count a replacement as one more.
			next := old
			next.ID, next.AgentID, next.CronExpr, next.Prompt = "", agentID, bs.Cron, bs.Prompt
			next.Name, next.LastRunAt = bs.Name, time.Time{}
			made, err := s.Scheduler.Create(next)
			if err != nil {
				return fmt.Errorf("schedule %s: %w", bs.Name, err)
			}
			a.schedules[bs.Name] = made.ID
			a.changed = true
			// The record learns of both before the old one goes. If the delete fails,
			// and the store with it, the next apply still knows what to delete.
			a.stale = append(a.stale, old.ID)
			if err := a.recordProgress(); err != nil {
				// Back to the old one. If the new one can't be deleted either, it is
				// the one that is left over.
				a.schedules[bs.Name] = old.ID
				a.stale = a.stale[:len(a.stale)-1]
				if delErr := s.Scheduler.Delete(made.ID); delErr != nil {
					a.stale = append(a.stale, made.ID)
					return fmt.Errorf("schedule %s: %w; the changed one (%s) was made and could not be deleted again: %v", bs.Name, err, made.ID, delErr)
				}
				return fmt.Errorf("schedule %s: %w", bs.Name, err)
			}
			if err := s.Scheduler.Delete(old.ID); err != nil {
				return fmt.Errorf("schedule %s: the changed one is made, but the one it replaces (%s) could not be deleted: %w. Apply again to delete it", bs.Name, old.ID, err)
			}
			a.stale = a.stale[:len(a.stale)-1]
			s.Governance.RecordAudit(a.p, "schedule.create", made.ID, map[string]any{"agentId": made.AgentID, "cronExpr": made.CronExpr, "replaces": old.ID})
			id := made.ID
			a.step("schedule", bs.Name, "update", id, kept, changes...)
			continue
		}
		if a.dry {
			a.step("schedule", bs.Name, "create", "", "")
			continue
		}
		id, err := a.createSchedule(bs, agentID, enabled)
		if err != nil {
			return err
		}
		a.step("schedule", bs.Name, "create", id, "")
	}
	return nil
}

func (a *bundleApply) createSchedule(bs enterprise.BundleSchedule, agentID string, enabled bool) (string, error) {
	code, body := a.s.inner(a.r, http.MethodPost, "/v1/schedules", map[string]any{
		"agentId": agentID, "name": bs.Name, "cronExpr": bs.Cron, "prompt": bs.Prompt, "enabled": enabled,
	})
	if code != http.StatusCreated && code != http.StatusOK {
		return "", innerErr("schedule "+bs.Name, code, body)
	}
	var made jobs.Schedule
	if err := json.Unmarshal(body, &made); err != nil {
		return "", err
	}
	a.schedules[bs.Name] = made.ID
	a.changed = true
	if err := a.recordProgress(); err != nil {
		return "", err
	}
	return made.ID, nil
}

// checkTriggers refuses what the trigger endpoints would refuse.
func (a *bundleApply) checkTriggers() error {
	if len(a.b.Triggers) == 0 {
		return nil
	}
	s := a.s
	current, err := a.currentTriggers()
	if err != nil {
		return err
	}
	harness := map[string]string{}
	for _, ba := range a.b.Agents {
		harness[ba.Name] = ba.Spec.Runtime.Harness
	}
	added := 0
	for _, bt := range a.b.Triggers {
		t, err := bt.Trigger(a.tenant, "")
		if err != nil {
			return fmt.Errorf("trigger %s: %w", bt.Name, err)
		}
		if !store.ValidEnvironment(t.Environment) {
			return fmt.Errorf("trigger %s: unknown environment %q (expected one of %s)", bt.Name, t.Environment, strings.Join(store.Environments, ", "))
		}
		old, has := current[a.prev.Triggers[bt.Name]]
		if !has {
			added++
		} else if old.Source != t.Source {
			return fmt.Errorf("trigger %s: a trigger keeps its source; give the changed one another name", bt.Name)
		}
		// As the endpoint does: one that is there already can change its other parts if
		// the app is gone.
		if t.GitHub != nil && (!has || old.GitHub == nil || old.GitHub.GitAccessID != t.GitHub.GitAccessID || old.GitHub.Checkout != t.GitHub.Checkout) {
			_, msg, err := s.gitHubTriggerProblem(a.r.Context(), t, harness[bt.Agent])
			switch {
			case errors.Is(err, enterprise.ErrNotFound):
				return fmt.Errorf("trigger %s: the workspace has no Git access %q. Add one under Integrations and give its id", bt.Name, t.GitHub.GitAccessID)
			case err != nil:
				log.Printf("bundles: the Git access of trigger %s: %v", bt.Name, err)
				return &bundleStepError{code: http.StatusServiceUnavailable, msg: "trigger " + bt.Name + ": could not read its Git access; try again"}
			case msg != "":
				return fmt.Errorf("trigger %s: %s", bt.Name, msg)
			}
		}
	}
	if most := enterprise.TriggerLimit(s.triggerLimit(a.tenant)); added > 0 && len(current)+added > most {
		return fmt.Errorf("the bundle adds %d triggers, and the workspace can have %d in all; delete some first", added, most)
	}
	return nil
}

func (a *bundleApply) currentTriggers() (map[string]enterprise.Trigger, error) {
	all, err := a.s.Governance.Triggers(func(t enterprise.Trigger) bool { return t.TenantID == a.tenant })
	if err != nil {
		log.Printf("bundles: %v", err)
		return nil, &bundleStepError{code: http.StatusServiceUnavailable, msg: "reading the workspace's triggers failed; try again"}
	}
	current := map[string]enterprise.Trigger{}
	for _, t := range all {
		current[t.ID] = t
	}
	return current, nil
}

// applyTriggers makes the bundle's triggers, or changes the ones an earlier apply made.
func (a *bundleApply) applyTriggers() error {
	if len(a.b.Triggers) == 0 {
		return nil
	}
	current, err := a.currentTriggers()
	if err != nil {
		return err
	}
	for _, bt := range a.b.Triggers {
		want, err := bt.Trigger(a.tenant, a.agents[bt.Agent].ID)
		if err != nil {
			return fmt.Errorf("trigger %s: %w", bt.Name, err)
		}
		old, ok := current[a.prev.Triggers[bt.Name]]
		// Which environment an existing trigger's runs use is the workspace's choice,
		// unless the bundle names one: people move a trigger to prod once the agent is
		// published.
		if ok && bt.Environment == "" {
			want.Environment = old.Environment
		}
		body := map[string]any{
			"agentId": want.AgentID, "name": want.Name, "source": want.Source, "prompt": want.Prompt, "conditions": want.Conditions,
			"environment": want.Environment, "runsPerDay": want.RunsPerDay, "enabled": want.Enabled,
		}
		if want.GitHub != nil {
			body["github"] = want.GitHub
		}
		if want.Work != nil {
			body["work"] = want.Work
		}
		if !ok {
			if a.dry {
				a.step("trigger", bt.Name, "create", "", a.unpublishedFor(bt.Agent, want))
				continue
			}
			code, raw := a.s.inner(a.r, http.MethodPost, "/v1/triggers", body)
			if code != http.StatusCreated {
				return innerErr("trigger "+bt.Name, code, raw)
			}
			var made enterprise.Trigger
			if err := json.Unmarshal(raw, &made); err != nil {
				return err
			}
			a.triggers[bt.Name] = made.ID
			a.changed = true
			if err := a.recordProgress(); err != nil {
				return err
			}
			detail := a.unpublishedFor(bt.Agent, want)
			if made.Source == enterprise.TriggerWebhook {
				detail = strings.TrimPrefix(detail+"; its address is on the agent's Deploy tab; make a new secret there to sign what you send", "; ")
			}
			a.step("trigger", bt.Name, "create", made.ID, detail)
			continue
		}
		// Whether a trigger runs is the workspace's choice once it exists.
		kept := ""
		if old.Enabled != want.Enabled {
			kept = "stays switched off; a bundle doesn't change this once the trigger exists"
			if old.Enabled {
				kept = "stays switched on; a bundle doesn't change this once the trigger exists"
			}
		}
		var changes []string
		for field, differs := range map[string]bool{
			"agent": old.AgentID != want.AgentID, "name": old.Name != want.Name, "prompt": old.Prompt != want.Prompt,
			"conditions":  !(len(old.Conditions) == 0 && len(want.Conditions) == 0) && !reflect.DeepEqual(old.Conditions, want.Conditions),
			"environment": old.Environment != want.Environment, "runsPerDay": old.RunsPerDay != want.RunsPerDay,
			"github": !sameGitHubTrigger(old.GitHub, want.GitHub),
			"work":   !reflect.DeepEqual(old.Work, want.Work),
		} {
			if differs {
				changes = append(changes, field)
			}
		}
		slices.Sort(changes)
		// The trigger keeps its environment when it gets another agent. One that the
		// new agent has no version in starts nothing until someone publishes it there.
		if old.AgentID != want.AgentID {
			if note := a.unpublishedFor(bt.Agent, want); kept == "" {
				kept = note
			} else if note != "" {
				kept += "; " + note
			}
		}
		a.triggers[bt.Name] = old.ID
		if len(changes) == 0 {
			a.step("trigger", bt.Name, "unchanged", old.ID, kept)
			continue
		}
		if a.dry {
			a.step("trigger", bt.Name, "update", old.ID, kept, changes...)
			continue
		}
		body["enabled"] = old.Enabled
		if code, raw := a.s.inner(a.r, http.MethodPut, "/v1/triggers/"+old.ID, body); code != http.StatusOK {
			return innerErr("trigger "+bt.Name, code, raw)
		}
		a.step("trigger", bt.Name, "update", old.ID, kept, changes...)
	}
	return nil
}

// unpublishedFor says, for a step's detail, that a trigger's agent has no version in the
// environment its runs use. An apply always leaves the bundle's agents with one in dev.
func (a *bundleApply) unpublishedFor(agent string, want enterprise.Trigger) string {
	if want.Environment == "dev" {
		return ""
	}
	rec, exists := a.s.Store.GetAgent(want.AgentID)
	if _, published := rec.SpecFor(want.Environment); exists && published {
		return ""
	}
	return fmt.Sprintf("its runs use %s, where agent %s has no version yet: publish it there, or the trigger's events start nothing", want.Environment, agent)
}

func sameGitHubTrigger(a, b *enterprise.GitHubTrigger) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.GitAccessID == b.GitAccessID && a.Checkout == b.Checkout && a.Bots == b.Bots &&
		slices.Equal(a.Events, b.Events) && slices.Equal(a.Repositories, b.Repositories)
}

// recordProgress saves, in the middle of an apply, what it has made so far.
func (a *bundleApply) recordProgress() error {
	a.incomplete = true
	defer func() { a.incomplete = false }()
	if err := a.record(a.answers); err != nil {
		// The store's fault, not the bundle's.
		return &bundleStepError{code: http.StatusInternalServerError, msg: err.Error()}
	}
	return nil
}

// record saves what the workspace now has of the bundle.
func (a *bundleApply) record(answers map[string]string) error {
	rec := enterprise.AppliedBundle{
		TenantID: a.tenant, Name: a.b.Name, Version: a.b.Version, Title: a.b.Title, Answers: answers,
		Agents: maps.Clone(a.agents), Schedules: maps.Clone(a.schedules), Triggers: maps.Clone(a.triggers), Evals: a.b.Evals,
		AppliedBy: a.p.Subject, AppliedAt: time.Now().UTC(), CreatedAt: a.prev.CreatedAt,
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = rec.AppliedAt
	}
	rec.StaleSchedules = slices.Clone(a.stale)
	if a.incomplete {
		// The version stays the last one that finished. The answers are this apply's,
		// because the agents it reached were written with them.
		rec.Incomplete, rec.Attempted = true, a.b.Version
		rec.Version, rec.Title, rec.Evals = a.prev.Version, a.prev.Title, a.prev.Evals
	}
	// What an earlier apply made and this one didn't reach is still the bundle's.
	for name, was := range a.prev.Agents {
		if _, ok := rec.Agents[name]; !ok {
			rec.Agents[name] = was
		}
	}
	for name, id := range a.prev.Schedules {
		if _, ok := rec.Schedules[name]; !ok {
			rec.Schedules[name] = id
		}
	}
	for name, id := range a.prev.Triggers {
		if _, ok := rec.Triggers[name]; !ok {
			if rec.Triggers == nil {
				rec.Triggers = map[string]string{}
			}
			rec.Triggers[name] = id
		}
	}
	if err := a.s.Governance.SaveAppliedBundle(rec); err != nil {
		return err
	}
	a.saved = rec
	return nil
}
