package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/spec"
)

type AgentRecord struct {
	ID            string                 `json:"id"`
	LatestVersion int                    `json:"latestVersion"`
	Environments  map[string]int         `json:"environments"` // dev | prod -> version
	Versions      map[int]spec.AgentSpec `json:"versions"`
	VersionMeta   map[int]VersionMeta    `json:"versionMeta,omitempty"`
	Deployments   []Deployment           `json:"deployments,omitempty"` // newest last
	Owner         string                 `json:"owner,omitempty"`
	Archived      bool                   `json:"archived,omitempty"`
	CreatedAt     time.Time              `json:"createdAt"`
	UpdatedAt     time.Time              `json:"updatedAt"`
}

// clone returns a copy that shares no maps or slices with the stored record, so
// callers can read it while the store is being written (the file store hands out
// records from its in-memory state).
func (r AgentRecord) clone() AgentRecord {
	out := r
	if r.Environments != nil {
		out.Environments = make(map[string]int, len(r.Environments))
		for k, v := range r.Environments {
			out.Environments[k] = v
		}
	}
	if r.Versions != nil {
		out.Versions = make(map[int]spec.AgentSpec, len(r.Versions))
		for k, v := range r.Versions {
			out.Versions[k] = v
		}
	}
	if r.VersionMeta != nil {
		out.VersionMeta = make(map[int]VersionMeta, len(r.VersionMeta))
		for k, v := range r.VersionMeta {
			out.VersionMeta[k] = v
		}
	}
	if r.Deployments != nil {
		out.Deployments = append([]Deployment(nil), r.Deployments...)
	}
	return out
}

// VersionMeta records who published an immutable version, when, and why.
type VersionMeta struct {
	Author    string    `json:"author,omitempty"`
	Note      string    `json:"note,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// Deployment records a version being pinned to an environment.
type Deployment struct {
	Environment string    `json:"environment"`
	Version     int       `json:"version"`
	FromVersion int       `json:"fromVersion"`
	Actor       string    `json:"actor,omitempty"`
	Note        string    `json:"note,omitempty"`
	At          time.Time `json:"at"`
}

// Environments are the release targets an agent version can be pinned to.
var Environments = []string{"dev", "prod"}

// ErrAlreadyExists is returned (wrapped) by CreateAgent when the chosen id is
// taken. The check and the insert are one atomic step in every Repository.
var ErrAlreadyExists = errors.New("already exists")

// ErrVersionConflict is returned by UpdateAgent when the agent has a newer version than
// the one the change was based on.
var ErrVersionConflict = errors.New("someone saved a newer version of this agent")

// ValidEnvironment reports whether env is a known release target.
func ValidEnvironment(env string) bool {
	for _, e := range Environments {
		if e == env {
			return true
		}
	}
	return false
}

func (a AgentRecord) ActiveSpec() spec.AgentSpec {
	return a.Versions[a.LatestVersion]
}

// SpecFor returns the version deployed to env, or false when nothing is.
func (a AgentRecord) SpecFor(env string) (spec.AgentSpec, bool) {
	ver, ok := a.Environments[env]
	if !ok || ver == 0 {
		return spec.AgentSpec{}, false
	}
	sp, ok := a.Versions[ver]
	return sp, ok
}

type ThreadRecord struct {
	ID          string                      `json:"id"`
	AgentID     string                      `json:"agentId"`
	EndUserID   string                      `json:"endUserId"`
	AccountID   string                      `json:"accountId,omitempty"` // see EndUser
	LastHarness string                      `json:"lastHarness,omitempty"`
	LastModel   string                      `json:"lastModel,omitempty"`
	Messages    []protocol.CanonicalMessage `json:"messages"`
	CreatedAt   time.Time                   `json:"createdAt"`
	UpdatedAt   time.Time                   `json:"updatedAt"`
	// Internal marks a thread that the end user didn't start: see CreateInternalThread.
	Internal bool `json:"internal,omitempty"`
	// Repositories take the place of the agent's, if there are any.
	Repositories []spec.Repository `json:"repositories,omitempty"`
}

// User is the person the thread belongs to.
func (t ThreadRecord) User() EndUser { return EndUser{AccountID: t.AccountID, ID: t.EndUserID} }

// EndUser is a person who talks to an agent. AccountID is the customer of the workspace
// that they belong to, "" for none. The same ID in two accounts is two people.
type EndUser struct {
	AccountID string
	ID        string
}

type persistedState struct {
	Agents   map[string]AgentRecord               `json:"agents"`
	Threads  map[string]ThreadRecord              `json:"threads"`
	Events   map[string][]protocol.CanonicalEvent `json:"events"`
	Memories map[string]mcpproxy.MemoryEntry      `json:"memories"`
	NextSeq  int64                                `json:"nextSeq"`
}

// Store is the Control Plane state repository (file-backed for local dev/CI; Postgres-ready).
type Store struct {
	mu       sync.RWMutex
	filePath string
	state    persistedState
}

func New(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	fp := filepath.Join(dataDir, "control-plane-state.json")
	s := &Store{
		filePath: fp,
		state: persistedState{
			Agents:   make(map[string]AgentRecord),
			Threads:  make(map[string]ThreadRecord),
			Events:   make(map[string][]protocol.CanonicalEvent),
			Memories: make(map[string]mcpproxy.MemoryEntry),
			NextSeq:  1,
		},
	}
	if data, err := os.ReadFile(fp); err == nil && len(data) > 0 {
		_ = json.Unmarshal(data, &s.state)
		if s.state.Agents == nil {
			s.state.Agents = make(map[string]AgentRecord)
		}
		if s.state.Threads == nil {
			s.state.Threads = make(map[string]ThreadRecord)
		}
		if s.state.Events == nil {
			s.state.Events = make(map[string][]protocol.CanonicalEvent)
		}
		if s.state.Memories == nil {
			s.state.Memories = make(map[string]mcpproxy.MemoryEntry)
		}
	}
	return s, nil
}

func (s *Store) saveLocked() {
	if s.filePath == "" {
		return
	}
	b, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return
	}
	tmp := s.filePath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err == nil {
		_ = os.Rename(tmp, s.filePath)
	}
}

func (s *Store) CreateAgent(a spec.AgentSpec) (AgentRecord, error) {
	if err := a.Validate(); err != nil {
		return AgentRecord{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id := a.Metadata.ID
	if id == "" {
		id = newID("agt")
	} else if _, exists := s.state.Agents[id]; exists {
		return AgentRecord{}, fmt.Errorf("agent %q: %w", id, ErrAlreadyExists)
	}
	now := time.Now().UTC()
	a.Metadata.ID = id
	a.Metadata.Version = 1
	// New agents serve dev only; prod changes only through a promote.
	rec := AgentRecord{
		ID:            id,
		LatestVersion: 1,
		Environments:  map[string]int{"dev": 1},
		Versions:      map[int]spec.AgentSpec{1: a},
		VersionMeta:   map[int]VersionMeta{1: {CreatedAt: now}},
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	s.state.Agents[id] = rec
	s.saveLocked()
	return rec.clone(), nil
}

func (s *Store) UpdateAgent(id string, a spec.AgentSpec, basedOn int) (AgentRecord, error) {
	if err := a.Validate(); err != nil {
		return AgentRecord{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.state.Agents[id]
	if !ok {
		return AgentRecord{}, fmt.Errorf("agent %q not found", id)
	}
	if basedOn != 0 && basedOn != rec.LatestVersion {
		return AgentRecord{}, ErrVersionConflict
	}
	nextVer := rec.LatestVersion + 1
	a.Metadata.ID = id
	a.Metadata.Version = nextVer
	rec.LatestVersion = nextVer
	rec.Versions[nextVer] = a
	if rec.VersionMeta == nil {
		rec.VersionMeta = map[int]VersionMeta{}
	}
	rec.VersionMeta[nextVer] = VersionMeta{CreatedAt: time.Now().UTC()}
	rec.Environments["dev"] = nextVer
	rec.UpdatedAt = time.Now().UTC()
	s.state.Agents[id] = rec
	s.saveLocked()
	return rec.clone(), nil
}

func (s *Store) PromoteAgent(id, env string, version int) (AgentRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.state.Agents[id]
	if !ok {
		return AgentRecord{}, fmt.Errorf("agent %q not found", id)
	}
	if _, ok := rec.Versions[version]; !ok {
		return AgentRecord{}, fmt.Errorf("version %d not found for agent %q", version, id)
	}
	rec.Environments[env] = version
	rec.UpdatedAt = time.Now().UTC()
	s.state.Agents[id] = rec
	s.saveLocked()
	return rec.clone(), nil
}

// AnnotateVersion sets author/note metadata on a published version.
func (s *Store) AnnotateVersion(id string, version int, meta VersionMeta) (AgentRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.state.Agents[id]
	if !ok {
		return AgentRecord{}, fmt.Errorf("agent %q not found", id)
	}
	if _, ok := rec.Versions[version]; !ok {
		return AgentRecord{}, fmt.Errorf("version %d not found for agent %q", version, id)
	}
	if rec.VersionMeta == nil {
		rec.VersionMeta = map[int]VersionMeta{}
	}
	if meta.CreatedAt.IsZero() {
		meta.CreatedAt = rec.VersionMeta[version].CreatedAt
		if meta.CreatedAt.IsZero() {
			meta.CreatedAt = time.Now().UTC()
		}
	}
	rec.VersionMeta[version] = meta
	if version == 1 && rec.Owner == "" {
		rec.Owner = meta.Author
	}
	s.state.Agents[id] = rec
	s.saveLocked()
	return rec.clone(), nil
}

// RecordDeployment appends to an agent's deployment history.
func (s *Store) RecordDeployment(id string, d Deployment) (AgentRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.state.Agents[id]
	if !ok {
		return AgentRecord{}, fmt.Errorf("agent %q not found", id)
	}
	if d.At.IsZero() {
		d.At = time.Now().UTC()
	}
	rec.Deployments = append(rec.Deployments, d)
	s.state.Agents[id] = rec
	s.saveLocked()
	return rec.clone(), nil
}

// SetArchived hides (or restores) an agent from default listings. Archived agents keep their history.
func (s *Store) SetArchived(id string, archived bool) (AgentRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.state.Agents[id]
	if !ok {
		return AgentRecord{}, fmt.Errorf("agent %q not found", id)
	}
	rec.Archived = archived
	rec.UpdatedAt = time.Now().UTC()
	s.state.Agents[id] = rec
	s.saveLocked()
	return rec.clone(), nil
}

// DeleteAgent permanently removes an agent and its threads and events.
func (s *Store) DeleteAgent(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.state.Agents[id]; !ok {
		return fmt.Errorf("agent %q not found", id)
	}
	delete(s.state.Agents, id)
	for tid, t := range s.state.Threads {
		if t.AgentID == id {
			delete(s.state.Threads, tid)
			delete(s.state.Events, tid)
		}
	}
	s.saveLocked()
	return nil
}

func (s *Store) AgentTenants() (map[string]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]string, len(s.state.Agents))
	for id, a := range s.state.Agents {
		out[id] = a.ActiveSpec().Metadata.Labels["tenantId"]
	}
	return out, nil
}

func (s *Store) AgentThreadIDs(agentID string) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for id, t := range s.state.Threads {
		if t.AgentID == agentID {
			out = append(out, id)
		}
	}
	return out, nil
}

func (s *Store) MissingThreads(ids []string) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for _, id := range ids {
		if _, ok := s.state.Threads[id]; !ok {
			out = append(out, id)
		}
	}
	return out, nil
}

func (s *Store) GetAgent(id string) (AgentRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.state.Agents[id]
	return rec.clone(), ok
}

func (s *Store) ListAgents() []AgentRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]AgentRecord, 0, len(s.state.Agents))
	for _, a := range s.state.Agents {
		out = append(out, a.clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

func (s *Store) CreateThread(agentID, endUserID string) (ThreadRecord, error) {
	return s.CreateUserThread(agentID, EndUser{ID: endUserID}, false)
}

func (s *Store) CreateInternalThread(agentID, endUserID string) (ThreadRecord, error) {
	return s.CreateUserThread(agentID, EndUser{ID: endUserID}, true)
}

func (s *Store) CreateUserThread(agentID string, u EndUser, internal bool, repos ...spec.Repository) (ThreadRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.state.Agents[agentID]; !ok {
		return ThreadRecord{}, fmt.Errorf("agent %q not found", agentID)
	}
	if u.ID == "" {
		u.ID = "user_default"
	}
	now := time.Now().UTC()
	tr := ThreadRecord{
		ID:        newID("thr"),
		AgentID:   agentID,
		EndUserID: u.ID,
		AccountID: u.AccountID,
		Internal:  internal,
		Messages:  []protocol.CanonicalMessage{},
		CreatedAt: now,
		UpdatedAt: now,

		Repositories: repos,
	}
	s.state.Threads[tr.ID] = tr
	s.saveLocked()
	return tr, nil
}

func (s *Store) GetThread(id string) (ThreadRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	tr, ok := s.state.Threads[id]
	return tr, ok
}

func (s *Store) ListThreads() []ThreadRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ThreadRecord, 0, len(s.state.Threads))
	for _, t := range s.state.Threads {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

func (s *Store) UserThreads(u EndUser) ([]ThreadRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []ThreadRecord
	for _, t := range s.state.Threads {
		if t.AccountID == u.AccountID && (u.ID == "" || t.EndUserID == u.ID) {
			out = append(out, t)
		}
	}
	return out, nil
}

func (s *Store) DeleteThreads(ids []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		delete(s.state.Threads, id)
		delete(s.state.Events, id)
	}
	if len(ids) > 0 {
		s.saveLocked()
	}
	return nil
}

func (s *Store) ListUserThreads(u EndUser, agentID string) ([]ThreadRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []ThreadRecord
	for _, t := range s.state.Threads {
		if t.User() == u && (agentID == "" || t.AgentID == agentID) && !t.Internal {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// threadPreviewRunes is how much of a thread's last message a preview holds.
const threadPreviewRunes = 200

// ThreadPreview sums up a thread's messages for a list.
type ThreadPreview struct {
	MessageCount int
	LastMessage  string // its beginning
}

func (s *Store) ThreadMessages(ids ...string) (map[string][]protocol.CanonicalMessage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := map[string][]protocol.CanonicalMessage{}
	for _, id := range ids {
		if msgs := s.state.Threads[id].Messages; len(msgs) > 0 {
			out[id] = append([]protocol.CanonicalMessage{}, msgs...)
		}
	}
	return out, nil
}

func (s *Store) ThreadPreviews(ids []string) (map[string]ThreadPreview, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := map[string]ThreadPreview{}
	for _, id := range ids {
		msgs := s.state.Threads[id].Messages
		if len(msgs) == 0 {
			continue
		}
		last := []rune(msgs[len(msgs)-1].Content)
		out[id] = ThreadPreview{MessageCount: len(msgs), LastMessage: string(last[:min(len(last), threadPreviewRunes)])}
	}
	return out, nil
}

func (s *Store) AppendThreadMessage(threadID string, msg protocol.CanonicalMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tr, ok := s.state.Threads[threadID]
	if !ok {
		return fmt.Errorf("thread %q not found", threadID)
	}
	tr.Messages = append(tr.Messages, msg)
	if msg.Harness != "" {
		tr.LastHarness = msg.Harness
	}
	if msg.Model != "" {
		tr.LastModel = msg.Model
	}
	tr.UpdatedAt = time.Now().UTC()
	s.state.Threads[threadID] = tr
	s.saveLocked()
	return nil
}

func (s *Store) AppendEvent(ev protocol.CanonicalEvent) protocol.CanonicalEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ev.ID == "" {
		ev.ID = newID("evt")
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	ev.Seq = s.state.NextSeq
	s.state.NextSeq++
	// A turn may still report after its thread was deleted; Postgres refuses that too.
	if _, ok := s.state.Threads[ev.ThreadID]; ok {
		s.state.Events[ev.ThreadID] = append(s.state.Events[ev.ThreadID], ev)
		s.saveLocked()
	}
	return ev
}

func (s *Store) ListEvents(threadID string, afterSeq int64) []protocol.CanonicalEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	all := s.state.Events[threadID]
	out := make([]protocol.CanonicalEvent, 0, len(all))
	for _, ev := range all {
		if ev.Seq > afterSeq {
			out = append(out, ev)
		}
	}
	return out
}

func (s *Store) ReadEvents(threadID string, afterSeq int64) ([]protocol.CanonicalEvent, error) {
	return s.ListEvents(threadID, afterSeq), nil
}

// FirstPrompt returns the first message of a thread, or "" if it has none.
func (s *Store) FirstPrompt(threadID string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, ev := range s.state.Events[threadID] {
		if ev.Type == protocol.EventRunStarted {
			prompt, _ := ev.Payload["prompt"].(string)
			return prompt
		}
	}
	return ""
}

// ListRunEvents returns the events of one run within a thread.
func (s *Store) ListRunEvents(threadID, runID string) []protocol.CanonicalEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]protocol.CanonicalEvent, 0)
	for _, ev := range s.state.Events[threadID] {
		if ev.RunID == runID {
			out = append(out, ev)
		}
	}
	return out
}

// ListRunEventsOfTypes returns the events of one run that have one of the given types.
func (s *Store) ListRunEventsOfTypes(threadID, runID string, types ...string) []protocol.CanonicalEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]protocol.CanonicalEvent, 0)
	for _, ev := range s.state.Events[threadID] {
		if ev.RunID == runID && slices.Contains(types, ev.Type) {
			out = append(out, ev)
		}
	}
	return out
}

// PutMemory implements mcpproxy.MemoryStore.
func (s *Store) PutMemory(entry mcpproxy.MemoryEntry) error {
	if len(entry.Embedding) == 0 {
		if vec, err := mcpproxy.DefaultEmbedder().Embed(context.Background(), entry.Key+" "+entry.Value); err == nil {
			entry.Embedding = vec
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := entry.Scope + "|" + entry.Key
	s.state.Memories[k] = entry
	s.saveLocked()
	return nil
}

// maxMemoryBackfillPerSearch bounds how many memories saved without an
// embedding (before embeddings existed) one search will embed.
const maxMemoryBackfillPerSearch = 16

// SearchMemory implements mcpproxy.MemoryStore with hybrid keyword + vector cosine similarity.
//
// Embedding calls can be remote HTTP requests, so they run with the lock
// released: the matching entries are copied first, and embeddings computed for
// old entries are written back so later searches reuse them.
func (s *Store) SearchMemory(scope, query string) ([]mcpproxy.MemoryEntry, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	s.mu.RLock()
	entries := make([]mcpproxy.MemoryEntry, 0, len(s.state.Memories))
	for _, m := range s.state.Memories {
		if scope != "" && m.Scope != scope {
			continue
		}
		entries = append(entries, m)
	}
	s.mu.RUnlock()

	if q == "" {
		sort.Slice(entries, func(i, j int) bool { return entries[i].UpdatedAt.Before(entries[j].UpdatedAt) })
		return entries, nil
	}

	emb := mcpproxy.DefaultEmbedder()
	qVec, _ := emb.Embed(context.Background(), query)
	var backfilled []mcpproxy.MemoryEntry
	type scored struct {
		entry mcpproxy.MemoryEntry
		score float64
	}
	var hits []scored
	for _, m := range entries {
		textMatch := strings.Contains(strings.ToLower(m.Key), q) || strings.Contains(strings.ToLower(m.Value), q)
		sim := 0.0
		if len(qVec) > 0 {
			mVec := m.Embedding
			if len(mVec) == 0 && len(backfilled) < maxMemoryBackfillPerSearch {
				if v, err := emb.Embed(context.Background(), m.Key+" "+m.Value); err == nil && len(v) > 0 {
					mVec = v
					m.Embedding = v
					backfilled = append(backfilled, m)
				}
			}
			if len(mVec) > 0 {
				sim = mcpproxy.CosineSimilarity(qVec, mVec)
			}
		}
		if textMatch {
			hits = append(hits, scored{entry: m, score: 1.0 + sim})
		} else if sim >= 0.18 {
			hits = append(hits, scored{entry: m, score: sim})
		}
	}
	if len(backfilled) > 0 {
		s.mu.Lock()
		for _, m := range backfilled {
			k := m.Scope + "|" + m.Key
			// Only if the entry did not change while we were embedding.
			if cur, ok := s.state.Memories[k]; ok && len(cur.Embedding) == 0 && cur.Value == m.Value {
				cur.Embedding = m.Embedding
				s.state.Memories[k] = cur
			}
		}
		s.saveLocked()
		s.mu.Unlock()
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].entry.UpdatedAt.After(hits[j].entry.UpdatedAt)
	})
	out := make([]mcpproxy.MemoryEntry, len(hits))
	for i, h := range hits {
		out[i] = h.entry
	}
	return out, nil
}

// DeleteMemories deletes every memory whose scope starts with scopePrefix, those last
// written up to until if it is set.
func (s *Store) DeleteMemories(scopePrefix string, until time.Time) error {
	if scopePrefix == "" {
		return errors.New("a memory scope prefix is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.state.Memories)
	for k, m := range s.state.Memories {
		if strings.HasPrefix(m.Scope, scopePrefix) && (until.IsZero() || !m.UpdatedAt.After(until)) {
			delete(s.state.Memories, k)
		}
	}
	if len(s.state.Memories) != n {
		s.saveLocked()
	}
	return nil
}

// DeleteMemoryScope is DeleteMemories for exactly this scope.
func (s *Store) DeleteMemoryScope(scope string, until time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.state.Memories)
	for k, m := range s.state.Memories {
		if m.Scope == scope && (until.IsZero() || !m.UpdatedAt.After(until)) {
			delete(s.state.Memories, k)
		}
	}
	if len(s.state.Memories) != n {
		s.saveLocked()
	}
	return nil
}

func newID(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}
