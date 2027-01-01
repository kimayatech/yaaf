package enterprise

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/work"
)

// StateWork is the persistence kind for pieces of work.
const StateWork = "agent_work"

// maxOpenWork is how many pieces of work can go on in a workspace at the same time.
const maxOpenWork = 200

// NewWork saves a record. It gives it an id, unless it has one: then ErrExists says that
// there is such a piece of work already.
func (g *Governance) NewWork(r *work.Record) error {
	store, ok := g.appStore().(StateCreator)
	if !ok {
		return errors.New("this store can't save work safely")
	}
	all, err := g.OpenWork()
	if err != nil {
		return err
	}
	open := 0
	for _, w := range all {
		if w.TenantID == r.TenantID {
			open++
		}
	}
	if open >= maxOpenWork {
		return fmt.Errorf("%w: this workspace already has %d pieces of work going on, the most it can have", ErrConflict, open)
	}
	if r.ID == "" {
		r.ID = newGovID("work")
	}
	if r.EndUserID == "" {
		r.EndUserID = "work:" + r.ID
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	created, err := store.CreateState(StateWork, r.ID, b)
	if err == nil && !created {
		err = ErrExists
	}
	return err
}

// ErrExists is for work whose id is taken.
var ErrExists = errors.New("there is such a piece of work already")

// Work lists a workspace's pieces of work, the newest first.
func (g *Governance) Work(tenant string) ([]work.Record, error) {
	return g.listWork("tenantId", tenant)
}

// OpenWork lists every workspace's pieces of work that go on.
func (g *Governance) OpenWork() ([]work.Record, error) { return g.listWork("open", "true") }

// UnfinishedWork lists a workspace's pieces of work that nobody closed, the newest first.
func (g *Governance) UnfinishedWork(tenant string) ([]work.Record, error) {
	return g.listWork("unfinished", tenant)
}

// WorkAwaitingPulls lists a workspace's pieces of work with an open pull request.
func (g *Governance) WorkAwaitingPulls(tenant string) ([]work.Record, error) {
	return g.listWork("awaitsPulls", tenant)
}

func (g *Governance) listWork(field, value string) ([]work.Record, error) {
	all, err := ListStateWhere(g.appStore(), StateWork, field, value)
	if err != nil {
		return nil, fmt.Errorf("reading the work: %w", err)
	}
	out := make([]work.Record, 0, len(all))
	for id, raw := range all {
		r, err := parseWork(id, raw)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b work.Record) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

// WorkByID finds a piece of work of any workspace.
func (g *Governance) WorkByID(id string) (work.Record, error) {
	r, _, err := g.readWork(id)
	return r, err
}

func (g *Governance) readWork(id string) (r work.Record, raw []byte, err error) {
	raw, found, err := g.appStore().GetState(StateWork, id)
	if err != nil {
		return r, nil, fmt.Errorf("reading work %s: %w", id, err)
	}
	if !found {
		return r, nil, ErrNotFound
	}
	r, err = parseWork(id, raw)
	return r, raw, err
}

func parseWork(id string, raw []byte) (r work.Record, err error) {
	if err := json.Unmarshal(raw, &r); err != nil {
		return r, fmt.Errorf("reading work %s: %w", id, err)
	}
	for i := range r.PullRequests {
		if p := &r.PullRequests[i]; p.State == "" { // an earlier version saved it
			p.State = work.PullOpen
		}
	}
	return r, nil
}

// ErrUnchanged is returned by a change that has nothing to save.
var ErrUnchanged = errors.New("nothing changed")

// ChangeWork applies change to a record as it is now, on any instance. change runs again if
// someone else was faster.
func (g *Governance) ChangeWork(id string, change func(*work.Record) error) (work.Record, error) {
	store, ok := g.appStore().(StateCreator)
	if !ok {
		return work.Record{}, errors.New("this store can't change work safely")
	}
	for try := 0; ; try++ {
		r, raw, err := g.readWork(id)
		if err != nil {
			return r, err
		}
		if err := change(&r); errors.Is(err, ErrUnchanged) {
			return r, nil
		} else if err != nil {
			return r, err
		}
		b, err := json.Marshal(r)
		if err != nil {
			return r, err
		}
		saved, err := store.ReplaceState(StateWork, id, raw, b)
		if err != nil {
			return r, fmt.Errorf("saving work %s: %w", id, err)
		}
		if saved {
			return r, nil
		}
		if try == 100 {
			return r, fmt.Errorf("%w: work %s changes too often; try again", ErrConflict, id)
		}
		time.Sleep(rand.N(time.Duration(min(try+1, 20)) * 5 * time.Millisecond))
	}
}

// DeleteWork deletes the pieces of work that have all of fields, those created up to until if
// it is set.
func (g *Governance) DeleteWork(fields map[string]string, until time.Time) error {
	if err := DeleteStateCreatedUntil(g.appStore(), StateWork, fields, until); err != nil {
		return fmt.Errorf("work: %w", err)
	}
	return nil
}
