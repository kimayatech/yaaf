package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/spec"
)

const maxDelegationDepth = 3

type runEnvironmentKey struct{}

// withEnvironment marks ctx as that of a run of the version deployed to env, "" for none.
func withEnvironment(ctx context.Context, env string) context.Context {
	return context.WithValue(ctx, runEnvironmentKey{}, env)
}

type fromChannelKey struct{}

// withFromChannel marks ctx as that of a run started by a message in Slack or Teams, which
// that conversation follows.
func withFromChannel(ctx context.Context) context.Context {
	return context.WithValue(ctx, fromChannelKey{}, true)
}

func environmentOf(ctx context.Context) string {
	env, _ := ctx.Value(runEnvironmentKey{}).(string)
	return env
}

// delegateSpec is the version of an agent that a delegated call runs, and the environment
// that run is in.
//
// A prod run gets the target's prod version and nothing else: a target that was never
// published is an error, because its latest version is a draft that no customer should
// get. A run that can't be found counts as prod, since it might be. Other runs get the
// target's latest version, or its prod version while they are on their own agent's.
func (s *Server) delegateSpec(req mcpproxy.DelegationRequest, target store.AgentRecord) (spec.AgentSpec, string, error) {
	run, known := s.getRun(req.ParentRunID)
	prod, published := target.SpecFor("prod")
	if !known || run.Environment == "prod" {
		if !published {
			return spec.AgentSpec{}, "", fmt.Errorf("target agent %q has no version in prod, so agents in prod can't call it. Promote a version of it to prod first", req.TargetAgentID)
		}
		return prod, "prod", nil
	}
	parent, found := s.Store.GetAgent(req.ParentAgentID)
	if published && found && run.Version > 0 && run.Version == parent.Environments["prod"] {
		return prod, run.Environment, nil
	}
	return target.ActiveSpec(), run.Environment, nil
}

// prodWarnings says which of the agents that sp may call are archived or have no prod version.
// In prod, calls to those fail.
func (s *Server) prodWarnings(sp spec.AgentSpec) []string {
	var out []string
	if err := s.checkSandboxEnvironment(sp); errors.Is(err, errEnvironmentRefused) {
		out = append(out, err.Error()+". Every run in prod fails until it exists, or the agent uses another one.")
	}
	if err := s.checkRepositories(runTenant(sp), sp.Runtime.Repositories); errors.Is(err, errRepositoriesRefused) {
		out = append(out, err.Error()+". Every run in prod fails until the workspace's Git access allows it.")
	}
	seen := map[string]bool{}
	for _, id := range sp.Tools.BuiltIn.DelegateAgents {
		id = strings.TrimSpace(id)
		rec, ok := s.Store.GetAgent(id)
		if !ok || seen[id] || agentTenant(rec) != runTenant(sp) {
			continue
		}
		seen[id] = true
		if rec.Archived {
			out = append(out, fmt.Sprintf("%s (%s) is archived, so this agent can't call it. Restore it, or remove it from this agent.", rec.ActiveSpec().Metadata.Name, rec.ID))
		} else if _, published := rec.SpecFor("prod"); !published {
			out = append(out, fmt.Sprintf("%s (%s) has no version in prod, so this agent can't call it there. Promote a version of it to prod too.", rec.ActiveSpec().Metadata.Name, rec.ID))
		}
	}
	return out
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

	childSpec, childEnv, err := s.delegateSpec(req, targetRec)
	if err != nil {
		return mcpproxy.DelegationResult{}, err
	}

	repos, err := s.helperRepositories(req.ParentRunID, childSpec)
	if err != nil {
		return mcpproxy.DelegationResult{}, err
	}
	childThread, err := s.Store.CreateUserThread(targetRec.ID, store.EndUser{AccountID: req.AccountID, ID: req.EndUserID}, true, repos...)
	if err != nil {
		return mcpproxy.DelegationResult{}, fmt.Errorf("create delegated thread: %w", err)
	}

	childChain := append(append([]string(nil), chain...), targetRec.ID)
	s.delegationChains.Store(childThread.ID, childChain)
	defer s.delegationChains.Delete(childThread.ID)

	evCh, unsub := s.Broker.Subscribe(childThread.ID)
	defer unsub()

	childCtx, cancel := context.WithTimeout(ctx, s.helperTimeout(childSpec))
	defer cancel()

	childRun := s.launchRunCtx(withEnvironment(withParentRun(childCtx, req.ParentRunID), childEnv), childThread.ID, childSpec, req.Prompt, "", false)
	forget := s.noteChild(req.ParentRunID, childRun.ID)
	defer forget()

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
			case protocol.EventRunCancelled:
				return mcpproxy.DelegationResult{}, fmt.Errorf("delegated agent %q was stopped before it finished", req.TargetAgentID)
			}
		}
	}
}

// helperTimeout is how long an agent waits for one it handed work to: two minutes, or the
// helper's own time limit if that is longer, so that a helper whose tool calls wait for a
// person's approval can be given the time. The agent that waits is still bound by its own.
func (s *Server) helperTimeout(helper spec.AgentSpec) time.Duration {
	wait := s.HelperTimeout
	if wait <= 0 {
		wait = 2 * time.Minute
	}
	return min(max(wait, time.Duration(helper.Policies.Budgets.SandboxTimeoutSec)*time.Second), maxCustomerTurn)
}
