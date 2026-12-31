package channels

import (
	"errors"
	"log"
	"time"

	"github.com/kimayatech/yaaf/protocol"
)

const (
	// slotTime is how long a message counts toward maxRelays. The limit holds back a
	// burst of messages. Runs that take longer, or wait for a person, have limits of
	// their own and must not keep a workspace's other conversations from starting.
	slotTime = 2 * time.Minute
	// relayCheckEvery is how often a relay looks in the store for events it wasn't sent.
	relayCheckEvery = 30 * time.Second
	// lastPosts is how long WaitRelays gives relays to say that they stop.
	lastPosts = 3 * time.Second
)

const (
	relayStopped = "yaaf restarted while the agent was still working, so its answer won't appear here. If the run goes on, you can find the answer in yaaf Studio."
	relayLost    = "The run has ended, but yaaf couldn't get its answer. Look for the run in yaaf Studio."
)

var errNoConversation = errors.New("the conversation can't be reached with the current settings")

// relayTo is the conversation that a run's outcome goes to.
type relayTo struct {
	say func(text string)
	// ask shows a request to connect an account or to approve a tool call.
	ask func(ev protocol.CanonicalEvent) error
}

// subscription is what a relay hears of a thread.
type subscription struct {
	threadID string
	events   <-chan protocol.CanonicalEvent
	lagged   <-chan struct{}
	stop     func()
}

func (g *Gateway) subscribe(threadID string) subscription {
	events, lagged, stop := g.broker.SubscribeLagged(threadID)
	return subscription{threadID, events, lagged, stop}
}

// follow brings what a run asks and how it ends to its conversation. It returns when the
// run has ended, however long that takes, or when the server stops.
func (g *Gateway) follow(runID string, sub subscription, to relayTo) {
	defer sub.stop()
	check := time.NewTicker(g.relayCheckEvery)
	defer check.Stop()

	seen := map[int64]bool{} // requests already shown, by sequence number
	var read int64           // the store was read up to here
	show := func(ev protocol.CanonicalEvent) (ended bool) {
		if ev.RunID != runID {
			return false
		}
		text, _ := ev.Payload["finalText"].(string)
		switch ev.Type {
		case protocol.EventAuthRequired, protocol.EventApprovalRequired:
			if ev.Seq > 0 && seen[ev.Seq] {
				return false
			}
			seen[ev.Seq] = true
			if err := to.ask(ev); err != nil && ev.Type == protocol.EventApprovalRequired && g.OnAskFailed != nil {
				n := ApprovalNotice{RunID: runID}
				n.CallID, _ = ev.Payload["callId"].(string)
				n.ToolName, _ = ev.Payload["toolName"].(string)
				n.Args, _ = ev.Payload["args"].(map[string]any)
				g.OnAskFailed(runID, n)
			}
			return false
		case protocol.EventRunCompleted:
			to.say(text)
		case protocol.EventRunFailed:
			msg, _ := ev.Payload["error"].(string)
			to.say("Agent run failed: " + msg)
		case protocol.EventRunCancelled:
			if text != "" {
				text += "\n\n"
			}
			to.say(text + "_The run was stopped._")
		default:
			return false
		}
		return true
	}
	// catchUp shows what the store has and the subscription didn't bring.
	catchUp := func() (ended bool, err error) {
		evs, err := g.store.ReadEvents(sub.threadID, read)
		if err != nil {
			return false, err
		}
		answered := map[any]bool{}
		for _, ev := range evs {
			if ev.RunID == runID && ev.Type == protocol.EventApprovalResolved {
				answered[ev.Payload["callId"]] = true
			}
		}
		for _, ev := range evs {
			read = max(read, ev.Seq)
			if ev.Type == protocol.EventApprovalRequired && answered[ev.Payload["callId"]] {
				continue
			}
			if show(ev) {
				return true, nil
			}
		}
		return false, nil
	}

	over := false
	for {
		select {
		case <-g.stopping:
			if ended, _ := catchUp(); !ended {
				to.say(relayStopped)
			}
			return
		case ev := <-sub.events:
			if ev.RunID == runID && ev.Type == protocol.EventRunStarted {
				read = max(read, ev.Seq) // earlier events are of earlier runs
			}
			if show(ev) {
				return
			}
		case <-sub.lagged:
			if ended, err := catchUp(); err != nil {
				log.Printf("channels: run %s: reading the events it missed: %v", runID, err)
			} else if ended {
				return
			}
		case <-check.C:
			// The run's record is read first: its last event is stored just after it.
			wasOver := over
			over = g.starter.RunOver(runID)
			ended, err := catchUp()
			if err != nil {
				log.Printf("channels: run %s: reading its events: %v", runID, err)
				over = false
			} else if ended {
				return
			} else if over && wasOver {
				log.Printf("channels: run %s ended without an event that says how", runID)
				to.say(relayLost)
				return
			}
		}
	}
}
