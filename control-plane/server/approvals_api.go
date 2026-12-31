package server

import (
	"net/http"
	"sort"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/protocol"
)

// waitingApproval is one tool call that waits for a person.
type waitingApproval struct {
	RunID     string         `json:"runId"`
	CallID    string         `json:"callId"`
	ThreadID  string         `json:"threadId"`
	AgentID   string         `json:"agentId"`
	AgentName string         `json:"agentName,omitempty"`
	EndUserID string         `json:"endUserId,omitempty"`
	AccountID string         `json:"accountId,omitempty"`
	WorkID    string         `json:"workId,omitempty"`
	ToolName  string         `json:"toolName"`
	Args      map[string]any `json:"args,omitempty"`
	// Reason is the tool rule's reason for asking.
	Reason      string    `json:"reason,omitempty"`
	RequestedAt time.Time `json:"requestedAt"`
}

// GET /v1/approvals lists the tool calls of the workspace's running runs that wait for an
// approval, oldest first. It reads the runs' stored events, so every instance gives the same
// answer whichever one runs the agent. Answer one with POST /v1/runs/{runId}/approvals/{callId}.
func (s *Server) handleApprovals(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	// The role that may answer them.
	p, ok := s.authorize(w, r, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"approvals": s.waitingApprovals(s.ownTenant(p))})
}

// approvalsFor is how long one reading of a workspace's waiting approvals is reused. Studio
// asks every few seconds from every open page, and a reading goes through the events of each
// running run.
const approvalsFor = 3 * time.Second

type approvalsReading struct {
	at   time.Time
	list []waitingApproval
}

// waitingApprovals lists what waits in one workspace. Someone working in the operator's
// workspace sees that workspace's calls here, not every workspace's, so that nobody answers
// a call without knowing whose it is.
func (s *Server) waitingApprovals(tenant string) []waitingApproval {
	if got, ok := s.approvalReadings.Load(tenant); ok {
		if r := got.(approvalsReading); time.Since(r.at) < approvalsFor {
			return r.list
		}
	}
	waiting := []waitingApproval{}
	names := map[string]string{}
	for _, rec := range s.listRuns() {
		if rec.Status != "running" || rec.IsEval || tenantOfRun(rec) != tenant {
			continue
		}
		open := map[string]protocol.CanonicalEvent{}
		for _, ev := range s.Store.ListRunEventsOfTypes(rec.ThreadID, rec.ID, protocol.EventApprovalRequired, protocol.EventApprovalResolved) {
			id, _ := ev.Payload["callId"].(string)
			switch ev.Type {
			case protocol.EventApprovalRequired:
				open[id] = ev
			case protocol.EventApprovalResolved:
				delete(open, id)
			}
		}
		if len(open) == 0 {
			continue
		}
		name, known := names[rec.AgentID]
		if !known {
			if agent, found := s.Store.GetAgent(rec.AgentID); found {
				name = agent.Versions[agent.LatestVersion].Metadata.Name
			}
			names[rec.AgentID] = name
		}
		for id, ev := range open {
			tool, _ := ev.Payload["toolName"].(string)
			args, _ := ev.Payload["args"].(map[string]any)
			reason, _ := ev.Payload["reason"].(string)
			waiting = append(waiting, waitingApproval{
				RunID: rec.ID, CallID: id, ThreadID: rec.ThreadID, AgentID: rec.AgentID, AgentName: name,
				EndUserID: rec.EndUserID, AccountID: rec.AccountID, WorkID: rec.WorkID,
				ToolName: tool, Args: args, Reason: reason, RequestedAt: ev.Timestamp,
			})
		}
	}
	sort.Slice(waiting, func(i, j int) bool {
		if !waiting[i].RequestedAt.Equal(waiting[j].RequestedAt) {
			return waiting[i].RequestedAt.Before(waiting[j].RequestedAt)
		}
		return waiting[i].RunID+waiting[i].CallID < waiting[j].RunID+waiting[j].CallID
	})
	s.approvalReadings.Store(tenant, approvalsReading{at: time.Now(), list: waiting})
	return waiting
}

func tenantOfRun(rec RunRecord) string {
	if rec.TenantID == "" {
		return defaultTenant
	}
	return rec.TenantID
}
