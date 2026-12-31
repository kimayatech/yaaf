package mcpproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kimayatech/yaaf/runtime/version"
)

// The headers of the Streamable HTTP transport.
const (
	sessionHeader         = "Mcp-Session-Id"
	protocolVersionHeader = "Mcp-Protocol-Version"
	// remoteProtocolVersion is the newest protocol version yaaf asks a tool server for. The
	// server answers with the one it wants to speak.
	remoteProtocolVersion = "2025-06-18"
)

// Remote is yaaf's side of the conversation with one tool server: it starts with initialize,
// and when the server answers with a session id, every later request carries it. A server
// that keeps state between calls (a browser, a shell, a cursor into a result) needs that.
// A server that doesn't answer initialize is spoken to as before, one request at a time.
//
// A Remote is for one run, or one probe. Its methods can be called at the same time.
type Remote struct {
	Client *http.Client
	URL    string
	// SkipInitialize makes the first request go without initialize, for a server that had
	// no session the last time. If the server refuses that request, Remote initializes
	// and asks again.
	SkipInitialize bool

	mu        sync.Mutex
	nextID    atomic.Int64
	tried     bool   // initialize was sent, or skipped
	confirmed bool   // the server answered initialize
	session   string // from the server's answer, "" for none
	protocol  string // the version the server chose
	// unnotified is true while the server has answered initialize and has not yet taken
	// notifications/initialized.
	unnotified  bool
	notifyTries int
	lastSet     func(*http.Request)
}

// Call sends one request and returns the JSON-RPC answer and the HTTP status. set adds the
// caller's headers (credentials, the end user) to every request made for this call.
func (r *Remote) Call(ctx context.Context, method string, params any, limit int64, set func(*http.Request)) ([]byte, int, error) {
	r.mu.Lock()
	if !r.tried {
		if !r.SkipInitialize {
			// A server that can't be reached fails here, once, and not again on the request.
			if err := r.initialize(ctx, set); err != nil {
				r.mu.Unlock()
				return nil, 0, err
			}
		}
		r.tried = true
	} else {
		r.notify(ctx, set)
	}
	session, confirmed := r.current(), r.confirmed
	r.lastSet = set
	r.mu.Unlock()

	raw, status, err := r.post(ctx, method, params, limit, set, session)
	if err != nil {
		return raw, status, err
	}
	// 404 with a session id means the server no longer knows the session. 400 or 404
	// without one, from a server that never answered initialize, can mean it wants one.
	// Either way the request did not run, so it can be sent again.
	forgotten := session.id != "" && status == http.StatusNotFound
	unstarted := session.id == "" && !confirmed && (status == http.StatusBadRequest || status == http.StatusNotFound)
	if !forgotten && !unstarted {
		return raw, status, nil
	}
	r.mu.Lock()
	if r.session == session.id { // nobody else started a new one meanwhile
		r.session, r.confirmed, r.unnotified = "", false, false
		_ = r.initialize(ctx, set) // without a new session, the first answer stands
	}
	again := r.current()
	r.mu.Unlock()
	if again.id == "" {
		return raw, status, nil
	}
	return r.post(ctx, method, params, limit, set, again)
}

// remoteSession is what a request needs to know of the session. It is copied under r.mu, so
// that a request never reads what another call is replacing.
type remoteSession struct{ id, protocol string }

func (r *Remote) current() remoteSession { return remoteSession{r.session, r.protocol} }

// Session reports the server's session id, and whether the server answered initialize at
// all. A server that answered without an id keeps no session.
func (r *Remote) Session() (id string, answered bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.session, r.confirmed
}

// Close tells the server that the session is over, so that it can free what it holds.
func (r *Remote) Close() {
	r.mu.Lock()
	session, set := r.current(), r.lastSet
	r.session = ""
	r.mu.Unlock()
	if session.id == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, r.URL, nil)
	if err != nil {
		return
	}
	r.headers(req, set, session)
	if resp, err := r.Client.Do(req); err == nil {
		resp.Body.Close() // a server may answer 405: it ends sessions on its own
	}
}

// initialize starts a session. r.mu is held. It leaves the Remote without a session when
// the server doesn't answer the way the protocol says: such a server gets plain requests.
// The error is for a server that didn't answer at all.
func (r *Remote) initialize(ctx context.Context, set func(*http.Request)) error {
	params := map[string]any{
		"protocolVersion": remoteProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "yaaf", "version": version.Version},
	}
	r.protocol = ""
	req, err := r.request(ctx, "initialize", params, true, set, remoteSession{})
	if err != nil {
		return err
	}
	resp, err := r.Client.Do(req)
	if err != nil {
		return err
	}
	raw, err := ReadRPCResponse(resp, MaxToolListBytes)
	resp.Body.Close()
	var answer struct {
		Result *struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"result"`
	}
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 || json.Unmarshal(raw, &answer) != nil || answer.Result == nil {
		return nil
	}
	r.confirmed = true
	r.protocol = headerValue(answer.Result.ProtocolVersion)
	r.session = headerValue(resp.Header.Get(sessionHeader))
	r.unnotified, r.notifyTries = true, 0
	r.notify(ctx, set)
	return nil
}

// notifyFor is how long the server gets to take the notification. The run doesn't wait a
// whole request's time for it.
const notifyFor = 5 * time.Second

// notify tells the server that the session is ready for use. r.mu is held. A strict server
// refuses everything else until it has this, so one that got lost is sent once more, before
// the next request. A server that doesn't take it then is used without it.
func (r *Remote) notify(ctx context.Context, set func(*http.Request)) {
	if !r.unnotified {
		return
	}
	r.unnotified = false
	for r.notifyTries < 2 {
		r.notifyTries++
		started := time.Now()
		if r.notifyOnce(ctx, set) {
			return
		}
		// A quick refusal is tried again at once. After a slow one the request goes first,
		// and the next call tries again.
		if time.Since(started) > time.Second {
			r.unnotified = r.notifyTries < 2
			return
		}
	}
}

func (r *Remote) notifyOnce(ctx context.Context, set func(*http.Request)) bool {
	ctx, cancel := context.WithTimeout(ctx, notifyFor)
	defer cancel()
	req, err := r.request(ctx, "notifications/initialized", nil, false, set, r.current())
	if err != nil {
		return false
	}
	resp, err := r.Client.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

func (r *Remote) post(ctx context.Context, method string, params any, limit int64, set func(*http.Request), session remoteSession) ([]byte, int, error) {
	req, err := r.request(ctx, method, params, true, set, session)
	if err != nil {
		return nil, 0, err
	}
	resp, err := r.Client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := ReadRPCResponse(resp, limit)
	return raw, resp.StatusCode, err
}

func (r *Remote) request(ctx context.Context, method string, params any, wantsAnswer bool, set func(*http.Request), session remoteSession) (*http.Request, error) {
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	if wantsAnswer {
		msg["id"] = r.nextID.Add(1)
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", AcceptMCP)
	r.headers(req, set, session)
	return req, nil
}

func (r *Remote) headers(req *http.Request, set func(*http.Request), session remoteSession) {
	if set != nil {
		set(req)
	}
	if session.id != "" {
		req.Header.Set(sessionHeader, session.id)
	}
	if session.protocol != "" && req.Header.Get(protocolVersionHeader) == "" {
		req.Header.Set(protocolVersionHeader, session.protocol)
	}
}

// headerValue returns v if it can go in a header as the protocol asks (visible ASCII, and
// of a sane length), otherwise "".
func headerValue(v string) string {
	v = strings.TrimSpace(v)
	if len(v) > 1024 {
		return ""
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x21 || v[i] > 0x7e {
			return ""
		}
	}
	return v
}
