package fleetclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/runtime/gitproxy"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/runtime/version"
	"github.com/kimayatech/yaaf/spec"
)

type Config struct {
	ControlPlaneURL string
	ClusterID       string
	ClusterName     string
	Region          string
	ClusterToken    string
	DataDir         string
	RepoRoot        string
	DriverMode      string
	ProviderEnv     map[string]string
	// Optional mutual TLS (mTLS) client credentials for BYOC VPC -> Control Plane tunnels.
	TLSCertPath string
	TLSKeyPath  string
	TLSCAPath   string
	TLSConfig   *tls.Config
}

type dispatchRunPayload struct {
	RunID     string         `json:"runId"`
	ThreadID  string         `json:"threadId"`
	EndUserID string         `json:"endUserId"`
	AccountID string         `json:"accountId,omitempty"`
	Agent     spec.AgentSpec `json:"agent"`
	// SandboxEnvironment is the machine that the agent works in, if it has one.
	SandboxEnvironment *spec.SandboxEnvironment `json:"sandboxEnvironment,omitempty"`
	// Repositories are what the agent works in, with the branches that it may push.
	Repositories []spec.Repository        `json:"repositories,omitempty"`
	Prompt       string                   `json:"prompt"`
	Handoff      *protocol.HandoffContext `json:"handoff,omitempty"`
	// Cancel is set on the cancel_run event, which ends the run with this id.
	Cancel bool `json:"cancel,omitempty"`
	// Message is set on the run_message event: something the user says to a run under way.
	Message *protocol.UserMessage `json:"message,omitempty"`
	// Resume says that the run was begun before, and Earlier what its user sent it since.
	Resume  bool                   `json:"resume,omitempty"`
	Earlier []protocol.UserMessage `json:"earlier,omitempty"`
}

// Client runs an Apache 2.0 standalone BYOC Agent Plane that connects OUTBOUND-ONLY
// to a remote Control Plane Fleet Manager (zero inbound ports required).
type Client struct {
	id         string // of this process
	cfg        Config
	dp         *dataplane.AgentPlane
	httpClient *http.Client
	streamHTTP *http.Client

	mu    sync.Mutex
	turns sync.WaitGroup                // that are running
	runs  map[string]time.Time          // runs received, by when, to run each only once
	live  map[string]context.CancelFunc // runs under way -> ends them
	long  map[string]bool               // those of them that are long-running
	ended map[string]endedRun           // long-running runs that ended here
}

// endedRun is what the control plane was told of a run's end. An instance that took the
// answer can stop before it writes it down, and the next one asks for the run again.
type endedRun struct {
	report map[string]any
	at     time.Time
}

func New(cfg Config) (*Client, error) {
	cfg.ControlPlaneURL = strings.TrimRight(cfg.ControlPlaneURL, "/")
	if cfg.ClusterID == "" {
		cfg.ClusterID = "byoc-default"
	}
	if cfg.ClusterName == "" {
		cfg.ClusterName = cfg.ClusterID
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	tlsCfg := cfg.TLSConfig
	if tlsCfg == nil && (cfg.TLSCertPath != "" || cfg.TLSCAPath != "") {
		tlsCfg = &tls.Config{MinVersion: tls.VersionTLS13}
		if cfg.TLSCertPath != "" && cfg.TLSKeyPath != "" {
			cert, err := tls.LoadX509KeyPair(cfg.TLSCertPath, cfg.TLSKeyPath)
			if err != nil {
				return nil, fmt.Errorf("load client mTLS cert: %w", err)
			}
			tlsCfg.Certificates = []tls.Certificate{cert}
		}
		if cfg.TLSCAPath != "" {
			caBytes, err := os.ReadFile(cfg.TLSCAPath)
			if err != nil {
				return nil, fmt.Errorf("read CA cert: %w", err)
			}
			pool := x509.NewCertPool()
			pool.AppendCertsFromPEM(caBytes)
			tlsCfg.RootCAs = pool
		}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if tlsCfg != nil {
		transport.TLSClientConfig = tlsCfg
	}

	id := make([]byte, 8)
	_, _ = rand.Read(id)
	c := &Client{
		id:         hex.EncodeToString(id),
		cfg:        cfg,
		runs:       map[string]time.Time{},
		live:       map[string]context.CancelFunc{},
		long:       map[string]bool{},
		ended:      map[string]endedRun{},
		httpClient: &http.Client{Timeout: 30 * time.Second, Transport: transport},
		streamHTTP: &http.Client{Timeout: 0, Transport: transport}, // long-lived SSE & HITL/OAuth waits
	}

	dp, err := dataplane.New(dataplane.Config{
		DataDir:        cfg.DataDir,
		RepoRoot:       cfg.RepoRoot,
		DriverMode:     cfg.DriverMode,
		ProviderEnv:    cfg.ProviderEnv,
		MemoryStore:    c,
		AuthBroker:     c,
		ApprovalBroker: c,

		RepositoryBroker: c,
	})
	if err != nil {
		return nil, err
	}
	c.dp = dp
	return c, nil
}

// Close waits until the turns that Run started have ended, or ctx has. Cancel Run's context
// first: that stops them, and their sandboxes save the threads' files here.
func (c *Client) Close(ctx context.Context) error {
	c.dp.StopSetups()
	ended := make(chan struct{})
	go func() {
		c.turns.Wait()
		close(ended)
	}()
	select {
	case <-ended:
	case <-ctx.Done():
		log.Print("closing before all turns have ended: files that they changed can be lost")
	}
	return c.dp.Close(context.WithoutCancel(ctx))
}

// Run connects outbound to the Control Plane Fleet stream and executes dispatched turns
// until ctx is cancelled. Signals readyCh once the initial tunnel handshake succeeds.
func (c *Client) Run(ctx context.Context, readyCh chan<- struct{}) error {
	q := url.Values{}
	q.Set("name", c.cfg.ClusterName)
	q.Set("region", c.cfg.Region)
	q.Set("driver", c.dp.DriverName())
	q.Set("version", version.Version)
	q.Set("accounts", "1")     // runs may be for a customer account's user
	q.Set("long", "1")         // long-running runs survive a restart on either side
	q.Set("environments", "1") // agents may have a sandbox environment
	q.Set("repositories", "1") // and Git repositories
	// Every harness can do all of that. The first is for control planes from before the second.
	q.Set("harnesses", "1")
	q.Set("harnessLevel", "3")
	q.Set("plane", c.id)
	if ps, known := c.dp.ReadyProviders(ctx); known {
		// Names only, never keys: Studio shows which models this cluster can run.
		q.Set("providers", strings.Join(ps, ","))
	}
	streamURL := fmt.Sprintf("%s/v1/fleet/clusters/%s/stream?%s",
		c.cfg.ControlPlaneURL, url.PathEscape(c.cfg.ClusterID), q.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)
	if err != nil {
		return err
	}
	if c.cfg.ClusterToken != "" {
		req.Header.Set("X-Yaaf-Cluster-Token", c.cfg.ClusterToken)
	}
	resp, err := c.streamHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("connect to control plane fleet: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("fleet stream rejected (%d): %s", resp.StatusCode, string(body))
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var eventName string
	signaledReady := false

	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "event: ") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
			continue
		}
		if strings.HasPrefix(line, "data: ") {
			data := strings.TrimPrefix(line, "data: ")
			if eventName == "connected" && !signaledReady && readyCh != nil {
				signaledReady = true
				close(readyCh)
			}
			if eventName == "dispatch_run" {
				var cmd dispatchRunPayload
				if err := json.Unmarshal([]byte(data), &cmd); err == nil && !cmd.Cancel && cmd.Message == nil && c.takes(cmd) {
					runCtx, cancel := context.WithCancel(ctx)
					c.mu.Lock()
					c.live[cmd.RunID] = cancel
					if cmd.Agent.Runtime.LongRunning {
						c.long[cmd.RunID] = true
					}
					c.mu.Unlock()
					c.turns.Go(func() { c.executeDispatchedRun(ctx, runCtx, cancel, cmd) })
				}
			}
			if eventName == "run_message" {
				var cmd dispatchRunPayload
				if err := json.Unmarshal([]byte(data), &cmd); err == nil && cmd.Message != nil {
					go func() { // the control plane sees the event, or tries again
						if err := c.dp.SendMessage(cmd.RunID, cmd.Message.ID, cmd.Message.Text); err != nil {
							log.Printf("run %s: a message from the user: %v", cmd.RunID, err)
						}
					}()
				}
			}
			if eventName == "cancel_run" {
				var cmd dispatchRunPayload
				if err := json.Unmarshal([]byte(data), &cmd); err == nil {
					c.endRun(cmd.RunID)
				}
			}
			eventName = ""
		}
	}
	return sc.Err()
}

// takes reports whether a dispatched run has to be started. A long-running one is sent
// again on every new connection, and goes on here if it isn't under way.
func (c *Client) takes(cmd dispatchRunPayload) bool {
	if !cmd.Agent.Runtime.LongRunning {
		return c.firstTime(cmd.RunID)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, e := range c.ended {
		if time.Since(e.at) > longRetryFor {
			delete(c.ended, id)
		}
	}
	if e, ok := c.ended[cmd.RunID]; ok {
		go func() {
			if err := c.postRun(context.Background(), cmd.RunID, "done", e.report); err != nil {
				log.Printf("run %s: reporting its end again: %v", cmd.RunID, err)
			}
		}()
		return false
	}
	return c.live[cmd.RunID] == nil
}

// patience is how long the control plane may be away until a request about a run fails.
// Meanwhile the run's agent waits.
func (c *Client) patience(long bool) time.Duration {
	if long {
		return longRetryFor
	}
	return retryFor
}

func (c *Client) isLong(runID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.long[runID]
}

// sharedPatience is patience for requests that don't say which run they are for.
func (c *Client) sharedPatience() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.long) > 0 {
		return max(retryFor, sharedRetryFor)
	}
	return retryFor
}

// firstTime reports whether a run is new. The control plane sends one again when it can't
// tell whether it arrived.
func (c *Client) firstTime(runID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, at := range c.runs {
		if time.Since(at) > time.Hour {
			delete(c.runs, id)
		}
	}
	if _, seen := c.runs[runID]; seen {
		return false
	}
	c.runs[runID] = time.Now()
	return true
}

// endRun stops a run that the control plane has ended.
func (c *Client) endRun(runID string) {
	c.mu.Lock()
	end := c.live[runID]
	c.mu.Unlock()
	if end != nil {
		log.Printf("run %s: the control plane has ended it; stopping", runID)
		end()
	}
}

func (c *Client) executeDispatchedRun(ctx, runCtx context.Context, cancel context.CancelFunc, cmd dispatchRunPayload) {
	defer cancel()
	defer func() {
		c.mu.Lock()
		delete(c.live, cmd.RunID)
		delete(c.long, cmd.RunID)
		c.mu.Unlock()
	}()
	// When this agent plane shuts down, what a long-running run did last is still reported.
	posting, stopPosting := context.WithCancel(context.WithoutCancel(runCtx))
	defer stopPosting()
	defer context.AfterFunc(runCtx, func() {
		if ctx.Err() != nil && cmd.Agent.Runtime.LongRunning {
			time.AfterFunc(5*time.Second, stopPosting)
			return
		}
		stopPosting()
	})()
	var unsent atomic.Bool
	var failure, final atomic.Value // what the worker said when it failed, or completed
	turnCtx := dataplane.WithAccount(runCtx, cmd.AccountID)
	if cmd.SandboxEnvironment != nil {
		turnCtx = dataplane.WithSandboxEnvironment(turnCtx, cmd.SandboxEnvironment)
	}
	if len(cmd.Repositories) > 0 {
		turnCtx = dataplane.WithRepositories(turnCtx, cmd.Repositories)
	}
	if cmd.Resume {
		turnCtx = dataplane.WithEarlier(turnCtx, cmd.Earlier)
	}
	err := c.dp.RunTurn(
		turnCtx,
		cmd.RunID,
		cmd.ThreadID,
		cmd.EndUserID,
		cmd.Agent,
		cmd.Prompt,
		cmd.Handoff,
		func(ev protocol.CanonicalEvent) {
			if msg, _ := ev.Payload["error"].(string); ev.Type == protocol.EventRunFailed && msg != "" {
				failure.CompareAndSwap(nil, msg)
			}
			if text, _ := ev.Payload["finalText"].(string); ev.Type == protocol.EventRunCompleted {
				final.Store(text)
			}
			if posting.Err() != nil {
				unsent.Store(true)
				return
			}
			err := c.postRun(posting, cmd.RunID, "events", ev)
			var refused *statusError
			if errors.As(err, &refused) && refused.code == http.StatusGone {
				log.Printf("run %s: the control plane has ended it; stopping", cmd.RunID)
				cancel()
			} else if err != nil {
				unsent.Store(true)
				if runCtx.Err() == nil {
					log.Printf("run %s: an event was lost: %v", cmd.RunID, err)
				}
			}
		},
	)
	if ctx.Err() != nil && cmd.Agent.Runtime.LongRunning && (err != nil || unsent.Load()) {
		return // the run goes on when this agent plane is back
	}
	donePayload := map[string]any{}
	if err != nil {
		donePayload["error"] = err.Error()
	}
	if msg, ok := failure.Load().(string); ok && cmd.Agent.Runtime.LongRunning {
		donePayload["error"] = msg // the instance that heard it may be gone
	}
	err = c.postRun(context.Background(), cmd.RunID, "done", donePayload)
	if err != nil && runCtx.Err() == nil {
		log.Printf("run %s: reporting its end: %v", cmd.RunID, err)
	}
	if err == nil && cmd.Agent.Runtime.LongRunning {
		if text, ok := final.Load().(string); ok {
			donePayload["finalText"] = text // its event went to the same instance
		}
		c.mu.Lock()
		c.ended[cmd.RunID] = endedRun{donePayload, time.Now()}
		c.mu.Unlock()
	}
}

// postRun reports something about a run, more than once if necessary.
func (c *Client) postRun(ctx context.Context, runID, what string, payload any) error {
	id := make([]byte, 12)
	_, _ = rand.Read(id)
	header := http.Header{"X-Yaaf-Event-Id": {hex.EncodeToString(id)}}
	long := c.isLong(runID)
	again := temporary
	if long {
		again = worthRepeating
	}
	return c.retryWithin(ctx, c.patience(long), again, func() error {
		return c.post(ctx, fmt.Sprintf("/v1/fleet/runs/%s/%s", runID, what), header, payload, nil)
	})
}

// statusError is an answer other than 2xx.
type statusError struct {
	path string
	code int
	body string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("POST %s failed (%d): %s", e.path, e.code, e.body)
}

// retryFor is how long a request is repeated while the control plane, or the instance of
// it that got the request, can't be reached.
var retryFor = 30 * time.Second

// temporary reports whether another try may work, perhaps on another instance.
func temporary(err error) bool {
	var refused *statusError
	if !errors.As(err, &refused) {
		return err != nil // no answer
	}
	return refused.code == http.StatusBadGateway || refused.code == http.StatusServiceUnavailable || refused.code == http.StatusGatewayTimeout
}

var (
	// longRetryFor is retryFor for long-running runs.
	longRetryFor = 24 * time.Hour
	// sharedRetryFor is retryFor for memory and tokens while a long-running run is under
	// way. It is short because the request may be another run's.
	sharedRetryFor = 5 * time.Minute
	// refusedRetryFor is how long they repeat a request that was answered with an error
	// that may pass, such as a token that the server can't check just now.
	refusedRetryFor = 15 * time.Minute
)

// unsettled reports an answer that says nothing about the request itself.
func unsettled(err error) bool {
	var refused *statusError
	if temporary(err) || !errors.As(err, &refused) {
		return temporary(err)
	}
	return refused.code == http.StatusUnauthorized || refused.code == http.StatusTooManyRequests
}

// worthRepeating is temporary for what a long-running run did. Losing that is worse than
// asking in vain.
func worthRepeating(err error) bool {
	var refused *statusError
	if temporary(err) || !errors.As(err, &refused) {
		return temporary(err)
	}
	switch refused.code {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusGone, http.StatusRequestEntityTooLarge:
		return false
	}
	return true
}

// retry repeats a request for as long as the runs under way can wait.
func (c *Client) retry(ctx context.Context, long bool, try func() error) error {
	again := temporary
	if long {
		again = unsettled
	}
	return c.retryWithin(ctx, c.patience(long), again, try)
}

func (c *Client) retryWithin(ctx context.Context, patience time.Duration, again func(error) bool, try func() error) error {
	wait := 200 * time.Millisecond
	failing := time.Now()
	var refused time.Time // since when it is answered, but refused
	for {
		started := time.Now()
		err := try()
		if err == nil || ctx.Err() != nil || !again(err) {
			return err
		}
		if temporary(err) {
			refused = time.Time{}
		} else if refused.IsZero() {
			refused = time.Now()
		} else if time.Since(refused) > refusedRetryFor {
			return err
		}
		if time.Since(started) > patience {
			// It waited for a person when the connection broke: start counting now.
			failing, wait = time.Now(), 200*time.Millisecond
		}
		if time.Since(failing) > patience {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
		wait = min(2*wait, 3*time.Second)
	}
}

// --- Remote mcpproxy.MemoryStore, AuthBroker, ApprovalBroker via Outbound HTTP ---

func (c *Client) PutMemory(entry mcpproxy.MemoryEntry) error {
	return c.postJSON(context.Background(), "/v1/fleet/broker/memory/put", entry, nil)
}

func (c *Client) SearchMemory(scope, query string) ([]mcpproxy.MemoryEntry, error) {
	var out struct {
		Entries []mcpproxy.MemoryEntry `json:"entries"`
	}
	err := c.postJSON(context.Background(), "/v1/fleet/broker/memory/search", map[string]any{
		"scope": scope, "query": query,
	}, &out)
	return out.Entries, err
}

// RepositoryCredential implements gitproxy.Broker.
func (c *Client) RepositoryCredential(ctx context.Context, runID, url string, _ bool) (gitproxy.Credential, error) {
	return c.repositoryCredential(ctx, map[string]any{"runId": runID, "url": url})
}

// PullRequestCredential implements gitproxy.Broker.
func (c *Client) PullRequestCredential(ctx context.Context, runID, url string) (gitproxy.Credential, error) {
	return c.repositoryCredential(ctx, map[string]any{"runId": runID, "url": url, "pullRequests": true})
}

func (c *Client) repositoryCredential(ctx context.Context, ask map[string]any) (gitproxy.Credential, error) {
	var out gitproxy.Credential
	err := c.postJSON(ctx, "/v1/fleet/broker/repository/credential", ask, &out)
	var refused *statusError
	if errors.As(err, &refused) && (refused.code == http.StatusUnprocessableEntity || refused.code == http.StatusServiceUnavailable) {
		err = errors.New(strings.TrimSpace(refused.body)) // the agent gets to read it
	}
	return out, err
}

func (c *Client) GetAccessToken(ctx context.Context, endUserID, provider string) (string, bool, error) {
	var out struct {
		Token string `json:"token"`
		Found bool   `json:"found"`
	}
	err := c.postJSON(ctx, "/v1/fleet/broker/auth/token", map[string]any{
		"endUserId": endUserID, "provider": provider,
	}, &out)
	return out.Token, out.Found, err
}

func (c *Client) BeginConnectAuth(ctx context.Context, runID, endUserID, provider string, scopes []string) (string, <-chan struct{}, error) {
	var resp *http.Response
	err := c.retry(ctx, c.isLong(runID), func() (err error) {
		resp, err = c.send(ctx, c.streamHTTP, "/v1/fleet/broker/auth/begin", nil, map[string]any{
			"runId": runID, "endUserId": endUserID, "provider": provider, "scopes": scopes,
		})
		return err
	})
	if err != nil {
		return "", nil, err
	}

	br := bufio.NewReader(resp.Body)
	firstLine, err := br.ReadBytes('\n')
	if err != nil {
		resp.Body.Close()
		return "", nil, err
	}
	var first struct {
		ConnectURL string `json:"connectUrl"`
	}
	if err := json.Unmarshal(firstLine, &first); err != nil {
		resp.Body.Close()
		return "", nil, err
	}

	waitCh := make(chan struct{})
	go func() {
		defer close(waitCh)
		_, err := br.ReadBytes('\n')
		resp.Body.Close()
		if err != nil {
			c.awaitConnection(ctx, endUserID, provider)
		}
	}()
	return first.ConnectURL, waitCh, nil
}

// connectionPoll is how often awaitConnection asks.
var connectionPoll = 2 * time.Second

// awaitConnection waits for the user to finish signing in after the request that waited
// for it broke, for example because its control-plane instance stopped.
func (c *Client) awaitConnection(ctx context.Context, endUserID, provider string) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(connectionPoll):
		}
		_, found, err := c.GetAccessToken(ctx, endUserID, provider)
		if found || (err != nil && !temporary(err)) {
			return
		}
	}
}

func (c *Client) RequestApproval(ctx context.Context, runID, callID, toolName string, args map[string]any) (bool, string, error) {
	approved, reason, _, err := c.RequestApprovalWithEdits(ctx, runID, callID, toolName, args)
	return approved, reason, err
}

// RequestApprovalWithEdits implements mcpproxy.EditedApprovalBroker, so a
// human's edited tool arguments reach a BYOC data plane.
func (c *Client) RequestApprovalWithEdits(ctx context.Context, runID, callID, toolName string, args map[string]any) (bool, string, map[string]any, error) {
	out, err := c.askControlPlane(ctx, runID, callID, toolName, args)
	if err != nil {
		return false, "", nil, fmt.Errorf("approval request: %w", err)
	}
	return out.Approved, out.Reason, out.EditedArgs, nil
}

// RequestAction implements mcpproxy.ActionBroker, so an agent on a BYOC data plane can
// use the app it is embedded in.
func (c *Client) RequestAction(ctx context.Context, runID, callID, toolName string, args map[string]any) (protocol.ActionResult, error) {
	out, err := c.askControlPlane(ctx, runID, callID, toolName, args)
	if err != nil {
		return protocol.ActionResult{}, fmt.Errorf("app action: %w", err)
	}
	if out.Action == nil {
		return protocol.ActionResult{}, errors.New("app action: the control plane sent no result")
	}
	return *out.Action, nil
}

// WorkTool implements mcpproxy.WorkBroker, so a lead agent on a BYOC data plane can start
// tasks.
func (c *Client) WorkTool(ctx context.Context, runID, callID, tool string, args map[string]any) (protocol.ActionResult, error) {
	out, err := c.askControlPlane(ctx, runID, callID, tool, args)
	if err != nil {
		return protocol.ActionResult{}, fmt.Errorf("%s: %w", tool, err)
	}
	if out.Action == nil {
		return protocol.ActionResult{}, fmt.Errorf("%s: the control plane sent no result", tool)
	}
	return *out.Action, nil
}

type controlPlaneAnswer struct {
	Approved   bool                   `json:"approved"`
	Reason     string                 `json:"reason"`
	EditedArgs map[string]any         `json:"editedArgs"`
	Action     *protocol.ActionResult `json:"action"`
}

// askControlPlane waits for a person's decision or, for an app action, the app's answer.
func (c *Client) askControlPlane(ctx context.Context, runID, callID, toolName string, args map[string]any) (out controlPlaneAnswer, err error) {
	// The control plane keeps the question open for a while, so asking again after a
	// broken connection gets the answer to the same one.
	err = c.retry(ctx, c.isLong(runID), func() error {
		resp, err := c.send(ctx, c.streamHTTP, "/v1/fleet/broker/approval/request", nil, map[string]any{
			"runId": runID, "callId": callID, "toolName": toolName, "args": args,
		})
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		return json.NewDecoder(resp.Body).Decode(&out)
	})
	return out, err
}

// postJSON is for requests that can be repeated without harm.
func (c *Client) postJSON(ctx context.Context, path string, payload any, out any) error {
	return c.retryWithin(ctx, c.sharedPatience(), temporary, func() error { return c.post(ctx, path, nil, payload, out) })
}

func (c *Client) post(ctx context.Context, path string, header http.Header, payload any, out any) error {
	resp, err := c.send(ctx, c.httpClient, path, header, payload)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// send posts payload. The caller closes the body of a 2xx answer; others are errors.
func (c *Client) send(ctx context.Context, hc *http.Client, path string, header http.Header, payload any) (*http.Response, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.ControlPlaneURL+path, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Yaaf-Plane", c.id)
	req.Header.Set("X-Yaaf-Cluster", c.cfg.ClusterID)
	if c.cfg.ClusterToken != "" {
		req.Header.Set("X-Yaaf-Cluster-Token", c.cfg.ClusterToken)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		return nil, &statusError{path, resp.StatusCode, string(raw)}
	}
	return resp, nil
}
