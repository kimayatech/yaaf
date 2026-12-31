package mcpproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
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
		return "", fmt.Errorf("%w of %s: %w", errNoToken, r.Name, err)
	}
	r.token, r.until = token, until
	return token, nil
}

var errNoToken = errors.New("no credential for the pull requests")

// errTokenRefused is GitHub's 401. The request didn't run.
var errTokenRefused = errors.New("GitHub refused the workspace's credential")

type refuseUnauthorized struct{ next http.RoundTripper }

func (t refuseUnauthorized) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		resp.Body.Close()
		return nil, errTokenRefused
	}
	return resp, err
}

// withGitHub calls do with a repository's tool server and token, and once more with a new
// token if GitHub refuses the first. It can have been replaced during the run.
func (p *Proxy) withGitHub(ctx context.Context, sc *SessionContext, r *GitHubRepository, do func(srv spec.MCPServerSpec, token string) error) error {
	srv := p.gitHubServer(sc, r)
	for again := false; ; again = true {
		token, err := r.credential(ctx)
		if err != nil {
			return err
		}
		if err = do(srv, token); again || !errors.Is(err, errTokenRefused) {
			return err
		}
		r.mu.Lock()
		if r.token == token {
			r.token = ""
		}
		r.mu.Unlock()
	}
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
		client := *p.httpClient
		if client.Transport == nil {
			client.Transport = http.DefaultTransport
		}
		client.Transport = refuseUnauthorized{client.Transport}
		sc.remotes[own] = &Remote{Client: &client, URL: srv.URL}
	}
	return srv
}

// gitHubRepositories returns the repositories whose pull requests the agent can work with.
// An agent that has its own server with this name uses that.
func gitHubRepositories(sc *SessionContext) []*GitHubRepository {
	if HasOwnGitHub(sc.Agent) {
		return nil
	}
	return sc.GitHub
}

// HasOwnGitHub says that an agent has a tool server of its own by the name of GitHub's.
func HasOwnGitHub(agent spec.AgentSpec) bool {
	return slices.ContainsFunc(agent.Tools.MCPServers, func(s spec.MCPServerSpec) bool { return s.Name == GitHubServer })
}

// listGitHubTools asks for one repository after another until one works. An agent whose
// credentials don't work for pull requests keeps its other tools.
func (p *Proxy) listGitHubTools(ctx context.Context, sc *SessionContext) (tools []mcpTool) {
	away := map[string]bool{} // servers that can't be reached
	for _, r := range gitHubRepositories(sc) {
		if away[r.Server] {
			continue
		}
		var all []mcpTool
		err := p.withGitHub(ctx, sc, r, func(srv spec.MCPServerSpec, token string) (err error) {
			all, err = p.fetchRemoteTools(ctx, sc, srv, token)
			return err
		})
		if err != nil {
			log.Printf("run %s: GitHub's tools for pull requests of %s: %v", sc.RunID, r.Repository, err)
			var unreached *url.Error
			away[r.Server] = errors.As(err, &unreached) && !errors.Is(err, errTokenRefused) && !errors.Is(err, errNoToken)
			continue
		}
		for _, t := range all {
			if slices.Contains(gitHubTools, t.Name) {
				t.Name = GitHubServer + "__" + t.Name
				tools = append(tools, t)
			}
		}
		return tools
	}
	return nil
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
	var out map[string]any
	err := p.withGitHub(ctx, sc, repo, func(srv spec.MCPServerSpec, token string) (err error) {
		out, err = p.callRemoteTool(ctx, sc, srv, tool, args, token)
		return err
	})
	if errors.Is(err, errNoToken) || errors.Is(err, errTokenRefused) {
		return mcpTextResult(err.Error(), true), nil
	}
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
