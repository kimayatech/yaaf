package persist

import (
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

func TestFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	f, err := NewFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SaveState("session", "a/../b", []byte(`{"x":1}`)); err != nil {
		t.Fatal(err)
	}
	f2, _ := NewFile(dir)
	b, ok, err := f2.GetState("session", "a/../b")
	if err != nil || !ok || string(b) != `{"x":1}` {
		t.Fatalf("get: %s %v %v", b, ok, err)
	}
	all, _ := f2.ListState("session")
	if len(all) != 1 || string(all["a/../b"]) != `{"x":1}` {
		t.Fatalf("list: %v", all)
	}
	if err := f2.DeleteState("session", "a/../b"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := f2.GetState("session", "a/../b"); ok {
		t.Fatal("deleted state still readable")
	}

	old := time.Now().Add(-48 * time.Hour)
	_ = f.AppendAudit(enterprise.AuditEntry{ID: "1", Timestamp: old, Action: "old"})
	for i := 0; i < 3; i++ {
		_ = f.AppendAudit(enterprise.AuditEntry{ID: string(rune('a' + i)), Timestamp: time.Now(), Action: "new"})
	}
	got, err := f2.LoadAudit(time.Now().Add(-time.Hour), 2)
	if err != nil || len(got) != 2 || got[1].ID != "c" {
		t.Fatalf("audit: %v %v", got, err)
	}
	_ = f.AppendUsage(enterprise.UsageRecord{RunID: "r", Timestamp: time.Now()})
	u, _ := f2.LoadUsage(time.Time{}, 0)
	if len(u) != 1 {
		t.Fatalf("usage: %v", u)
	}
}

func TestGovernanceOnFile(t *testing.T) {
	dir := t.TempDir()
	f, _ := NewFile(dir)
	g := enterprise.NewGovernance()
	if err := g.UsePersistence(f); err != nil {
		t.Fatal(err)
	}
	if _, err := g.InviteMember("dana@acme.io", "Dana", enterprise.RoleDeveloper, "root"); err != nil {
		t.Fatal(err)
	}
	f2, _ := NewFile(dir)
	g2 := enterprise.NewGovernance()
	if err := g2.UsePersistence(f2); err != nil {
		t.Fatal(err)
	}
	if ms := g2.ListMembers(); len(ms) != 1 || ms[0].Email != "dana@acme.io" {
		t.Fatalf("members after restart: %v", ms)
	}
}
