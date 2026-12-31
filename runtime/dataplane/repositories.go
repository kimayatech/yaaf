package dataplane

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/gitproxy"
	"github.com/kimayatech/yaaf/spec"
)

type repositoriesKey struct{}

// WithRepositories sets the Git repositories that a run's agent works in. The caller has
// checked that the run may have them, and the branches that each names for pushes.
func WithRepositories(ctx context.Context, repos []spec.Repository) context.Context {
	return context.WithValue(ctx, repositoriesKey{}, repos)
}

func repositoriesOf(ctx context.Context) []spec.Repository {
	repos, _ := ctx.Value(repositoriesKey{}).([]spec.Repository)
	return slices.Clone(repos) // the check changes them
}

// SetRepositoryBroker sets who finds the credentials for Git hosts. Call it before the first
// run.
func (ap *AgentPlane) SetRepositoryBroker(b gitproxy.Broker) { ap.gitBroker = b }

// SupportsRepositories reports whether this plane's agents can work in Git repositories.
// They need a sandbox, as environments do.
func (ap *AgentPlane) SupportsRepositories() bool { return ap.SupportsEnvironments() }

func (ap *AgentPlane) checkRepositories(agent spec.AgentSpec, repos []spec.Repository) error {
	if len(repos) == 0 {
		return nil
	}
	if !ap.SupportsRepositories() {
		return fmt.Errorf("the agent has repositories, which need the docker, kubernetes or gke-gvisor driver. This agent plane uses %s", ap.driver.Name())
	}
	if agent.Runtime.Harness != spec.HarnessClaudeAgentSDK {
		return fmt.Errorf("the agent has repositories, which need the %s harness", spec.HarnessClaudeAgentSDK)
	}
	return ap.git.Check(repos)
}

// gitSetup lets a run's sandbox reach its repositories, until end is called.
func (ap *AgentPlane) gitSetup(t turn) (setup *protocol.GitSetup, end func()) {
	if len(t.repos) == 0 {
		return nil, func() {}
	}
	token, end := ap.git.Register(gitproxy.Run{
		ID: t.runID, Repositories: t.repos, Broker: ap.gitBroker,
		Pushed: func(repo spec.Repository, updates []gitproxy.Update) {
			for _, u := range updates {
				payload := map[string]any{"repository": repo.URL, "branch": u.Branch}
				switch {
				case u.Commit == "":
					payload["deleted"] = true
				case u.Created:
					payload["created"] = true
					fallthrough
				default:
					payload["commit"] = u.Commit
				}
				t.onEvent(t.event(protocol.EventRepositoryPushed, payload))
			}
		},
		Refused: func(repo spec.Repository, reason string) {
			t.onEvent(t.event(protocol.EventPolicyBlocked, map[string]any{
				"toolName": "git", "action": spec.PolicyActionBlock, "repository": repo.URL, "reason": reason,
			}))
		},
	})
	return &protocol.GitSetup{
		URL: strings.TrimSuffix(ap.mcpProxy.URL(), "/mcp") + gitproxy.Path, Token: token, Repositories: t.repos, Name: t.agent.Metadata.Name,
	}, end
}

// aboutRepositories tells the agent what it has, after its own instructions.
func aboutRepositories(system string, repos []spec.Repository) string {
	if len(repos) == 0 {
		return system
	}
	var b strings.Builder
	if system != "" {
		b.WriteString(system + "\n\n")
	}
	b.WriteString("These Git repositories are checked out in your workspace. Git is signed in to them already.\n")
	for _, r := range repos {
		fmt.Fprintf(&b, "- %s, in the folder %s. ", r.URL, r.Path)
		if len(r.Push) == 0 {
			b.WriteString("You can't push to it.\n")
		} else {
			fmt.Fprintf(&b, "You can push only to branches that match: %s. Create such a branch for your changes. Pushes to others are refused.\n", strings.Join(r.Push, ", "))
		}
	}
	return b.String()
}
