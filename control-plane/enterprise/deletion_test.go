package enterprise

import (
	"testing"
	"time"
)

// What the operator's log says about a deletion must outlive the deleted entries.
func TestDropLedgerKeepsWhatCameAfter(t *testing.T) {
	at := time.Now().UTC()
	g := &Governance{audit: []AuditEntry{
		{ID: "own", TenantID: "ws_gone", Timestamp: at.Add(time.Second)},
		{ID: "about", TenantID: "default", ResourceID: "org_gone", Timestamp: at.Add(-time.Second)},
		{ID: "agent", TenantID: "default", ResourceID: "evl_1", Details: map[string]any{"agentId": "agt_gone"}, Timestamp: at.Add(-time.Second)},
		{ID: "deleted", TenantID: "default", Action: "organization.deleted", ResourceID: "org_gone", Timestamp: at.Add(time.Second)},
		{ID: "other", TenantID: "default", ResourceID: "org_other", Timestamp: at.Add(-time.Second)},
	}}
	g.dropLedgerLocked("org_gone", []string{"ws_gone"}, []string{"org_gone", "agt_gone"}, at)
	if len(g.audit) != 2 || g.audit[0].ID != "deleted" || g.audit[1].ID != "other" {
		t.Errorf("left: %+v", g.audit)
	}
}
