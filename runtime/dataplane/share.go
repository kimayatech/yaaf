package dataplane

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"

	"github.com/kimayatech/yaaf/runtime/llmproxy"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
)

// A worker in the cloud calls back to one public address, behind which there may be
// several control-plane instances. The one that gets the call may not be the one running
// the turn, so runs with such workers are shared:
//
//   - Model calls are answered by whichever instance gets them. They only need the
//     upstream address and key.
//   - Tool calls are forwarded to the instance running the turn. It has the turn's files,
//     and knows about its approvals, sign-ins and delegated runs.
//
// What is shared is encrypted with a key made from the run's session token, and stored
// under a hash of it. Whoever can read the store but doesn't have the token learns
// nothing from it.

// SessionSharer connects control-plane instances.
type SessionSharer interface {
	// ShareSession stores data under id for as long as the run lasts.
	ShareSession(ctx context.Context, id string, data []byte) (stop func(), err error)
	// FindSession returns what an instance shares under id, and which one it is.
	FindSession(ctx context.Context, id string) (data []byte, owner string, found bool, err error)
	// Forward gives payload to owner's AnswerForwarded and returns the answer.
	Forward(ctx context.Context, owner string, payload []byte) ([]byte, error)
}

// sharing is common to a plane and its WithDriver views.
type sharing struct {
	mu     sync.RWMutex
	sharer SessionSharer
	tokens map[string]string // session id -> token, for the runs shared from here
}

// SetSessionSharer lets other instances answer callbacks for this one's runs.
func (ap *AgentPlane) SetSessionSharer(s SessionSharer) {
	ap.shared.mu.Lock()
	ap.shared.sharer = s
	ap.shared.mu.Unlock()
}

func (sh *sharing) get() SessionSharer {
	if sh == nil {
		return nil
	}
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	return sh.sharer
}

// shareSession makes a run's session usable on every instance until stop is called.
func (ap *AgentPlane) shareSession(ctx context.Context, sess *llmproxy.Session) (stop func()) {
	sharer := ap.shared.get()
	if sharer == nil || !ap.ServesRemoteWorkers() {
		return func() {}
	}
	id, seal := sessionID(sess.Token), newSealer(sess.Token)
	raw, err := json.Marshal(sess)
	if err == nil {
		raw, err = seal.seal(raw)
	}
	var unshare func()
	if err == nil {
		unshare, err = sharer.ShareSession(ctx, id, raw)
	}
	if err != nil {
		// Callbacks that reach this instance still work.
		log.Printf("run %s: sharing it with other instances: %v", sess.RunID, err)
		return func() {}
	}
	ap.shared.mu.Lock()
	ap.shared.tokens[id] = sess.Token
	ap.shared.mu.Unlock()
	return func() {
		ap.shared.mu.Lock()
		delete(ap.shared.tokens, id)
		ap.shared.mu.Unlock()
		unshare()
	}
}

func (ap *AgentPlane) findSession(ctx context.Context, token string) (*llmproxy.Session, string, error) {
	sharer := ap.shared.get()
	if sharer == nil || token == "" {
		return nil, "", nil
	}
	raw, owner, found, err := sharer.FindSession(ctx, sessionID(token))
	if err != nil || !found {
		return nil, "", err
	}
	if raw, err = newSealer(token).open(raw); err != nil {
		return nil, "", err
	}
	var sess llmproxy.Session
	if err := json.Unmarshal(raw, &sess); err != nil {
		return nil, "", err
	}
	return &sess, owner, nil
}

const sharingUnavailable = "can't look up the run right now; try again"

func (ap *AgentPlane) serveLLM(w http.ResponseWriter, r *http.Request) {
	token := llmproxy.SessionToken(r)
	if ap.llmProxy.HasSession(token) {
		ap.llmProxy.Handler().ServeHTTP(w, r)
		return
	}
	sess, _, err := ap.findSession(r.Context(), token)
	if err != nil {
		log.Printf("worker proxy: %v", err)
		http.Error(w, sharingUnavailable, http.StatusServiceUnavailable)
		return
	}
	ap.llmProxy.ServeSession(w, r, sess)
}

type forwardedCall struct {
	Session string `json:"session"`
	Body    []byte `json:"body"` // sealed
}

type forwardedAnswer struct {
	Status      int    `json:"status"`
	ContentType string `json:"contentType,omitempty"`
	Body        []byte `json:"body"`
}

func (ap *AgentPlane) serveMCP(w http.ResponseWriter, r *http.Request) {
	token := mcpproxy.SessionToken(r)
	if r.Method != http.MethodPost || ap.mcpProxy.HasSession(token) {
		ap.mcpProxy.Handler().ServeHTTP(w, r)
		return
	}
	sess, owner, err := ap.findSession(r.Context(), token)
	if err != nil {
		log.Printf("worker proxy: %v", err)
		http.Error(w, sharingUnavailable, http.StatusServiceUnavailable)
		return
	}
	if sess == nil {
		ap.mcpProxy.Handler().ServeHTTP(w, r) // answers 401
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, mcpproxy.MaxRequestBytes))
	if err != nil {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	stop := mcpproxy.KeepAlive(w)
	defer stop()
	ans, err := ap.forward(r.Context(), owner, token, body)
	started := stop()
	if err != nil {
		if r.Context().Err() == nil {
			log.Printf("run %s: forwarding a tool call: %v", sess.RunID, err)
		}
		const msg = "the server instance running this turn can't be reached"
		if started { // too late for a status
			var req struct {
				ID json.RawMessage `json:"id"`
			}
			_ = json.Unmarshal(body, &req)
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32000, "message": msg}})
			return
		}
		http.Error(w, msg, http.StatusBadGateway)
		return
	}
	if ans.ContentType != "" {
		w.Header().Set("Content-Type", ans.ContentType)
	}
	if !started {
		w.WriteHeader(ans.Status)
	}
	_, _ = w.Write(ans.Body)
}

func (ap *AgentPlane) forward(ctx context.Context, owner, token string, body []byte) (forwardedAnswer, error) {
	var ans forwardedAnswer
	seal := newSealer(token)
	sealed, err := seal.seal(body)
	if err != nil {
		return ans, err
	}
	payload, err := json.Marshal(forwardedCall{Session: sessionID(token), Body: sealed})
	if err != nil {
		return ans, err
	}
	raw, err := ap.shared.get().Forward(ctx, owner, payload)
	if err != nil {
		return ans, err
	}
	if raw, err = seal.open(raw); err != nil {
		return ans, err
	}
	return ans, json.Unmarshal(raw, &ans)
}

// AnswerForwarded runs a tool call another instance received for a run on this one.
func (ap *AgentPlane) AnswerForwarded(ctx context.Context, payload []byte) ([]byte, error) {
	var call forwardedCall
	if err := json.Unmarshal(payload, &call); err != nil {
		return nil, err
	}
	ap.shared.mu.RLock()
	token, ok := ap.shared.tokens[call.Session]
	ap.shared.mu.RUnlock()
	if !ok {
		return nil, errors.New("the run has ended")
	}
	seal := newSealer(token)
	body, err := seal.open(call.Body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/mcp", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := &answerRecorder{header: http.Header{}, status: http.StatusOK}
	ap.mcpProxy.Handler().ServeHTTP(rec, req)
	out, err := json.Marshal(forwardedAnswer{Status: rec.status, ContentType: rec.header.Get("Content-Type"), Body: rec.body.Bytes()})
	if err != nil {
		return nil, err
	}
	return seal.seal(out)
}

type answerRecorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (a *answerRecorder) Header() http.Header         { return a.header }
func (a *answerRecorder) WriteHeader(status int)      { a.status = status }
func (a *answerRecorder) Write(b []byte) (int, error) { return a.body.Write(b) }

func sessionID(token string) string {
	sum := sha256.Sum256([]byte("yaaf session id\x00" + strings.TrimSpace(token)))
	return hex.EncodeToString(sum[:])
}

// sealer encrypts with AES-256-GCM. Session tokens are 192 random bits, so a hash of one
// is as good a key as any.
type sealer struct{ key [32]byte }

func newSealer(token string) sealer {
	return sealer{sha256.Sum256([]byte("yaaf session key\x00" + strings.TrimSpace(token)))}
}

func (s sealer) aead() (cipher.AEAD, error) {
	block, err := aes.NewCipher(s.key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (s sealer) seal(plain []byte) ([]byte, error) {
	a, err := s.aead()
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, a.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return a.Seal(nonce, nonce, plain, nil), nil
}

func (s sealer) open(sealed []byte) ([]byte, error) {
	a, err := s.aead()
	if err != nil {
		return nil, err
	}
	if len(sealed) < a.NonceSize() {
		return nil, errors.New("sealed data is too short")
	}
	return a.Open(nil, sealed[:a.NonceSize()], sealed[a.NonceSize():], nil)
}
