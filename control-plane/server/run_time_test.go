package server

import (
	"testing"
	"time"
)

func TestRunClock(t *testing.T) {
	c := newRunClock()
	at := time.Unix(0, 0)
	c.now = func() time.Time { return at }
	pass := func(sec int) { at = at.Add(time.Duration(sec) * time.Second) }
	check := func(name string, stop func() (time.Duration, time.Duration), total, idle int) {
		t.Helper()
		if a, b := stop(); a != time.Duration(total)*time.Second || b != time.Duration(idle)*time.Second {
			t.Errorf("%s: %s with %s idle, want %ds with %ds", name, a, b, total, idle)
		}
	}

	// Two approvals at once are one wait.
	r := c.start("r", "", false)
	pass(1)
	c.approval("r", true)
	c.approval("r", true)
	pass(10)
	c.approval("r", false)
	pass(10)
	c.approval("r", false)
	pass(2)
	check("approvals", r, 23, 20)

	// A delegated run counts while its parent waits, for it or for a person, and its own
	// approval stops the time of both.
	parent := c.start("p", "", false)
	pass(1)
	child := c.start("k", "p", false)
	c.approval("p", true)
	pass(5)
	c.approval("p", false)
	c.approval("k", true)
	pass(30)
	c.approval("k", false)
	pass(1)
	check("child", child, 36, 36)
	pass(1)
	check("parent", parent, 38, 30)

	// On another cluster a run has its own time, and what it delegates back counts here.
	away := c.start("a", "", true)
	pass(1)
	c.approval("a", true)
	back := c.start("b", "a", false)
	pass(4)
	check("back", back, 4, 0)
	check("away", away, 5, 4)

	home := c.start("h", "", false)
	away = c.start("a", "h", true)
	back = c.start("b", "a", false)
	pass(3)
	check("back under a run here", back, 3, 3)
	check("away", away, 3, 0)
	check("home", home, 3, 0)

	// A delegated run that outlives its parent counts from then on.
	parent, child = c.start("p", "", false), c.start("k", "p", false)
	pass(2)
	check("parent that ends first", parent, 2, 0)
	pass(3)
	check("child that goes on", child, 5, 2)
	if len(c.runs) != 0 {
		t.Errorf("left over: %v", c.runs)
	}
}
