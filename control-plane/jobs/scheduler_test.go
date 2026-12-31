package jobs

import (
	"errors"
	"testing"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// refusingSaves is a store that can refuse to save.
type refusingSaves struct {
	enterprise.Persistence
	refuse bool
}

func (p *refusingSaves) SaveState(kind, id string, data []byte) error {
	if p.refuse {
		return errors.New("the store is away")
	}
	return p.Persistence.SaveState(kind, id, data)
}

// A schedule that couldn't be switched off in the store keeps running, so the caller has to
// hear about it, and this instance's copy has to say so too.
func TestSetEnabledReportsAFailedSave(t *testing.T) {
	p := &refusingSaves{Persistence: enterprise.NewMemoryPersistence()}
	s := NewScheduler(func(Schedule) (string, error) { return "", nil })
	if err := s.UsePersistence(p); err != nil {
		t.Fatal(err)
	}
	sc, err := s.Create(Schedule{AgentID: "a", Prompt: "p", CronExpr: "@daily", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	p.refuse = true
	if _, _, err := s.SetEnabled(sc.ID, false); err == nil {
		t.Error("a change the store refused was reported as made")
	}
	if got, _ := s.Get(sc.ID); !got.Enabled {
		t.Error("this instance shows the schedule as off, but the store has it on")
	}
	p.refuse = false
	if got, ok, err := s.SetEnabled(sc.ID, false); err != nil || !ok || got.Enabled {
		t.Errorf("switching it off: %v %v %v", got, ok, err)
	}
	if got, _ := s.Get(sc.ID); got.Enabled {
		t.Error("the schedule is still on")
	}
	if _, ok, err := s.SetEnabled("sch_none", true); ok || err != nil {
		t.Errorf("a schedule that doesn't exist: %v %v", ok, err)
	}
}
