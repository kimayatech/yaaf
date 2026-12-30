package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/runtime/drivers"
)

// Serverless hosts such as Cloud Run with request-based billing give the server CPU only
// while it answers a request, and stop it when it is idle. A waker makes background work
// run there. It asks Cloud Tasks to call WakePath when the next schedule is due, and
// while anything runs in the background it keeps one request to the server itself open.
//
// It serves one control-plane instance: a request to the public URL may reach another
// one, which can't keep this one awake.

// WakePath answers once this instance has no background work left.
const WakePath = "/v1/wake"

const (
	wakeTokenHeader    = "X-Yaaf-Wake"
	wakeInstanceHeader = "X-Yaaf-Wake-Instance"
	cloudTasksEndpoint = "https://cloudtasks.googleapis.com"

	// Cloud Tasks accepts tasks up to 30 days ahead. A schedule further away than this
	// gets a wake-up in between, which books the next one.
	maxWakeAhead = 28 * 24 * time.Hour

	// Proxies on the way drop connections that are silent for long.
	wakeHeartbeat = time.Minute
	maxWakeRetry  = 30 * time.Second
)

var wakeQueueRe = regexp.MustCompile(`^projects/[^/]+/locations/[^/]+/queues/[^/]+$`)

// WakeConfig sets up a waker.
type WakeConfig struct {
	Queue     string // Cloud Tasks queue: projects/<project>/locations/<region>/queues/<name>
	PublicURL string // where Cloud Tasks and the server itself reach this server

	// For tests: another Cloud Tasks address, which gets no Google credentials.
	Endpoint string
}

type waker struct {
	cfg      WakeConfig
	url      string
	token    string
	instance string
	busy     func() bool
	google   func(context.Context) (string, error)
	client   *http.Client

	minHold     time.Duration // lets work that is about to start show up
	maxHold     time.Duration // below the 30 minutes Cloud Tasks waits for an answer
	maxSelfHold time.Duration // below the hour Cloud Run allows a request
	opened      time.Duration // how long to wait for our own request to arrive
	retry       time.Duration // before sending our own request again; doubles

	mu      sync.Mutex
	holds   int
	opening chan struct{} // closed when the request we sent ourselves arrives
	failing bool          // our last request to ourselves didn't arrive
}

// EnableWake turns the waker on. Call it before Scheduler.Start.
func (s *Server) EnableWake(cfg WakeConfig) error {
	if !wakeQueueRe.MatchString(cfg.Queue) {
		return fmt.Errorf("%q is not a Cloud Tasks queue: use projects/<project>/locations/<region>/queues/<name>", cfg.Queue)
	}
	if !strings.HasPrefix(cfg.PublicURL, "https://") && cfg.Endpoint == "" {
		return fmt.Errorf("Cloud Tasks needs the server's public https address, not %q", cfg.PublicURL)
	}
	mac := hmac.New(sha256.New, s.JWTSecret)
	mac.Write([]byte("yaaf wake"))
	w := &waker{
		cfg:         cfg,
		url:         strings.TrimRight(cfg.PublicURL, "/") + WakePath,
		token:       hex.EncodeToString(mac.Sum(nil)),
		instance:    s.life.instance,
		busy:        s.busyInBackground,
		client:      &http.Client{},
		minHold:     2 * time.Second,
		maxHold:     25 * time.Minute,
		maxSelfHold: 55 * time.Minute,
		opened:      time.Second, // Slack repeats an event that isn't answered within 3
		retry:       time.Second,
	}
	if cfg.Endpoint == "" {
		w.cfg.Endpoint = cloudTasksEndpoint
		var err error
		if w.google, err = drivers.GoogleAccessToken(""); err != nil {
			return err
		}
	}
	s.wake = w
	s.Scheduler.OnNext = w.book
	s.Channels.OnRelay = s.stayAwake
	return nil
}

// busyInBackground reports whether this instance has work that no request waits for.
func (s *Server) busyInBackground() bool {
	return s.life.liveRuns() > 0 || s.background.Load() > 0 || s.Jobs.Busy() || s.Channels.Relaying() ||
		s.pool().delivering() || s.tracePool().delivering() || s.Fleet.Deploying()
}

// inBackground runs f, which no request waits for.
func (s *Server) inBackground(f func()) {
	s.background.Add(1)
	go func() {
		defer s.background.Add(-1)
		f()
	}()
	s.stayAwake()
}

// stayAwake makes sure that a request is open while background work runs. Call it after
// the work is registered and before the request that started it is answered.
func (s *Server) stayAwake() {
	if s.wake != nil && !s.life.isDraining() {
		s.wake.hold()
	}
}

func (w *waker) hold() {
	w.mu.Lock()
	if w.holds > 0 {
		w.mu.Unlock()
		return
	}
	arrived := w.opening
	if arrived == nil {
		arrived = make(chan struct{})
		w.opening = arrived
		go w.callSelf(arrived)
	}
	failing := w.failing
	w.mu.Unlock()
	if failing { // callSelf keeps trying; don't make every caller wait for it
		return
	}
	t := time.NewTimer(w.opened)
	defer t.Stop()
	select {
	case <-arrived:
	case <-t.C:
	}
}

// callSelf sends the request that keeps this instance awake, until it arrives or no work
// is left.
func (w *waker) callSelf(arrived chan struct{}) {
	wait := w.retry
	for attempt := 1; ; attempt++ {
		err := w.post()
		w.mu.Lock()
		if w.opening != arrived { // it arrived; the handler saw to the rest
			w.mu.Unlock()
			return
		}
		if err == nil || !w.busy() {
			w.opening, w.failing = nil, false
			close(arrived)
			w.mu.Unlock()
			return
		}
		w.failing = true
		w.mu.Unlock()
		if attempt == 3 {
			log.Printf("wake: can't keep the server awake for background work, still trying: %v", err)
		}
		time.Sleep(wait)
		wait = min(2*wait, maxWakeRetry)
	}
}

func (w *waker) post() error {
	req, err := http.NewRequest(http.MethodPost, w.url, nil)
	if err != nil {
		return err
	}
	req.Header.Set(wakeTokenHeader, w.token)
	req.Header.Set(wakeInstanceHeader, w.instance)
	resp, err := w.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %s", w.url, resp.Status)
	}
	return nil
}

// handleWake runs due schedules and answers when this instance's background work is done.
func (s *Server) handleWake(rw http.ResponseWriter, r *http.Request) {
	w := s.wake
	if w == nil {
		http.NotFound(rw, r)
		return
	}
	if !hmac.Equal([]byte(r.Header.Get(wakeTokenHeader)), []byte(w.token)) {
		writeErr(rw, http.StatusUnauthorized, "unauthorized")
		return
	}
	if r.Method != http.MethodPost {
		writeErr(rw, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	self := r.Header.Get(wakeInstanceHeader)
	if self != "" && self != w.instance {
		writeErr(rw, http.StatusConflict, "this is another instance")
		return
	}

	w.mu.Lock()
	w.holds++
	if w.opening != nil {
		close(w.opening)
		w.opening = nil
	}
	w.failing = false
	w.mu.Unlock()

	maxHold := w.maxHold
	if self != "" {
		maxHold = w.maxSelfHold
		rw.WriteHeader(http.StatusOK)
	}
	beat := time.Now()
	fired := s.Scheduler.Tick(time.Now())
	started := time.Now()
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		over := s.life.isDraining() || time.Since(started) >= maxHold
		select {
		case <-r.Context().Done():
			over = true
		case <-t.C:
		}
		if self != "" && time.Since(beat) >= wakeHeartbeat {
			beat = time.Now()
			_, _ = rw.Write([]byte("\n"))
			_ = http.NewResponseController(rw).Flush()
		}
		if w.release(over, time.Since(started) >= w.minHold) {
			break
		}
	}
	if w.busy() {
		s.stayAwake() // our time is up, but the work isn't done
	}
	if self != "" {
		return
	}
	// Cloud Tasks repeats a call that fails. Without the next booking, or when this
	// instance stops with work left, nothing else might wake the server again.
	if s.life.isDraining() {
		writeErr(rw, http.StatusServiceUnavailable, "the server is restarting")
		return
	}
	fired += s.Scheduler.Tick(time.Now())
	if err := s.Scheduler.TellNext(); err != nil {
		writeErr(rw, http.StatusServiceUnavailable, "the next wake-up could not be booked")
		return
	}
	writeJSON(rw, http.StatusOK, map[string]any{"fired": fired})
}

// release ends a hold when it is over, or when no work is left. New work is registered
// before hold looks for a request that is open, so one of the two sees the other.
func (w *waker) release(over, settled bool) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !over && (!settled || w.busy()) {
		return false
	}
	w.holds--
	return true
}

// book asks Cloud Tasks to wake the server at next, when a schedule is due.
func (w *waker) book(next time.Time) error {
	if limit := time.Now().Add(maxWakeAhead).UTC().Truncate(24 * time.Hour); next.After(limit) {
		next = limit
	}
	// The name keeps one task per time, address and token, however often it is booked.
	sum := sha256.Sum256([]byte(w.url + "\n" + w.token))
	name := fmt.Sprintf("%s/tasks/wake-%d-%s", w.cfg.Queue, next.Unix(), hex.EncodeToString(sum[:4]))
	body, err := json.Marshal(map[string]any{"task": map[string]any{
		"name":             name,
		"scheduleTime":     next.Add(time.Second).UTC().Format(time.RFC3339),
		"dispatchDeadline": "1800s",
		"httpRequest": map[string]any{
			"url": w.url, "httpMethod": "POST", "headers": map[string]string{wakeTokenHeader: w.token},
		},
	}})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.cfg.Endpoint+"/v2/"+w.cfg.Queue+"/tasks", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if w.google != nil {
		tok, err := w.google(ctx)
		if err != nil {
			return fmt.Errorf("sign in to Google Cloud: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusConflict { // 409: already booked
		return nil
	}
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
	return fmt.Errorf("Cloud Tasks answered %s: %s", resp.Status, strings.TrimSpace(string(msg)))
}
