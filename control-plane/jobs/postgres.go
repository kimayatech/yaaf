package jobs

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// PostgresJobStore implements durable, multi-replica JobStore against PostgreSQL's
// background_jobs table (Migration 002) using SELECT ... FOR UPDATE SKIP LOCKED.
type PostgresJobStore struct {
	db *sql.DB
}

func NewPostgresJobStore(db *sql.DB) *PostgresJobStore {
	return &PostgresJobStore{db: db}
}

// queuedWork is what a queued job of a piece of work has as its status in the table. An
// instance from before work records, which would run it as an ordinary job, doesn't claim it.
const queuedWork = "queued_work"

func storedStatus(job Job) string {
	if job.WorkID != "" && job.Status == StatusQueued {
		return queuedWork
	}
	return string(job.Status)
}

func (p *PostgresJobStore) SaveJob(job Job) error {
	tenant := job.TenantID
	if tenant == "" {
		tenant = "default"
	}
	runAfter := job.RunAfter
	if runAfter.IsZero() {
		runAfter = time.Now().UTC()
	}
	_, err := p.db.Exec(`
		INSERT INTO background_jobs
			(id, tenant_id, agent_id, thread_id, end_user_id, prompt, environment, webhook_url, status, attempts, max_attempts, run_after, last_error, created_at, updated_at, account_id, trigger_id, repository, work_id, work_step, work_about, work_title)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22)
		ON CONFLICT (id) DO UPDATE SET
			thread_id = COALESCE(NULLIF(EXCLUDED.thread_id, ''), background_jobs.thread_id),
			status = EXCLUDED.status,
			attempts = EXCLUDED.attempts,
			max_attempts = EXCLUDED.max_attempts,
			run_after = EXCLUDED.run_after,
			last_error = EXCLUDED.last_error,
			updated_at = EXCLUDED.updated_at
	`, job.ID, tenant, job.AgentID, job.ThreadID, job.EndUserID, job.Prompt, job.Environment, job.WebhookURL,
		storedStatus(job), job.Attempts, job.MaxAttempts, runAfter, job.LastError, job.CreatedAt, job.UpdatedAt, job.AccountID, job.TriggerID, job.Repository, job.WorkID, job.WorkStep, job.WorkAbout, job.WorkTitle)
	return err
}

// InsertJobIfAbsent inserts job unless a row with its ID exists. Replicas
// firing the same schedule slot race here and exactly one wins.
func (p *PostgresJobStore) InsertJobIfAbsent(job Job) (bool, error) {
	tenant := job.TenantID
	if tenant == "" {
		tenant = "default"
	}
	runAfter := job.RunAfter
	if runAfter.IsZero() {
		runAfter = time.Now().UTC()
	}
	res, err := p.db.Exec(`
		INSERT INTO background_jobs
			(id, tenant_id, agent_id, thread_id, end_user_id, prompt, environment, webhook_url, status, attempts, max_attempts, run_after, last_error, created_at, updated_at, account_id, trigger_id, repository, work_id, work_step, work_about, work_title)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22)
		ON CONFLICT (id) DO NOTHING
	`, job.ID, tenant, job.AgentID, job.ThreadID, job.EndUserID, job.Prompt, job.Environment, job.WebhookURL,
		storedStatus(job), job.Attempts, job.MaxAttempts, runAfter, job.LastError, job.CreatedAt, job.UpdatedAt, job.AccountID, job.TriggerID, job.Repository, job.WorkID, job.WorkStep, job.WorkAbout, job.WorkTitle)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (p *PostgresJobStore) GetJob(id string) (*Job, bool, error) {
	row := p.db.QueryRow(`
		SELECT id, tenant_id, agent_id, thread_id, end_user_id, prompt, environment, webhook_url, status, attempts, max_attempts, run_after, last_error, created_at, updated_at, account_id, trigger_id, repository, work_id, work_step, work_about, work_title
		FROM background_jobs WHERE id = $1
	`, id)
	j, err := scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return j, true, nil
}

func (p *PostgresJobStore) ListJobs(tenantID string) ([]Job, error) {
	var rows *sql.Rows
	var err error
	if tenantID == "" {
		rows, err = p.db.Query(`
			SELECT id, tenant_id, agent_id, thread_id, end_user_id, prompt, environment, webhook_url, status, attempts, max_attempts, run_after, last_error, created_at, updated_at, account_id, trigger_id, repository, work_id, work_step, work_about, work_title
			FROM background_jobs ORDER BY created_at DESC LIMIT 200
		`)
	} else {
		rows, err = p.db.Query(`
			SELECT id, tenant_id, agent_id, thread_id, end_user_id, prompt, environment, webhook_url, status, attempts, max_attempts, run_after, last_error, created_at, updated_at, account_id, trigger_id, repository, work_id, work_step, work_about, work_title
			FROM background_jobs WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT 200
		`, tenantID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

// ClaimNextJob atomically claims one due queued job across concurrent Control Plane replicas.
func (p *PostgresJobStore) ClaimNextJob(ctx context.Context, now time.Time) (*Job, error) {
	row := p.db.QueryRowContext(ctx, `
		UPDATE background_jobs
		SET status = 'running', attempts = attempts + 1, updated_at = $1
		WHERE id = (
			SELECT id FROM background_jobs
			WHERE status IN ('queued', 'queued_work') AND run_after <= $1
			ORDER BY run_after ASC, created_at ASC
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		RETURNING id, tenant_id, agent_id, thread_id, end_user_id, prompt, environment, webhook_url, status, attempts, max_attempts, run_after, last_error, created_at, updated_at, account_id, trigger_id, repository, work_id, work_step, work_about, work_title
	`, now)
	j, err := scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return j, nil
}

func (p *PostgresJobStore) RequeueStaleRunning(ctx context.Context, olderThan time.Time) (int, error) {
	res, err := p.db.ExecContext(ctx, `
		UPDATE background_jobs
		SET status = CASE WHEN work_id = '' THEN 'queued' ELSE 'queued_work' END, run_after = NOW(), updated_at = NOW()
		WHERE status = 'running' AND updated_at < $1
	`, olderThan)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanJob(r rowScanner) (*Job, error) {
	var j Job
	var status string
	if err := r.Scan(
		&j.ID, &j.TenantID, &j.AgentID, &j.ThreadID, &j.EndUserID, &j.Prompt,
		&j.Environment, &j.WebhookURL, &status, &j.Attempts, &j.MaxAttempts,
		&j.RunAfter, &j.LastError, &j.CreatedAt, &j.UpdatedAt, &j.AccountID, &j.TriggerID, &j.Repository, &j.WorkID, &j.WorkStep, &j.WorkAbout, &j.WorkTitle,
	); err != nil {
		return nil, err
	}
	if j.Status = Status(status); status == queuedWork {
		j.Status = StatusQueued
	}
	return &j, nil
}

func (p *PostgresJobStore) DeleteJobs(tenantID, agentID string) error {
	_, err := p.db.Exec(`DELETE FROM background_jobs WHERE ($1 <> '' AND tenant_id = $1) OR ($2 <> '' AND agent_id = $2)`, tenantID, agentID)
	return err
}

func (p *PostgresJobStore) DeleteUserJobs(u User, until time.Time) error {
	_, err := p.db.Exec(`DELETE FROM background_jobs WHERE tenant_id = $1 AND account_id = $2 AND ($3 = '' OR end_user_id = $3)
		AND ($4::timestamptz IS NULL OR created_at <= $4)`, u.TenantID, u.AccountID, u.ID, sql.NullTime{Time: until, Valid: !until.IsZero()})
	return err
}
