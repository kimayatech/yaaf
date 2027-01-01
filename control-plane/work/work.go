// Package work holds pieces of work that several agents do together: a lead agent, and the
// tasks it hands to others.
//
// A Record changes only through its methods, and each change ends with Next, which says what
// has to run. Whoever saves the record starts those steps. As a step's prompt follows from
// the record, another instance can start it as well.
package work

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kimayatech/yaaf/spec"
)

const (
	StatusWorking   = "working"
	StatusNeedsYou  = "needs_you" // someone has to decide something
	StatusReady     = "ready"     // the lead agent has nothing left to do
	StatusDone      = "done"
	StatusCancelled = "cancelled"

	// Tasks and steps are also one of these.
	Queued    = "queued"
	Running   = "running"
	Completed = "completed"
	Failed    = "failed"

	DefaultMaxTasks    = 20
	DefaultMaxParallel = 5
	DefaultMaxRounds   = 3
	limitTasks         = 100
	limitRounds        = 10
	limitParallel      = 20

	MaxPrompt  = 32 << 10
	maxTitle   = 200
	maxResult  = 20 << 10
	maxOutput  = 8 << 10 // of a check
	maxInbox   = 20      // messages that wait for the lead agent
	maxKept    = 200     // messages in a record
	maxRestart = 2       // times that a step cut off by a restart is started again
)

// Record is a piece of work.
type Record struct {
	ID          string `json:"id"`
	TenantID    string `json:"tenantId"`
	AgentID     string `json:"agentId"` // the lead agent
	Environment string `json:"environment,omitempty"`
	Title       string `json:"title"`
	EndUserID   string `json:"endUserId"`
	AccountID   string `json:"accountId,omitempty"`
	CreatedBy   string `json:"createdBy,omitempty"`
	ThreadID    string `json:"threadId,omitempty"` // the lead agent's
	// About is what events are about that go to this piece of work, such as an issue's address.
	About     string `json:"about,omitempty"`
	TriggerID string `json:"triggerId,omitempty"` // what started it
	// Repositories are what all agents of the work have, in place of their own.
	Repositories []spec.Repository `json:"repositories,omitempty"`
	Limits       Limits            `json:"limits"`

	Status string `json:"status"`
	// Reason says why Status is needs_you.
	Reason string `json:"reason,omitempty"`
	// Open is "true" while something may still have to be started, or may end.
	Open    string  `json:"open,omitempty"`
	CostUSD float64 `json:"costUsd"`
	Summary string  `json:"summary,omitempty"` // what the lead agent said last

	Messages []Message `json:"messages"`
	Tasks    []Task    `json:"tasks"`
	Steps    []Step    `json:"steps"`
	// PullRequests are those that agents of the work opened.
	PullRequests []PullRequest `json:"pullRequests"`

	// Unfinished is the workspace's id until the work is closed, which lists such work.
	Unfinished string `json:"unfinished,omitempty"`
	// AwaitsPulls is the workspace's id while a pull request is open, so that events about it
	// find the work.
	AwaitsPulls string `json:"awaitsPulls,omitempty"`

	// Trouble is why the lead agent isn't started again by itself.
	Trouble string `json:"trouble,omitempty"`
	// HeldStep is the lead agent's step whose checks failed when the cost limit was reached. It
	// goes on once the limit is higher.
	HeldStep string `json:"heldStep,omitempty"`
	Closed   string `json:"closed,omitempty"` // done or cancelled
	// ByPulls is set if the work is done because its pull requests were merged or closed.
	ByPulls   bool      `json:"byPulls,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// Limits bound a piece of work.
type Limits struct {
	MaxTasks    int `json:"maxTasks"`
	MaxParallel int `json:"maxParallel"`
	// MaxCostUSD starts nothing more once the ended runs cost that much; 0 is no limit.
	MaxCostUSD float64 `json:"maxCostUsd,omitempty"`
	// MaxRounds is how often an agent goes on because its checks failed, for each task.
	MaxRounds int `json:"maxRounds"`
}

// Check fills the defaults.
func (l *Limits) Check() error {
	if l.MaxTasks == 0 {
		l.MaxTasks = DefaultMaxTasks
	}
	if l.MaxParallel == 0 {
		l.MaxParallel = DefaultMaxParallel
	}
	if l.MaxRounds == 0 {
		l.MaxRounds = DefaultMaxRounds
	}
	switch {
	case l.MaxRounds < 1 || l.MaxRounds > limitRounds:
		return fmt.Errorf("limits.maxRounds must be between 1 and %d", limitRounds)
	case l.MaxTasks < 1 || l.MaxTasks > limitTasks:
		return fmt.Errorf("limits.maxTasks must be between 1 and %d", limitTasks)
	case l.MaxParallel < 1 || l.MaxParallel > limitParallel:
		return fmt.Errorf("limits.maxParallel must be between 1 and %d", limitParallel)
	case !(l.MaxCostUSD >= 0 && l.MaxCostUSD <= 1e6):
		return errors.New("limits.maxCostUsd must be between 0 and 1000000")
	}
	return nil
}

// Message is what someone asked of the lead agent. The first one is what the work is about.
type Message struct {
	ID   string    `json:"id"`
	Text string    `json:"text"`
	By   string    `json:"by,omitempty"`
	At   time.Time `json:"at"`
	Step string    `json:"step,omitempty"` // that told the lead agent
	// Event is the job of the event that sent it, if one did.
	Event string `json:"event,omitempty"`
}

// Task is a part of the work that the lead agent gave to an agent.
type Task struct {
	ID      string `json:"id"`
	AgentID string `json:"agentId"`
	Title   string `json:"title"`
	Prompt  string `json:"prompt"`
	// Branch is the only one that the task's agent can push, in each of its repositories.
	Branch   string `json:"branch,omitempty"`
	Status   string `json:"status"` // queued, running, completed, failed or cancelled
	ThreadID string `json:"threadId,omitempty"`
	Result   string `json:"result,omitempty"`
	Error    string `json:"error,omitempty"`
	// After is an earlier task of the same agent that this one goes on from, in its thread
	// and on its branch.
	After string `json:"after,omitempty"`
	// StartedBy is the step that asked for it, and ToldIn the one that got its result.
	StartedBy string `json:"startedBy"`
	ToldIn    string `json:"toldIn,omitempty"`
	// Settled is set for a failed task once the lead agent, which knew, started another one, or
	// a person who knew went on. Until then the work isn't ready.
	Settled   bool       `json:"settled,omitempty"`
	CreatedAt time.Time  `json:"createdAt"`
	EndedAt   *time.Time `json:"endedAt,omitempty"`
}

func (t Task) ended() bool { return t.Status != Queued && t.Status != Running }

// Step is one run of the lead agent, or of the agent of a task.
type Step struct {
	ID     string `json:"id"`
	TaskID string `json:"taskId,omitempty"` // "" is the lead agent
	RunID  string `json:"runId,omitempty"`  // once it is about to start
	// Restarts counts the runs in a row that a restart of the server cut off.
	Restarts int  `json:"restarts,omitempty"`
	GoesOn   bool `json:"goesOn,omitempty"` // in a thread that has the prompt already
	// Round counts the runs before it whose checks failed. Expects is how many checks the
	// run's agent has, and Checks what became of them.
	Round int `json:"round,omitempty"`
	// Feedback is what the agent is told if checks failed.
	Feedback  string     `json:"feedback,omitempty"`
	Expects   int        `json:"expects,omitempty"`
	Checks    []Check    `json:"checks,omitempty"`
	Status    string     `json:"status"` // running, completed, failed or cancelled
	Error     string     `json:"error,omitempty"`
	CostUSD   float64    `json:"costUsd"` // with that of the agents it asked
	CreatedAt time.Time  `json:"createdAt"`
	EndedAt   *time.Time `json:"endedAt,omitempty"`
}

// Check is the result of one of an agent's checks.
type Check struct {
	Name       string `json:"name"`
	Passed     bool   `json:"passed"`
	Output     string `json:"output,omitempty"` // without the middle, if it is long
	DurationMs int64  `json:"durationMs,omitempty"`
}

// PullRequest is one that an agent of the work opened.
type PullRequest struct {
	URL        string `json:"url"`
	Repository string `json:"repository"`
	Title      string `json:"title,omitempty"`
	TaskID     string `json:"taskId,omitempty"` // "" if the lead agent opened it
	State      string `json:"state"`            // open, merged or closed
	// Rounds counts the commits whose failed checks started runs, RoundAt is the last of them.
	Rounds  int    `json:"rounds,omitempty"`
	RoundAt string `json:"roundAt,omitempty"`
	// FailedAt is the last commit that failed, and Suites are its check suites that did. Failed
	// is what its agent still has to hear about them.
	FailedAt string  `json:"failedAt,omitempty"`
	Suites   []int64 `json:"suites,omitempty"`
	Failed   string  `json:"failed,omitempty"`
	// Replaced is the commit that the newest one took the place of.
	Replaced string `json:"replaced,omitempty"`
	// GaveUp is why its agent isn't sent back any more.
	GaveUp string `json:"gaveUp,omitempty"`
}

const (
	PullOpen   = "open"
	PullMerged = "merged"
	PullClosed = "closed"
)

// Outcome is how a step's run ended.
type Outcome struct {
	Status string // completed, failed or cancelled
	Text   string
	Error  string
	// CutOff is set if the server stopped while the run was working. NotBegun is set if the
	// agent never got the prompt.
	CutOff, NotBegun bool
	Checks           []Check
	PullRequests     []PullRequest // TaskID is filled in
}

// New makes a record from what is asked for.
func New(r Record, prompt string, now time.Time) (*Record, error) {
	if err := CheckText("prompt", prompt); err != nil {
		return nil, err
	}
	if err := r.Limits.Check(); err != nil {
		return nil, err
	}
	r.Title = strings.TrimSpace(r.Title)
	if utf8.RuneCountInString(r.Title) > maxTitle {
		return nil, fmt.Errorf("title can have at most %d characters", maxTitle)
	}
	if r.Title == "" {
		r.Title = titleOf(prompt)
	}
	r.CreatedAt = now
	r.Messages, r.Tasks, r.Steps, r.PullRequests = []Message{}, []Task{}, []Step{}, []PullRequest{}
	r.Messages = append(r.Messages, Message{ID: "msg-1", Text: prompt, By: r.CreatedBy, At: now})
	r.next(now)
	return &r, nil
}

// CheckText checks a prompt or a message.
func CheckText(name, text string) error {
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("%s is required", name)
	}
	if len(text) > MaxPrompt {
		return fmt.Errorf("%s can have at most %d KB", name, MaxPrompt>>10)
	}
	return nil
}

func titleOf(prompt string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(prompt), "\n")
	if r := []rune(strings.TrimSpace(line)); len(r) > 80 {
		return strings.TrimSpace(string(r[:80])) + "…"
	}
	return strings.TrimSpace(line)
}

var (
	// ErrRefused is wrapped by what the record doesn't allow now.
	ErrRefused = errors.New("not allowed")
	// ErrFull is why a message can't be sent before the lead agent has read others, and ErrLong
	// why none can be sent any more.
	ErrFull = fmt.Errorf("%w", ErrRefused)
	ErrLong = fmt.Errorf("%w", ErrRefused)
)

func refuse(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrRefused, fmt.Sprintf(format, args...))
}

// Say passes a message to the lead agent, which starts again. Finished work goes on.
func (r *Record) Say(text, by string, now time.Time) error {
	if err := CheckText("text", text); err != nil {
		return err
	}
	if r.Closed == StatusCancelled {
		return refuse("the work was cancelled; start it anew")
	}
	waiting := 0
	for _, m := range r.Messages {
		if m.Step == "" {
			waiting++
		}
	}
	if len(r.Messages) >= maxKept {
		return fmt.Errorf("%w: it already has %d messages, the most it can have; start another piece of work", ErrLong, len(r.Messages))
	}
	if waiting >= maxInbox {
		return fmt.Errorf("%w: %d messages wait for the lead agent already; try again when it has read them", ErrFull, waiting)
	}
	if strings.HasSuffix(r.Trouble, startedNoOther) {
		r.settle()
	}
	r.Closed, r.ByPulls, r.Trouble, r.HeldStep = "", false, "", ""
	r.Messages = append(r.Messages, Message{ID: fmt.Sprintf("msg-%d", len(r.Messages)+1), Text: text, By: by, At: now})
	r.next(now)
	return nil
}

// Hear passes an event on to the lead agent, once.
func (r *Record) Hear(event, text string, now time.Time) error {
	if slices.ContainsFunc(r.Messages, func(m Message) bool { return m.Event == event }) {
		return nil
	}
	if err := r.Say(text, "", now); err != nil {
		return err
	}
	r.Messages[len(r.Messages)-1].Event = event
	return nil
}

// Close ends the work as done or cancelled. The caller stops the runs of cancelled work,
// which ends their steps.
func (r *Record) Close(as string, now time.Time) error {
	if r.Closed == as {
		return nil
	}
	if r.Closed != "" {
		return refuse("the work is already %s", r.Closed)
	}
	if as == StatusDone && r.Open != "" {
		return refuse("the agents are still working; cancel the work or wait for them")
	}
	r.Closed = as
	if as == StatusCancelled {
		for i := range r.Steps {
			if st := &r.Steps[i]; st.Status == Running && st.RunID == "" {
				r.endStep(st, Outcome{Status: StatusCancelled}, now)
			}
		}
		for i := range r.Tasks {
			if t := &r.Tasks[i]; t.Status == Queued {
				t.Status, t.EndedAt = StatusCancelled, &now
			}
		}
	}
	r.next(now)
	return nil
}

// SetLimits changes the limits, which may let the work go on.
func (r *Record) SetLimits(l Limits, now time.Time) error {
	if err := l.Check(); err != nil {
		return err
	}
	r.Limits = l
	if st := r.Step(r.HeldStep); st != nil && r.Closed == "" && !r.atCost() {
		r.Trouble, r.HeldStep = "", ""
		r.fix(*st, now)
	}
	r.next(now)
	return nil
}

// StartTask adds a task for the lead agent, which works in step. A call that comes again
// gets the same task.
func (r *Record) StartTask(step, callID, agentID, title, prompt string, now time.Time) (Task, error) {
	st := r.Step(step)
	if st == nil || st.TaskID != "" || st.Status != Running || r.Closed != "" {
		return Task{}, refuse("this work takes no more tasks")
	}
	id := taskID(r.ID, callID)
	if t := r.Task(id); t != nil {
		return *t, nil
	}
	if err := CheckText("prompt", prompt); err != nil {
		return Task{}, err
	}
	title = strings.TrimSpace(title)
	if utf8.RuneCountInString(title) > maxTitle {
		return Task{}, fmt.Errorf("title can have at most %d characters", maxTitle)
	}
	if title == "" {
		title = titleOf(prompt)
	}
	if len(r.Tasks) >= r.Limits.MaxTasks {
		return Task{}, refuse("this work already has %d tasks, the most it can have", len(r.Tasks))
	}
	r.settle()
	r.Tasks = append(r.Tasks, Task{ID: id, AgentID: agentID, Title: title, Prompt: prompt, Status: Queued, StartedBy: step, CreatedAt: now})
	r.next(now)
	return *r.Task(id), nil
}

// StartTaskAfter is StartTask for a task that goes on where an earlier one of the same agent
// ended: in its thread, with its files, and on its branch. after is that task's id, or "".
func (r *Record) StartTaskAfter(step, callID, agentID, title, prompt, after string, now time.Time) (Task, error) {
	if after == "" {
		return r.StartTask(step, callID, agentID, title, prompt, now)
	}
	if t := r.Task(taskID(r.ID, callID)); t != nil {
		return *t, nil
	}
	earlier := r.Task(after)
	switch {
	case earlier == nil:
		return Task{}, refuse("this work has no task %q to go on from", after)
	case earlier.AgentID != agentID:
		return Task{}, refuse("task %s was another agent's; a task can only go on from one of the same agent", after)
	case !earlier.ended() || earlier.ThreadID == "":
		return Task{}, refuse("task %s hasn't ended yet, or never started", after)
	}
	for _, t := range r.Tasks {
		if t.ThreadID == earlier.ThreadID && !t.ended() {
			return Task{}, refuse("task %s already goes on from there and hasn't ended", t.ID)
		}
	}
	thread, branch := earlier.ThreadID, earlier.Branch
	task, err := r.StartTask(step, callID, agentID, title, prompt, now)
	if err != nil {
		return Task{}, err
	}
	t := r.Task(task.ID)
	t.After, t.ThreadID, t.Branch = after, thread, branch
	return *t, nil
}

const startedNoOther = ", and the lead agent started no other."

// settle notes that the failed tasks which the lead agent knows of were dealt with.
func (r *Record) settle() {
	for i := range r.Tasks {
		if t := &r.Tasks[i]; t.Status == Failed && t.ToldIn != "" {
			t.Settled = true
		}
	}
}

func taskID(record, callID string) string {
	sum := sha256.Sum256([]byte(record + "\x00" + callID))
	return "task_" + hex.EncodeToString(sum[:8])
}

// Begin notes the run that a step is about to be. It reports false if the step is over, or
// has another run.
func (r *Record) Begin(step, runID, threadID string, checks int, now time.Time) bool {
	st := r.Step(step)
	if st == nil || st.Status != Running || r.Closed != "" || (st.RunID != "" && st.RunID != runID) {
		return false
	}
	st.RunID, st.Expects = runID, checks
	if t := r.Task(st.TaskID); t != nil {
		t.ThreadID = threadID
	} else {
		r.ThreadID = threadID
	}
	r.UpdatedAt = now
	return true
}

// End notes how a step's run ended. Of several calls the first one counts.
func (r *Record) End(step string, o Outcome, now time.Time) bool {
	st := r.Step(step)
	if st == nil || st.Status != Running {
		return false
	}
	r.endStep(st, o, now)
	r.next(now)
	return true
}

func (r *Record) endStep(st *Step, o Outcome, now time.Time) {
	st.Status, st.Error, st.EndedAt = o.Status, clip(o.Error, 2000), &now
	for _, c := range o.Checks {
		c.Output = middle(c.Output, maxOutput)
		st.Checks = append(st.Checks, c)
	}
	for _, pr := range o.PullRequests {
		r.addPull(st.TaskID, pr)
	}
	ended := *st // r.Steps may move below
	if ended.TaskID != "" {
		t := r.Task(ended.TaskID)
		if o.CutOff && ended.Restarts < maxRestart && r.Closed == "" {
			r.restart(ended, o, now)
			return
		}
		again, why := r.verdict(ended)
		if again {
			r.fix(ended, now)
			return
		}
		if why != "" {
			o.Status, o.Error = Failed, why
		}
		t.Status, t.Result, t.Error, t.EndedAt = o.Status, clip(o.Text, maxResult), clip(o.Error, 2000), &now
		return
	}
	// What someone said during this turn. Messages that this step was to pass on don't count.
	said := r.waiting()
	if o.NotBegun {
		// Nobody told the agent, so whoever comes next has to.
		for i := range r.Messages {
			if r.Messages[i].Step == ended.ID {
				r.Messages[i].Step = ""
			}
		}
		for i := range r.Tasks {
			if r.Tasks[i].ToldIn == ended.ID {
				r.Tasks[i].ToldIn = ""
			}
		}
	}
	if o.CutOff && ended.Restarts < maxRestart && r.Closed == "" {
		if !o.NotBegun || ended.GoesOn {
			r.restart(ended, o, now)
		} else if st := r.startLead(now); st != nil {
			st.Restarts = ended.Restarts + 1
		}
		return
	}
	if o.Text != "" {
		r.Summary = clip(o.Text, maxResult)
	}
	switch o.Status {
	case Failed:
		r.Trouble = "The lead agent failed: " + clip(o.Error, 500)
	case StatusCancelled:
		r.Trouble = "Someone stopped the lead agent."
	default:
		since := r.goesOnFrom(ended.ID) // which may have started tasks too
		failed, more := 0, false
		for _, t := range r.Tasks {
			if t.Status == Failed && !t.Settled {
				failed++
			}
			more = more || since[t.StartedBy] || t.ToldIn == ""
		}
		if more {
			return // it gets another turn, so what its checks say doesn't matter yet
		}
		again, why := r.verdict(ended)
		if again {
			r.fix(ended, now)
			return
		}
		if why != "" {
			r.Trouble = why
		} else if failed > 0 {
			r.Trouble = fmt.Sprintf("%d %s failed", failed, plural(failed, "task", "tasks")) + startedNoOther
		}
	}
	if said && o.Status != StatusCancelled {
		r.Trouble, r.HeldStep = "", "" // that may be the answer
	}
}

// waiting reports whether the lead agent still has to be told a message.
func (r *Record) waiting() bool {
	return slices.ContainsFunc(r.Messages, func(m Message) bool { return m.Step == "" })
}

// restart starts another step in place of one that the server cut off.
func (r *Record) restart(cut Step, o Outcome, now time.Time) {
	next := r.addStep(cut.TaskID, now)
	next.Restarts, next.GoesOn, next.Round = cut.Restarts+1, !o.NotBegun || cut.GoesOn, cut.Round
	if o.NotBegun {
		next.Feedback = cut.Feedback // nobody told the agent
	}
}

// fix starts another step for an agent whose checks failed.
func (r *Record) fix(failed Step, now time.Time) {
	next := r.addStep(failed.TaskID, now)
	next.GoesOn, next.Round, next.Feedback = true, failed.Round+1, fixPrompt(failed.Checks)
}

// goesOnFrom returns a step of the lead agent with those that it goes on from.
func (r *Record) goesOnFrom(step string) map[string]bool {
	out, wanted := map[string]bool{}, false
	for i := len(r.Steps) - 1; i >= 0; i-- {
		st := r.Steps[i]
		if st.TaskID != "" || (st.ID != step && !wanted) {
			continue
		}
		out[st.ID] = true
		if wanted = st.GoesOn; !wanted {
			break
		}
	}
	return out
}

/* ---- Pull requests ---- */

func (r *Record) addPull(task string, pr PullRequest) bool {
	if pr.URL == "" || r.Pull(pr.URL) != nil {
		return false
	}
	pr.TaskID, pr.State = task, PullOpen
	r.PullRequests = append(r.PullRequests, pr)
	return true
}

// Opened notes a pull request while the run that opened it goes on, since the first news
// about it can come before the run ends.
func (r *Record) Opened(step string, pr PullRequest, now time.Time) bool {
	st := r.Step(step)
	if st == nil || !r.addPull(st.TaskID, pr) {
		return false
	}
	r.next(now)
	return true
}

// Pull returns nil if no agent of the work opened the pull request.
func (r *Record) Pull(url string) *PullRequest {
	if i := slices.IndexFunc(r.PullRequests, func(p PullRequest) bool { return strings.EqualFold(p.URL, url) }); i >= 0 {
		return &r.PullRequests[i]
	}
	return nil
}

// PullIs notes that a pull request is open again, merged or closed. The work is done when
// none is open any more.
func (r *Record) PullIs(url, state string, now time.Time) bool {
	p := r.Pull(url)
	if p == nil || p.State == state {
		return false
	}
	p.State, p.Failed = state, ""
	if state == PullOpen && r.ByPulls {
		r.Closed, r.ByPulls = "", false
	}
	if gave := p.GaveUp; gave != "" && state != PullOpen {
		// Someone decided about it, so its checks don't need a person any more.
		p.GaveUp = ""
		if t := r.Task(p.TaskID); t != nil && t.Status == Failed && t.Error == gave {
			t.Status, t.Error = Completed, ""
		}
		tasksFailed := slices.ContainsFunc(r.Tasks, func(t Task) bool { return t.Status == Failed && !t.Settled })
		if r.Trouble == gave || (!tasksFailed && strings.HasSuffix(r.Trouble, startedNoOther)) {
			r.Trouble = ""
		}
	}
	r.next(now)
	return true
}

// PullChanged notes that a pull request has a newer commit than before. What failed until then
// doesn't matter any more.
func (r *Record) PullChanged(url, before, commit string, now time.Time) bool {
	p := r.Pull(url)
	if p == nil || (before != "" && p.Replaced == before) {
		return false
	}
	p.Replaced = before
	if p.FailedAt != commit {
		p.Failed = ""
	}
	r.next(now)
	return true
}

// Heard reports whether a failed check suite of a commit is known, or doesn't matter.
func (p *PullRequest) Heard(commit string, suite int64) bool {
	return p.State != PullOpen || p.Replaced == commit || (p.FailedAt == commit && (p.GaveUp != "" || slices.Contains(p.Suites, suite)))
}

// PullFailed sends the agent that opened a pull request back to it, because a check suite of a
// commit failed there. It hears of each suite once.
func (r *Record) PullFailed(url, commit string, suite int64, report string, now time.Time) bool {
	p := r.Pull(url)
	if p == nil || r.Closed != "" || p.Heard(commit, suite) {
		return false
	}
	if p.FailedAt != commit {
		p.FailedAt, p.Suites, p.Failed = commit, nil, ""
	}
	p.Suites = append(p.Suites, suite)
	p.Failed = middle(strings.TrimSpace(p.Failed+"\n\n"+report), maxResult)
	r.next(now)
	return true
}

// sharesThread reports whether another task works in t's thread and is as is says.
func (r *Record) sharesThread(t *Task, is func(Task) bool) bool {
	return t.ThreadID != "" && slices.ContainsFunc(r.Tasks, func(o Task) bool { return o.ID != t.ID && o.ThreadID == t.ThreadID && is(o) })
}

// FirstTask returns the id of the task that a task goes on from, through every "after", or
// the task's own id. Its branch and thread are named after that one.
func (r *Record) FirstTask(id string) string {
	for range r.Tasks {
		t := r.Task(id)
		if t == nil || t.After == "" {
			break
		}
		id = t.After
	}
	return id
}

// stopped reports whether someone stopped the last run of a task's agent, or of the lead agent
// for "". A task that others go on from shares its thread with them, so the last run in that
// thread counts, whichever of them it was for.
func (r *Record) stopped(task string) bool {
	first := r.FirstTask(task)
	for i := len(r.Steps) - 1; i >= 0; i-- {
		if id := r.Steps[i].TaskID; id == task || (id != "" && task != "" && r.FirstTask(id) == first) {
			return r.Steps[i].Status == StatusCancelled
		}
	}
	return false
}

// sendBack starts the agents that have to hear of a failure and aren't working. It reports
// whether some have to wait for more budget.
func (r *Record) sendBack(now time.Time) (held bool) {
	for i := range r.PullRequests {
		p := &r.PullRequests[i]
		working := 0
		busy := false
		for _, s := range r.Steps {
			if s.Status == Running {
				busy = busy || s.TaskID == p.TaskID
				if s.TaskID != "" {
					working++
				}
			}
		}
		t := r.Task(p.TaskID)
		if p.Failed == "" || busy || r.Closed != "" || (t != nil && (!t.ended() || working >= r.Limits.MaxParallel)) {
			continue
		}
		// A task that goes on from this one works in the same thread and on the same
		// branch. The failure waits until it has ended.
		if t != nil && r.sharesThread(t, func(o Task) bool { return !o.ended() }) {
			continue
		}
		if r.stopped(p.TaskID) {
			p.Failed = ""
			continue
		}
		again := p.RoundAt == p.FailedAt // it heard of another failure of the commit
		if p.Rounds >= r.Limits.MaxRounds && !again {
			why := fmt.Sprintf("Checks of %s still fail after %d more %s.", p.URL, p.Rounds, plural(p.Rounds, "turn", "turns"))
			p.Failed, p.GaveUp = "", why
			if t == nil {
				if !r.waiting() { // or the lead agent goes on with what someone said
					r.Trouble = why
				}
				continue
			}
			t.Status, t.Error, t.ToldIn, t.Settled = Failed, why, "", false
			continue
		}
		if r.atCost() {
			held = true
			continue
		}
		if !again {
			p.Rounds, p.RoundAt = p.Rounds+1, p.FailedAt
		}
		st := r.addStep(p.TaskID, now)
		st.GoesOn, st.Feedback = true, "Checks of your pull request "+p.URL+" failed. Find out why and fix it. Push the fix to the same branch, and don't open another pull request.\n\n"+p.Failed
		p.Failed, p.GaveUp = "", ""
		if strings.HasSuffix(r.Trouble, startedNoOther) {
			r.Trouble = "" // the lead agent hears of this task, and then decides about all of them
		}
		if t != nil {
			t.Status, t.Error, t.EndedAt, t.ToldIn, t.Settled = Running, "", nil, "", false // the lead agent hears again how it ends
		} else {
			r.Trouble, r.HeldStep = "", "" // how this turn ends decides anew
		}
	}
	return held
}

// merged reports whether the pull requests are all merged or closed.
func (r *Record) merged() bool {
	return len(r.PullRequests) > 0 && !slices.ContainsFunc(r.PullRequests, func(p PullRequest) bool { return p.State == PullOpen })
}

// verdict says what the checks of a completed step mean: that the agent goes on, or why the
// step failed after all, or neither.
func (r *Record) verdict(st Step) (again bool, why string) {
	if st.Status != Completed || st.Expects == 0 {
		return false, ""
	}
	var failed []string
	for _, c := range st.Checks {
		if !c.Passed {
			failed = append(failed, c.Name)
		}
	}
	switch {
	case len(failed) == 0 && len(st.Checks) < st.Expects:
		return false, "The checks didn't run, so nobody knows whether the work is right."
	case len(failed) == 0:
		return false, ""
	case r.Closed != "":
		return false, "Checks failed: " + strings.Join(failed, ", ")
	case st.Round >= r.Limits.MaxRounds:
		return false, fmt.Sprintf("Checks still fail after %d more %s: %s", st.Round, plural(st.Round, "turn", "turns"), strings.Join(failed, ", "))
	case r.atCost():
		if st.TaskID == "" {
			r.HeldStep = st.ID
		}
		return false, "Checks failed, and the cost limit is reached: " + strings.Join(failed, ", ")
	}
	return true, ""
}

func (r *Record) atCost() bool { return r.Limits.MaxCostUSD > 0 && r.CostUSD >= r.Limits.MaxCostUSD }

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// addStep starts a run of a task's agent, or of the lead agent for "".
func (r *Record) addStep(task string, now time.Time) *Step {
	n := 1
	for _, s := range r.Steps {
		if s.TaskID == task {
			n++
		}
	}
	id := fmt.Sprintf("lead-%d", n)
	if task != "" {
		id = fmt.Sprintf("%s-%d", task, n)
	}
	r.Steps = append(r.Steps, Step{ID: id, TaskID: task, Status: Running, CreatedAt: now})
	return &r.Steps[len(r.Steps)-1]
}

// startLead starts the lead agent with all it wasn't told yet, if there is something.
func (r *Record) startLead(now time.Time) *Step {
	messages, results := false, false
	for _, m := range r.Messages {
		messages = messages || m.Step == ""
	}
	for _, t := range r.Tasks {
		results = results || (t.ended() && t.ToldIn == "")
	}
	if !messages && !results {
		return nil
	}
	st := r.addStep("", now)
	for i := range r.Messages {
		if r.Messages[i].Step == "" {
			r.Messages[i].Step = st.ID
		}
	}
	for i := range r.Tasks {
		if t := &r.Tasks[i]; t.ended() && t.ToldIn == "" {
			t.ToldIn = st.ID
		}
	}
	return st
}

// next starts the steps that can start now, and sets Status.
func (r *Record) next(now time.Time) {
	held := r.sendBack(now) // by the cost limit
	leading, working, queued := false, 0, 0
	for _, s := range r.Steps {
		if s.Status == Running && s.TaskID == "" {
			leading = true
		} else if s.Status == Running {
			working++
		}
	}
	atCost := r.atCost()
	for i := range r.Tasks {
		t := &r.Tasks[i]
		if t.Status != Queued {
			continue
		}
		// One that goes on from another waits while that one's agent is back at work.
		if r.sharesThread(t, func(o Task) bool { return o.Status == Running }) {
			queued++
			continue
		}
		if r.Closed == "" && !atCost && working < r.Limits.MaxParallel {
			t.Status = Running
			r.addStep(t.ID, now)
			working++
			continue
		}
		queued++
		held = held || atCost
	}
	untold := slices.ContainsFunc(r.Tasks, func(t Task) bool { return t.ended() && t.ToldIn == "" })
	if !leading && r.Closed == "" && r.Trouble == "" && (r.waiting() || (untold && working == 0 && queued == 0)) {
		if atCost {
			held = true
		} else {
			leading = r.startLead(now) != nil
		}
	}
	r.Reason, r.Open, r.AwaitsPulls, r.Unfinished = "", "", "", ""
	busy := leading || working > 0
	if !busy && !held && r.Closed == "" && r.Trouble == "" && r.merged() {
		r.Closed, r.ByPulls = StatusDone, true
	}
	if r.Closed == "" {
		r.Unfinished = r.TenantID
	}
	// Work that someone marked as done may go on, so it has to know what became of them.
	if r.Closed != StatusCancelled && slices.ContainsFunc(r.PullRequests, func(p PullRequest) bool { return p.State == PullOpen }) {
		r.AwaitsPulls = r.TenantID
	}
	if busy {
		r.Open = "true"
	}
	switch {
	case r.Closed != "":
		r.Status = r.Closed
	case busy:
		r.Status = StatusWorking
	case r.Trouble != "":
		r.Status, r.Reason = StatusNeedsYou, r.Trouble
	case held:
		r.Status = StatusNeedsYou
		r.Reason = fmt.Sprintf("The work reached its cost limit of $%.2f.", r.Limits.MaxCostUSD)
	default:
		r.Status = StatusReady
	}
	r.UpdatedAt = now
}

// AddCost adds the cost of a run to its step.
func (r *Record) AddCost(step string, usd float64) {
	if st := r.Step(step); st != nil && usd > 0 {
		st.CostUSD += usd
		r.CostUSD += usd
	}
}

// Step returns nil if there is no such step.
func (r *Record) Step(id string) *Step {
	if i := slices.IndexFunc(r.Steps, func(s Step) bool { return s.ID == id }); i >= 0 {
		return &r.Steps[i]
	}
	return nil
}

// Task returns nil if there is no such task.
func (r *Record) Task(id string) *Task {
	if i := slices.IndexFunc(r.Tasks, func(t Task) bool { return t.ID == id }); i >= 0 {
		return &r.Tasks[i]
	}
	return nil
}

// maxTold bounds the results that a prompt has, all together.
const maxTold = 60 << 10

// Prompt is what the agent of a step is told.
func (r *Record) Prompt(step string) string {
	st := r.Step(step)
	if st == nil {
		return ""
	}
	if st.Feedback != "" {
		return st.Feedback
	}
	if st.GoesOn {
		return "The server restarted while you were working, which cut your last turn off. See what is done already, then go on."
	}
	if t := r.Task(st.TaskID); t != nil {
		return t.Prompt
	}
	var parts []string
	for _, m := range r.Messages {
		if m.Step == st.ID {
			parts = append(parts, m.Text)
		}
	}
	var told []Task
	for _, t := range r.Tasks {
		if t.ToldIn == st.ID {
			told = append(told, t)
		}
	}
	if len(told) > 0 {
		var b strings.Builder
		b.WriteString("These tasks that you started have ended:\n")
		for _, t := range told {
			fmt.Fprintf(&b, "\n## %s (%s, %s)\n", t.Title, t.ID, t.Status)
			text := t.Result
			if t.Error != "" {
				text = strings.TrimSpace("Error: " + t.Error + "\n\n" + text)
			}
			if text == "" {
				text = "(The agent said nothing.)"
			}
			b.WriteString(clip(text, maxTold/len(told)) + "\n")
		}
		open := 0
		for _, t := range r.Tasks {
			if !t.ended() {
				open++
			}
		}
		if open > 0 {
			fmt.Fprintf(&b, "\n%d %s still going on.", open, plural(open, "task is", "tasks are"))
		} else {
			b.WriteString("\nNo other task is going on. Start more if something is missing. Otherwise say what the result of the whole work is.")
		}
		parts = append(parts, b.String())
	}
	return strings.Join(parts, "\n\n")
}

func fixPrompt(checks []Check) string {
	var b strings.Builder
	b.WriteString("Your work isn't finished, because these checks failed after your last turn. Find out why and fix it. If you push your work, push the fix to the same branch.\n")
	for _, c := range checks {
		if !c.Passed {
			fmt.Fprintf(&b, "\n## %s\n%s\n", c.Name, middle(c.Output, maxResult/min(len(checks), 4)))
		}
	}
	return b.String()
}

// middle shortens s to about n bytes by leaving out its middle.
func middle(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n/2], "") + "\n[…]\n" + strings.ToValidUTF8(s[len(s)-n/2:], "")
}

// clip shortens s to about n bytes.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}
