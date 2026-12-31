package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/work"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// What GitHub says about the pull requests that agents opened for a piece of work: failed
// checks go back to the agent, and the work is done once all of them are merged or closed.

func pullOf(ev protocol.CanonicalEvent) work.PullRequest {
	text := func(name string) string { v, _ := ev.Payload[name].(string); return noNUL(v) }
	return work.PullRequest{URL: text("url"), Repository: text("repository"), Title: text("title")}
}

// workOpenedPull notes a pull request at once: its checks can fail before the run ends.
func (s *Server) workOpenedPull(ev protocol.CanonicalEvent) {
	run, ok := s.getRun(ev.RunID)
	if !ok || run.WorkID == "" {
		return
	}
	_, err := s.changeWork(run.WorkID, func(r *work.Record) error {
		if !r.Opened(run.WorkStep, pullOf(ev), time.Now().UTC()) {
			return enterprise.ErrUnchanged
		}
		return nil
	})
	if err != nil && !errors.Is(err, enterprise.ErrNotFound) {
		log.Printf("work %s: noting a pull request: %v; it is noted when the run ends", run.WorkID, err)
	}
}

type gitHubResult struct {
	Action     string `json:"action"`
	Before     string `json:"before"` // the commit until a synchronize
	Repository struct {
		FullName string `json:"full_name"`
		HTMLURL  string `json:"html_url"`
	} `json:"repository"`
	PullRequest struct {
		HTMLURL string `json:"html_url"`
		Merged  bool   `json:"merged"`
		Head    struct {
			SHA string `json:"sha"`
		} `json:"head"`
	} `json:"pull_request"`
	CheckSuite struct {
		ID           int64  `json:"id"`
		HeadSHA      string `json:"head_sha"`
		Conclusion   string `json:"conclusion"`
		PullRequests []struct {
			Number int64 `json:"number"`
			Head   struct {
				SHA string `json:"sha"`
			} `json:"head"`
		} `json:"pull_requests"`
	} `json:"check_suite"`
}

// workHearsGitHub passes an event on to the piece of work whose pull request it is about, and
// returns its id.
func (s *Server) workHearsGitHub(ctx context.Context, a enterprise.GitAccess, name string, body []byte) (string, error) {
	var ev gitHubResult
	if (name != "pull_request" && name != "check_suite") || json.Unmarshal(body, &ev) != nil {
		return "", nil
	}
	repository := "https://" + gitHost(a) + "/" + ev.Repository.FullName
	if ev.Repository.FullName == "" || !a.Covers(repository) {
		return "", nil
	}
	var urls []string
	var change func(r *work.Record, url string, now time.Time) bool
	failed := false
	switch {
	case name == "pull_request" && slices.Contains([]string{"closed", "reopened", "synchronize"}, ev.Action):
		urls = []string{ev.PullRequest.HTMLURL}
		change = func(r *work.Record, url string, now time.Time) bool {
			switch {
			case ev.Action == "synchronize":
				return r.PullChanged(url, ev.Before, ev.PullRequest.Head.SHA, now)
			case ev.Action == "reopened":
				return r.PullIs(url, work.PullOpen, now)
			case ev.PullRequest.Merged:
				return r.PullIs(url, work.PullMerged, now)
			}
			return r.PullIs(url, work.PullClosed, now)
		}
	case name == "check_suite" && ev.Action == "completed" && slices.Contains([]string{"failure", "timed_out", "startup_failure"}, ev.CheckSuite.Conclusion):
		failed = true
		for _, p := range ev.CheckSuite.PullRequests {
			if p.Head.SHA != "" && p.Head.SHA != ev.CheckSuite.HeadSHA {
				continue // it has a newer commit by now
			}
			urls = append(urls, fmt.Sprintf("%s/pull/%d", ev.Repository.HTMLURL, p.Number))
		}
	}
	if len(urls) == 0 {
		return "", nil
	}
	find := s.Governance.WorkAwaitingPulls
	if ev.Action == "reopened" {
		find = s.Governance.Work // it may have been done
	}
	waiting, err := find(a.TenantID)
	if err != nil {
		return "", err
	}
	for _, rec := range waiting {
		for _, url := range urls {
			p := rec.Pull(url)
			if p == nil {
				continue
			}
			if failed {
				if rec.Closed != "" || p.Heard(ev.CheckSuite.HeadSHA, ev.CheckSuite.ID) {
					return rec.ID, nil // its agent knows
				}
				report := s.failedChecks(ctx, a, repository, ev.CheckSuite.ID)
				change = func(r *work.Record, url string, now time.Time) bool {
					return r.PullFailed(url, ev.CheckSuite.HeadSHA, ev.CheckSuite.ID, report, now)
				}
			}
			_, err := s.changeWork(rec.ID, func(r *work.Record) error {
				if !change(r, url, time.Now().UTC()) {
					return enterprise.ErrUnchanged
				}
				return nil
			})
			if errors.Is(err, enterprise.ErrNotFound) {
				err = nil
			}
			return rec.ID, err
		}
	}
	return "", nil
}

const (
	maxFailedRuns = 20      // whose names the agent gets
	maxFailedLogs = 4       // and whose logs
	logTail       = 1 << 20 // of a log is searched for its last error
	maxNotes      = 10
	logPart       = 4 << 10
)

type checkRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
	DetailsURL string `json:"details_url"`
	App        struct {
		Slug string `json:"slug"`
	} `json:"app"`
	Output struct {
		Title       string `json:"title"`
		Summary     string `json:"summary"`
		Annotations int    `json:"annotations_count"`
	} `json:"output"`
}

// failedChecks describes the failed runs of a check suite, as far as the app may see them.
// GitHub waits ten seconds for an answer to the event.
func (s *Server) failedChecks(ctx context.Context, a enterprise.GitAccess, repository string, suite int64) string {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	runs, logOf, notesOf, err := s.failedRuns(ctx, a, repository, suite)
	if err != nil {
		log.Printf("git access %s: reading failed checks: %v", a.ID, err)
	}
	if len(runs) == 0 {
		return "yaaf couldn't read which checks failed. Look at the pull request."
	}
	var b strings.Builder
	for i, run := range runs {
		if i == maxFailedRuns {
			fmt.Fprintf(&b, "and %d more\n", len(runs)-i)
			break
		}
		fmt.Fprintf(&b, "## %s\n%s: %s\n", truncate(run.Name, 200), run.Conclusion, run.DetailsURL)
		if text := strings.TrimSpace(run.Output.Title + "\n" + run.Output.Summary); text != "" {
			b.WriteString(truncate(text, 2000) + "\n")
		}
		text := ""
		if i < maxFailedLogs && run.App.Slug == "github-actions" {
			if text = logOf(run.ID); text != "" {
				b.WriteString("The end of its log:\n" + text + "\n")
			}
		}
		if i < maxFailedLogs && text == "" && run.Output.Annotations > 0 {
			b.WriteString(notesOf(run.ID)) // such as why GitHub didn't start it
		}
		b.WriteString("\n")
	}
	return noNUL(strings.TrimSpace(b.String()))
}

func (s *Server) failedRuns(ctx context.Context, a enterprise.GitAccess, repository string, suite int64) (failed []checkRun, logOf, notesOf func(id int64) string, err error) {
	key, ok, err := s.Vault.GetWorkspaceSecretStrict(ctx, gitAccessSecretName(a.TenantID, a.ID))
	if err != nil || !ok {
		return nil, nil, nil, fmt.Errorf("its credential: found %v, %v", ok, err)
	}
	logs := false
	token, err := s.installationToken(ctx, a, key, repository, func(granted map[string]string) (map[string]string, string) {
		ask := map[string]string{"checks": "read"}
		if logs = granted["actions"] != ""; logs {
			ask["actions"] = "read"
		}
		return ask, "Checks (read)"
	})
	if err != nil {
		return nil, nil, nil, err
	}
	host, name, err := spec.ParseRepositoryURL(repository)
	if err != nil {
		return nil, nil, nil, err
	}
	api := s.GitHubAPI(host) + "/repos/" + name
	var out struct {
		Runs []checkRun `json:"check_runs"`
	}
	status, msg, err := s.callGitHub(ctx, http.MethodGet, fmt.Sprintf("%s/check-suites/%d/check-runs?per_page=100", api, suite), token.Token, nil, &out)
	if err == nil && status != http.StatusOK {
		err = fmt.Errorf("GitHub answered %d: %s", status, msg)
	}
	if err != nil {
		return nil, nil, nil, err
	}
	for _, r := range out.Runs {
		if slices.Contains([]string{"failure", "timed_out", "startup_failure"}, r.Conclusion) {
			failed = append(failed, r)
		}
	}
	return failed, func(id int64) string {
			if !logs {
				return ""
			}
			text, err := s.gitHubLog(ctx, fmt.Sprintf("%s/actions/jobs/%d/logs", api, id), token.Token)
			if err != nil {
				log.Printf("git access %s: reading a log: %v", a.ID, err)
			}
			return text
		}, func(id int64) string {
			var notes []struct {
				Path    string `json:"path"`
				Line    int    `json:"start_line"`
				Message string `json:"message"`
			}
			status, msg, err := s.callGitHub(ctx, http.MethodGet, fmt.Sprintf("%s/check-runs/%d/annotations?per_page=%d", api, id, maxNotes), token.Token, nil, &notes)
			if err != nil || status != http.StatusOK {
				log.Printf("git access %s: reading a check's annotations: %d %s %v", a.ID, status, msg, err)
				return ""
			}
			var b strings.Builder
			for _, n := range notes {
				fmt.Fprintf(&b, "%s:%d: %s\n", truncate(n.Path, 300), n.Line, truncate(n.Message, 500))
			}
			return b.String()
		}, nil
}

var logTime = regexp.MustCompile(`(?m)^\x{feff}?\d{4}-\d\d-\d\dT[\d:.]+Z `)

// gitHubLog reads the part of a job's log that ends with its last error.
func (s *Server) gitHubLog(ctx context.Context, address, token string) (string, error) {
	get := func(address, token string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return nil, withoutURL(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("User-Agent", "yaaf")
		resp, err := s.probeClient(false).Do(req)
		return resp, withoutURL(err)
	}
	resp, err := get(address, token)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusFound {
		// The log is in a storage service, at an address that is signed already.
		to, err := resp.Location()
		if err != nil {
			return "", err
		}
		stored, err := get(to.String(), "")
		if err != nil {
			return "", err
		}
		defer stored.Body.Close()
		resp = stored
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GitHub answered %d", resp.StatusCode)
	}
	raw, err := readTail(resp.Body, logTail)
	if err != nil {
		return "", err
	}
	return lastError(string(raw)), nil
}

// readTail reads r to its end and returns the last n bytes.
func readTail(r io.Reader, n int) ([]byte, error) {
	var tail []byte
	part := make([]byte, 64<<10)
	for {
		got, err := r.Read(part)
		if tail = append(tail, part[:got]...); len(tail) > 2*n {
			tail = append(tail[:0], tail[len(tail)-n:]...)
		}
		if errors.Is(err, io.EOF) {
			return tail[max(0, len(tail)-n):], nil
		} else if err != nil {
			return nil, err
		}
	}
}

func lastError(text string) string {
	if i := strings.LastIndex(text, "##[error]"); i >= 0 { // what follows is only the job's clean-up
		if end := strings.IndexByte(text[i:], '\n'); end >= 0 {
			text = text[:i+end]
		}
	}
	text = text[max(0, len(text)-3*logPart):]
	text = logTime.ReplaceAllString(text, "")
	text = text[max(0, len(text)-logPart):]
	return strings.TrimSpace(strings.ToValidUTF8(text, ""))
}
