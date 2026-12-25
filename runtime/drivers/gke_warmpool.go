package drivers

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// WarmPod represents a pre-booted, idle gVisor sandbox pod waiting to be claimed for a turn.
type WarmPod struct {
	Name      string
	Harness   string
	Namespace string
	CreatedAt time.Time
}

// PodLifecycle abstracts Kubernetes pod creation & deletion for the WarmPodPool controller.
type PodLifecycle interface {
	SpawnWarmPod(ctx context.Context, harness string) (WarmPod, error)
	DeletePod(ctx context.Context, pod WarmPod) error
}

// DefaultWarmPodMaxAge is the maximum age of an idle warm pod before Claim
// discards it and picks a fresher pod (kept safely below the pod's 3600s activeDeadlineSeconds).
const DefaultWarmPodMaxAge = 50 * time.Minute

// WarmPodPool maintains pre-booted idle gVisor pods per native harness for sub-second
// cold-start claim times, recycling every claimed pod after execution for strict isolation.
type WarmPodPool struct {
	mu            sync.Mutex
	targetSize    int
	maxAge        time.Duration
	lifecycle     PodLifecycle
	idleByHarness map[string][]WarmPod
	inflight      map[string]int
	claimedTotal  int64
	recycledTotal int64
	closed        bool
	poolCtx       context.Context
	poolCancel    context.CancelFunc
	wg            sync.WaitGroup
}

func NewWarmPodPool(targetSize int, lifecycle PodLifecycle) *WarmPodPool {
	if targetSize <= 0 {
		targetSize = 2
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &WarmPodPool{
		targetSize:    targetSize,
		maxAge:        DefaultWarmPodMaxAge,
		lifecycle:     lifecycle,
		idleByHarness: make(map[string][]WarmPod),
		inflight:      make(map[string]int),
		poolCtx:       ctx,
		poolCancel:    cancel,
	}
}

// EnsureWarm fills the pool for each requested harness up to targetSize, accounting
// for in-flight spawns so concurrent callers never stampede past targetSize.
func (p *WarmPodPool) EnsureWarm(ctx context.Context, harnesses ...string) error {
	for _, h := range harnesses {
		for {
			p.mu.Lock()
			if p.closed {
				p.mu.Unlock()
				return nil
			}
			need := p.targetSize - (len(p.idleByHarness[h]) + p.inflight[h])
			if need <= 0 {
				p.mu.Unlock()
				break
			}
			p.inflight[h]++
			p.mu.Unlock()

			pod, err := p.lifecycle.SpawnWarmPod(ctx, h)

			p.mu.Lock()
			p.inflight[h]--
			if err != nil {
				p.mu.Unlock()
				return fmt.Errorf("warm pool spawn (%s): %w", h, err)
			}
			if p.closed {
				p.mu.Unlock()
				_ = p.lifecycle.DeletePod(context.Background(), pod)
				return nil
			}
			p.idleByHarness[h] = append(p.idleByHarness[h], pod)
			p.mu.Unlock()
		}
	}
	return nil
}

func (p *WarmPodPool) triggerReplenish(harness string) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.wg.Add(1)
	p.mu.Unlock()
	go func() {
		defer p.wg.Done()
		_ = p.EnsureWarm(p.poolCtx, harness)
	}()
}

// Claim pops a ready warm pod immediately (or spawns on demand if pool is empty)
// and triggers background replenishment on both hits and cold misses.
func (p *WarmPodPool) Claim(ctx context.Context, harness string) (WarmPod, bool, error) {
	var expired []WarmPod
	var claimed WarmPod
	hit := false

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return WarmPod{}, false, fmt.Errorf("warm pool is drained")
	}
	list := p.idleByHarness[harness]
	now := time.Now()
	for len(list) > 0 {
		candidate := list[0]
		list = list[1:]
		if p.maxAge > 0 && !candidate.CreatedAt.IsZero() && now.Sub(candidate.CreatedAt) > p.maxAge {
			expired = append(expired, candidate)
			continue
		}
		claimed = candidate
		hit = true
		p.claimedTotal++
		break
	}
	p.idleByHarness[harness] = list
	p.mu.Unlock()

	for _, stale := range expired {
		go func(pod WarmPod) {
			_ = p.lifecycle.DeletePod(context.Background(), pod)
		}(stale)
	}

	if hit {
		p.triggerReplenish(harness)
		return claimed, true, nil
	}

	pod, err := p.lifecycle.SpawnWarmPod(ctx, harness)
	if err != nil {
		return WarmPod{}, false, err
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = p.lifecycle.DeletePod(context.Background(), pod)
		return WarmPod{}, false, fmt.Errorf("warm pool is drained")
	}
	p.claimedTotal++
	p.mu.Unlock()

	// Replenish asynchronously after a cold miss so subsequent turns hit warm pods.
	p.triggerReplenish(harness)
	return pod, false, nil
}

// Recycle destroys a used pod after a turn finishes (never reuses tainted sandbox pods).
func (p *WarmPodPool) Recycle(ctx context.Context, pod WarmPod) error {
	if err := p.lifecycle.DeletePod(ctx, pod); err != nil {
		return err
	}
	p.mu.Lock()
	p.recycledTotal++
	p.mu.Unlock()
	return nil
}

func (p *WarmPodPool) Stats(harness string) (idle int, claimed int64, recycled int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.idleByHarness[harness]), p.claimedTotal, p.recycledTotal
}

// Drain stops background replenishment, waits for in-flight spawns (bounded by ctx),
// and deletes every idle warm pod currently held by the pool.
func (p *WarmPodPool) Drain(ctx context.Context) {
	p.mu.Lock()
	p.closed = true
	var all []WarmPod
	for h, list := range p.idleByHarness {
		all = append(all, list...)
		delete(p.idleByHarness, h)
	}
	p.mu.Unlock()

	p.poolCancel()

	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}

	// Pick up any pod that might have raced before closed was observed.
	p.mu.Lock()
	for h, list := range p.idleByHarness {
		all = append(all, list...)
		delete(p.idleByHarness, h)
	}
	p.mu.Unlock()

	for _, pod := range all {
		_ = p.lifecycle.DeletePod(ctx, pod)
	}
}
