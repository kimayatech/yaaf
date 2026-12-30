package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// Webhook deliveries run on a bounded pool shared by every tenant. Each
// subscription has its own queue and may use at most webhookPerHookWorkers of
// the pool's workers at once, and workers are handed out round-robin across
// subscriptions, so one slow or hanging endpoint can hold at most a small
// share of the pool and never starves the other tenants' deliveries. Retries
// wait on a timer instead of holding a worker, and a waiting retry counts
// against its subscription's queue, so timers are bounded too.
const (
	webhookWorkers        = 8
	webhookPerHookWorkers = 2
	webhookQueueLen       = 1024 // queued + waiting retries, all subscriptions
	webhookPerHookQueue   = 128  // queued + waiting retries, one subscription
	webhookDeliverTimeout = 10 * time.Second
)

type poolLimits struct{ workers, perHookWorkers, queue, perHookQueue int }

var webhookLimits = poolLimits{webhookWorkers, webhookPerHookWorkers, webhookQueueLen, webhookPerHookQueue}

type webhookJob struct {
	hook    enterprise.Webhook
	ev      WebhookEvent
	attempt int
	run     *RunRecord // for trace exports, whose pool works the same way
}

type hookQueue struct {
	pending []webhookJob
	running int
	waiting int // retries sitting on a timer
}

type webhookPool struct {
	what    string // for the log
	limits  poolLimits
	deliver func(context.Context, webhookJob) (int, error)
	// noRetry, when set, is told of a failed job that is dropped because the queue has no
	// room for its retry. enqueue's callers learn of the other drops from its result.
	noRetry func(webhookJob)

	ctx    context.Context // cancelled by Close once its deadline passes
	cancel context.CancelFunc

	mu      sync.Mutex
	hooks   map[string]*hookQueue
	order   []string // subscriptions with pending jobs, round-robin
	total   int      // pending + waiting over all subscriptions
	free    int      // idle worker slots
	timers  map[*time.Timer]struct{}
	closed  bool
	running sync.WaitGroup
	idle    chan struct{} // closed when the pool drains after Close
}

func newWebhookPool(deliver func(context.Context, webhookJob) (int, error)) *webhookPool {
	return newPool("webhook", webhookLimits, deliver)
}

func newPool(what string, limits poolLimits, deliver func(context.Context, webhookJob) (int, error)) *webhookPool {
	ctx, cancel := context.WithCancel(context.Background())
	return &webhookPool{
		what:    what,
		limits:  limits,
		deliver: deliver,
		ctx:     ctx,
		cancel:  cancel,
		hooks:   map[string]*hookQueue{},
		free:    limits.workers,
		timers:  map[*time.Timer]struct{}{},
	}
}

func (s *Server) pool() *webhookPool {
	s.webhookPoolOnce.Do(func() {
		s.webhookPool = newWebhookPool(func(ctx context.Context, j webhookJob) (int, error) {
			return s.deliverWebhookOnce(ctx, j.hook, j.ev)
		})
	})
	return s.webhookPool
}

func (s *Server) enqueueWebhook(j webhookJob) {
	s.pool().enqueue(j, false)
	s.stayAwake()
}

// delivering reports whether deliveries are queued, in flight or waiting for a retry.
func (p *webhookPool) delivering() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.free < p.limits.workers || p.total > 0
}

// enqueue adds j to its subscription's queue. fromRetry marks a job whose
// slot was already counted while its timer waited. It reports false when the queue is
// full and j is dropped.
func (p *webhookPool) enqueue(j webhookJob, fromRetry bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.enqueueLocked(j, fromRetry)
}

func (p *webhookPool) enqueueLocked(j webhookJob, fromRetry bool) bool {
	q := p.hooks[j.hook.ID]
	if fromRetry && q != nil {
		q.waiting--
		p.total--
	}
	if p.closed {
		p.gcLocked(j.hook.ID)
		return true // shutting down
	}
	if q == nil {
		q = &hookQueue{}
		p.hooks[j.hook.ID] = q
	}
	if p.total >= p.limits.queue || len(q.pending)+q.waiting >= p.limits.perHookQueue {
		log.Printf("%s %s: delivery queue full, dropping %s (%s)", p.what, j.hook.ID, j.ev.ID, j.ev.Type)
		p.gcLocked(j.hook.ID)
		return false
	}
	if len(q.pending) == 0 {
		p.order = append(p.order, j.hook.ID)
	}
	q.pending = append(q.pending, j)
	p.total++
	p.pumpLocked()
	return true
}

// pumpLocked starts deliveries while there are idle workers and some
// subscription with queued jobs is under its share of the pool.
func (p *webhookPool) pumpLocked() {
	for p.free > 0 {
		started := false
		for i := 0; i < len(p.order); i++ {
			id := p.order[i]
			q := p.hooks[id]
			if q.running >= p.limits.perHookWorkers {
				continue
			}
			j := q.pending[0]
			q.pending = q.pending[1:]
			q.running++
			p.total--
			p.free--
			// Rotate: this subscription goes to the back of the line (or
			// leaves it when it has nothing more queued).
			p.order = append(p.order[:i], p.order[i+1:]...)
			if len(q.pending) > 0 {
				p.order = append(p.order, id)
			}
			p.running.Add(1)
			go p.run(j)
			started = true
			break
		}
		if !started {
			return
		}
	}
}

func (p *webhookPool) run(j webhookJob) {
	defer p.running.Done()
	ctx, cancel := context.WithTimeout(p.ctx, webhookDeliverTimeout)
	status, err := p.deliver(ctx, j)
	cancel()

	noRoom := false
	defer func() { // after unlocking
		if noRoom && p.noRetry != nil {
			p.noRetry(j)
		}
	}()
	p.mu.Lock()
	defer p.mu.Unlock()
	q := p.hooks[j.hook.ID]
	q.running--
	p.free++
	if err != nil {
		// A 4xx other than 408/429 won't succeed on retry.
		retryable := status == 0 || status >= 500 || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests
		switch {
		case p.closed:
			log.Printf("%s %s: shutting down, dropping %s (%s): %v", p.what, j.hook.ID, j.ev.ID, j.ev.Type, err)
		case !retryable || j.attempt >= len(webhookRetryDelays):
			log.Printf("%s %s: giving up on %s (%s): %v", p.what, j.hook.ID, j.ev.ID, j.ev.Type, err)
		case p.total >= p.limits.queue || len(q.pending)+q.waiting >= p.limits.perHookQueue:
			noRoom = true
			log.Printf("%s %s: retry queue full, dropping %s (%s): %v", p.what, j.hook.ID, j.ev.ID, j.ev.Type, err)
		default:
			next := j
			next.attempt++
			q.waiting++
			p.total++
			var t *time.Timer
			t = time.AfterFunc(webhookRetryDelays[j.attempt], func() {
				p.mu.Lock()
				defer p.mu.Unlock()
				// Close forgets every timer (and the slot it held); a timer
				// that fired just before that must not re-queue.
				if _, live := p.timers[t]; live {
					delete(p.timers, t)
					p.enqueueLocked(next, true)
				}
			})
			p.timers[t] = struct{}{}
		}
	}
	p.gcLocked(j.hook.ID)
	p.pumpLocked()
	p.signalIdleLocked()
}

// gcLocked forgets a subscription's queue once nothing refers to it.
func (p *webhookPool) gcLocked(id string) {
	if q := p.hooks[id]; q != nil && len(q.pending) == 0 && q.running == 0 && q.waiting == 0 {
		delete(p.hooks, id)
	}
}

func (p *webhookPool) signalIdleLocked() {
	if p.closed && p.idle != nil && p.total == 0 && p.free == p.limits.workers {
		close(p.idle)
		p.idle = nil
	}
}

// Close stops taking new deliveries and drops waiting retries, then lets
// queued and in-flight deliveries finish until ctx is done, when it cancels
// whatever is still running and waits for it to return.
func (p *webhookPool) Close(ctx context.Context) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	for t := range p.timers {
		t.Stop()
	}
	// Waiting retries are dropped: release the slots they held.
	for id, q := range p.hooks {
		p.total -= q.waiting
		q.waiting = 0
		p.gcLocked(id)
	}
	p.timers = map[*time.Timer]struct{}{}
	idle := make(chan struct{})
	p.idle = idle
	p.signalIdleLocked()
	p.mu.Unlock()

	var err error
	select {
	case <-idle:
	case <-ctx.Done():
		err = ctx.Err()
		p.mu.Lock()
		for id, q := range p.hooks {
			p.total -= len(q.pending)
			q.pending = nil
			p.gcLocked(id)
		}
		p.order = nil
		p.mu.Unlock()
	}
	p.cancel()
	p.running.Wait()
	return err
}

// Close stops the server's background work: the delivery of webhooks and of workspaces'
// traces, and their retry timers. Deliveries still running when ctx is done are
// cancelled. It is safe to call more than once.
func (s *Server) Close(ctx context.Context) error {
	traces := make(chan error, 1)
	go func() { traces <- s.tracePool().Close(ctx) }()
	return errors.Join(s.pool().Close(ctx), <-traces)
}
