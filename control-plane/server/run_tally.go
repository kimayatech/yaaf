package server

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/models"
	"github.com/kimayatech/yaaf/protocol"
)

// runTally adds up what a run said and used, from its events.
type runTally struct {
	in, cacheRead, cacheWrite, out int64

	text  strings.Builder
	final string // the last complete message
}

func (t *runTally) add(ev protocol.CanonicalEvent) {
	switch ev.Type {
	case protocol.EventMessageDelta:
		if d, ok := ev.Payload["delta"].(string); ok {
			t.text.WriteString(d)
		}
	case protocol.EventMessageCompleted:
		if s, ok := ev.Payload["text"].(string); ok && s != "" {
			t.final = s
		}
	case protocol.EventUsageMetrics:
		tokens := func(name string) int64 {
			v, _ := ev.Payload[name].(float64)
			return int64(v)
		}
		t.in += tokens("inputTokens")
		t.out += tokens("outputTokens")
		t.cacheRead += tokens("cacheReadTokens")
		t.cacheWrite += tokens("cacheWriteTokens")
	}
}

func (t *runTally) cost(model string) float64 {
	return enterprise.EstimateCostUSD(model, models.Tokens{
		Input: t.in, CacheRead: t.cacheRead, CacheWrite: t.cacheWrite, Output: t.out,
	})
}

func (t *runTally) reply() string {
	if t.final != "" {
		return t.final
	}
	return t.text.String()
}

// earlierEvents reads what a run did on earlier instances. It tries until it can: without
// them the run would start from the beginning.
func (s *Server) earlierEvents(ctx context.Context, threadID, runID string) ([]protocol.CanonicalEvent, error) {
	for {
		all, err := s.Store.ReadEvents(threadID, 0)
		if err == nil {
			var out []protocol.CanonicalEvent
			for _, ev := range all {
				if ev.RunID == runID {
					out = append(out, ev)
				}
			}
			return out, nil
		}
		log.Printf("run %s: reading what it did before: %v", runID, err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// countEarlier records what a run used that ends without having gone on here, and returns
// what its agent had said.
func (s *Server) countEarlier(rec RunRecord) string {
	var t runTally
	events := s.Store.ListRunEvents(rec.ThreadID, rec.ID)
	for _, ev := range events {
		t.add(ev)
	}
	if t.in == 0 && t.out == 0 {
		return t.reply()
	}
	total, idle := timesOf(events, rec.ClusterID == "" || rec.ClusterID == "local")
	took := total.Milliseconds()
	cost := t.cost(rec.Model)
	orgID, _ := s.tenantLimits(rec.TenantID)
	s.Governance.RecordUsage(enterprise.UsageRecord{
		RunID: rec.ID, TenantID: rec.TenantID, AgentID: rec.AgentID, Harness: rec.Harness, Model: rec.Model,
		ClusterID: rec.ClusterID, InputTokens: t.in, OutputTokens: t.out, EstimatedCostUSD: cost, DurationMs: took, IdleMs: idle.Milliseconds(),
		OrgID: orgID, AccountID: rec.AccountID,
	})
	s.setRunUsage(rec.ID, t.in, t.out, took, cost)
	return t.reply()
}

// newServer marks the first run.resumed event of a run on another server instance. The
// others only mean that the same one started another sandbox.
const newServer = "newServer"

// timesOf returns how long a run went on, by its events, and how much of that it only
// waited for a person or the app. On the built-in cluster nothing happens while no server
// has the run, so the time from its last event there until another server goes on with it is
// idle too.
func timesOf(events []protocol.CanonicalEvent, onBuiltIn bool) (total, idle time.Duration) {
	if len(events) == 0 {
		return 0, 0
	}
	open, since := map[string]bool{}, time.Time{}
	for i, ev := range events {
		id, _ := ev.Payload["callId"].(string)
		switch ev.Type {
		case protocol.EventRunResumed:
			if moved, _ := ev.Payload[newServer].(bool); moved && onBuiltIn && i > 0 && since.IsZero() {
				idle += ev.Timestamp.Sub(events[i-1].Timestamp)
			}
		case protocol.EventApprovalRequired, protocol.EventActionRequired:
			if len(open) == 0 {
				since = ev.Timestamp
			}
			open[id] = true
		case protocol.EventApprovalResolved, protocol.EventActionResolved:
			if delete(open, id); len(open) == 0 && !since.IsZero() {
				idle += ev.Timestamp.Sub(since)
				since = time.Time{}
			}
		}
	}
	last := events[len(events)-1].Timestamp
	if !since.IsZero() {
		idle += last.Sub(since)
	}
	return last.Sub(events[0].Timestamp), idle
}

func (s *Server) hasThread(threadID, runID string) bool {
	p := s.runPersistence()
	if p == nil {
		return false
	}
	by, ok := longThreadOf(p, threadID)
	return ok && by == runID
}

// takeThread notes that a long-running run has its thread now, see stateLongThread.
func (s *Server) takeThread(threadID, runID string) {
	p := s.runPersistence()
	if p == nil {
		return
	}
	b, _ := json.Marshal(longThread{RunID: runID})
	if err := p.SaveState(stateLongThread, threadID, b); err != nil {
		log.Printf("run %s: %v", runID, err)
	}
}
