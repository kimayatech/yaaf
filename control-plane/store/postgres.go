package store

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/spec"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// AutoMigrate applies embedded SQL migrations idempotently against PostgreSQL.
func AutoMigrate(db *sql.DB) error {
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	// Instances that start together take turns: IF NOT EXISTS alone doesn't stop two
	// of them from creating the same table at once.
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(hashtext('yaaf migrations'))`); err != nil {
		return err
	}
	defer func() { _, _ = conn.ExecContext(ctx, `SELECT pg_advisory_unlock(hashtext('yaaf migrations'))`) }()
	for _, name := range names {
		sqlBytes, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, string(sqlBytes)); err != nil {
			return fmt.Errorf("migration %s failed: %w", name, err)
		}
	}
	return nil
}

// Repository defines the persistence contract implemented by both the local
// file-backed Store (zero-dep dev/CI) and PostgresStore (production).
type Repository interface {
	mcpproxy.MemoryStore
	// DeleteMemories deletes every memory whose scope starts with scopePrefix, those last
	// written up to until if it is set.
	DeleteMemories(scopePrefix string, until time.Time) error
	// DeleteMemoryScope is DeleteMemories for exactly this scope.
	DeleteMemoryScope(scope string, until time.Time) error
	CreateAgent(a spec.AgentSpec) (AgentRecord, error)
	// UpdateAgent saves a as the next version and moves dev to it. With basedOn, it fails
	// with ErrVersionConflict unless that is still the latest version.
	UpdateAgent(id string, a spec.AgentSpec, basedOn int) (AgentRecord, error)
	PromoteAgent(id, env string, version int) (AgentRecord, error)
	GetAgent(id string) (AgentRecord, bool)
	ListAgents() []AgentRecord
	CreateThread(agentID, endUserID string) (ThreadRecord, error)
	// CreateInternalThread is CreateThread for a conversation that the end user didn't
	// start, such as one agent asking another. ListUserThreads leaves it out.
	CreateInternalThread(agentID, endUserID string) (ThreadRecord, error)
	// CreateUserThread is CreateThread, or CreateInternalThread, for a user who may belong
	// to a customer account. repos take the place of the agent's repositories.
	CreateUserThread(agentID string, u EndUser, internal bool, repos ...spec.Repository) (ThreadRecord, error)
	// UserThreads returns all threads of a user on any agent, internal ones included, and
	// without an ID those of everyone in the account. Accounts and users of different
	// workspaces can have the same ids: check the agent's.
	UserThreads(u EndUser) ([]ThreadRecord, error)
	// DeleteThreads deletes threads with their events.
	DeleteThreads(ids []string) error
	// GetThread and ListThreads may leave Messages out; ThreadMessages has them.
	GetThread(id string) (ThreadRecord, bool)
	// ListUserThreads returns an end user's own threads, latest first. An empty agentID
	// means every agent.
	ListUserThreads(u EndUser, agentID string) ([]ThreadRecord, error)
	ListThreads() []ThreadRecord
	// ThreadMessages returns what was said in each of ids, in order. A turn that failed
	// has no reply.
	ThreadMessages(ids ...string) (map[string][]protocol.CanonicalMessage, error)
	// ThreadPreviews sums up the messages of those of ids that have any.
	ThreadPreviews(ids []string) (map[string]ThreadPreview, error)
	AppendThreadMessage(threadID string, msg protocol.CanonicalMessage) error
	AppendEvent(ev protocol.CanonicalEvent) protocol.CanonicalEvent
	ListEvents(threadID string, afterSeq int64) []protocol.CanonicalEvent
	// ReadEvents is ListEvents for callers that must not miss an event: it reports a
	// failed read.
	ReadEvents(threadID string, afterSeq int64) ([]protocol.CanonicalEvent, error)
	ListRunEvents(threadID, runID string) []protocol.CanonicalEvent
	ListRunEventsOfTypes(threadID, runID string, types ...string) []protocol.CanonicalEvent
	// FirstPrompt returns the first message of a thread, or "" if it has none.
	FirstPrompt(threadID string) string
	AnnotateVersion(id string, version int, meta VersionMeta) (AgentRecord, error)
	RecordDeployment(id string, d Deployment) (AgentRecord, error)
	SetArchived(id string, archived bool) (AgentRecord, error)
	DeleteAgent(id string) error
	// AgentTenants maps every agent to the tenantId label of its latest version ("" for
	// none). Unlike ListAgents it reports a failed read, for callers that delete.
	AgentTenants() (map[string]string, error)
	// AgentThreadIDs lists an agent's threads.
	AgentThreadIDs(agentID string) ([]string, error)
	// MissingThreads returns those of ids that no thread has. Unlike GetThread it reports
	// a failed read.
	MissingThreads(ids []string) ([]string, error)
}

// Compile-time assertions that both Store and PostgresStore implement Repository.
var _ Repository = (*Store)(nil)
var _ Repository = (*PostgresStore)(nil)

// PostgresStore implements Repository against PostgreSQL (+ pgvector) using database/sql
// and the schema in control-plane/store/migrations/001_init.sql.
type PostgresStore struct {
	db *sql.DB
}

func NewPostgresStore(db *sql.DB) *PostgresStore {
	return &PostgresStore{db: db}
}

func (p *PostgresStore) CreateAgent(a spec.AgentSpec) (AgentRecord, error) {
	if err := a.Validate(); err != nil {
		return AgentRecord{}, err
	}
	id := a.Metadata.ID
	if id == "" {
		id = newID("agt")
	}
	a.Metadata.ID = id
	a.Metadata.Version = 1
	specJSON, _ := json.Marshal(a)
	now := time.Now().UTC()

	tx, err := p.db.Begin()
	if err != nil {
		return AgentRecord{}, err
	}
	defer tx.Rollback()

	// ON CONFLICT DO NOTHING makes the uniqueness check and the insert one
	// atomic statement, so concurrent creates with the same id get a clean
	// ErrAlreadyExists instead of a constraint-violation error.
	res, err := tx.Exec(
		`INSERT INTO agents (id, name, description, latest_version, env_dev_version, env_staging_version, env_prod_version, created_at, updated_at)
		 VALUES ($1, $2, $3, 1, 1, 0, 0, $4, $4)
		 ON CONFLICT (id) DO NOTHING`,
		id, a.Metadata.Name, a.Metadata.Description, now,
	)
	if err != nil {
		return AgentRecord{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return AgentRecord{}, err
	} else if n == 0 {
		return AgentRecord{}, fmt.Errorf("agent %q: %w", id, ErrAlreadyExists)
	}
	_, err = tx.Exec(
		`INSERT INTO agent_versions (agent_id, version, spec_json, created_at) VALUES ($1, 1, $2, $3)`,
		id, specJSON, now,
	)
	if err != nil {
		return AgentRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return AgentRecord{}, err
	}
	return AgentRecord{
		ID:            id,
		LatestVersion: 1,
		Environments:  map[string]int{"dev": 1},
		Versions:      map[int]spec.AgentSpec{1: a},
		CreatedAt:     now,
		UpdatedAt:     now,
	}, nil
}

func (p *PostgresStore) UpdateAgent(id string, a spec.AgentSpec, basedOn int) (AgentRecord, error) {
	if err := a.Validate(); err != nil {
		return AgentRecord{}, err
	}
	cur, ok := p.GetAgent(id)
	if !ok {
		return AgentRecord{}, fmt.Errorf("agent %q not found", id)
	}
	if basedOn != 0 && basedOn != cur.LatestVersion {
		return AgentRecord{}, ErrVersionConflict
	}
	nextVer := cur.LatestVersion + 1
	a.Metadata.ID = id
	a.Metadata.Version = nextVer
	specJSON, _ := json.Marshal(a)
	now := time.Now().UTC()

	tx, err := p.db.Begin()
	if err != nil {
		return AgentRecord{}, err
	}
	defer tx.Rollback()

	res, err := tx.Exec(
		`INSERT INTO agent_versions (agent_id, version, spec_json, created_at) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
		id, nextVer, specJSON, now,
	)
	if err != nil {
		return AgentRecord{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 { // another instance saved this version first
		return AgentRecord{}, cmp.Or(err, ErrVersionConflict)
	}
	_, err = tx.Exec(
		`UPDATE agents SET name=$1, description=$2, latest_version=$3, env_dev_version=$3, updated_at=$4 WHERE id=$5`,
		a.Metadata.Name, a.Metadata.Description, nextVer, now, id,
	)
	if err != nil {
		return AgentRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return AgentRecord{}, err
	}
	cur.LatestVersion = nextVer
	cur.Environments["dev"] = nextVer
	cur.Versions[nextVer] = a
	cur.UpdatedAt = now
	return cur, nil
}

func (p *PostgresStore) PromoteAgent(id, env string, version int) (AgentRecord, error) {
	col := ""
	switch env {
	case "dev":
		col = "env_dev_version"
	case "staging":
		col = "env_staging_version"
	case "prod":
		col = "env_prod_version"
	default:
		return AgentRecord{}, fmt.Errorf("unsupported environment %q", env)
	}
	// Only pin a version that exists, and say so when the agent doesn't.
	res, err := p.db.Exec(fmt.Sprintf(`UPDATE agents SET %s=$1, updated_at=$2
		WHERE id=$3 AND EXISTS (SELECT 1 FROM agent_versions WHERE agent_id=$3 AND version=$1)`, col),
		version, time.Now().UTC(), id)
	if err != nil {
		return AgentRecord{}, err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		if _, exists := p.GetAgent(id); !exists {
			return AgentRecord{}, fmt.Errorf("agent %q not found", id)
		}
		return AgentRecord{}, fmt.Errorf("version %d not found for agent %q", version, id)
	}
	rec, ok := p.GetAgent(id)
	if !ok {
		return AgentRecord{}, fmt.Errorf("agent %q not found", id)
	}
	return rec, nil
}

func (p *PostgresStore) GetAgent(id string) (AgentRecord, bool) {
	var rec AgentRecord
	var devV, stgV, prodV int
	err := p.db.QueryRow(
		`SELECT id, latest_version, env_dev_version, env_staging_version, env_prod_version, archived, owner, created_at, updated_at
		 FROM agents WHERE id=$1`, id,
	).Scan(&rec.ID, &rec.LatestVersion, &devV, &stgV, &prodV, &rec.Archived, &rec.Owner, &rec.CreatedAt, &rec.UpdatedAt)
	if err != nil {
		return AgentRecord{}, false
	}
	// Version 0 means not deployed to that environment.
	rec.Environments = map[string]int{}
	if devV > 0 {
		rec.Environments["dev"] = devV
	}
	if prodV > 0 {
		rec.Environments["prod"] = prodV
	}
	_ = stgV // legacy column, no longer surfaced
	rec.Versions = make(map[int]spec.AgentSpec)
	rec.VersionMeta = make(map[int]VersionMeta)
	rows, err := p.db.Query(`SELECT version, spec_json, author, note, created_at FROM agent_versions WHERE agent_id=$1`, id)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var v int
			var raw []byte
			var meta VersionMeta
			if rows.Scan(&v, &raw, &meta.Author, &meta.Note, &meta.CreatedAt) == nil {
				var sp spec.AgentSpec
				if json.Unmarshal(raw, &sp) == nil {
					rec.Versions[v] = sp
					rec.VersionMeta[v] = meta
				}
			}
		}
	}
	drows, err := p.db.Query(
		`SELECT environment, version, from_version, actor, note, deployed_at FROM agent_deployments WHERE agent_id=$1 ORDER BY deployed_at ASC, id ASC`, id)
	if err == nil {
		defer drows.Close()
		for drows.Next() {
			var d Deployment
			if drows.Scan(&d.Environment, &d.Version, &d.FromVersion, &d.Actor, &d.Note, &d.At) == nil {
				rec.Deployments = append(rec.Deployments, d)
			}
		}
	}
	return rec, true
}

func (p *PostgresStore) AnnotateVersion(id string, version int, meta VersionMeta) (AgentRecord, error) {
	res, err := p.db.Exec(`UPDATE agent_versions SET author=$1, note=$2 WHERE agent_id=$3 AND version=$4`, meta.Author, meta.Note, id, version)
	if err != nil {
		return AgentRecord{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return AgentRecord{}, fmt.Errorf("version %d not found for agent %q", version, id)
	}
	if version == 1 && meta.Author != "" {
		_, _ = p.db.Exec(`UPDATE agents SET owner=$1 WHERE id=$2 AND owner=''`, meta.Author, id)
	}
	rec, _ := p.GetAgent(id)
	return rec, nil
}

func (p *PostgresStore) RecordDeployment(id string, d Deployment) (AgentRecord, error) {
	if d.At.IsZero() {
		d.At = time.Now().UTC()
	}
	if _, err := p.db.Exec(
		`INSERT INTO agent_deployments (agent_id, environment, version, from_version, actor, note, deployed_at) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		id, d.Environment, d.Version, d.FromVersion, d.Actor, d.Note, d.At,
	); err != nil {
		return AgentRecord{}, err
	}
	rec, ok := p.GetAgent(id)
	if !ok {
		return AgentRecord{}, fmt.Errorf("agent %q not found", id)
	}
	return rec, nil
}

func (p *PostgresStore) SetArchived(id string, archived bool) (AgentRecord, error) {
	res, err := p.db.Exec(`UPDATE agents SET archived=$1, updated_at=$2 WHERE id=$3`, archived, time.Now().UTC(), id)
	if err != nil {
		return AgentRecord{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return AgentRecord{}, fmt.Errorf("agent %q not found", id)
	}
	rec, _ := p.GetAgent(id)
	return rec, nil
}

// DeleteAgent removes an agent, its versions, deployments, threads and events.
func (p *PostgresStore) DeleteAgent(id string) error {
	tx, err := p.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM workspace_snapshots WHERE key IN (SELECT id || '.tar.gz' FROM threads WHERE agent_id=$1)`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM threads WHERE agent_id=$1`, id); err != nil {
		return err
	}
	res, err := tx.Exec(`DELETE FROM agents WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("agent %q not found", id)
	}
	return tx.Commit()
}

func (p *PostgresStore) AgentTenants() (map[string]string, error) {
	rows, err := p.db.Query(`SELECT a.id, COALESCE(v.spec_json->'metadata'->'labels'->>'tenantId', '')
		FROM agents a LEFT JOIN agent_versions v ON v.agent_id = a.id AND v.version = a.latest_version`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, tenant string
		if err := rows.Scan(&id, &tenant); err != nil {
			return nil, err
		}
		out[id] = tenant
	}
	return out, rows.Err()
}

func (p *PostgresStore) AgentThreadIDs(agentID string) ([]string, error) {
	rows, err := p.db.Query(`SELECT id FROM threads WHERE agent_id = $1`, agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (p *PostgresStore) MissingThreads(ids []string) ([]string, error) {
	rows, err := p.db.Query(`SELECT id FROM unnest($1::text[]) id WHERE NOT EXISTS (SELECT 1 FROM threads t WHERE t.id = id.id)`, append([]string{}, ids...))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (p *PostgresStore) ListRunEvents(threadID, runID string) []protocol.CanonicalEvent {
	out := make([]protocol.CanonicalEvent, 0)
	for _, ev := range p.ListEvents(threadID, 0) {
		if ev.RunID == runID {
			out = append(out, ev)
		}
	}
	return out
}

// ListRunEventsOfTypes reads only the matching rows, so a long thread costs no more than
// what is asked for.
func (p *PostgresStore) ListRunEventsOfTypes(threadID, runID string, types ...string) []protocol.CanonicalEvent {
	out := make([]protocol.CanonicalEvent, 0)
	if len(types) == 0 {
		return out
	}
	args := []any{threadID, runID}
	marks := make([]string, len(types))
	for i, t := range types {
		args = append(args, t)
		marks[i] = fmt.Sprintf("$%d", len(args))
	}
	rows, err := p.db.Query(
		`SELECT seq, id, run_id, thread_id, agent_id, harness, model, event_type, payload_json, created_at
		 FROM canonical_events WHERE thread_id=$1 AND run_id=$2 AND event_type IN (`+strings.Join(marks, ",")+`) ORDER BY seq ASC`,
		args...,
	)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var ev protocol.CanonicalEvent
		var pl []byte
		if err := rows.Scan(&ev.Seq, &ev.ID, &ev.RunID, &ev.ThreadID, &ev.AgentID, &ev.Harness, &ev.Model, &ev.Type, &pl, &ev.Timestamp); err != nil {
			return out
		}
		_ = json.Unmarshal(pl, &ev.Payload)
		out = append(out, ev)
	}
	return out
}

func (p *PostgresStore) ListAgents() []AgentRecord {
	rows, err := p.db.Query(`SELECT id FROM agents ORDER BY created_at ASC`)
	if err != nil {
		return []AgentRecord{}
	}
	defer rows.Close()
	out := make([]AgentRecord, 0)
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			if rec, ok := p.GetAgent(id); ok {
				out = append(out, rec)
			}
		}
	}
	return out
}

func (p *PostgresStore) CreateThread(agentID, endUserID string) (ThreadRecord, error) {
	return p.CreateUserThread(agentID, EndUser{ID: endUserID}, false)
}

func (p *PostgresStore) CreateInternalThread(agentID, endUserID string) (ThreadRecord, error) {
	return p.CreateUserThread(agentID, EndUser{ID: endUserID}, true)
}

func (p *PostgresStore) CreateUserThread(agentID string, u EndUser, internal bool, repos ...spec.Repository) (ThreadRecord, error) {
	if u.ID == "" {
		u.ID = "user_default"
	}
	tr := ThreadRecord{
		ID:        newID("thr"),
		AgentID:   agentID,
		EndUserID: u.ID,
		AccountID: u.AccountID,
		Internal:  internal,
		Messages:  []protocol.CanonicalMessage{},
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),

		Repositories: repos,
	}
	var reposJSON any // NULL without any
	if len(repos) > 0 {
		b, err := json.Marshal(repos)
		if err != nil {
			return ThreadRecord{}, err
		}
		reposJSON = string(b)
	}
	_, err := p.db.Exec(
		`INSERT INTO threads (id, agent_id, end_user_id, created_at, updated_at, internal, account_id, repositories) VALUES ($1, $2, $3, $4, $4, $5, $6, $7::jsonb)`,
		tr.ID, tr.AgentID, tr.EndUserID, tr.CreatedAt, internal, tr.AccountID, reposJSON,
	)
	return tr, err
}

const threadColumns = `id, agent_id, end_user_id, account_id, last_harness, last_model, created_at, updated_at, repositories`

func threadFields(t *ThreadRecord) []any {
	return []any{&t.ID, &t.AgentID, &t.EndUserID, &t.AccountID, &t.LastHarness, &t.LastModel, &t.CreatedAt, &t.UpdatedAt, (*repositoriesColumn)(&t.Repositories)}
}

// repositoriesColumn reads a thread's repositories, which are NULL for most.
type repositoriesColumn []spec.Repository

func (c *repositoriesColumn) Scan(v any) error {
	switch b := v.(type) {
	case nil:
		*c = nil
		return nil
	case []byte:
		return json.Unmarshal(b, c)
	case string:
		return json.Unmarshal([]byte(b), c)
	default:
		return fmt.Errorf("a thread's repositories are a %T", v)
	}
}

func scanThreads(rows *sql.Rows, err error) ([]ThreadRecord, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ThreadRecord
	for rows.Next() {
		var tr ThreadRecord
		if err := rows.Scan(threadFields(&tr)...); err != nil {
			return nil, err
		}
		out = append(out, tr)
	}
	return out, rows.Err()
}

func (p *PostgresStore) UserThreads(u EndUser) ([]ThreadRecord, error) {
	return scanThreads(p.db.Query(`SELECT `+threadColumns+` FROM threads WHERE account_id=$1 AND ($2='' OR end_user_id=$2)`, u.AccountID, u.ID))
}

func (p *PostgresStore) DeleteThreads(ids []string) error {
	_, err := p.db.Exec(`DELETE FROM threads WHERE id = ANY($1::text[])`, append([]string{}, ids...)) // with their events
	return err
}

func (p *PostgresStore) GetThread(id string) (ThreadRecord, bool) {
	var tr ThreadRecord
	err := p.db.QueryRow(
		`SELECT `+threadColumns+` FROM threads WHERE id=$1`, id,
	).Scan(threadFields(&tr)...)
	if err != nil {
		return ThreadRecord{}, false
	}
	return tr, true
}

// saidInThreads selects the messages of the threads in $1 from their events: each turn's
// prompt when it starts, what its user said meanwhile, and its reply when it completes.
const saidInThreads = `
	SELECT thread_id, seq, role, content, harness, model FROM (
		SELECT thread_id, seq,
			CASE event_type WHEN 'run.completed' THEN 'assistant' ELSE 'user' END AS role,
			CASE event_type WHEN 'run.started' THEN payload_json->>'prompt' WHEN 'message.user' THEN payload_json->>'text' ELSE payload_json->>'finalText' END AS content,
			CASE event_type WHEN 'run.completed' THEN harness ELSE '' END AS harness,
			CASE event_type WHEN 'run.completed' THEN model ELSE '' END AS model
		FROM canonical_events
		WHERE thread_id = ANY($1::text[]) AND event_type IN ('run.started', 'run.completed', 'message.user')
	) e WHERE content <> ''`

func (p *PostgresStore) ThreadMessages(ids ...string) (map[string][]protocol.CanonicalMessage, error) {
	rows, err := p.db.Query(`SELECT thread_id, role, content, harness, model FROM (`+saidInThreads+`) m ORDER BY seq ASC`, append([]string{}, ids...))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]protocol.CanonicalMessage{}
	for rows.Next() {
		var id string
		var m protocol.CanonicalMessage
		if err := rows.Scan(&id, &m.Role, &m.Content, &m.Harness, &m.Model); err != nil {
			return nil, err
		}
		out[id] = append(out[id], m)
	}
	return out, rows.Err()
}

func (p *PostgresStore) ThreadPreviews(ids []string) (map[string]ThreadPreview, error) {
	rows, err := p.db.Query(
		`SELECT thread_id, count(*), (array_agg(left(content, $2) ORDER BY seq DESC))[1]
		 FROM (`+saidInThreads+`) m GROUP BY thread_id`,
		append([]string{}, ids...), threadPreviewRunes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ThreadPreview{}
	for rows.Next() {
		var id string
		var tp ThreadPreview
		if err := rows.Scan(&id, &tp.MessageCount, &tp.LastMessage); err != nil {
			return nil, err
		}
		out[id] = tp
	}
	return out, rows.Err()
}

func (p *PostgresStore) ListThreads() []ThreadRecord {
	rows, err := p.db.Query(`SELECT ` + threadColumns + ` FROM threads ORDER BY created_at ASC`)
	if err != nil {
		return []ThreadRecord{}
	}
	defer rows.Close()
	out := make([]ThreadRecord, 0)
	for rows.Next() {
		var tr ThreadRecord
		if rows.Scan(threadFields(&tr)...) == nil {
			out = append(out, tr)
		}
	}
	return out
}

func (p *PostgresStore) ListUserThreads(u EndUser, agentID string) ([]ThreadRecord, error) {
	return scanThreads(p.db.Query(
		`SELECT `+threadColumns+` FROM threads
		 WHERE account_id=$1 AND end_user_id=$2 AND ($3='' OR agent_id=$3) AND NOT internal ORDER BY updated_at DESC, id`,
		u.AccountID, u.ID, agentID,
	))
}

// AppendThreadMessage notes who answered last. The text is already in the turn's events,
// where ThreadMessages reads it.
func (p *PostgresStore) AppendThreadMessage(threadID string, msg protocol.CanonicalMessage) error {
	_, err := p.db.Exec(
		`UPDATE threads SET last_harness = COALESCE(NULLIF($1,''), last_harness), last_model = COALESCE(NULLIF($2,''), last_model), updated_at=$3 WHERE id=$4`,
		msg.Harness, msg.Model, time.Now().UTC(), threadID,
	)
	return err
}

// withoutNUL removes NUL characters, which jsonb can't hold.
func withoutNUL(v any) any {
	switch v := v.(type) {
	case string:
		return strings.ReplaceAll(v, "\x00", "")
	case map[string]any:
		for k, x := range v {
			delete(v, k)
			v[strings.ReplaceAll(k, "\x00", "")] = withoutNUL(x)
		}
	case []any:
		for i, x := range v {
			v[i] = withoutNUL(x)
		}
	}
	return v
}

func (p *PostgresStore) AppendEvent(ev protocol.CanonicalEvent) protocol.CanonicalEvent {
	if ev.ID == "" {
		ev.ID = newID("evt")
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	pl, err := json.Marshal(ev.Payload)
	if bytes.Contains(pl, []byte(`\u0000`)) {
		var v any
		if json.Unmarshal(pl, &v) == nil {
			pl, err = json.Marshal(withoutNUL(v))
		}
	}
	if err != nil {
		log.Printf("store: run %s: encoding its %s event: %v", ev.RunID, ev.Type, err)
	}
	if err := p.db.QueryRow(
		`INSERT INTO canonical_events (id, run_id, thread_id, agent_id, harness, model, event_type, payload_json, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING seq`,
		ev.ID, ev.RunID, ev.ThreadID, ev.AgentID, ev.Harness, ev.Model, ev.Type, pl, ev.Timestamp,
	).Scan(&ev.Seq); err != nil {
		log.Printf("store: run %s: saving its %s event: %v", ev.RunID, ev.Type, err)
	}
	return ev
}

func (p *PostgresStore) FirstPrompt(threadID string) string {
	var prompt sql.NullString
	_ = p.db.QueryRow(
		`SELECT payload_json->>'prompt' FROM canonical_events WHERE thread_id=$1 AND event_type=$2 ORDER BY seq ASC LIMIT 1`,
		threadID, protocol.EventRunStarted,
	).Scan(&prompt)
	return prompt.String
}

func (p *PostgresStore) ListEvents(threadID string, afterSeq int64) []protocol.CanonicalEvent {
	out, _ := p.ReadEvents(threadID, afterSeq)
	return out
}

func (p *PostgresStore) ReadEvents(threadID string, afterSeq int64) ([]protocol.CanonicalEvent, error) {
	out := make([]protocol.CanonicalEvent, 0)
	rows, err := p.db.Query(
		`SELECT seq, id, run_id, thread_id, agent_id, harness, model, event_type, payload_json, created_at
		 FROM canonical_events WHERE thread_id=$1 AND seq > $2 ORDER BY seq ASC`,
		threadID, afterSeq,
	)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var ev protocol.CanonicalEvent
		var pl []byte
		if err := rows.Scan(&ev.Seq, &ev.ID, &ev.RunID, &ev.ThreadID, &ev.AgentID, &ev.Harness, &ev.Model, &ev.Type, &pl, &ev.Timestamp); err != nil {
			return out, err
		}
		_ = json.Unmarshal(pl, &ev.Payload)
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (p *PostgresStore) PutMemory(entry mcpproxy.MemoryEntry) error {
	if len(entry.Embedding) == 0 {
		if vec, err := mcpproxy.DefaultEmbedder().Embed(context.Background(), entry.Key+" "+entry.Value); err == nil {
			entry.Embedding = vec
		}
	}
	vecLit := mcpproxy.FormatPGVector(entry.Embedding)
	if vecLit != "" {
		_, err := p.db.Exec(
			`INSERT INTO memory_entries (id, scope, mem_key, mem_value, embedding, updated_at)
			 VALUES ($1,$2,$3,$4,$5::vector,$6)
			 ON CONFLICT (scope, mem_key) DO UPDATE SET mem_value=EXCLUDED.mem_value, embedding=EXCLUDED.embedding, updated_at=EXCLUDED.updated_at`,
			entry.ID, entry.Scope, entry.Key, entry.Value, vecLit, entry.UpdatedAt,
		)
		return err
	}
	_, err := p.db.Exec(
		`INSERT INTO memory_entries (id, scope, mem_key, mem_value, updated_at)
		 VALUES ($1,$2,$3,$4,$5)
		 ON CONFLICT (scope, mem_key) DO UPDATE SET mem_value=EXCLUDED.mem_value, updated_at=EXCLUDED.updated_at`,
		entry.ID, entry.Scope, entry.Key, entry.Value, entry.UpdatedAt,
	)
	return err
}

func (p *PostgresStore) DeleteMemories(scopePrefix string, until time.Time) error {
	if scopePrefix == "" {
		return errors.New("a memory scope prefix is required")
	}
	_, err := p.db.Exec(`DELETE FROM memory_entries WHERE left(scope, length($1::text)) = $1::text
		AND ($2::timestamptz IS NULL OR updated_at <= $2)`, scopePrefix, sql.NullTime{Time: until, Valid: !until.IsZero()})
	return err
}

func (p *PostgresStore) DeleteMemoryScope(scope string, until time.Time) error {
	_, err := p.db.Exec(`DELETE FROM memory_entries WHERE scope = $1 AND ($2::timestamptz IS NULL OR updated_at <= $2)`,
		scope, sql.NullTime{Time: until, Valid: !until.IsZero()})
	return err
}

func (p *PostgresStore) SearchMemory(scope, query string) ([]mcpproxy.MemoryEntry, error) {
	q := strings.TrimSpace(query)
	var rows *sql.Rows
	var err error
	if q == "" {
		rows, err = p.db.Query(
			`SELECT id, scope, mem_key, mem_value, updated_at FROM memory_entries
			 WHERE ($1 = '' OR scope = $1)
			 ORDER BY updated_at ASC`,
			scope,
		)
	} else {
		vec, _ := mcpproxy.DefaultEmbedder().Embed(context.Background(), q)
		vecLit := mcpproxy.FormatPGVector(vec)
		if vecLit != "" {
			rows, err = p.db.Query(
				`SELECT id, scope, mem_key, mem_value, updated_at FROM memory_entries
				 WHERE ($1 = '' OR scope = $1)
				   AND (mem_key ILIKE '%' || $2 || '%'
				     OR mem_value ILIKE '%' || $2 || '%'
				     OR (embedding IS NOT NULL AND (1 - (embedding <=> $3::vector)) >= 0.18))
				 ORDER BY
				   CASE WHEN mem_key ILIKE '%' || $2 || '%' OR mem_value ILIKE '%' || $2 || '%' THEN 0 ELSE 1 END ASC,
				   COALESCE(embedding <=> $3::vector, 2.0) ASC,
				   updated_at DESC
				 LIMIT 50`,
				scope, q, vecLit,
			)
		} else {
			rows, err = p.db.Query(
				`SELECT id, scope, mem_key, mem_value, updated_at FROM memory_entries
				 WHERE ($1 = '' OR scope = $1)
				   AND (mem_key ILIKE '%' || $2 || '%' OR mem_value ILIKE '%' || $2 || '%')
				 ORDER BY updated_at ASC`,
				scope, q,
			)
		}
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]mcpproxy.MemoryEntry, 0)
	for rows.Next() {
		var m mcpproxy.MemoryEntry
		if rows.Scan(&m.ID, &m.Scope, &m.Key, &m.Value, &m.UpdatedAt) == nil {
			out = append(out, m)
		}
	}
	return out, nil
}
