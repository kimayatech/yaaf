package server

import (
	"sync"
	"time"
)

// runClock measures how long agents work on the built-in cluster. A run and the runs it
// delegates to there count as one: time passes while any of them works, and stops while
// all of them wait for a person's approval or for each other.
type runClock struct {
	now  func() time.Time
	mu   sync.Mutex
	runs map[string]*timedRun
}

type timedRun struct {
	away      bool // on a cluster that isn't the built-in one
	parent    *timedRun
	group     *runGroup // nil when away
	first     bool      // the run the group's time is recorded on
	approvals int
	children  int // running on the built-in cluster too

	waitingSince time.Time
	waited       time.Duration
}

type runGroup struct {
	runs         map[*timedRun]bool
	workingSince time.Time // zero while every run waits
	worked       time.Duration
	ended        time.Time // when its first run did
}

func newRunClock() *runClock { return &runClock{now: time.Now, runs: map[string]*timedRun{}} }

// start begins a run's time. stop ends it and returns how much of it is idle: spent
// waiting, or counted on the run that delegated to this one.
func (c *runClock) start(runID, parentID string, away bool) (stop func() (total, idle time.Duration)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	r := &timedRun{away: away, parent: c.runs[parentID]}
	if !away {
		for p := r.parent; p != nil && r.group == nil; p = p.parent {
			r.group = p.group
		}
		if r.group == nil {
			r.group, r.first = &runGroup{runs: map[*timedRun]bool{}}, true
		}
		r.group.runs[r] = true
		if r.parent != nil && !r.parent.away {
			r.parent.children++
		}
		r.group.update(now)
	}
	c.runs[runID] = r
	return func() (total, idle time.Duration) {
		c.mu.Lock()
		defer c.mu.Unlock()
		end := c.now()
		total = end.Sub(now)
		delete(c.runs, runID)
		if away {
			if r.approvals > 0 {
				r.waited += end.Sub(r.waitingSince)
			}
			return total, r.waited
		}
		g := r.group
		if r.parent != nil && !r.parent.away {
			r.parent.children--
		}
		delete(g.runs, r)
		g.update(end)
		switch {
		case r.first:
			worked := g.worked
			if !g.workingSince.IsZero() {
				worked += end.Sub(g.workingSince)
			}
			g.ended = end
			idle = total - worked
		case !g.ended.IsZero():
			idle = total - end.Sub(g.ended) // it outlived the run that counted it
		default:
			idle = total
		}
		return total, min(max(idle, 0), total)
	}
}

// approval records that a run started or stopped waiting for a person.
func (c *runClock) approval(runID string, waiting bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.runs[runID]
	if r == nil {
		return
	}
	now := c.now()
	if waiting {
		if r.approvals++; r.approvals == 1 {
			r.waitingSince = now
		}
	} else if r.approvals > 0 {
		if r.approvals--; r.approvals == 0 {
			r.waited += now.Sub(r.waitingSince)
		}
	}
	if r.group != nil {
		r.group.update(now)
	}
}

func (g *runGroup) update(now time.Time) {
	working := false
	for r := range g.runs {
		working = working || (r.approvals == 0 && r.children == 0)
	}
	switch {
	case working && g.workingSince.IsZero():
		g.workingSince = now
	case !working && !g.workingSince.IsZero():
		g.worked += now.Sub(g.workingSince)
		g.workingSince = time.Time{}
	}
}
