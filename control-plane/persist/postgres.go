// Package persist implements enterprise.Persistence on PostgreSQL (production) and on
// local JSON files (single-node development).
package persist

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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
var _ enterprise.LedgerPurger = (*Postgres)(nil)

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
	return p.ListStatePrefix(kind, "")
}

// ListStatePrefix lists the entries of a kind whose id starts with prefix.
func (p *Postgres) ListStatePrefix(kind, prefix string) (map[string][]byte, error) {
	rows, err := p.DB.Query(`SELECT id, data::text FROM control_plane_state WHERE kind = $1 AND left(id, length($2::text)) = $2::text`, kind, prefix)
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
		(run_id, tenant_id, agent_id, harness, model, cluster_id, input_tokens, output_tokens, duration_ms, estimated_cost_usd, created_at, org_id, idle_ms, account_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
		u.RunID, tenant, u.AgentID, u.Harness, u.Model, cluster, u.InputTokens, u.OutputTokens, u.DurationMs, u.EstimatedCostUSD, u.Timestamp, u.OrgID, u.IdleMs, u.AccountID)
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

// OrgUsage totals an organization's usage from since up to until across every replica.
func (p *Postgres) OrgUsage(orgID string, tenants []string, since, until time.Time) (enterprise.OrgUsage, error) {
	var out enterprise.OrgUsage
	if tenants == nil {
		tenants = []string{}
	}
	rows, err := p.DB.Query(`SELECT cluster_id = 'local', COUNT(*), SUM(duration_ms - idle_ms), SUM(input_tokens), SUM(output_tokens), SUM(estimated_cost_usd)
		FROM usage_metering
		WHERE created_at >= $1 AND created_at < $2 AND ((org_id <> '' AND org_id = $3) OR (org_id = '' AND tenant_id = ANY($4)))
		GROUP BY 1`, since, until, orgID, tenants)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var builtIn bool
		var t enterprise.UsageTotals
		if err := rows.Scan(&builtIn, &t.Runs, &t.ActiveMs, &t.InputTokens, &t.OutputTokens, &t.EstimatedCostUSD); err != nil {
			return out, err
		}
		if builtIn {
			out.BuiltIn = t
		} else {
			out.Connected = t
		}
	}
	return out, rows.Err()
}

// PurgeLedger deletes audit entries and usage for good.
func (p *Postgres) PurgeLedger(orgID string, tenants, resources []string) error {
	tenants, resources = append([]string{}, tenants...), append([]string{}, resources...) // never NULL
	if _, err := p.DB.Exec(`DELETE FROM audit_logs WHERE tenant_id = ANY($1) OR resource_id = ANY($2) OR details_json->>'agentId' = ANY($2)`, tenants, resources); err != nil {
		return err
	}
	_, err := p.DB.Exec(`DELETE FROM usage_metering WHERE tenant_id = ANY($1) OR (org_id <> '' AND org_id = $2)`, tenants, orgID)
	return err
}

// DeleteStateWhere deletes the entries of a kind whose field has the value.
func (p *Postgres) DeleteStateWhere(kind, field, value string) error {
	_, err := p.DB.Exec(`DELETE FROM control_plane_state WHERE kind = $1 AND data->>$2::text = $3`, kind, field, value)
	return err
}

// ListStateWhere returns the entries of a kind whose field has the value.
func (p *Postgres) ListStateWhere(kind, field, value string) (map[string][]byte, error) {
	rows, err := p.DB.Query(`SELECT id, data::text FROM control_plane_state WHERE kind = $1 AND data->>$2::text = $3`, kind, field, value)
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

// DeleteStateMatching deletes the entries of a kind that have all of fields.
func (p *Postgres) DeleteStateMatching(kind string, fields map[string]string) error {
	query, args := `DELETE FROM control_plane_state WHERE kind = $1`, []any{kind}
	for f, v := range fields {
		args = append(args, f, v)
		query += fmt.Sprintf(` AND COALESCE(data->>$%d::text, '') = $%d`, len(args)-1, len(args))
	}
	if len(fields) == 0 {
		return errors.New("name the fields to match")
	}
	_, err := p.DB.Exec(query, args...)
	return err
}

// AccountUsage totals what a workspace's customer accounts used since a time, across every
// replica; account "" is all of them.
func (p *Postgres) AccountUsage(tenant, account string, since time.Time) (map[string]enterprise.HarnessUsage, error) {
	rows, err := p.DB.Query(`SELECT account_id, COUNT(*), SUM(input_tokens), SUM(output_tokens), SUM(estimated_cost_usd)
		FROM usage_metering WHERE tenant_id = $1 AND account_id <> '' AND ($2 = '' OR account_id = $2) AND created_at >= $3
		GROUP BY 1`, tenant, account, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]enterprise.HarnessUsage{}
	for rows.Next() {
		var id string
		var u enterprise.HarnessUsage
		if err := rows.Scan(&id, &u.Runs, &u.InputTokens, &u.OutputTokens, &u.EstimatedCostUSD); err != nil {
			return nil, err
		}
		out[id] = u
	}
	return out, rows.Err()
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
	rows, err := p.DB.Query(`SELECT run_id, tenant_id, agent_id, harness, model, cluster_id, input_tokens, output_tokens, duration_ms, estimated_cost_usd, created_at, org_id, idle_ms, account_id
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
			&u.InputTokens, &u.OutputTokens, &u.DurationMs, &u.EstimatedCostUSD, &u.Timestamp, &u.OrgID, &u.IdleMs, &u.AccountID); err != nil {
			return nil, err
		}
		u.Timestamp = u.Timestamp.UTC()
		out = append(out, u)
	}
	return out, rows.Err()
}
