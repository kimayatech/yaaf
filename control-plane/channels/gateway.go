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
	// RunTenant is the workspace a run belongs to, or "" when there is no such run.
	RunTenant(runID string) string
	// RunOver reports whether a run has ended or is gone.
	RunOver(runID string) bool
	// RunStaffApprovals says only the workspace's team may answer the run's approvals.
	RunStaffApprovals(runID string) bool
}

// DefaultWorkspace is the operator's workspace. Its Slack and Teams apps answer on the
// paths without a workspace id.
const DefaultWorkspace = "default"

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

const defaultSlackAPI = "https://slack.com/api"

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
	// ApprovalsChannel is the Slack channel that hears about tool calls waiting for a
	// person, in runs that weren't started from Slack. Set it with SetApprovalsChannel.
	ApprovalsChannel string `json:"approvalsChannel,omitempty"`

	workspace string
}

type TeamsConfig struct {
	AppID       string `json:"appId"`
	AppPassword string `json:"appPassword,omitempty"`
	// TenantID is the Microsoft Entra directory of a single-tenant bot. Empty means a
	// multi-tenant bot.
	TenantID          string `json:"tenantId,omitempty"`
	JWTVerifySecret   string `json:"jwtVerifySecret,omitempty"`   // if set, verifies Authorization: Bearer <HS256 JWT> with aud=appId
	OpenIDMetadataURL string `json:"openIdMetadataUrl,omitempty"` // Azure Bot Framework OpenID metadata URL for RS256 JWKS verification
	RequireRS256      bool   `json:"requireRs256,omitempty"`      // enforce RS256 Bot Framework JWKS verification on incoming activities
	DefaultAgentID    string `json:"defaultAgentId"`
	// Routes send messages from particular Teams channels, teams or chats to other
	// agents. Match is a channel ID (19:…@thread.tacv2), a team ID or a conversation ID.
	Routes []Route `json:"routes,omitempty"`

	workspace string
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
// Each workspace has its own Slack and Teams apps.
type Gateway struct {
	mu               sync.RWMutex
	store            store.Repository
	broker           *broker.Broker
	starter          RunStarter
	slack            map[string]*SlackConfig           // by workspace
	teams            map[string]*TeamsConfig           // by workspace
	sockets          map[string]*SlackSocketModeClient // by workspace
	threadMap        map[string]string                 // conversationKey -> yaafThreadID
	threadChan       map[string]string                 // yaafThreadID -> "slack" | "teams", the reverse of threadMap
	teamsTokens      map[string]teamsToken
	httpClient       *http.Client
	jwksPublicClient *http.Client
	jwksPrivClient   *http.Client
	allowPrivateURLs bool

	state         StateStore // nil keeps conversations in memory only
	threadsSynced time.Time
	relays        sync.WaitGroup
	relaying      atomic.Int32
	relaySlots    map[string]int // recent messages without an answer, by workspace
	stopping      chan struct{}  // closed when relays have to give up
	stopOnce      sync.Once

	slotTime, relayCheckEvery time.Duration // see the constants; shorter in tests

	approvalPosts map[string]approvalPost // the messages in approvals channels, by run and call
	// followed counts the conversations that follow each run and ask for its approvals.
	followed map[string]int
	// approvalOutcomes is how recently answered requests ended, by run and call.
	approvalOutcomes map[string]approvalOutcome

	// OnChannelApproval, when set, hears that a person answered an approval with a button
	// in Slack or Teams. user is their id there.
	OnChannelApproval func(ws, channel, user, runID, callID string, approved bool)

	// OnAskFailed, when set, hears of a request for approval that couldn't be shown in the
	// conversation that follows the run.
	OnAskFailed func(runID string, n ApprovalNotice)

	// TeamsLoginURL is where bots get their access tokens; empty is Microsoft's.
	TeamsLoginURL string

	// OnRelay, when set, is called when an outcome is about to be posted in the background.
	OnRelay func()
}

var errPrivateChannelURL = errors.New("the address is not public, or belongs to the machine yaaf runs on; private and loopback addresses are refused unless the control plane runs with YAAF_ALLOW_PRIVATE_PROBES=1")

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
		slack:            make(map[string]*SlackConfig),
		teams:            make(map[string]*TeamsConfig),
		sockets:          make(map[string]*SlackSocketModeClient),
		relaySlots:       make(map[string]int),
		stopping:         make(chan struct{}),
		slotTime:         slotTime,
		relayCheckEvery:  relayCheckEvery,
		approvalPosts:    make(map[string]approvalPost),
		approvalOutcomes: make(map[string]approvalOutcome),
		followed:         make(map[string]int),
		teamsTokens:      make(map[string]teamsToken),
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

// clientFor is the HTTP client for calls to addresses that a workspace's settings or
// messages chose. Only the operator's may reach private ones.
func (g *Gateway) clientFor(ws string) *http.Client {
	if ws == DefaultWorkspace {
		return g.httpClient
	}
	c, _ := g.jwksClient()
	return c
}

// checkPublicURL refuses an address that isn't public https, unless private ones are allowed.
func (g *Gateway) checkPublicURLLocked(field, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New(field + " must be a valid URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && !(g.allowPrivateURLs && scheme == "http") {
		return errors.New(field + " must use https://")
	}
	if g.allowPrivateURLs {
		return nil
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return fmt.Errorf("%s: %w", field, errPrivateChannelURL)
	}
	if ip := net.ParseIP(host); ip != nil && !netguard.IsPublicIP(ip) {
		return fmt.Errorf("%s: %w", field, errPrivateChannelURL)
	}
	return nil
}

// ConfigureSlack is ConfigureSlackFor the operator's workspace.
func (g *Gateway) ConfigureSlack(cfg SlackConfig) (SlackConfig, error) {
	return g.ConfigureSlackFor(DefaultWorkspace, cfg)
}

// ConfigureSlackFor sets a workspace's Slack integration. Empty secrets keep the stored ones,
// so Studio can change the agent or routes without asking for them again. Routes
// left nil keep the stored routes.
//
// When socketMode is on, the outbound Socket Mode connection is (re)started; when
// it is off, any running connection is stopped.
func (g *Gateway) ConfigureSlackFor(ws string, cfg SlackConfig) (SlackConfig, error) {
	out, err := g.configureSlack(ws, cfg)
	if err != nil {
		return out, err
	}
	if out.SocketMode {
		if err := g.startSlackSocketMode(context.Background(), ws); err != nil {
			return out, err
		}
	} else {
		g.stopSlackSocketMode(ws)
	}
	return out, nil
}

func (g *Gateway) configureSlack(ws string, cfg SlackConfig) (SlackConfig, error) {
	cfg.workspace = ws
	if cfg.APIBaseURL == "" {
		cfg.APIBaseURL = defaultSlackAPI
	}
	cfg.APIBaseURL = strings.TrimRight(cfg.APIBaseURL, "/")
	g.mu.Lock()
	defer g.mu.Unlock()
	if ws != DefaultWorkspace {
		if err := g.checkPublicURLLocked("apiBaseUrl", cfg.APIBaseURL); err != nil {
			return SlackConfig{}, err
		}
	}
	if old := g.slack[ws]; old != nil {
		if cfg.APIBaseURL != old.APIBaseURL && cfg.APIBaseURL != defaultSlackAPI &&
			(cfg.BotToken == "" || (cfg.AppToken == "" && old.AppToken != "")) {
			return SlackConfig{}, errors.New("enter the tokens again to send them to another apiBaseUrl")
		}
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
	cfg.ApprovalsChannel = strings.TrimSpace(cfg.ApprovalsChannel)
	if cfg.ApprovalsChannel != "" && !slackChannelID.MatchString(cfg.ApprovalsChannel) {
		return SlackConfig{}, errApprovalsChannelID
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
	g.slack[ws] = &cfg
	return cfg, nil
}

// ConfigureTeams is ConfigureTeamsFor the operator's workspace.
func (g *Gateway) ConfigureTeams(cfg TeamsConfig) (TeamsConfig, error) {
	return g.ConfigureTeamsFor(DefaultWorkspace, cfg)
}

// ConfigureTeamsFor sets a workspace's Teams integration; empty secrets and nil routes
// keep the stored ones.
func (g *Gateway) ConfigureTeamsFor(ws string, cfg TeamsConfig) (TeamsConfig, error) {
	cfg.workspace = ws
	g.mu.Lock()
	defer g.mu.Unlock()
	cfg.OpenIDMetadataURL = strings.TrimSpace(cfg.OpenIDMetadataURL)
	if old := g.teams[ws]; old != nil {
		// Whoever signs requests decides where the bot's access token goes.
		if cfg.OpenIDMetadataURL != old.OpenIDMetadataURL && cfg.OpenIDMetadataURL != "" && cfg.AppPassword == "" && old.AppPassword != "" {
			return TeamsConfig{}, errors.New("enter the app password again to change openIdMetadataUrl")
		}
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
	cfg.TenantID = strings.TrimSpace(cfg.TenantID)
	if cfg.TenantID != "" && !entraTenantRe.MatchString(cfg.TenantID) {
		return TeamsConfig{}, errors.New("tenantId must be a directory ID or domain")
	}
	if ws != DefaultWorkspace {
		if cfg.AppPassword == "" {
			return TeamsConfig{}, errors.New("appPassword is required")
		}
		if cfg.JWTVerifySecret != "" {
			return TeamsConfig{}, errors.New("jwtVerifySecret is only for the operator's workspace; requests are checked against Microsoft's signing keys")
		}
		cfg.RequireRS256 = true
	}
	if cfg.OpenIDMetadataURL != "" {
		if err := g.checkPublicURLLocked("openIdMetadataUrl", cfg.OpenIDMetadataURL); err != nil {
			return TeamsConfig{}, err
		}
	}
	routes, err := cleanRoutes(cfg.Routes)
	if err != nil {
		return TeamsConfig{}, err
	}
	cfg.Routes = routes
	g.teams[ws] = &cfg
	return cfg, nil
}

// SetRoutes changes which agents answer on a workspace's configured channel ("slack"
// or "teams") without touching its credentials. An empty defaultAgentID keeps the
// current default.
func (g *Gateway) SetRoutes(ws, channel, defaultAgentID string, routes []Route) error {
	clean, err := cleanRoutes(routes)
	if err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	switch channel {
	case "slack":
		if g.slack[ws] == nil {
			return ErrNotConfigured
		}
		c := *g.slack[ws]
		c.Routes = clean
		if defaultAgentID != "" {
			c.DefaultAgentID = defaultAgentID
		}
		g.slack[ws] = &c
	case "teams":
		if g.teams[ws] == nil {
			return ErrNotConfigured
		}
		c := *g.teams[ws]
		c.Routes = clean
		if defaultAgentID != "" {
			c.DefaultAgentID = defaultAgentID
		}
		g.teams[ws] = &c
	default:
		return fmt.Errorf("unknown channel %q", channel)
	}
	return nil
}

// Remove disconnects a workspace's channel and forgets its credentials.
func (g *Gateway) Remove(ws, channel string) {
	if channel == "slack" {
		g.stopSlackSocketMode(ws)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	switch channel {
	case "slack":
		delete(g.slack, ws)
	case "teams":
		delete(g.teams, ws)
	}
}

// ForgetConversations deletes which threads a workspace's conversations belong to.
func (g *Gateway) ForgetConversations(ws string) error {
	g.mu.RLock()
	st := g.state
	keys := map[string]bool{}
	for k := range g.threadMap {
		keys[k] = true
	}
	g.mu.RUnlock()
	if st != nil {
		all, err := st.ListState(stateChannelThread)
		if err != nil {
			return err
		}
		for k := range all {
			keys[k] = true
		}
	}
	for k := range keys {
		if _, owner := conversationOwner(k); owner != ws {
			continue
		}
		if st != nil {
			if err := st.DeleteState(stateChannelThread, k); err != nil {
				return err
			}
		}
		g.mu.Lock()
		delete(g.threadChan, g.threadMap[k])
		delete(g.threadMap, k)
		g.mu.Unlock()
	}
	return nil
}

// Configs is ConfigsFor the operator's workspace.
func (g *Gateway) Configs() (*SlackConfig, *TeamsConfig) { return g.ConfigsFor(DefaultWorkspace) }

// ConfigsFor returns copies of the current configs (nil when not set up), for persisting.
func (g *Gateway) ConfigsFor(ws string) (*SlackConfig, *TeamsConfig) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	var sc *SlackConfig
	var tc *TeamsConfig
	if g.slack[ws] != nil {
		c := *g.slack[ws]
		c.Routes = append([]Route(nil), c.Routes...)
		sc = &c
	}
	if g.teams[ws] != nil {
		c := *g.teams[ws]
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

// conversationKey names a conversation. Two workspaces may both be connected to the same
// Slack channel, so the key carries the workspace, except the operator's.
func conversationKey(ws, channel, conversation string) string {
	if ws != DefaultWorkspace {
		channel += "/" + ws
	}
	return channel + ":" + conversation
}

// conversationOwner returns the channel and workspace of a conversationKey.
func conversationOwner(key string) (channel, ws string) {
	head, _, _ := strings.Cut(key, ":")
	channel, ws, ok := strings.Cut(head, "/")
	if !ok {
		ws = DefaultWorkspace
	}
	return channel, ws
}

// ForgetThreads drops the conversations of deleted threads.
func (g *Gateway) ForgetThreads(threadIDs []string) error {
	gone := make(map[string]bool, len(threadIDs))
	for _, id := range threadIDs {
		gone[id] = true
	}
	g.mu.Lock()
	st := g.state
	for key, id := range g.threadMap {
		if gone[id] {
			delete(g.threadMap, key)
		}
	}
	for id := range gone {
		delete(g.threadChan, id)
	}
	g.mu.Unlock()
	if st == nil || len(gone) == 0 {
		return nil
	}
	all, err := st.ListState(stateChannelThread)
	if err != nil {
		return err
	}
	for key, raw := range all {
		var stored storedThread
		if json.Unmarshal(raw, &stored) == nil && gone[stored.ThreadID] {
			if err := st.DeleteState(stateChannelThread, key); err != nil {
				return err
			}
		}
	}
	return nil
}

func (g *Gateway) mapThreadLocked(externalKey, threadID string) {
	g.threadMap[externalKey] = threadID
	g.threadChan[threadID], _ = conversationOwner(externalKey)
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

// maxRelays is how many messages of one workspace from the last slotTime can wait for
// their answer at once.
const maxRelays = 200

var errTooManyMessages = errors.New("too many messages are waiting for an answer")

// relaySlot reserves the place of one message until release or for slotTime, whichever
// is shorter. The operator's workspace has no limit.
func (g *Gateway) relaySlot(ws string) (release func(), err error) {
	if ws == DefaultWorkspace {
		return func() {}, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.relaySlots[ws] >= maxRelays {
		return nil, errTooManyMessages
	}
	g.relaySlots[ws]++
	free := sync.OnceFunc(func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.relaySlots[ws]--; g.relaySlots[ws] <= 0 {
			delete(g.relaySlots, ws)
		}
	})
	t := time.AfterFunc(g.slotTime, free)
	return func() {
		t.Stop()
		free()
	}, nil
}

// relay runs f, which posts a run's outcome to its conversation, in the background. It
// then gives back the message's slot.
func (g *Gateway) relay(release, f func()) {
	g.relays.Add(1)
	g.relaying.Add(1)
	go func() {
		defer g.relays.Done()
		defer g.relaying.Add(-1)
		defer release()
		f()
	}()
	if g.OnRelay != nil {
		g.OnRelay()
	}
}

// Relaying reports whether an outcome is still to be posted.
func (g *Gateway) Relaying() bool { return g.relaying.Load() > 0 }

// WaitRelays waits until the outcomes of finished runs are posted, or ctx ends. The
// relays still open then say in their conversations that they stop.
func (g *Gateway) WaitRelays(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		g.relays.Wait()
		close(done)
	}()
	select {
	case <-done:
		return
	case <-ctx.Done():
	}
	g.stopOnce.Do(func() { close(g.stopping) })
	select {
	case <-done:
	case <-time.After(lastPosts):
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

// maxChannelBody bounds what the public webhook endpoints read.
const maxChannelBody = 1 << 20

// requestWorkspace is the workspace whose app a webhook request is for.
func requestWorkspace(r *http.Request) string {
	if ws := r.PathValue("workspace"); ws != "" {
		return ws
	}
	return DefaultWorkspace
}

// readSlack returns the body of a request that Slack signed for the workspace's app.
func (g *Gateway) readSlack(w http.ResponseWriter, r *http.Request) (*SlackConfig, []byte, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxChannelBody))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return nil, nil, false
	}
	g.mu.RLock()
	cfg := g.slack[requestWorkspace(r)]
	g.mu.RUnlock()
	if cfg == nil {
		// Slack checks the URL as soon as someone enters it, which is usually before
		// the app's signing secret is saved here. The answer only repeats the question.
		if challenge, ok := slackChallenge(raw); ok {
			writeSlackChallenge(w, challenge)
			return nil, nil, false
		}
		http.Error(w, "slack channel not configured", http.StatusServiceUnavailable)
		return nil, nil, false
	}
	if !verifySlackSignature(cfg.SigningSecret, r.Header.Get("X-Slack-Request-Timestamp"), r.Header.Get("X-Slack-Signature"), raw) {
		http.Error(w, "invalid slack signature", http.StatusUnauthorized)
		return nil, nil, false
	}
	return cfg, raw, true
}

func slackChallenge(raw []byte) (string, bool) {
	var body struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
	}
	if json.Unmarshal(raw, &body) != nil || body.Type != "url_verification" {
		return "", false
	}
	return body.Challenge, true
}

func writeSlackChallenge(w http.ResponseWriter, challenge string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"challenge": challenge})
}

func (g *Gateway) HandleSlackEvents(w http.ResponseWriter, r *http.Request) {
	cfg, raw, ok := g.readSlack(w, r)
	if !ok {
		return
	}
	if !json.Valid(raw) {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	if challenge, ok := slackChallenge(raw); ok {
		writeSlackChallenge(w, challenge)
		return
	}
	if err := g.dispatchSlackEventPayload(cfg, raw); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
}

func (g *Gateway) HandleSlackInteractions(w http.ResponseWriter, r *http.Request) {
	cfg, raw, ok := g.readSlack(w, r)
	if !ok {
		return
	}
	vals, err := url.ParseQuery(string(raw))
	if err != nil {
		http.Error(w, "invalid form payload", http.StatusBadRequest)
		return
	}
	if err := g.dispatchSlackInteractionPayload(cfg, []byte(vals.Get("payload"))); err != nil {
		http.Error(w, "invalid interaction payload json", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
}

// resolveApproval answers an approval from a button in Slack or Teams. The request is
// only proven to come from this workspace's own app, so it can't answer for the runs of
// another workspace. The operator's app may serve agents of any workspace.
// errStaffOnly refuses an answer that came from the conversation with the agent, for a
// run whose approvals only the workspace's team may answer.
var errStaffOnly = errors.New("only the workspace's team can answer this approval")

// resolveApproval answers a waiting approval. fromTeam says the answer came from where
// the workspace's team answers: its approvals channel.
func (g *Gateway) resolveApproval(ws, channel, user, runID, callID string, approved bool, reason string, fromTeam bool) error {
	if ws != DefaultWorkspace && g.starter.RunTenant(runID) != ws {
		return errors.New("the run belongs to another workspace")
	}
	if !fromTeam && g.starter.RunStaffApprovals(runID) {
		return errStaffOnly
	}
	err := g.broker.ResolveApproval(runID, callID, approved, reason)
	if err == nil && g.OnChannelApproval != nil {
		g.OnChannelApproval(ws, channel, user, runID, callID, approved)
	}
	return err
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
			extKey := conversationKey(cfg.workspace, "slack", envelope.Event.Channel+":"+threadTS)
			endUserID := "slack:" + envelope.Event.User
			agentID := agentFor(cfg.Routes, cfg.DefaultAgentID, envelope.Event.Channel)
			release, err := g.relaySlot(cfg.workspace)
			if err != nil {
				return err
			}
			threadID, err := g.getOrCreateThread(extKey, agentID, endUserID)
			if err != nil {
				release()
				return err
			}
			// Subscribe BEFORE starting the run so no events are missed.
			sub := g.subscribe(threadID)
			runID, err := g.starter.StartThreadRun(threadID, prompt)
			if msg := channelReply(err); msg != "" {
				sub.stop()
				g.relay(release, func() { g.postSlackMessage(*cfg, envelope.Event.Channel, threadTS, msg, nil) })
				return nil
			}
			if err != nil {
				sub.stop()
				release()
				return err
			}
			stop := g.followRun(runID)
			g.relay(release, func() { defer stop(); g.relayRunToSlack(*cfg, envelope.Event.Channel, threadTS, runID, sub) })
		}
	}
	return nil
}

func (g *Gateway) dispatchSlackInteractionPayload(cfg *SlackConfig, raw []byte) error {
	var payload struct {
		Type string `json:"type"`
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		Actions []struct {
			ActionID string `json:"action_id"`
			Value    string `json:"value"`
		} `json:"actions"`
		Container struct {
			ChannelID string `json:"channel_id"`
			MessageTS string `json:"message_ts"`
		} `json:"container"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return err
	}
	for _, act := range payload.Actions {
		if act.ActionID == "yaaf_approve" || act.ActionID == "yaaf_reject" {
			parts := strings.SplitN(act.Value, "|", 2)
			if len(parts) == 2 {
				approved := act.ActionID == "yaaf_approve"
				reason := slackReasonPrefix + payload.User.ID
				fromTeam := cfg.ApprovalsChannel != "" && payload.Container.ChannelID == cfg.ApprovalsChannel
				err := g.resolveApproval(cfg.workspace, "slack", payload.User.ID, parts[0], parts[1], approved, reason, fromTeam)
				if errors.Is(err, errStaffOnly) {
					// Slack wants its answer within three seconds, so this doesn't wait for the post.
					go g.postSlackEphemeral(*cfg, payload.Container.ChannelID, payload.User.ID, "Only the team can answer this one. It waits for them.")
				}
				if errors.Is(err, broker.ErrNotWaiting) && cfg.ApprovalsChannel != "" && payload.Container.ChannelID == cfg.ApprovalsChannel {
					// A second press, or one from a client that still showed the buttons.
					// If this instance knows how the request ended, the message says so
					// again. If it is still showing the outcome, or the request was
					// answered where this instance didn't see it, the message is left
					// alone, so that a late press never erases who answered; only the
					// person who pressed is told.
					switch outcome := g.approvalOutcome(parts[0], parts[1]); {
					case outcome != "":
						g.forgetApprovalPost(parts[0], parts[1])
						g.setSlackMessage(*cfg, payload.Container.ChannelID, payload.Container.MessageTS, outcome)
					case g.tracksApprovalPost(parts[0], parts[1]):
						// ApprovalAnswered is about to show the outcome.
					default:
						// No instance tracks the message, for example after a restart.
						// Slack wants its answer to the press within 3 seconds, so the
						// rest happens after this returns.
						go g.closeStaleApprovalMessage(*cfg, payload.Container.ChannelID, payload.Container.MessageTS, payload.User.ID)
					}
				}
			}
		}
	}
	return nil
}

func (g *Gateway) relayRunToSlack(cfg SlackConfig, channel, threadTS, runID string, sub subscription) {
	// The run can outlive the settings it started with, such as a token replaced since.
	post := func(text string, blocks []map[string]any) error {
		g.mu.RLock()
		cur := g.slack[cfg.workspace]
		g.mu.RUnlock()
		if cur == nil {
			log.Printf("slack: workspace %s disconnected Slack while run %s was going, so its conversation hears no more", cfg.workspace, runID)
			return errNoConversation
		}
		_, err := g.postSlackMessageErr(*cur, channel, threadTS, text, blocks)
		if err != nil {
			log.Printf("slack: posting to the conversation of run %s: %v", runID, err)
		}
		return err
	}
	say := func(text string) { _ = post(text, nil) }
	ask := func(ev protocol.CanonicalEvent) error {
		switch ev.Type {
		case protocol.EventAuthRequired:
			provider, _ := ev.Payload["provider"].(string)
			connectURL, _ := ev.Payload["connectUrl"].(string)
			toolName, _ := ev.Payload["toolName"].(string)
			return post(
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
			args, _ := ev.Payload["args"].(map[string]any)
			val := runID + "|" + callID
			if ev.Payload["approvers"] == "staff" {
				// The team answers, elsewhere. The conversation only hears of it.
				return post("Waiting for the team to approve "+slackCode(toolName)+".", nil)
			}
			return post(
				fmt.Sprintf("Approval required for %s", toolName),
				[]map[string]any{
					{
						"type": "section",
						"text": map[string]any{
							"type": "mrkdwn",
							"text": "*Approval needed:* " + slackCode(toolName) + slackArgs(toolName, args),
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
		}
		return nil
	}
	g.follow(runID, sub, relayTo{say, ask})
}

func (g *Gateway) postSlackMessage(cfg SlackConfig, channel, threadTS, text string, blocks []map[string]any) string {
	ts, _ := g.postSlackMessageErr(cfg, channel, threadTS, text, blocks)
	return ts
}

// postSlackMessageErr is postSlackMessage with the reason when Slack doesn't take the
// message: Slack's own error code, such as not_in_channel, or the transport's error.
func (g *Gateway) postSlackMessageErr(cfg SlackConfig, channel, threadTS, text string, blocks []map[string]any) (string, error) {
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
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.BotToken)
	resp, err := g.clientFor(cfg.workspace).Do(req)
	if err != nil {
		return "", errors.New("Slack could not be reached")
	}
	defer resp.Body.Close()
	var out struct {
		TS    string `json:"ts"`
		Error string `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, maxChannelBody)).Decode(&out)
	if out.TS == "" {
		if out.Error == "" {
			out.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return "", &SlackError{Code: shortenTo(out.Error, 80)}
	}
	return out.TS, nil
}

// SlackError is Slack's refusal of an API call, with its error code.
type SlackError struct{ Code string }

func (e *SlackError) Error() string { return "Slack answered " + e.Code }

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
	resp, err := g.clientFor(cfg.workspace).Do(req)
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
	cfg := g.teams[requestWorkspace(r)]
	g.mu.RUnlock()
	if cfg == nil {
		http.Error(w, "teams channel not configured", http.StatusServiceUnavailable)
		return
	}
	authHdr := r.Header.Get("Authorization")
	signedServiceURL := ""
	rs256 := cfg.RequireRS256 || cfg.OpenIDMetadataURL != ""
	if rs256 {
		cl, allowPriv := g.jwksClient()
		var ok bool
		if signedServiceURL, ok = verifyTeamsRS256JWT(cl, allowPriv, cfg.OpenIDMetadataURL, cfg.AppID, authHdr); !ok {
			http.Error(w, "invalid teams rs256 authorization jwt", http.StatusUnauthorized)
			return
		}
	} else if !verifyTeamsJWT(cfg.JWTVerifySecret, cfg.AppID, authHdr) {
		http.Error(w, "invalid teams authorization jwt", http.StatusUnauthorized)
		return
	}
	var act teamsActivity
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxChannelBody)).Decode(&act); err != nil {
		http.Error(w, "invalid teams activity", http.StatusBadRequest)
		return
	}
	if signedServiceURL != "" && strings.TrimRight(signedServiceURL, "/") != strings.TrimRight(act.ServiceURL, "/") {
		http.Error(w, "the activity's serviceUrl is not the one in its token", http.StatusUnauthorized)
		return
	}
	// The bot's access token goes only to an address that Microsoft signed.
	to := teamsConversation{cfg: *cfg, serviceURL: act.ServiceURL, id: act.Conversation.ID, trusted: signedServiceURL != "",
		unverified: signedServiceURL == "" && (rs256 || cfg.JWTVerifySecret == "")}

	// Adaptive Card Action.Submit callback for HITL approval.
	if act.Value != nil {
		if action, ok := act.Value["yaafAction"].(string); ok && (action == "approve" || action == "reject") {
			runID, _ := act.Value["runId"].(string)
			callID, _ := act.Value["callId"].(string)
			_ = g.resolveApproval(cfg.workspace, "teams", act.From.ID, runID, callID, action == "approve", "Resolved in Microsoft Teams by "+act.From.ID, false)
			w.WriteHeader(http.StatusOK)
			return
		}
	}

	if act.Type == "message" && strings.TrimSpace(act.Text) != "" {
		extKey := conversationKey(cfg.workspace, "teams", act.Conversation.ID)
		endUserID := "teams:" + act.From.ID
		conv, _, _ := strings.Cut(act.Conversation.ID, ";")
		agentID := agentFor(cfg.Routes, cfg.DefaultAgentID, act.ChannelData.Channel.ID, act.ChannelData.Team.ID, conv)
		release, err := g.relaySlot(cfg.workspace)
		if err != nil {
			http.Error(w, err.Error(), http.StatusTooManyRequests)
			return
		}
		threadID, err := g.getOrCreateThread(extKey, agentID, endUserID)
		if err != nil {
			release()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		sub := g.subscribe(threadID)
		runID, err := g.starter.StartThreadRun(threadID, strings.TrimSpace(act.Text))
		if msg := channelReply(err); msg != "" {
			sub.stop()
			g.relay(release, func() {
				g.postTeamsActivity(to, map[string]any{
					"type": "message",
					"text": msg,
				})
			})
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if err != nil {
			sub.stop()
			release()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		stop := g.followRun(runID)
		g.relay(release, func() { defer stop(); g.relayRunToTeams(to, runID, sub) })
	}

	w.WriteHeader(http.StatusAccepted)
}

func (g *Gateway) relayRunToTeams(to teamsConversation, runID string, sub subscription) {
	// The run can outlive the settings it started with, such as a password replaced since.
	send := func(activity map[string]any) error {
		g.mu.RLock()
		cur := g.teams[to.cfg.workspace]
		g.mu.RUnlock()
		if cur == nil {
			log.Printf("teams: workspace %s disconnected Teams while run %s was going, so its conversation hears no more", to.cfg.workspace, runID)
			return errNoConversation
		}
		// The reply's address was checked against the settings of that time. Credentials
		// entered for another bot or signer must not go there.
		if cur.AppID != to.cfg.AppID || cur.OpenIDMetadataURL != to.cfg.OpenIDMetadataURL || cur.RequireRS256 != to.cfg.RequireRS256 {
			log.Printf("teams: workspace %s set up another bot or signer while run %s was going, so its conversation hears no more", to.cfg.workspace, runID)
			return errNoConversation
		}
		now := to
		now.cfg = *cur
		return g.postTeamsActivity(now, activity)
	}
	say := func(text string) { _ = send(map[string]any{"type": "message", "text": text}) }
	ask := func(ev protocol.CanonicalEvent) error {
		switch ev.Type {
		case protocol.EventAuthRequired:
			provider, _ := ev.Payload["provider"].(string)
			connectURL, _ := ev.Payload["connectUrl"].(string)
			return send(map[string]any{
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
			args, _ := ev.Payload["args"].(map[string]any)
			if ev.Payload["approvers"] == "staff" {
				return send(map[string]any{"type": "message", "text": "Waiting for the team to approve " + toolName + "."})
			}
			return send(map[string]any{
				"type": "message",
				"text": "Approval required for " + toolName,
				"attachments": []map[string]any{
					{
						"contentType": "application/vnd.microsoft.card.adaptive",
						"content": map[string]any{
							"type":    "AdaptiveCard",
							"version": "1.4",
							"body":    append([]map[string]any{{"type": "TextBlock", "text": "Approval required: " + toolName, "weight": "Bolder"}}, teamsArgs(toolName, args)...),
							"actions": []map[string]any{
								{"type": "Action.Submit", "title": "Approve", "data": map[string]any{"yaafAction": "approve", "runId": runID, "callId": callID}},
								{"type": "Action.Submit", "title": "Reject", "data": map[string]any{"yaafAction": "reject", "runId": runID, "callId": callID}},
							},
						},
					},
				},
			})
		}
		return nil
	}
	g.follow(runID, sub, relayTo{say, ask})
}

// ChannelStatus summarizes one channel integration for Studio.
type ChannelStatus struct {
	Channel string `json:"channel"`
	// WebhookPath is where the app sends its events, without the last segment.
	WebhookPath       string  `json:"webhookPath,omitempty"`
	Configured        bool    `json:"configured"`
	DefaultAgentID    string  `json:"defaultAgentId,omitempty"`
	AppID             string  `json:"appId,omitempty"`
	TenantID          string  `json:"tenantId,omitempty"`
	APIBaseURL        string  `json:"apiBaseUrl,omitempty"`
	SocketMode        bool    `json:"socketMode,omitempty"`
	ApprovalsChannel  string  `json:"approvalsChannel,omitempty"`
	RequireRS256      bool    `json:"requireRs256,omitempty"`
	OpenIDMetadataURL string  `json:"openIdMetadataUrl,omitempty"`
	Threads           int     `json:"threads"`
	Routes            []Route `json:"routes,omitempty"`
}

// Status reports a workspace's Slack and Teams configuration (never secrets) and mapped thread counts.
func (g *Gateway) Status(ws string) []ChannelStatus {
	g.syncThreads()
	g.mu.RLock()
	defer g.mu.RUnlock()
	suffix := ""
	if ws != DefaultWorkspace {
		suffix = "/" + ws
	}
	slack := ChannelStatus{Channel: "slack", WebhookPath: "/v1/channels/slack" + suffix}
	if c := g.slack[ws]; c != nil {
		slack.Configured = true
		slack.DefaultAgentID = c.DefaultAgentID
		slack.APIBaseURL = c.APIBaseURL
		slack.SocketMode = c.SocketMode
		slack.ApprovalsChannel = c.ApprovalsChannel
		slack.Routes = append([]Route(nil), c.Routes...)
	}
	teams := ChannelStatus{Channel: "teams", WebhookPath: "/v1/channels/teams" + suffix}
	if c := g.teams[ws]; c != nil {
		teams.Configured = true
		teams.DefaultAgentID = c.DefaultAgentID
		teams.AppID = c.AppID
		teams.TenantID = c.TenantID
		teams.RequireRS256 = c.RequireRS256
		teams.OpenIDMetadataURL = c.OpenIDMetadataURL
		teams.Routes = append([]Route(nil), c.Routes...)
	}
	for k := range g.threadMap {
		switch ch, owner := conversationOwner(k); {
		case owner != ws:
		case ch == "slack":
			slack.Threads++
		case ch == "teams":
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
