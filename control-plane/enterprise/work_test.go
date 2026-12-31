package enterprise

import (
	"testing"

	"github.com/kimayatech/yaaf/control-plane/work"
)

func TestPullRequestsWithoutAStateAreOpen(t *testing.T) {
	p := NewMemoryPersistence()
	g := NewGovernance()
	g.UsePersistence(p)
	if err := p.SaveState(StateWork, "w1", []byte(`{"id": "w1", "tenantId": "t1", "pullRequests": [{"url": "u1"}, {"url": "u2", "state": "merged"}]}`)); err != nil {
		t.Fatal(err)
	}
	one, err := g.WorkByID("w1")
	all, err2 := g.Work("t1")
	if err != nil || err2 != nil || len(all) != 1 {
		t.Fatal(all, err, err2)
	}
	for _, r := range []work.Record{one, all[0]} {
		if r.PullRequests[0].State != work.PullOpen || r.PullRequests[1].State != work.PullMerged {
			t.Errorf("%+v", r.PullRequests)
		}
	}
}
