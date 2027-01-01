package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/jobs"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/triggers"
	"github.com/kimayatech/yaaf/control-plane/work"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/spec"
)

// A piece of work goes on in steps, each of which is a run. Whatever changes the record,
// on any instance, then queues a job for each new step, under an id that follows from the
// step, so there is one job however many instances try. The record is saved first: if an
// instance dies in between, watchWork finds the step and queues it.

func (s *Server) workRoutes() {
	s.mux.HandleFunc("GET /v1/work", s.handleWorkList)
	s.mux.HandleFunc("POST /v1/work", s.handleWorkCreate)
	s.mux.HandleFunc("GET /v1/work/{id}", s.handleWork)
	s.mux.HandleFunc("PATCH /v1/work/{id}", s.handleWorkUpdate)
	s.mux.HandleFunc("POST /v1/work/{id}/messages", s.handleWorkMessage)
	s.mux.HandleFunc("POST /v1/work/{id}/done", func(w http.ResponseWriter, r *http.Request) { s.handleWorkClose(w, r, work.StatusDone) })
	s.mux.HandleFunc("POST /v1/work/{id}/cancel", func(w http.ResponseWriter, r *http.Request) { s.handleWorkClose(w, r, work.StatusCancelled) })
}

type workStep struct {
	Work, Step string
	// Agents are those the lead agent can give tasks to; none for the agent of a task.
	Agents []spec.TaskAgent
}

type workStepKey struct{}

// withWorkStep marks ctx as that of a run for a step of a piece of work.
func withWorkStep(ctx context.Context, st workStep) context.Context {
	return context.WithValue(ctx, workStepKey{}, st)
}

// noteWork has a new run know the work that it is for. A helper's run belongs to the step of
// the run that asked it.
func (s *Server) noteWork(ctx context.Context, r *RunRecord, sp *spec.AgentSpec) {
	st, _ := ctx.Value(workStepKey{}).(workStep)
	sp.Tools.BuiltIn.TaskAgents = st.Agents
	if st.Work == "" {
		sp.Policies.Checks = nil // nobody would send the agent back
	}
	r.WorkID, r.WorkStep = st.Work, st.Step
	if parent, _ := ctx.Value(parentRunKey{}).(string); parent != "" {
		if p, ok := s.getRun(parent); ok {
			r.WorkID, r.WorkStep, r.WorkHelper = p.WorkID, p.WorkStep, p.WorkID != ""
		}
	}
}

func (s *Server) workError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, enterprise.ErrNotFound):
		writeErrCode(w, http.StatusNotFound, codeNotFound, "work not found")
	case errors.Is(err, enterprise.ErrConflict):
		writeErr(w, http.StatusConflict, strings.TrimPrefix(err.Error(), enterprise.ErrConflict.Error()+": "))
	case errors.Is(err, work.ErrRefused):
		writeErr(w, http.StatusConflict, strings.TrimPrefix(err.Error(), work.ErrRefused.Error()+": "))
	default:
		log.Printf("work: %v", err)
		writeErr(w, http.StatusInternalServerError, "could not read or save the work; try again")
	}
}

// workView is a record with what waits for approval.
type workView struct {
	work.Record
	Approvals []waitingApproval `json:"approvals,omitempty"`
}

// viewWork leaves out the texts that only the record itself has if brief is set.
func (s *Server) viewWork(brief bool, all ...work.Record) []workView {
	waiting := map[string][]waitingApproval{}
	for _, r := range all {
		if r.Open == "" {
			continue
		}
		for _, a := range s.waitingApprovals(r.TenantID) {
			if a.WorkID != "" {
				waiting[a.WorkID] = append(waiting[a.WorkID], a)
			}
		}
		break // they are of one workspace
	}
	out := make([]workView, 0, len(all))
	for _, r := range all {
		v := workView{Record: r, Approvals: waiting[r.ID]}
		if len(v.Approvals) > 0 && r.Status == work.StatusWorking {
			v.Status, v.Reason = work.StatusNeedsYou, "A tool call waits for approval."
		}
		v.AwaitsPulls, v.Unfinished, v.ByPulls = "", "", false
		v.PullRequests = slices.Clone(r.PullRequests)
		for i := range v.PullRequests {
			// Its agent gets the failure, and the rest is only for the record.
			p := &v.PullRequests[i]
			p.Failed, p.Suites, p.RoundAt, p.Replaced = "", nil, "", ""
		}
		v.Steps = slices.Clone(r.Steps)
		for i := range v.Steps {
			v.Steps[i].Feedback = ""
		}
		if brief {
			v.Messages, v.Steps, v.Approvals = []work.Message{}, []work.Step{}, nil
			v.Tasks = slices.Clone(r.Tasks)
			for i := range v.Tasks {
				v.Tasks[i].Prompt, v.Tasks[i].Result = "", ""
			}
		}
		out = append(out, v)
	}
	return out
}

func (s *Server) handleWorkList(w http.ResponseWriter, r *http.Request) {
	_, tenant, ok := s.authorizeSelected(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit := 100
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 500 {
			writeErr(w, http.StatusBadRequest, "limit must be between 1 and 500")
			return
		}
		limit = n
	}
	if c := q.Get("closed"); c != "" && c != "true" && c != "false" {
		writeErr(w, http.StatusBadRequest, "closed must be true or false")
		return
	}
	list := s.Governance.Work
	if q.Get("closed") == "false" {
		list = s.Governance.UnfinishedWork
	}
	all, err := list(tenant)
	if err != nil {
		s.workError(w, err)
		return
	}
	views := s.viewWork(true, all...)
	views = slices.DeleteFunc(views, func(v workView) bool {
		closed := v.Closed != ""
		return (q.Get("closed") != "" && q.Get("closed") != strconv.FormatBool(closed)) || (q.Get("agentId") != "" && v.AgentID != q.Get("agentId")) || (q.Get("status") != "" && v.Status != q.Get("status"))
	})
	writeJSON(w, http.StatusOK, map[string]any{"work": views[:min(limit, len(views))]})
}

// workFor finds the piece of work that a request names, if the caller may see it.
func (s *Server) workFor(w http.ResponseWriter, r *http.Request, role enterprise.Role) (work.Record, enterprise.Principal, bool) {
	p, _, ok := s.authorizeSelected(w, r, role)
	if !ok {
		return work.Record{}, p, false
	}
	rec, err := s.Governance.WorkByID(r.PathValue("id"))
	if err == nil && p.TenantID != defaultTenant && rec.TenantID != p.TenantID {
		err = enterprise.ErrNotFound
	}
	if err != nil {
		s.workError(w, err)
		return rec, p, false
	}
	return rec, p, true
}

func (s *Server) handleWork(w http.ResponseWriter, r *http.Request) {
	if rec, _, ok := s.workFor(w, r, enterprise.RoleViewer); ok {
		writeJSON(w, http.StatusOK, s.viewWork(false, rec)[0])
	}
}

// readWorkBody reads a request strictly, and drops what the store can't keep.
func readWorkBody(w http.ResponseWriter, r *http.Request, in any) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return false
	}
	return true
}

func noNUL(s string) string { return strings.ReplaceAll(s, "\x00", "") }

// allowWork checks what counts for the runs that a request starts.
func (s *Server) allowWork(w http.ResponseWriter, tenant string, user store.EndUser, cluster string) bool {
	return s.allowBudget(w, tenant, cluster) && s.allowUserRun(w, tenant, user, false)
}

func (s *Server) handleWorkCreate(w http.ResponseWriter, r *http.Request) {
	p, tenant, ok := s.authorizeSelected(w, r, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	var in struct {
		AgentID     string      `json:"agentId"`
		Prompt      string      `json:"prompt"`
		Title       string      `json:"title"`
		Environment string      `json:"environment"`
		EndUserID   string      `json:"endUserId"`
		AccountID   string      `json:"accountId"`
		Limits      work.Limits `json:"limits"`
		// Repositories take the place of the agents' own.
		Repositories []spec.Repository `json:"repositories"`
	}
	if !readWorkBody(w, r, &in) {
		return
	}
	agent, exists := s.Store.GetAgent(in.AgentID)
	if !exists || agentTenant(agent) != tenant {
		writeErr(w, http.StatusNotFound, "agent not found")
		return
	}
	if in.Environment != "" && !store.ValidEnvironment(in.Environment) {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("unknown environment %q (expected one of %s)", in.Environment, strings.Join(store.Environments, ", ")))
		return
	}
	sp, err := workAgentSpec(agent, in.Environment)
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	user, ok := s.namedUser(w, tenant, in.AccountID, in.EndUserID)
	if !ok {
		return
	}
	if !s.allowRepositories(w, tenant, sp, in.Repositories, false) {
		return
	}
	rec, err := work.New(work.Record{
		Repositories: in.Repositories,
		TenantID:     tenant, AgentID: in.AgentID, Environment: in.Environment, Title: noNUL(in.Title),
		EndUserID: in.EndUserID, AccountID: in.AccountID, CreatedBy: p.Subject, Limits: in.Limits,
	}, noNUL(in.Prompt), time.Now().UTC())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.allowWork(w, tenant, user, sp.Runtime.ClusterID) {
		return
	}
	if err := s.Governance.NewWork(rec); err != nil {
		s.workError(w, err)
		return
	}
	s.startSteps(*rec)
	s.Governance.RecordAudit(p, "work.create", rec.ID, map[string]any{"agentId": rec.AgentID})
	writeJSON(w, http.StatusCreated, s.viewWork(false, *rec)[0])
}

func (s *Server) handleWorkUpdate(w http.ResponseWriter, r *http.Request) {
	rec, p, ok := s.workFor(w, r, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	var in struct {
		Limits struct {
			MaxTasks    *int     `json:"maxTasks"`
			MaxParallel *int     `json:"maxParallel"`
			MaxCostUSD  *float64 `json:"maxCostUsd"`
			MaxRounds   *int     `json:"maxRounds"`
		} `json:"limits"`
	}
	if !readWorkBody(w, r, &in) {
		return
	}
	set := func(l work.Limits) work.Limits {
		if in.Limits.MaxTasks != nil {
			l.MaxTasks = *in.Limits.MaxTasks
		}
		if in.Limits.MaxParallel != nil {
			l.MaxParallel = *in.Limits.MaxParallel
		}
		if in.Limits.MaxCostUSD != nil {
			l.MaxCostUSD = *in.Limits.MaxCostUSD
		}
		if in.Limits.MaxRounds != nil {
			l.MaxRounds = *in.Limits.MaxRounds
		}
		return l
	}
	l := set(rec.Limits)
	if err := l.Check(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	rec, err := s.changeWork(rec.ID, func(r *work.Record) error { return r.SetLimits(set(r.Limits), time.Now().UTC()) })
	if err != nil {
		s.workError(w, err)
		return
	}
	s.Governance.RecordAudit(p, "work.update", rec.ID, map[string]any{"agentId": rec.AgentID})
	writeJSON(w, http.StatusOK, s.viewWork(false, rec)[0])
}

func (s *Server) handleWorkMessage(w http.ResponseWriter, r *http.Request) {
	rec, p, ok := s.workFor(w, r, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	var in struct {
		Text string `json:"text"`
	}
	if !readWorkBody(w, r, &in) {
		return
	}
	if err := work.CheckText("text", in.Text); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	cluster := ""
	if agent, ok := s.Store.GetAgent(rec.AgentID); ok {
		cluster = agent.ActiveSpec().Runtime.ClusterID
	}
	if !s.allowWork(w, rec.TenantID, store.EndUser{AccountID: rec.AccountID, ID: rec.EndUserID}, cluster) {
		return
	}
	rec, err := s.changeWork(rec.ID, func(r *work.Record) error { return r.Say(noNUL(in.Text), p.Subject, time.Now().UTC()) })
	if err != nil {
		s.workError(w, err)
		return
	}
	s.Governance.RecordAudit(p, "work.message", rec.ID, map[string]any{"agentId": rec.AgentID})
	writeJSON(w, http.StatusOK, s.viewWork(false, rec)[0])
}

func (s *Server) handleWorkClose(w http.ResponseWriter, r *http.Request, as string) {
	rec, p, ok := s.workFor(w, r, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	rec, err := s.closeWork(r.Context(), rec.ID, as)
	if err != nil {
		s.workError(w, err)
		return
	}
	s.Governance.RecordAudit(p, "work."+as, rec.ID, map[string]any{"agentId": rec.AgentID})
	writeJSON(w, http.StatusOK, s.viewWork(false, rec)[0])
}

func (s *Server) closeWork(ctx context.Context, id, as string) (work.Record, error) {
	rec, err := s.changeWork(id, func(r *work.Record) error { return r.Close(as, time.Now().UTC()) })
	if err != nil || as != work.StatusCancelled {
		return rec, err
	}
	for _, st := range rec.Steps {
		if st.Status == work.Running && st.RunID != "" {
			if err := s.requestStop(ctx, st.RunID); err != nil {
				return rec, err // asking again tries again
			}
		}
	}
	return rec, nil
}

/* ---- Steps ---- */

// changeWork changes a record and starts what can start then.
func (s *Server) changeWork(id string, change func(*work.Record) error) (work.Record, error) {
	rec, err := s.Governance.ChangeWork(id, change)
	if err == nil {
		s.startSteps(rec)
	}
	return rec, err
}

func workJobID(workID, step string) string { return workID + ":" + step }

// startSteps queues the steps that have no run yet.
func (s *Server) startSteps(rec work.Record) {
	for _, st := range rec.Steps {
		if st.Status != work.Running || st.RunID != "" {
			continue
		}
		agent := rec.AgentID
		if t := rec.Task(st.TaskID); t != nil {
			agent = t.AgentID
		}
		_, created, err := s.Jobs.EnqueueOnce(jobs.Job{
			ID: workJobID(rec.ID, st.ID), TenantID: rec.TenantID, AgentID: agent, EndUserID: rec.EndUserID, AccountID: rec.AccountID,
			Environment: rec.Environment, WorkID: rec.ID, WorkStep: st.ID,
		})
		if err != nil {
			log.Printf("work %s: queueing %s: %v; it is tried again soon", rec.ID, st.ID, err)
		} else if created {
			s.stayAwake()
		}
	}
}

// workAgentSpec is the version of an agent that works in env, or its latest one for "".
func workAgentSpec(rec store.AgentRecord, env string) (spec.AgentSpec, error) {
	name := rec.ActiveSpec().Metadata.Name
	if rec.Archived {
		return spec.AgentSpec{}, fmt.Errorf("agent %q (%s) is archived", name, rec.ID)
	}
	if env == "" {
		return rec.ActiveSpec(), nil
	}
	sp, ok := rec.SpecFor(env)
	if !ok {
		return sp, fmt.Errorf("agent %q (%s) has no version in %s. Promote one to %s first", name, rec.ID, env, env)
	}
	return sp, nil
}

// workRunID is the id of the run that a job of a piece of work starts.
func workRunID(job string) string { return messageRunID("work", job) }

// executeWorkJob starts the run of a step. The step ends when the run does, see workRunEnded.
func (s *Server) executeWorkJob(ctx context.Context, job *jobs.Job) error {
	rec, err := s.Governance.WorkByID(job.WorkID)
	if errors.Is(err, enterprise.ErrNotFound) {
		return nil // deleted
	} else if err != nil {
		return err
	}
	st := rec.Step(job.WorkStep)
	if st == nil || st.Status != work.Running || st.RunID != "" || rec.Closed != "" {
		return nil
	}
	// The step fails if its run can't start, and the lead agent or a person gets to know why.
	refuse := func(why error) error {
		_, err := s.changeWork(rec.ID, func(r *work.Record) error {
			if !r.End(st.ID, work.Outcome{Status: work.Failed, Error: why.Error(), NotBegun: true}, time.Now().UTC()) {
				return enterprise.ErrUnchanged
			}
			return nil
		})
		return err
	}
	agent, ok := s.Store.GetAgent(job.AgentID)
	if !ok {
		return refuse(fmt.Errorf("agent %q was deleted", job.AgentID))
	}
	sp, err := workAgentSpec(agent, rec.Environment)
	if err != nil {
		return refuse(err)
	}
	if s.life.isDraining() || s.turnsBusy(ctx, sp) {
		return jobs.ErrLater
	}
	user := store.EndUser{AccountID: rec.AccountID, ID: rec.EndUserID}
	if gone, err := s.userGone(rec.TenantID, user, rec.CreatedAt); err != nil {
		return err
	} else if gone {
		return refuse(errUserDeleted)
	}
	if err := s.budgetError(rec.TenantID); err != nil {
		return refuse(err)
	}

	threadID, ws := rec.ThreadID, workStep{Work: rec.ID, Step: st.ID}
	if t := rec.Task(st.TaskID); t != nil {
		threadID = t.ThreadID
		// Where only the team answers the lead agent's approvals, only the team answers the
		// task's, like a helper's in launchRunCtx.
		lead := ""
		if from := rec.Step(t.StartedBy); from != nil {
			lead = from.RunID
		}
		if run, ok := s.getRun(lead); !ok || run.StaffApprovals {
			sp.Policies.Approvals.Approvers = spec.ApproversStaff
		}
	} else {
		ws.Agents = s.taskAgents(rec.TenantID, rec.Environment, agent.ID, sp)
	}
	if threadID == "" {
		threadID = job.ThreadID // from a try before
	}
	if threadID == "" {
		repos, branch := rec.Repositories, ""
		if st.TaskID != "" {
			if repos, branch, err = s.taskRepositories(rec, st.TaskID, sp); errors.Is(err, errRepositoriesRefused) {
				return refuse(err)
			} else if err != nil {
				return err
			}
		}
		tr, err := s.Store.CreateUserThread(agent.ID, user, true, repos...)
		if err != nil {
			return err
		}
		if branch != "" {
			if _, err := s.Governance.ChangeWork(rec.ID, func(r *work.Record) error { r.Task(st.TaskID).Branch = branch; return nil }); err != nil {
				return err
			}
		}
		threadID = tr.ID
	}
	job.ThreadID = threadID

	runID := workRunID(job.ID)
	defer s.sending.lock(runID)()
	if _, taken, err := s.claimMessageRun(runID); err != nil {
		return err
	} else if taken {
		return nil
	}
	// The record names the run before it starts, so cancelling the work finds it.
	begun := false
	rec, err = s.Governance.ChangeWork(rec.ID, func(r *work.Record) error {
		if begun = r.Begin(job.WorkStep, runID, threadID, len(sp.Policies.Checks), time.Now().UTC()); !begun {
			return enterprise.ErrUnchanged
		}
		return nil
	})
	if err != nil || !begun {
		s.releaseMessageRun(runID)
		if errors.Is(err, enterprise.ErrNotFound) {
			err = nil
		}
		return err
	}
	runCtx := withWorkStep(withEnvironment(context.WithoutCancel(ctx), rec.Environment), ws)
	runCtx = withChatMessage(runCtx, chatMessage{RunID: runID})
	s.launchRunCtx(runCtx, threadID, sp, rec.Prompt(job.WorkStep), "", false)
	return nil
}

// taskRepositories are what the agent of a task works in, each with one branch to push,
// which no other task has. A repository whose branches the workspace names one by one keeps
// them, and one that agents may only read stays so.
func (s *Server) taskRepositories(rec work.Record, task string, sp spec.AgentSpec) (repos []spec.Repository, branch string, err error) {
	all := rec.Repositories
	if len(all) == 0 {
		all = sp.Runtime.Repositories
	}
	repos = slices.Clone(all)
	may, err := s.withPushBranches(rec.TenantID, all)
	if err != nil {
		return nil, "", err
	}
	name := fmt.Sprintf("%.8s-%.8s", strings.TrimPrefix(rec.ID, "work_"), strings.TrimPrefix(task, "task_"))
	for i := range repos {
		for _, pattern := range may[i].Push {
			if before, after, any := strings.Cut(pattern, "*"); any {
				own := before + name + strings.ReplaceAll(after, "*", "")
				if spec.ValidateBranchPatterns([]string{own}) != nil {
					continue
				}
				repos[i].Push = []string{own}
				if branch == "" {
					branch = own
				}
				break
			}
		}
	}
	return repos, branch, nil
}

// helperRepositories are what an agent works in that an agent of a piece of work asks for help,
// in place of its own: the work's repositories, and in a task the task's branch. An agent
// without repositories gets none.
func (s *Server) helperRepositories(parentRun string, sp spec.AgentSpec) ([]spec.Repository, error) {
	run, ok := s.getRun(parentRun)
	if !ok || run.WorkID == "" || len(sp.Runtime.Repositories) == 0 {
		return nil, nil
	}
	rec, err := s.Governance.WorkByID(run.WorkID)
	if err != nil {
		return nil, err
	}
	st := rec.Step(run.WorkStep)
	if st == nil || st.TaskID == "" {
		return rec.Repositories, nil
	}
	// A task that goes on from another has that one's branch.
	repos, _, err := s.taskRepositories(rec, rec.FirstTask(st.TaskID), sp)
	return repos, err
}

// taskAgents are the agents that a lead agent can give tasks to: itself, and those that it
// may ask for help.
func (s *Server) taskAgents(tenant, env, lead string, sp spec.AgentSpec) (out []spec.TaskAgent) {
	for _, id := range append([]string{lead}, sp.Tools.BuiltIn.DelegateAgents...) {
		id = strings.TrimSpace(id)
		rec, ok := s.Store.GetAgent(id)
		if !ok || agentTenant(rec) != tenant || slices.ContainsFunc(out, func(a spec.TaskAgent) bool { return a.ID == id }) {
			continue
		}
		its, err := workAgentSpec(rec, env)
		if err != nil {
			continue
		}
		a := spec.TaskAgent{ID: id, Name: its.Metadata.Name, Description: truncate(its.Metadata.Description, 300)}
		if id == lead {
			a.Description = strings.TrimSpace("The same agent as you. " + a.Description)
		}
		out = append(out, a)
	}
	return out
}

// workRunEnded tells the work of a run how it ended.
func (s *Server) workRunEnded(run RunRecord) {
	now := time.Now().UTC()
	_, err := s.changeWork(run.WorkID, func(r *work.Record) error {
		if run.WorkHelper {
			r.AddCost(run.WorkStep, run.CostUSD)
			return nil
		}
		if st := r.Step(run.WorkStep); st == nil || st.RunID != run.ID {
			return enterprise.ErrUnchanged
		}
		o := work.Outcome{Status: run.Status, Text: noNUL(run.FinalText), Error: noNUL(run.Error)}
		o.Checks, o.PullRequests = s.resultsOf(run)
		if run.Status == work.Failed {
			o.CutOff = run.Error == errTurnInterrupted.Error()
			o.NotBegun = len(s.Store.ListRunEventsOfTypes(run.ThreadID, run.ID, protocol.EventRunStarted)) == 0
		}
		if st := r.Step(run.WorkStep); st.Status == work.Running {
			r.AddCost(run.WorkStep, run.CostUSD) // first, as it may reach the limit
		}
		if !r.End(run.WorkStep, o, now) {
			return enterprise.ErrUnchanged
		}
		return nil
	})
	if err != nil && !errors.Is(err, enterprise.ErrNotFound) {
		log.Printf("work %s: noting the end of run %s: %v; it is tried again soon", run.WorkID, run.ID, err)
	}
}

// resultsOf reads what a run's checks said, and which pull requests it opened.
func (s *Server) resultsOf(run RunRecord) (checks []work.Check, prs []work.PullRequest) {
	for _, ev := range s.Store.ListRunEventsOfTypes(run.ThreadID, run.ID, protocol.EventCheckCompleted, protocol.EventPullRequestOpened) {
		text := func(name string) string { v, _ := ev.Payload[name].(string); return noNUL(v) }
		if ev.Type == protocol.EventPullRequestOpened {
			prs = append(prs, pullOf(ev))
			continue
		}
		c := work.Check{Name: text("name"), Output: text("output")}
		c.Passed, _ = ev.Payload["passed"].(bool)
		took, _ := ev.Payload["durationMs"].(float64)
		c.DurationMs = int64(took)
		// A run that lost its sandbox during the checks did them again.
		if i := slices.IndexFunc(checks, func(o work.Check) bool { return o.Name == c.Name }); i >= 0 {
			checks[i] = c
		} else {
			checks = append(checks, c)
		}
	}
	return checks, prs
}

// workJobTime is how long a job may take to start its run, which goes on without it.
const workJobTime = 3 * time.Minute

/* ---- Events ---- */

// eventWorkID is the same for all events about one thing that go to one agent, whichever
// trigger they came by.
func eventWorkID(t enterprise.Trigger, job jobs.Job) string {
	about := job.WorkAbout
	if about == "" {
		about = job.ID
	}
	user := t.EndUserID
	if user == "trigger:"+t.ID {
		user = ""
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{t.TenantID, t.AgentID, t.Environment, t.AccountID, user, about}, "\x00")))
	return "work_" + hex.EncodeToString(sum[:8])
}

// workEventPrompt fits in a message to a lead agent.
func workEventPrompt(t enterprise.Trigger, event any) string {
	return triggers.RenderUpTo(max(0, work.MaxPrompt-len(t.Prompt)-4<<10), t.Prompt, event)
}

// executeWorkEvent passes a trigger's event to the piece of work that it is about, or starts
// one. Another one takes the place of work that was cancelled or can have no more messages.
func (s *Server) executeWorkEvent(_ context.Context, job *jobs.Job) error {
	t, err := s.Governance.TriggerByID(job.TriggerID)
	if errors.Is(err, enterprise.ErrNotFound) || err == nil && t.Work == nil {
		return errors.New("the trigger was deleted, or doesn't start work any more")
	} else if err != nil {
		return err
	}
	agent, ok := s.Store.GetAgent(job.AgentID)
	if !ok {
		return fmt.Errorf("agent %q not found", job.AgentID)
	}
	sp, err := workAgentSpec(agent, job.Environment)
	if err != nil {
		return err
	}
	user := store.EndUser{AccountID: job.AccountID, ID: job.EndUserID}
	if gone, err := s.userGone(job.TenantID, user, job.CreatedAt); err != nil {
		return err
	} else if gone {
		return errUserDeleted
	}
	if err := s.budgetError(job.TenantID); err != nil {
		return err
	}
	hear := func(r *work.Record) error {
		if slices.ContainsFunc(r.Messages, func(m work.Message) bool { return m.Event == job.ID }) {
			return enterprise.ErrUnchanged // a try before got this far
		}
		return r.Hear(job.ID, job.Prompt, time.Now().UTC())
	}
	tryLater := time.Since(job.CreatedAt) < 24*time.Hour
	const most = 100 // about the same thing
	for n := range most {
		id := job.WorkID
		if n > 0 {
			id += "-" + strconv.Itoa(n)
		}
		rec, err := s.Governance.WorkByID(id)
		if errors.Is(err, enterprise.ErrNotFound) {
			var made *work.Record
			made, err = work.New(work.Record{
				ID: id, TenantID: job.TenantID, AgentID: job.AgentID, Environment: job.Environment, Title: titleFor(job),
				EndUserID: job.EndUserID, AccountID: job.AccountID, About: job.WorkAbout, TriggerID: job.TriggerID,
				Repositories: jobRepositories(sp, job.Repository), Limits: t.Work.Limits,
			}, job.Prompt, time.Now().UTC())
			if err != nil {
				return err
			}
			made.Messages[0].Event = job.ID
			if err = s.Governance.NewWork(made); err == nil {
				s.startSteps(*made)
				return nil
			}
			if errors.Is(err, enterprise.ErrConflict) && tryLater {
				return jobs.ErrLater // the workspace has too much work going on
			}
			if errors.Is(err, enterprise.ErrExists) { // another event was faster
				rec, err = s.Governance.WorkByID(id)
			}
		}
		if err != nil {
			return err
		}
		mine := slices.ContainsFunc(rec.Messages, func(m work.Message) bool { return m.Event == job.ID })
		if rec.Closed == work.StatusCancelled && !mine {
			continue
		}
		_, err = s.changeWork(id, hear)
		if errors.Is(err, work.ErrLong) {
			continue // the next one goes on
		}
		if errors.Is(err, work.ErrFull) && tryLater {
			return jobs.ErrLater
		}
		return err
	}
	return fmt.Errorf("there are %d pieces of work about %s already", most, job.WorkAbout)
}

// titleFor shortens what an event says to a title.
func titleFor(job *jobs.Job) string {
	title := strings.Join(strings.Fields(job.WorkTitle), " ")
	if title == "" {
		title = job.WorkAbout
	}
	if r := []rune(title); len(r) > 150 {
		title = string(r[:150]) + "…"
	}
	return title
}

// workSweep is how often watchWork looks.
const workSweep = 15 * time.Second

// WatchWork goes on, now and until ctx ends, with work whose instance died between two steps.
func (s *Server) WatchWork(ctx context.Context) {
	go func() {
		t := time.NewTicker(workSweep)
		defer t.Stop()
		for {
			if !s.life.isDraining() {
				s.sweepWork()
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

func (s *Server) sweepWork() {
	open, err := s.Governance.OpenWork()
	if err != nil {
		log.Printf("work: looking for steps to go on with: %v", err)
		return
	}
	for _, rec := range open {
		s.startSteps(rec)
		for _, st := range rec.Steps {
			if st.Status == work.Running {
				s.checkStep(rec, st)
			}
		}
	}
}

// checkStep ends a step whose end nobody could note.
func (s *Server) checkStep(rec work.Record, st work.Step) {
	lost := func(o work.Outcome) {
		if _, err := s.changeWork(rec.ID, func(r *work.Record) error {
			if now := r.Step(st.ID); now == nil || now.RunID != st.RunID || !r.End(st.ID, o, time.Now().UTC()) {
				return enterprise.ErrUnchanged
			}
			return nil
		}); err != nil && !errors.Is(err, enterprise.ErrNotFound) {
			log.Printf("work %s: ending %s: %v", rec.ID, st.ID, err)
		}
	}
	if st.RunID == "" {
		job, ok := s.Jobs.Get(workJobID(rec.ID, st.ID))
		switch {
		case !ok:
		case job.Status == jobs.StatusDeadLetter:
			lost(work.Outcome{Status: work.Failed, Error: job.LastError, NotBegun: true})
		case job.Status == jobs.StatusCompleted, job.Status == jobs.StatusRunning && time.Since(job.UpdatedAt) > workJobTime:
			// Its instance died. If it is only slow, it finds that the step is over.
			lost(work.Outcome{Status: work.Failed, Error: errTurnInterrupted.Error(), CutOff: true, NotBegun: true})
		}
		return
	}
	p := s.runPersistence()
	run, found := s.getRun(st.RunID)
	if !found && p != nil {
		// Its instance has it until it is recorded.
		if _, claimed, err := p.GetState(stateActiveRun, st.RunID); err != nil || claimed {
			return
		}
		if run, found = s.getRun(st.RunID); !found {
			lost(work.Outcome{Status: work.Failed, Error: errTurnInterrupted.Error(), CutOff: true, NotBegun: true})
			return
		}
	}
	if found && run.Status != "running" {
		s.workRunEnded(run)
	}
}

/* ---- What the lead agent can do ---- */

// WorkTool implements mcpproxy.WorkBroker: the tools that the control plane answers.
func (s *Server) WorkTool(ctx context.Context, runID, callID, tool string, args map[string]any) (protocol.ActionResult, error) {
	fail := func(format string, a ...any) (protocol.ActionResult, error) {
		return protocol.ActionResult{Output: fmt.Sprintf(format, a...), IsError: true}, nil
	}
	run, ok := s.getRun(runID)
	if ok && (tool == mcpproxy.SearchKnowledgeTool || tool == mcpproxy.ReadDocumentTool) {
		return s.knowledgeTool(ctx, run, tool, args)
	}
	if !ok || run.WorkID == "" || run.WorkHelper || run.Status != "running" {
		return fail("This run isn't the lead agent of a piece of work.")
	}
	rec, err := s.Governance.WorkByID(run.WorkID)
	if err != nil {
		return protocol.ActionResult{}, err
	}
	if tool == mcpproxy.ListTasksTool {
		return protocol.ActionResult{Output: describeTasks(rec)}, nil
	}
	if tool != mcpproxy.StartTaskTool {
		return fail("Unknown tool: %s", tool)
	}
	text := func(name string) string { v, _ := args[name].(string); return noNUL(v) }
	id := strings.TrimSpace(text("agentId"))
	lead, ok := s.Store.GetAgent(rec.AgentID)
	if !ok {
		return fail("The lead agent was deleted.")
	}
	sp, err := workAgentSpec(lead, rec.Environment)
	if err != nil {
		return fail("%s", err)
	}
	agents := s.taskAgents(rec.TenantID, rec.Environment, lead.ID, sp)
	i := slices.IndexFunc(agents, func(a spec.TaskAgent) bool { return a.ID == id })
	if i < 0 {
		return fail("You can't give tasks to agent %q.", id)
	}
	var task work.Task
	rec, err = s.changeWork(rec.ID, func(r *work.Record) (err error) {
		task, err = r.StartTaskAfter(run.WorkStep, callID, id, text("title"), text("prompt"), strings.TrimSpace(text("after")), time.Now().UTC())
		return err
	})
	if errors.Is(err, enterprise.ErrConflict) || errors.Is(err, enterprise.ErrNotFound) {
		return protocol.ActionResult{}, err
	} else if err != nil {
		return fail("%s", strings.TrimPrefix(err.Error(), work.ErrRefused.Error()+": "))
	}
	return protocol.ActionResult{Output: fmt.Sprintf(
		"Task %s is %s with %s. The work has %d of at most %d tasks. Start others if you need them, then end your turn: you get another one with the results.",
		task.ID, task.Status, agents[i].Name, len(rec.Tasks), rec.Limits.MaxTasks)}, nil
}

func describeTasks(rec work.Record) string {
	if len(rec.Tasks) == 0 {
		return "This work has no tasks yet."
	}
	var b strings.Builder
	for _, t := range rec.Tasks {
		fmt.Fprintf(&b, "- %s: %s (%s, agent %s)\n", t.ID, t.Title, t.Status, t.AgentID)
		if t.Error != "" {
			fmt.Fprintf(&b, "  Error: %s\n", t.Error)
		}
		if t.Result != "" {
			fmt.Fprintf(&b, "  Result: %s\n", truncate(t.Result, 2000))
		}
	}
	return b.String()
}
