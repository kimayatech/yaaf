package channels

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/netguard"
)

// RunStarter is provided by the Control Plane server so channels launch runs
// through the exact same canonical execution pipeline as Web/API clients.
type RunStarter interface {
	StartThreadRun(threadID, prompt string) (runID string, err error)
}

// ErrNotDeployed is returned by StartThreadRun when the agent has no
// production deployment. Channels answer the user instead of failing the
// webhook, so the platform does not retry the event.
var ErrNotDeployed = errors.New("agent is not deployed to prod")

// ErrBudgetExceeded is returned by StartThreadRun when the workspace's
// monthly budget is spent. Channels tell the user instead of failing.
var ErrBudgetExceeded = errors.New("workspace monthly budget reached")

// ErrRateLimited is returned by StartThreadRun when the end user is over the
// workspace's per-user run limits. Channels tell the user instead of failing.
var ErrRateLimited = errors.New("end-user run limit reached")

// channelReply returns the message to post to the user for a run that
// couldn't start, or "" for an unexpected error.
func channelReply(err error) string {
	switch {
	case errors.Is(err, ErrNotDeployed):
		return "This assistant isn't live yet: an admin needs to promote a version to production in yaaf Studio."
	case errors.Is(err, ErrBudgetExceeded):
		return "This assistant has reached its monthly usage budget. An admin can raise it in yaaf Studio."
	case errors.Is(err, ErrRateLimited):
		return "You've reached the limit of requests you can make for now. Please try again later."
	}
	return ""
}

type SlackConfig struct {
	SigningSecret  string `json:"signingSecret"`
	BotToken       string `json:"botToken"`
	AppToken       string `json:"appToken,omitempty"`   // xapp-... token for outbound-only Socket Mode
	SocketMode     bool   `json:"socketMode,omitempty"` // when true, connects outbound via Socket Mode WebSocket
	APIBaseURL     string `json:"apiBaseUrl,omitempty"` // defaults to https://slack.com/api
	DefaultAgentID string `json:"defaultAgentId"`
	// Routes send messages from particular Slack channels to other agents. Match is
	// a Slack channel ID (C0123ABCD, or D… for a DM).
	Routes []Route `json:"routes,omitempty"`
}

type TeamsConfig struct {
	AppID             string `json:"appId"`
	AppPassword       string `json:"appPassword,omitempty"`
	JWTVerifySecret   string `json:"jwtVerifySecret,omitempty"`   // if set, verifies Authorization: Bearer <HS256 JWT> with aud=appId
	OpenIDMetadataURL string `json:"openIdMetadataUrl,omitempty"` // Azure Bot Framework OpenID metadata URL for RS256 JWKS verification
	RequireRS256      bool   `json:"requireRs256,omitempty"`      // enforce RS256 Bot Framework JWKS verification on incoming activities
	DefaultAgentID    string `json:"defaultAgentId"`
	// Routes send messages from particular Teams channels, teams or chats to other
	// agents. Match is a channel ID (19:…@thread.tacv2), a team ID or a conversation ID.
	Routes []Route `json:"routes,omitempty"`
}

// Route links one Slack channel or Teams channel/team/chat to an agent.
type Route struct {
	Match   string `json:"match"`
	AgentID string `json:"agentId"`
	Label   string `json:"label,omitempty"`
}

// ErrNotConfigured is returned when routes are set on a channel that isn't set up.
var ErrNotConfigured = errors.New("channel is not configured")

// agentFor picks the agent for the first matching key, else the default.
func agentFor(routes []Route, def string, keys ...string) string {
	for _, k := range keys {
		if k == "" {
			continue
		}
		for _, r := range routes {
			if r.Match == k {
				return r.AgentID
			}
		}
	}
	return def
}

func cleanRoutes(in []Route) ([]Route, error) {
	out := make([]Route, 0, len(in))
	seen := map[string]bool{}
	for _, r := range in {
		r.Match = strings.TrimSpace(r.Match)
		r.AgentID = strings.TrimSpace(r.AgentID)
		r.Label = strings.TrimSpace(r.Label)
		if r.Match == "" || r.AgentID == "" {
			return nil, errors.New("each route needs a match and an agentId")
		}
		if seen[r.Match] {
			return nil, fmt.Errorf("%q is routed twice", r.Match)
		}
		seen[r.Match] = true
		out = append(out, r)
	}
	return out, nil
}

// Gateway translates Slack & Microsoft Teams events, interactive cards,
// HITL approvals, and OAuth Connect prompts into canonical yaaf threads/runs.
type Gateway struct {
	mu               sync.RWMutex
	store            store.Repository
	broker           *broker.Broker
	starter          RunStarter
	slackCfg         *SlackConfig
	teamsCfg         *TeamsConfig
	socketClient     *SlackSocketModeClient
	threadMap        map[string]string // key: "slack:<chan>:<thread_ts>" or "teams:<convId>" -> yaafThreadID
	threadChan       map[string]string // yaafThreadID -> "slack" | "teams", the reverse of threadMap
	httpClient       *http.Client
	jwksPublicClient *http.Client
	jwksPrivClient   *http.Client
	allowPrivateURLs bool

	state         StateStore // nil keeps conversations in memory only
	threadsSynced time.Time
	relays        sync.WaitGroup
	relaying      atomic.Int32

	// OnRelay, when set, is called when an outcome is about to be posted in the background.
	OnRelay func()
}

var errPrivateChannelURL = errors.New("channel metadata address is not public; private and loopback addresses are refused")

func newGuardedChannelClient(allowPrivate bool) *http.Client {
	dialer := netguard.Dialer(10*time.Second, !allowPrivate, errPrivateChannelURL)
	tr := &http.Transport{DialContext: dialer.DialContext}
	if !allowPrivate {
		tr.Proxy = nil
	}
	return &http.Client{
		Timeout:       15 * time.Second,
		Transport:     tr,
		CheckRedirect: netguard.NoRedirects,
	}
}

func NewGateway(st store.Repository, br *broker.Broker, starter RunStarter) *Gateway {
	return &Gateway{
		store:            st,
		broker:           br,
		starter:          starter,
		threadMap:        make(map[string]string),
		threadChan:       make(map[string]string),
		httpClient:       &http.Client{Timeout: 15 * time.Second},
		jwksPublicClient: newGuardedChannelClient(false),
		jwksPrivClient:   newGuardedChannelClient(true),
	}
}

// SetAllowPrivateURLs permits loopback/private OpenID metadata and JWKS URLs in local tests.
func (g *Gateway) SetAllowPrivateURLs(allow bool) {
	g.mu.Lock()
	g.allowPrivateURLs = allow
	g.mu.Unlock()
}

func (g *Gateway) jwksClient() (*http.Client, bool) {
	g.mu.RLock()
	allow := g.allowPrivateURLs
	g.mu.RUnlock()
	if allow {
		return g.jwksPrivClient, true
	}
	return g.jwksPublicClient, false
}

// ConfigureSlack sets the Slack integration. Empty secrets keep the stored ones,
// so Studio can change the agent or routes without asking for them again. Routes
// left nil keep the stored routes.
//
// When socketMode is on, the outbound Socket Mode connection is (re)started; when
// it is off, any running connection is stopped.
func (g *Gateway) ConfigureSlack(cfg SlackConfig) (SlackConfig, error) {
	out, err := g.configureSlack(cfg)
	if err != nil {
		return out, err
	}
	if out.SocketMode {
		if err := g.StartSlackSocketMode(context.Background()); err != nil {
			return out, err
		}
	} else {
		g.StopSlackSocketMode()
	}
	return out, nil
}

func (g *Gateway) configureSlack(cfg SlackConfig) (SlackConfig, error) {
	if cfg.APIBaseURL == "" {
		cfg.APIBaseURL = "https://slack.com/api"
	}
	cfg.APIBaseURL = strings.TrimRight(cfg.APIBaseURL, "/")
	g.mu.Lock()
	defer g.mu.Unlock()
	if old := g.slackCfg; old != nil {
		if cfg.SigningSecret == "" {
			cfg.SigningSecret = old.SigningSecret
		}
		if cfg.BotToken == "" {
			cfg.BotToken = old.BotToken
		}
		if cfg.AppToken == "" {
			cfg.AppToken = old.AppToken
		}
		if cfg.Routes == nil {
			cfg.Routes = old.Routes
		}
	}
	if cfg.BotToken == "" || (!cfg.SocketMode && cfg.SigningSecret == "") {
		return SlackConfig{}, errors.New("signingSecret and botToken are required")
	}
	if cfg.SocketMode && cfg.AppToken == "" {
		return SlackConfig{}, errors.New("appToken is required when socketMode is enabled")
	}
	routes, err := cleanRoutes(cfg.Routes)
	if err != nil {
		return SlackConfig{}, err
	}
	cfg.Routes = routes
	g.slackCfg = &cfg
	return cfg, nil
}

// ConfigureTeams sets the Teams integration; empty secrets and nil routes keep the stored ones.
func (g *Gateway) ConfigureTeams(cfg TeamsConfig) (TeamsConfig, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if old := g.teamsCfg; old != nil {
		if cfg.AppPassword == "" {
			cfg.AppPassword = old.AppPassword
		}
		if cfg.JWTVerifySecret == "" {
			cfg.JWTVerifySecret = old.JWTVerifySecret
		}
		if cfg.Routes == nil {
			cfg.Routes = old.Routes
		}
	}
	if strings.TrimSpace(cfg.AppID) == "" {
		return TeamsConfig{}, errors.New("appId is required")
	}
	if raw := strings.TrimSpace(cfg.OpenIDMetadataURL); raw != "" {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return TeamsConfig{}, errors.New("openIdMetadataUrl must be a valid URL")
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "https" && !(g.allowPrivateURLs && scheme == "http") {
			return TeamsConfig{}, errors.New("openIdMetadataUrl must use https://")
		}
		if !g.allowPrivateURLs {
			host := u.Hostname()
			if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
				return TeamsConfig{}, fmt.Errorf("openIdMetadataUrl: %w", errPrivateChannelURL)
			}
			if ip := net.ParseIP(host); ip != nil && !netguard.IsPublicIP(ip) {
				return TeamsConfig{}, fmt.Errorf("openIdMetadataUrl: %w", errPrivateChannelURL)
			}
		}
		cfg.OpenIDMetadataURL = raw
	}
	routes, err := cleanRoutes(cfg.Routes)
	if err != nil {
		return TeamsConfig{}, err
	}
	cfg.Routes = routes
	g.teamsCfg = &cfg
	return cfg, nil
}

// SetRoutes changes which agents answer on a configured channel ("slack" or
// "teams") without touching its credentials. An empty defaultAgentID keeps the
// current default.
func (g *Gateway) SetRoutes(channel, defaultAgentID string, routes []Route) error {
	clean, err := cleanRoutes(routes)
	if err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	switch channel {
	case "slack":
		if g.slackCfg == nil {
			return ErrNotConfigured
		}
		c := *g.slackCfg
		c.Routes = clean
		if defaultAgentID != "" {
			c.DefaultAgentID = defaultAgentID
		}
		g.slackCfg = &c
	case "teams":
		if g.teamsCfg == nil {
			return ErrNotConfigured
		}
		c := *g.teamsCfg
		c.Routes = clean
		if defaultAgentID != "" {
			c.DefaultAgentID = defaultAgentID
		}
		g.teamsCfg = &c
	default:
		return fmt.Errorf("unknown channel %q", channel)
	}
	return nil
}

// Configs returns copies of the current configs (nil when not set up), for persisting.
func (g *Gateway) Configs() (*SlackConfig, *TeamsConfig) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	var sc *SlackConfig
	var tc *TeamsConfig
	if g.slackCfg != nil {
		c := *g.slackCfg
		c.Routes = append([]Route(nil), c.Routes...)
		sc = &c
	}
	if g.teamsCfg != nil {
		c := *g.teamsCfg
		c.Routes = append([]Route(nil), c.Routes...)
		tc = &c
	}
	return sc, tc
}

// StateStore keeps which thread belongs to which conversation, across restarts and for
// every control-plane instance. enterprise.Persistence is one.
type StateStore interface {
	SaveState(kind, id string, data []byte) error
	DeleteState(kind, id string) error
	GetState(kind, id string) ([]byte, bool, error)
	ListState(kind string) (map[string][]byte, error)
}

const stateChannelThread = "channel_thread" // external key -> storedThread

type storedThread struct {
	ThreadID string `json:"threadId"`
}

// threadSyncTTL is how old the list of conversations may be that Studio shows.
const threadSyncTTL = 10 * time.Second

// AttachState makes st keep the conversations' threads. Call it before serving requests.
func (g *Gateway) AttachState(st StateStore) {
	g.mu.Lock()
	g.state = st
	g.mu.Unlock()
}

func (g *Gateway) mapThreadLocked(externalKey, threadID string) {
	g.threadMap[externalKey] = threadID
	if ch, _, ok := strings.Cut(externalKey, ":"); ok {
		g.threadChan[threadID] = ch
	}
}

func (g *Gateway) getOrCreateThread(externalKey, agentID, endUserID string) (string, error) {
	// Two messages of a new conversation may reach two instances at once.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	unlock, err := g.broker.LockThread(ctx, "channel:"+externalKey)
	if err != nil {
		return "", err
	}
	defer unlock()

	g.mu.RLock()
	tid, st := g.threadMap[externalKey], g.state
	g.mu.RUnlock()
	if st != nil {
		raw, ok, err := st.GetState(stateChannelThread, externalKey)
		if err != nil {
			return "", err
		}
		var stored storedThread
		if ok && json.Unmarshal(raw, &stored) == nil && stored.ThreadID != "" {
			tid = stored.ThreadID
		}
	}
	if tid != "" {
		if _, ok := g.store.GetThread(tid); ok {
			g.mu.Lock()
			g.mapThreadLocked(externalKey, tid)
			g.mu.Unlock()
			return tid, nil
		}
	}

	tr, err := g.store.CreateThread(agentID, endUserID)
	if err != nil {
		return "", err
	}
	if st != nil {
		b, _ := json.Marshal(storedThread{ThreadID: tr.ID})
		if err := st.SaveState(stateChannelThread, externalKey, b); err != nil {
			return "", err
		}
	}
	g.mu.Lock()
	g.mapThreadLocked(externalKey, tr.ID)
	g.mu.Unlock()
	return tr.ID, nil
}

// syncThreads picks up conversations that other instances started.
func (g *Gateway) syncThreads() {
	g.mu.Lock()
	st := g.state
	if st == nil || time.Since(g.threadsSynced) < threadSyncTTL {
		g.mu.Unlock()
		return
	}
	g.threadsSynced = time.Now()
	g.mu.Unlock()
	all, err := st.ListState(stateChannelThread)
	if err != nil {
		log.Printf("channels: list conversations: %v", err)
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for key, raw := range all {
		var stored storedThread
		if json.Unmarshal(raw, &stored) == nil && stored.ThreadID != "" {
			g.mapThreadLocked(key, stored.ThreadID)
		}
	}
}

// relay runs f, which posts a run's outcome to its conversation, in the background.
func (g *Gateway) relay(f func()) {
	g.relays.Add(1)
	g.relaying.Add(1)
	go func() {
		defer g.relays.Done()
		defer g.relaying.Add(-1)
		f()
	}()
	if g.OnRelay != nil {
		g.OnRelay()
	}
}

// Relaying reports whether an outcome is still to be posted.
func (g *Gateway) Relaying() bool { return g.relaying.Load() > 0 }

// WaitRelays waits until the outcomes of finished runs are posted, or ctx ends.
func (g *Gateway) WaitRelays(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		g.relays.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// --- Slack Events API & Block Kit Interactions ---

var slackMentionRe = regexp.MustCompile(`<@[A-Z0-9]+>\s*`)

// verifySlackSignature checks Slack's v0 request signature. With no signing
// secret (a Socket Mode-only setup) every HTTP request is refused: the public
// webhook endpoints must never be open.
func verifySlackSignature(signingSecret, timestamp, sig string, body []byte) bool {
	if signingSecret == "" {
		return false
	}
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return false
	}
	diff := time.Now().Unix() - ts
	if diff < -300 || diff > 300 {
		return false
	}
	base := fmt.Sprintf("v0:%s:%s", timestamp, string(body))
	mac := hmac.New(sha256.New, []byte(signingSecret))
	_, _ = mac.Write([]byte(base))
	expected := "v0=" + hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(expected), []byte(sig))
}

func (g *Gateway) HandleSlackEvents(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	g.mu.RLock()
	cfg := g.slackCfg
	g.mu.RUnlock()
	if cfg == nil {
		http.Error(w, "slack channel not configured", http.StatusServiceUnavailable)
		return
	}
	if !verifySlackSignature(cfg.SigningSecret, r.Header.Get("X-Slack-Request-Timestamp"), r.Header.Get("X-Slack-Signature"), raw) {
		http.Error(w, "invalid slack signature", http.StatusUnauthorized)
		return
	}

	var envelope struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
		Event     struct {
			Type     string `json:"type"`
			User     string `json:"user"`
			BotID    string `json:"bot_id"`
			Text     string `json:"text"`
			Channel  string `json:"channel"`
			TS       string `json:"ts"`
			ThreadTS string `json:"thread_ts"`
		} `json:"event"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}

	if envelope.Type == "url_verification" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"challenge": envelope.Challenge})
		return
	}

	if envelope.Type == "event_callback" && envelope.Event.BotID == "" &&
		(envelope.Event.Type == "app_mention" || envelope.Event.Type == "message") {
		threadTS := envelope.Event.ThreadTS
		if threadTS == "" {
			threadTS = envelope.Event.TS
		}
		prompt := strings.TrimSpace(slackMentionRe.ReplaceAllString(envelope.Event.Text, ""))
		if prompt != "" {
			extKey := fmt.Sprintf("slack:%s:%s", envelope.Event.Channel, threadTS)
			endUserID := "slack:" + envelope.Event.User
			agentID := agentFor(cfg.Routes, cfg.DefaultAgentID, envelope.Event.Channel)
			threadID, err := g.getOrCreateThread(extKey, agentID, endUserID)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}

			// Subscribe BEFORE starting the run so no events are missed.
			ch, unsub := g.broker.Subscribe(threadID)
			runID, err := g.starter.StartThreadRun(threadID, prompt)
			if msg := channelReply(err); msg != "" {
				unsub()
				g.relay(func() { g.postSlackMessage(*cfg, envelope.Event.Channel, threadTS, msg, nil) })
				w.WriteHeader(http.StatusOK)
				return
			}
			if err != nil {
				unsub()
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			g.relay(func() { g.relayRunToSlack(*cfg, envelope.Event.Channel, threadTS, runID, ch, unsub) })
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
}

func (g *Gateway) HandleSlackInteractions(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	g.mu.RLock()
	cfg := g.slackCfg
	g.mu.RUnlock()
	if cfg == nil {
		http.Error(w, "slack channel not configured", http.StatusServiceUnavailable)
		return
	}
	if !verifySlackSignature(cfg.SigningSecret, r.Header.Get("X-Slack-Request-Timestamp"), r.Header.Get("X-Slack-Signature"), raw) {
		http.Error(w, "invalid slack signature", http.StatusUnauthorized)
		return
	}

	vals, err := url.ParseQuery(string(raw))
	if err != nil {
		http.Error(w, "invalid form payload", http.StatusBadRequest)
		return
	}
	var payload struct {
		Type string `json:"type"`
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		Actions []struct {
			ActionID string `json:"action_id"`
			Value    string `json:"value"`
		} `json:"actions"`
	}
	if err := json.Unmarshal([]byte(vals.Get("payload")), &payload); err != nil {
		http.Error(w, "invalid interaction payload json", http.StatusBadRequest)
		return
	}

	for _, act := range payload.Actions {
		if act.ActionID == "yaaf_approve" || act.ActionID == "yaaf_reject" {
			parts := strings.SplitN(act.Value, "|", 2)
			if len(parts) == 2 {
				approved := act.ActionID == "yaaf_approve"
				reason := fmt.Sprintf("Resolved in Slack by %s", payload.User.ID)
				_ = g.broker.ResolveApproval(parts[0], parts[1], approved, reason)
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
}

func (g *Gateway) dispatchSlackEventPayload(cfg *SlackConfig, raw []byte) error {
	var envelope struct {
		Type  string `json:"type"`
		Event struct {
			Type     string `json:"type"`
			User     string `json:"user"`
			BotID    string `json:"bot_id"`
			Text     string `json:"text"`
			Channel  string `json:"channel"`
			TS       string `json:"ts"`
			ThreadTS string `json:"thread_ts"`
		} `json:"event"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return err
	}
	if envelope.Type == "event_callback" && envelope.Event.BotID == "" &&
		(envelope.Event.Type == "app_mention" || envelope.Event.Type == "message") {
		threadTS := envelope.Event.ThreadTS
		if threadTS == "" {
			threadTS = envelope.Event.TS
		}
		prompt := strings.TrimSpace(slackMentionRe.ReplaceAllString(envelope.Event.Text, ""))
		if prompt != "" {
			extKey := fmt.Sprintf("slack:%s:%s", envelope.Event.Channel, threadTS)
			endUserID := "slack:" + envelope.Event.User
			agentID := agentFor(cfg.Routes, cfg.DefaultAgentID, envelope.Event.Channel)
			threadID, err := g.getOrCreateThread(extKey, agentID, endUserID)
			if err != nil {
				return err
			}
			ch, unsub := g.broker.Subscribe(threadID)
			runID, err := g.starter.StartThreadRun(threadID, prompt)
			if msg := channelReply(err); msg != "" {
				unsub()
				g.relay(func() { g.postSlackMessage(*cfg, envelope.Event.Channel, threadTS, msg, nil) })
				return nil
			}
			if err != nil {
				unsub()
				return err
			}
			g.relay(func() { g.relayRunToSlack(*cfg, envelope.Event.Channel, threadTS, runID, ch, unsub) })
		}
	}
	return nil
}

func (g *Gateway) dispatchSlackInteractionPayload(_ *SlackConfig, raw []byte) {
	var payload struct {
		Type string `json:"type"`
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		Actions []struct {
			ActionID string `json:"action_id"`
			Value    string `json:"value"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return
	}
	for _, act := range payload.Actions {
		if act.ActionID == "yaaf_approve" || act.ActionID == "yaaf_reject" {
			parts := strings.SplitN(act.Value, "|", 2)
			if len(parts) == 2 {
				approved := act.ActionID == "yaaf_approve"
				reason := fmt.Sprintf("Resolved in Slack by %s", payload.User.ID)
				_ = g.broker.ResolveApproval(parts[0], parts[1], approved, reason)
			}
		}
	}
}

func (g *Gateway) relayRunToSlack(cfg SlackConfig, channel, threadTS, runID string, ch <-chan protocol.CanonicalEvent, unsub func()) {
	defer unsub()
	timeout := time.NewTimer(2 * time.Minute)
	defer timeout.Stop()

	var textBuf strings.Builder
	for {
		select {
		case <-timeout.C:
			return
		case ev := <-ch:
			if ev.RunID != runID {
				continue
			}
			switch ev.Type {
			case protocol.EventMessageDelta:
				if d, ok := ev.Payload["delta"].(string); ok {
					textBuf.WriteString(d)
				}
			case protocol.EventAuthRequired:
				provider, _ := ev.Payload["provider"].(string)
				connectURL, _ := ev.Payload["connectUrl"].(string)
				toolName, _ := ev.Payload["toolName"].(string)
				g.postSlackMessage(cfg, channel, threadTS,
					fmt.Sprintf("Connect %s to continue (%s)", provider, toolName),
					[]map[string]any{
						{
							"type": "section",
							"text": map[string]any{
								"type": "mrkdwn",
								"text": fmt.Sprintf("*Authorization Required:* Connect *%s* for `%s`", provider, toolName),
							},
						},
						{
							"type": "actions",
							"elements": []map[string]any{
								{
									"type":      "button",
									"action_id": "yaaf_oauth_connect",
									"style":     "primary",
									"text":      map[string]any{"type": "plain_text", "text": "Connect " + provider},
									"url":       connectURL,
								},
							},
						},
					},
				)
			case protocol.EventApprovalRequired:
				callID, _ := ev.Payload["callId"].(string)
				toolName, _ := ev.Payload["toolName"].(string)
				val := runID + "|" + callID
				g.postSlackMessage(cfg, channel, threadTS,
					fmt.Sprintf("Approval required for %s", toolName),
					[]map[string]any{
						{
							"type": "section",
							"text": map[string]any{
								"type": "mrkdwn",
								"text": fmt.Sprintf("*Approval Required:* Tool `%s` wants to execute.", toolName),
							},
						},
						{
							"type": "actions",
							"elements": []map[string]any{
								{
									"type":      "button",
									"action_id": "yaaf_approve",
									"style":     "primary",
									"value":     val,
									"text":      map[string]any{"type": "plain_text", "text": "Approve"},
								},
								{
									"type":      "button",
									"action_id": "yaaf_reject",
									"style":     "danger",
									"value":     val,
									"text":      map[string]any{"type": "plain_text", "text": "Reject"},
								},
							},
						},
					},
				)
			case protocol.EventRunCompleted:
				finalText, _ := ev.Payload["finalText"].(string)
				if finalText == "" {
					finalText = textBuf.String()
				}
				g.postSlackMessage(cfg, channel, threadTS, finalText, nil)
				return
			case protocol.EventRunFailed:
				errMsg, _ := ev.Payload["error"].(string)
				g.postSlackMessage(cfg, channel, threadTS, "Agent run failed: "+errMsg, nil)
				return
			}
		}
	}
}

func (g *Gateway) postSlackMessage(cfg SlackConfig, channel, threadTS, text string, blocks []map[string]any) string {
	body := map[string]any{
		"channel":   channel,
		"thread_ts": threadTS,
		"text":      text,
	}
	if len(blocks) > 0 {
		body["blocks"] = blocks
	}
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, cfg.APIBaseURL+"/chat.postMessage", bytes.NewReader(b))
	if err != nil {
		return ""
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.BotToken)
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var out struct {
		TS string `json:"ts"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out.TS
}

// UpdateSlackMessage updates an existing Slack message in-place (for throttled live streaming).
func (g *Gateway) UpdateSlackMessage(cfg SlackConfig, channel, ts, text string) {
	if ts == "" {
		return
	}
	b, _ := json.Marshal(map[string]any{
		"channel": channel,
		"ts":      ts,
		"text":    text,
	})
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, cfg.APIBaseURL+"/chat.update", bytes.NewReader(b))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.BotToken)
	resp, err := g.httpClient.Do(req)
	if err == nil {
		resp.Body.Close()
	}
}

// --- Microsoft Teams Bot Framework Adapter (Adaptive Cards) ---

type teamsActivity struct {
	Type         string                    `json:"type"`
	ID           string                    `json:"id"`
	ServiceURL   string                    `json:"serviceUrl"`
	Text         string                    `json:"text"`
	From         struct{ ID, Name string } `json:"from"`
	Conversation struct{ ID string }       `json:"conversation"`
	ChannelData  struct {
		Team    struct{ ID string } `json:"team"`
		Channel struct{ ID string } `json:"channel"`
	} `json:"channelData"`
	Value map[string]any `json:"value"`
}

func verifyTeamsJWT(secret, expectedAud, authHeader string) bool {
	if secret == "" {
		return true
	}
	tok := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(parts[0] + "." + parts[1]))
	expectedSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(expectedSig), []byte(parts[2])) {
		return false
	}
	rawClaims, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	var claims struct {
		Aud string `json:"aud"`
		Exp int64  `json:"exp"`
	}
	if err := json.Unmarshal(rawClaims, &claims); err != nil {
		return false
	}
	if expectedAud != "" && claims.Aud != expectedAud {
		return false
	}
	if claims.Exp > 0 && time.Now().Unix() > claims.Exp {
		return false
	}
	return true
}

func (g *Gateway) HandleTeamsMessages(w http.ResponseWriter, r *http.Request) {
	g.mu.RLock()
	cfg := g.teamsCfg
	g.mu.RUnlock()
	if cfg == nil {
		http.Error(w, "teams channel not configured", http.StatusServiceUnavailable)
		return
	}
	authHdr := r.Header.Get("Authorization")
	if cfg.RequireRS256 || cfg.OpenIDMetadataURL != "" {
		cl, allowPriv := g.jwksClient()
		if !verifyTeamsRS256JWT(cl, allowPriv, cfg.OpenIDMetadataURL, cfg.AppID, authHdr) {
			http.Error(w, "invalid teams rs256 authorization jwt", http.StatusUnauthorized)
			return
		}
	} else if !verifyTeamsJWT(cfg.JWTVerifySecret, cfg.AppID, authHdr) {
		http.Error(w, "invalid teams authorization jwt", http.StatusUnauthorized)
		return
	}
	var act teamsActivity
	if err := json.NewDecoder(r.Body).Decode(&act); err != nil {
		http.Error(w, "invalid teams activity", http.StatusBadRequest)
		return
	}

	// Adaptive Card Action.Submit callback for HITL approval.
	if act.Value != nil {
		if action, ok := act.Value["yaafAction"].(string); ok && (action == "approve" || action == "reject") {
			runID, _ := act.Value["runId"].(string)
			callID, _ := act.Value["callId"].(string)
			_ = g.broker.ResolveApproval(runID, callID, action == "approve", "Resolved in Microsoft Teams by "+act.From.ID)
			w.WriteHeader(http.StatusOK)
			return
		}
	}

	if act.Type == "message" && strings.TrimSpace(act.Text) != "" {
		extKey := "teams:" + act.Conversation.ID
		endUserID := "teams:" + act.From.ID
		conv, _, _ := strings.Cut(act.Conversation.ID, ";")
		agentID := agentFor(cfg.Routes, cfg.DefaultAgentID, act.ChannelData.Channel.ID, act.ChannelData.Team.ID, conv)
		threadID, err := g.getOrCreateThread(extKey, agentID, endUserID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		ch, unsub := g.broker.Subscribe(threadID)
		runID, err := g.starter.StartThreadRun(threadID, strings.TrimSpace(act.Text))
		if msg := channelReply(err); msg != "" {
			unsub()
			g.relay(func() {
				g.postTeamsActivity(act.ServiceURL, act.Conversation.ID, map[string]any{
					"type": "message",
					"text": msg,
				})
			})
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if err != nil {
			unsub()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		g.relay(func() { g.relayRunToTeams(act.ServiceURL, act.Conversation.ID, runID, ch, unsub) })
	}

	w.WriteHeader(http.StatusAccepted)
}

func (g *Gateway) relayRunToTeams(serviceURL, convID, runID string, ch <-chan protocol.CanonicalEvent, unsub func()) {
	defer unsub()
	timeout := time.NewTimer(2 * time.Minute)
	defer timeout.Stop()

	var textBuf strings.Builder
	for {
		select {
		case <-timeout.C:
			return
		case ev := <-ch:
			if ev.RunID != runID {
				continue
			}
			switch ev.Type {
			case protocol.EventMessageDelta:
				if d, ok := ev.Payload["delta"].(string); ok {
					textBuf.WriteString(d)
				}
			case protocol.EventAuthRequired:
				provider, _ := ev.Payload["provider"].(string)
				connectURL, _ := ev.Payload["connectUrl"].(string)
				g.postTeamsActivity(serviceURL, convID, map[string]any{
					"type": "message",
					"text": "Connect " + provider,
					"attachments": []map[string]any{
						{
							"contentType": "application/vnd.microsoft.card.adaptive",
							"content": map[string]any{
								"type":    "AdaptiveCard",
								"version": "1.4",
								"body":    []map[string]any{{"type": "TextBlock", "text": "Connect " + provider + " to continue", "weight": "Bolder"}},
								"actions": []map[string]any{{"type": "Action.OpenUrl", "title": "Connect " + provider, "url": connectURL}},
							},
						},
					},
				})
			case protocol.EventApprovalRequired:
				callID, _ := ev.Payload["callId"].(string)
				toolName, _ := ev.Payload["toolName"].(string)
				g.postTeamsActivity(serviceURL, convID, map[string]any{
					"type": "message",
					"text": "Approval required for " + toolName,
					"attachments": []map[string]any{
						{
							"contentType": "application/vnd.microsoft.card.adaptive",
							"content": map[string]any{
								"type":    "AdaptiveCard",
								"version": "1.4",
								"body":    []map[string]any{{"type": "TextBlock", "text": "Approval required: " + toolName, "weight": "Bolder"}},
								"actions": []map[string]any{
									{"type": "Action.Submit", "title": "Approve", "data": map[string]any{"yaafAction": "approve", "runId": runID, "callId": callID}},
									{"type": "Action.Submit", "title": "Reject", "data": map[string]any{"yaafAction": "reject", "runId": runID, "callId": callID}},
								},
							},
						},
					},
				})
			case protocol.EventRunCompleted:
				finalText, _ := ev.Payload["finalText"].(string)
				if finalText == "" {
					finalText = textBuf.String()
				}
				g.postTeamsActivity(serviceURL, convID, map[string]any{
					"type": "message",
					"text": finalText,
				})
				return
			case protocol.EventRunFailed:
				errMsg, _ := ev.Payload["error"].(string)
				g.postTeamsActivity(serviceURL, convID, map[string]any{
					"type": "message",
					"text": "Agent run failed: " + errMsg,
				})
				return
			}
		}
	}
}

func (g *Gateway) postTeamsActivity(serviceURL, convID string, activity map[string]any) {
	if serviceURL == "" {
		return
	}
	endpoint := fmt.Sprintf("%s/v3/conversations/%s/activities", strings.TrimRight(serviceURL, "/"), convID)
	b, _ := json.Marshal(activity)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.httpClient.Do(req)
	if err == nil {
		resp.Body.Close()
	}
}

// ChannelStatus summarizes one channel integration for Studio.
type ChannelStatus struct {
	Channel           string  `json:"channel"`
	Configured        bool    `json:"configured"`
	DefaultAgentID    string  `json:"defaultAgentId,omitempty"`
	AppID             string  `json:"appId,omitempty"`
	APIBaseURL        string  `json:"apiBaseUrl,omitempty"`
	SocketMode        bool    `json:"socketMode,omitempty"`
	RequireRS256      bool    `json:"requireRs256,omitempty"`
	OpenIDMetadataURL string  `json:"openIdMetadataUrl,omitempty"`
	Threads           int     `json:"threads"`
	Routes            []Route `json:"routes,omitempty"`
}

// Status reports Slack and Teams configuration (never secrets) and mapped thread counts.
func (g *Gateway) Status() []ChannelStatus {
	g.syncThreads()
	g.mu.RLock()
	defer g.mu.RUnlock()
	slack := ChannelStatus{Channel: "slack"}
	if g.slackCfg != nil {
		slack.Configured = true
		slack.DefaultAgentID = g.slackCfg.DefaultAgentID
		slack.APIBaseURL = g.slackCfg.APIBaseURL
		slack.SocketMode = g.slackCfg.SocketMode
		slack.Routes = append([]Route(nil), g.slackCfg.Routes...)
	}
	teams := ChannelStatus{Channel: "teams"}
	if g.teamsCfg != nil {
		teams.Configured = true
		teams.DefaultAgentID = g.teamsCfg.DefaultAgentID
		teams.AppID = g.teamsCfg.AppID
		teams.RequireRS256 = g.teamsCfg.RequireRS256
		teams.OpenIDMetadataURL = g.teamsCfg.OpenIDMetadataURL
		teams.Routes = append([]Route(nil), g.teamsCfg.Routes...)
	}
	for k := range g.threadMap {
		switch {
		case strings.HasPrefix(k, "slack:"):
			slack.Threads++
		case strings.HasPrefix(k, "teams:"):
			teams.Threads++
		}
	}
	return []ChannelStatus{slack, teams}
}

// ChannelForThread returns "slack", "teams" or "" for a yaaf thread id.
func (g *Gateway) ChannelForThread(threadID string) string {
	g.syncThreads()
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.threadChan[threadID]
}
