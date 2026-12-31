package mcpproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// GitHubServer is the name of the tool server that agents get for pull requests.
const GitHubServer = "github"

// gitHubTools are the tools of GitHub's server that agents get. Each takes the owner and the
// repo that it works on, which is how a call is kept to the run's repositories. None pushes,
// merges, or approves a pull request.
var gitHubTools = []string{
	"create_pull_request", "update_pull_request", "list_pull_requests", "pull_request_read",
	"add_issue_comment", "add_reply_to_pull_request_comment",
}

// GitHubRepository is a repository whose pull requests a run's agent works with.
type GitHubRepository struct {
	Repository string // its address
	Name       string // such as acme/shop
	Server     string // the address of GitHub's tool server
	// Token returns a credential for its pull requests, and when that ends.
	Token func(ctx context.Context) (string, time.Time, error)

	mu    sync.Mutex
	token string
	until time.Time
}

// credential returns a token that is good for a few minutes more.
func (r *GitHubRepository) credential(ctx context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.token != "" && time.Until(r.until) > 5*time.Minute {
		return r.token, nil
	}
	token, until, err := r.Token(ctx)
	if err == nil && token == "" {
		err = errors.New("the workspace has no Git access for it")
	}
	if err != nil {
		return "", fmt.Errorf("pull requests of %s: %w", r.Name, err)
	}
	r.token, r.until = token, until
	return token, nil
}

// gitHubServer returns the tool server for a repository, after its session with the run
// has been set up. Every repository has its own, because each can have its own credential.
func (p *Proxy) gitHubServer(sc *SessionContext, r *GitHubRepository) spec.MCPServerSpec {
	srv := spec.MCPServerSpec{Name: GitHubServer + "\x00" + r.Name, URL: r.Server}
	own := remoteKey(srv, true)
	sc.remoteMu.Lock()
	defer sc.remoteMu.Unlock()
	if sc.remotes[own] == nil {
		if sc.remotes == nil {
			sc.remotes = map[string]*Remote{}
		}
		// The address is GitHub's or the operator's, never one from an agent.
		sc.remotes[own] = &Remote{Client: p.httpClient, URL: srv.URL}
	}
	return srv
}

// gitHubRepositories returns the repositories whose pull requests the agent can work with.
// An agent that has its own server with this name uses that.
func gitHubRepositories(sc *SessionContext) []*GitHubRepository {
	if slices.ContainsFunc(sc.Agent.Tools.MCPServers, func(s spec.MCPServerSpec) bool { return s.Name == GitHubServer }) {
		return nil
	}
	return sc.GitHub
}

func (p *Proxy) listGitHubTools(ctx context.Context, sc *SessionContext) ([]mcpTool, error) {
	repos := gitHubRepositories(sc)
	if len(repos) == 0 {
		return nil, nil
	}
	token, err := repos[0].credential(ctx)
	if err != nil {
		return nil, err
	}
	all, err := p.fetchRemoteTools(ctx, sc, p.gitHubServer(sc, repos[0]), token)
	if err != nil {
		return nil, fmt.Errorf("discover GitHub's tools for pull requests: %w", err)
	}
	var tools []mcpTool
	for _, t := range all {
		if slices.Contains(gitHubTools, t.Name) {
			t.Name = GitHubServer + "__" + t.Name
			tools = append(tools, t)
		}
	}
	return tools, nil
}

func (p *Proxy) callGitHubTool(ctx context.Context, sc *SessionContext, tool string, args map[string]any) (map[string]any, error) {
	if !slices.Contains(gitHubTools, tool) {
		return mcpTextResult("Unknown tool: "+GitHubServer+"__"+tool, true), nil
	}
	owner, _ := args["owner"].(string)
	name, _ := args["repo"].(string)
	repos := gitHubRepositories(sc)
	i := slices.IndexFunc(repos, func(r *GitHubRepository) bool { return strings.EqualFold(r.Name, owner+"/"+name) })
	if i < 0 {
		names := make([]string, len(repos))
		for i, r := range repos {
			names[i] = r.Name
		}
		return mcpTextResult(fmt.Sprintf("You can't work with pull requests of %s/%s, only with those of %s.", owner, name, strings.Join(names, ", ")), true), nil
	}
	repo := repos[i]
	token, err := repo.credential(ctx)
	if err != nil {
		return mcpTextResult(err.Error(), true), nil
	}
	out, err := p.callRemoteTool(ctx, sc, p.gitHubServer(sc, repo), tool, args, token)
	if err == nil && tool == "create_pull_request" && sc.Emit != nil {
		if url := createdPullRequest(out); url != "" {
			sc.Emit(protocol.CanonicalEvent{
				RunID: sc.RunID, ThreadID: sc.ThreadID, AgentID: sc.Agent.Metadata.ID, Harness: sc.Agent.Runtime.Harness, Model: sc.Agent.Runtime.Model,
				Type: protocol.EventPullRequestOpened, Timestamp: time.Now().UTC(),
				Payload: map[string]any{"repository": repo.Repository, "url": url, "title": args["title"], "head": args["head"], "base": args["base"]},
			})
		}
	}
	return out, err
}

// createdPullRequest finds the address of a new pull request in the tool's result, which is
// JSON in a text.
func createdPullRequest(result map[string]any) string {
	if failed, _ := result["isError"].(bool); failed {
		return ""
	}
	content, _ := result["content"].([]any)
	for _, c := range content {
		block, _ := c.(map[string]any)
		text, _ := block["text"].(string)
		var made struct {
			URL     string `json:"url"`
			HTMLURL string `json:"html_url"`
		}
		if json.Unmarshal([]byte(text), &made) != nil {
			continue
		}
		for _, url := range []string{made.HTMLURL, made.URL} {
			if strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "http://") {
				return url
			}
		}
	}
	return ""
}
