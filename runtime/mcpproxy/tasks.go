package mcpproxy

import (
	"context"
	"fmt"
	"strings"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

const (
	StartTaskTool = "start_task"
	ListTasksTool = "list_tasks"

	// WorkCallPrefix starts the call id of every tool that the control plane answers, which tells it from an approval
	// on the way to the control plane.
	WorkCallPrefix = "wrk_"
)

// WorkBroker answers the tools of the control plane: those of the lead agent of a piece of
// work, and those that search documents. A call that is repeated
// with the same id has the same effect as one.
type WorkBroker interface {
	WorkTool(ctx context.Context, runID, callID, tool string, args map[string]any) (protocol.ActionResult, error)
}

// SetWorkBroker attaches the handler of the task tools.
func (p *Proxy) SetWorkBroker(b WorkBroker) {
	p.mu.Lock()
	p.workBroker = b
	p.mu.Unlock()
}

// taskTools are the tools of a lead agent, none for other agents.
func taskTools(agents []spec.TaskAgent) []mcpTool {
	if len(agents) == 0 {
		return nil
	}
	ids := make([]string, len(agents))
	var list strings.Builder
	for i, a := range agents {
		ids[i] = a.ID
		fmt.Fprintf(&list, "\n- %s: %s", a.ID, a.Name)
		if a.Description != "" {
			list.WriteString(". " + a.Description)
		}
	}
	return []mcpTool{
		{
			Name: StartTaskTool,
			Description: "Give a part of this work to an agent, which works on it on its own, with its own files. " +
				"Returns at once, so you can start several tasks that go on at the same time. Don't wait for them: end your turn when you have started all of them. " +
				"You get another turn with their results when all have ended. " +
				"In a Git repository, each task gets a branch of its own, the only one that its agent can push. So make one task for each pull request, and leave the branch's name to the agent. To have an agent change what it did in an earlier task, name that task in after: the new task goes on in the same thread, with the same files and branch, so the agent can push more commits to its pull request. A new task sees only the prompt, so put everything in it that the agent needs to know.\nAgents:" + list.String(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"agentId": map[string]any{"type": "string", "enum": ids, "description": "The agent that does the task"},
					"title":   map[string]any{"type": "string", "description": "A few words that say what the task is"},
					"prompt":  map[string]any{"type": "string", "description": "What the agent has to do, and how to tell that it is done"},
					"after":   map[string]any{"type": "string", "description": "Optional: the id of an ended task of the same agent to go on from, in its thread and on its branch"},
				},
				"required": []string{"agentId", "title", "prompt"},
			},
		},
		{
			Name:        ListTasksTool,
			Description: "List the tasks of this work with their status and results.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
	}
}

func (p *Proxy) callTaskTool(ctx context.Context, sc *SessionContext, tool string, args map[string]any) (map[string]any, error) {
	if len(sc.Agent.Tools.BuiltIn.TaskAgents) == 0 {
		return mcpTextResult("This run isn't the lead agent of a piece of work, so it can't start tasks", true), nil
	}
	return p.askControlPlane(ctx, sc, tool, args)
}

func (p *Proxy) askControlPlane(ctx context.Context, sc *SessionContext, tool string, args map[string]any) (map[string]any, error) {
	if p.workBroker == nil {
		return mcpTextResult(tool+" is not available here", true), nil
	}
	res, err := p.workBroker.WorkTool(ctx, sc.RunID, randomID("wrk"), tool, args)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return mcpTextResult(err.Error(), true), nil
	}
	text, _ := res.Output.(string)
	return mcpTextResult(text, res.IsError), nil
}
