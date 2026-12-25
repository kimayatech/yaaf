// Package persist implements enterprise.Persistence on PostgreSQL (production) and on
// local JSON files (single-node development).
package persist

import (
	"database/sql"
	"encoding/json"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// Postgres stores state in control_plane_state (migration 004) and the ledgers in
// audit_logs and usage_metering (migration 002). The caller opens the *sql.DB with a
// registered driver and runs store.AutoMigrate first.
type Postgres struct {
	DB *sql.DB
}

var _ enterprise.Persistence = (*Postgres)(nil)
var _ enterprise.StateCreator = (*Postgres)(nil)

func (p *Postgres) SaveState(kind, id string, data []byte) error {
	_, err := p.DB.Exec(`INSERT INTO control_plane_state (kind, id, data, updated_at)
		VALUES ($1, $2, $3::jsonb, NOW())
		ON CONFLICT (kind, id) DO UPDATE SET data = EXCLUDED.data, updated_at = NOW()`,
		kind, id, string(data))
	return err
}

func (p *Postgres) CreateState(kind, id string, data []byte) (bool, error) {
	res, err := p.DB.Exec(`INSERT INTO control_plane_state (kind, id, data, updated_at)
		VALUES ($1, $2, $3::jsonb, NOW())
		ON CONFLICT (kind, id) DO NOTHING`,
		kind, id, string(data))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (p *Postgres) ReplaceState(kind, id string, old, data []byte) (bool, error) {
	res, err := p.DB.Exec(`UPDATE control_plane_state SET data = $4::jsonb, updated_at = NOW()
		WHERE kind = $1 AND id = $2 AND data = $3::jsonb`,
		kind, id, string(old), string(data))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (p *Postgres) DeleteState(kind, id string) error {
	_, err := p.DB.Exec(`DELETE FROM control_plane_state WHERE kind = $1 AND id = $2`, kind, id)
	return err
}

func (p *Postgres) TakeState(kind, id string) (bool, error) {
	res, err := p.DB.Exec(`DELETE FROM control_plane_state WHERE kind = $1 AND id = $2`, kind, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (p *Postgres) GetState(kind, id string) ([]byte, bool, error) {
	var data string
	err := p.DB.QueryRow(`SELECT data::text FROM control_plane_state WHERE kind = $1 AND id = $2`, kind, id).Scan(&data)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return []byte(data), true, nil
}

func (p *Postgres) ListState(kind string) (map[string][]byte, error) {
	rows, err := p.DB.Query(`SELECT id, data::text FROM control_plane_state WHERE kind = $1`, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]byte{}
	for rows.Next() {
		var id, data string
		if err := rows.Scan(&id, &data); err != nil {
			return nil, err
		}
		out[id] = []byte(data)
	}
	return out, rows.Err()
}

func (p *Postgres) AppendAudit(e enterprise.AuditEntry) error {
	details, err := json.Marshal(e.Details)
	if err != nil || e.Details == nil {
		details = []byte("{}")
	}
	tenant := e.TenantID
	if tenant == "" {
		tenant = "default"
	}
	_, err = p.DB.Exec(`INSERT INTO audit_logs (id, tenant_id, actor, role, action, resource_id, details_json, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8) ON CONFLICT (id) DO NOTHING`,
		e.ID, tenant, e.Actor, string(e.Role), e.Action, e.ResourceID, string(details), e.Timestamp)
	return err
}

func (p *Postgres) AppendUsage(u enterprise.UsageRecord) error {
	tenant := u.TenantID
	if tenant == "" {
		tenant = "default"
	}
	cluster := u.ClusterID
	if cluster == "" {
		cluster = "local"
	}
	_, err := p.DB.Exec(`INSERT INTO usage_metering
		(run_id, tenant_id, agent_id, harness, model, cluster_id, input_tokens, output_tokens, duration_ms, estimated_cost_usd, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		u.RunID, tenant, u.AgentID, u.Harness, u.Model, cluster, u.InputTokens, u.OutputTokens, u.DurationMs, u.EstimatedCostUSD, u.Timestamp)
	return err
}

// CostSince totals a tenant's estimated spend since t across every replica.
func (p *Postgres) CostSince(tenant string, since time.Time) (float64, error) {
	if tenant == "" {
		tenant = "default"
	}
	var sum float64
	err := p.DB.QueryRow(`SELECT COALESCE(SUM(estimated_cost_usd), 0) FROM usage_metering WHERE tenant_id = $1 AND created_at >= $2`,
		tenant, since).Scan(&sum)
	return sum, err
}

// LoadAudit returns the newest limit entries at or after since, oldest first.
func (p *Postgres) LoadAudit(since time.Time, limit int) ([]enterprise.AuditEntry, error) {
	rows, err := p.DB.Query(`SELECT id, tenant_id, actor, role, action, resource_id, details_json::text, created_at
		FROM (SELECT * FROM audit_logs WHERE created_at >= $1 ORDER BY created_at DESC LIMIT $2) recent
		ORDER BY created_at ASC`, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []enterprise.AuditEntry
	for rows.Next() {
		var e enterprise.AuditEntry
		var role, details string
		if err := rows.Scan(&e.ID, &e.TenantID, &e.Actor, &role, &e.Action, &e.ResourceID, &details, &e.Timestamp); err != nil {
			return nil, err
		}
		e.Role = enterprise.Role(role)
		if details != "" && details != "{}" {
			_ = json.Unmarshal([]byte(details), &e.Details)
		}
		e.Timestamp = e.Timestamp.UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

// LoadUsage returns the newest limit records at or after since, oldest first.
func (p *Postgres) LoadUsage(since time.Time, limit int) ([]enterprise.UsageRecord, error) {
	rows, err := p.DB.Query(`SELECT run_id, tenant_id, agent_id, harness, model, cluster_id, input_tokens, output_tokens, duration_ms, estimated_cost_usd, created_at
		FROM (SELECT * FROM usage_metering WHERE created_at >= $1 ORDER BY created_at DESC LIMIT $2) recent
		ORDER BY created_at ASC`, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []enterprise.UsageRecord
	for rows.Next() {
		var u enterprise.UsageRecord
		if err := rows.Scan(&u.RunID, &u.TenantID, &u.AgentID, &u.Harness, &u.Model, &u.ClusterID,
			&u.InputTokens, &u.OutputTokens, &u.DurationMs, &u.EstimatedCostUSD, &u.Timestamp); err != nil {
			return nil, err
		}
		u.Timestamp = u.Timestamp.UTC()
		out = append(out, u)
	}
	return out, rows.Err()
}
