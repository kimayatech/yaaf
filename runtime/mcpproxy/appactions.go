package mcpproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// ActionCallPrefix starts the call id of every app action, which tells its answer from
// an approval.
const ActionCallPrefix = "act_"

// maxActionOutput bounds the answer of an app action that reaches the model.
const maxActionOutput = 256 << 10

func appActionTools(a spec.AgentSpec) []mcpTool {
	var tools []mcpTool
	for _, act := range a.Tools.AppActions {
		schema := act.InputSchema
		if len(schema) == 0 {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		tools = append(tools, mcpTool{
			Name:        spec.AppServerName + "__" + act.Name,
			Description: act.Description,
			InputSchema: schema,
		})
	}
	return tools
}

func appAction(a spec.AgentSpec, name string) (spec.AppActionSpec, bool) {
	for _, act := range a.Tools.AppActions {
		if act.Name == name {
			return act, true
		}
	}
	return spec.AppActionSpec{}, false
}

// callAppAction asks the app to run one of its actions. Tool rules were checked before.
func (p *Proxy) callAppAction(ctx context.Context, sc *SessionContext, act spec.AppActionSpec, args map[string]any) (map[string]any, error) {
	broker, ok := p.approvalBroker.(ActionBroker)
	if !ok {
		return mcpTextResult("App actions are not available on this agent plane", true), nil
	}
	timeout := act.TimeoutSec
	if timeout <= 0 {
		timeout = spec.DefaultAppActionTimeoutSec
	}
	callID := randomID("act")
	toolName := spec.AppServerName + ":" + act.Name
	emit := func(typ string, payload map[string]any) {
		if sc.Emit == nil {
			return
		}
		payload["callId"], payload["toolName"], payload["name"] = callID, toolName, act.Name
		sc.Emit(protocol.CanonicalEvent{
			RunID:     sc.RunID,
			ThreadID:  sc.ThreadID,
			AgentID:   sc.Agent.Metadata.ID,
			Harness:   sc.Agent.Runtime.Harness,
			Model:     sc.Agent.Runtime.Model,
			Type:      typ,
			Timestamp: time.Now().UTC(),
			Payload:   payload,
		})
	}
	emit(protocol.EventActionRequired, map[string]any{"args": args, "timeoutSec": timeout})

	wctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	over := sc.waiting()
	res, err := broker.RequestAction(wctx, sc.RunID, callID, toolName, args)
	over()
	if err != nil {
		if ctx.Err() != nil {
			// The run or its worker is gone. The app must not go on offering the action.
			emit(protocol.EventActionResolved, map[string]any{"isError": true, "reason": "the agent stopped waiting"})
			return nil, ctx.Err()
		}
		reason := "the app could not be reached"
		if errors.Is(wctx.Err(), context.DeadlineExceeded) {
			reason = fmt.Sprintf("the app didn't answer within %d seconds", timeout)
		}
		emit(protocol.EventActionResolved, map[string]any{"isError": true, "reason": reason})
		// The app may still have done it.
		return mcpTextResult(fmt.Sprintf("No result from %s: %s. It is not known whether the action happened.", toolName, reason), true), nil
	}
	text, ok := res.Output.(string)
	if !ok {
		if res.Output == nil {
			text = "Done."
		} else if b, err := json.Marshal(res.Output); err == nil {
			text = string(b)
		}
	}
	if len(text) > maxActionOutput {
		text, res.IsError = fmt.Sprintf("The result of %s is too large (%d bytes; the limit is %d)", toolName, len(text), maxActionOutput), true
	}
	emit(protocol.EventActionResolved, map[string]any{"isError": res.IsError})
	return mcpTextResult(text, res.IsError), nil
}
