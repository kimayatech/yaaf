package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/spec"
)

const maxDelegationDepth = 3

// delegateSpec is the version of an agent that a delegated call runs. When the calling run
// is on its agent's prod version, that is the target's prod version, so saving a new
// version of the target doesn't change what prod users get. Without one it is the latest.
func (s *Server) delegateSpec(req mcpproxy.DelegationRequest, target store.AgentRecord) spec.AgentSpec {
	run, ok := s.getRun(req.ParentRunID)
	parent, found := s.Store.GetAgent(req.ParentAgentID)
	if ok && found && run.Version > 0 && run.Version == parent.Environments["prod"] {
		if sp, ok := target.SpecFor("prod"); ok {
			return sp
		}
	}
	return target.ActiveSpec()
}

// DelegateToAgent implements mcpproxy.DelegationBroker so an authorized agent
// can invoke another agent in the same workspace via the delegate_to_agent MCP tool.
func (s *Server) DelegateToAgent(ctx context.Context, req mcpproxy.DelegationRequest) (mcpproxy.DelegationResult, error) {
	if req.TargetAgentID == "" {
		return mcpproxy.DelegationResult{}, fmt.Errorf("targetAgentId is required")
	}
	// The chain of agents above this call: recorded for delegated child
	// threads, otherwise just the parent (a top-level run).
	chain := []string{req.ParentAgentID}
	if v, ok := s.delegationChains.Load(req.ParentThreadID); ok && req.ParentThreadID != "" {
		chain = v.([]string)
	}
	if depth := len(chain); depth > maxDelegationDepth {
		return mcpproxy.DelegationResult{}, fmt.Errorf("maximum delegation depth (%d) exceeded", maxDelegationDepth)
	}
	for _, a := range chain {
		if a == req.TargetAgentID {
			if req.TargetAgentID == req.ParentAgentID {
				return mcpproxy.DelegationResult{}, fmt.Errorf("agent %q cannot delegate to itself", req.ParentAgentID)
			}
			return mcpproxy.DelegationResult{}, fmt.Errorf("delegation cycle: %s -> %s", strings.Join(chain, " -> "), req.TargetAgentID)
		}
	}

	targetRec, ok := s.Store.GetAgent(req.TargetAgentID)
	parentTenant := req.TenantID
	if parentTenant == "" {
		parentTenant = defaultTenant
	}
	if !ok || agentTenant(targetRec) != parentTenant {
		return mcpproxy.DelegationResult{}, fmt.Errorf("target agent %q not found", req.TargetAgentID)
	}
	if targetRec.Archived {
		return mcpproxy.DelegationResult{}, fmt.Errorf("target agent %q is archived", req.TargetAgentID)
	}

	childThread, err := s.Store.CreateInternalThread(targetRec.ID, req.EndUserID)
	if err != nil {
		return mcpproxy.DelegationResult{}, fmt.Errorf("create delegated thread: %w", err)
	}

	childChain := append(append([]string(nil), chain...), targetRec.ID)
	s.delegationChains.Store(childThread.ID, childChain)
	defer s.delegationChains.Delete(childThread.ID)

	evCh, unsub := s.Broker.Subscribe(childThread.ID)
	defer unsub()

	childCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	childRun := s.launchRunCtx(withParentRun(childCtx, req.ParentRunID), childThread.ID, s.delegateSpec(req, targetRec), req.Prompt, "", false)

	var finalText strings.Builder
	for {
		select {
		case <-childCtx.Done():
			return mcpproxy.DelegationResult{}, fmt.Errorf("delegated agent %q timed out: %w", req.TargetAgentID, childCtx.Err())
		case ev := <-evCh:
			if ev.RunID != childRun.ID {
				continue
			}
			switch ev.Type {
			case protocol.EventMessageDelta:
				if d, ok := ev.Payload["delta"].(string); ok {
					finalText.WriteString(d)
				}
			case protocol.EventRunCompleted:
				ft, _ := ev.Payload["finalText"].(string)
				if ft == "" {
					ft = finalText.String()
				}
				return mcpproxy.DelegationResult{
					ChildRunID:    childRun.ID,
					ChildThreadID: childThread.ID,
					TargetAgentID: req.TargetAgentID,
					FinalText:     ft,
				}, nil
			case protocol.EventRunFailed:
				errMsg, _ := ev.Payload["error"].(string)
				return mcpproxy.DelegationResult{}, fmt.Errorf("delegated agent %q failed: %s", req.TargetAgentID, errMsg)
			}
		}
	}
}
