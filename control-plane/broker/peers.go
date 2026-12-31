package broker

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Peers lets control-plane instances work together through Redis: an instance can lease
// a key to say "I have this", and call the instance that does. Calls go through Redis,
// not over the network between instances, because platforms such as Cloud Run give an
// instance no address of its own.
//
// Redis holds what a run needs while it lasts and nothing that must survive a restart.
// Callers encrypt anything secret.
type Peers struct {
	ID    string // this instance, new on every start
	rc    *RedisRESPClient
	times peerTimes

	mu       sync.Mutex
	handlers map[string]PeerHandler
	leases   map[string]*heldLease
	calls    map[string]context.CancelFunc // being handled, or handled within the last minute
}

// PeerHandler answers a call from another instance. ctx ends when the caller gives up.
type PeerHandler func(ctx context.Context, payload []byte) ([]byte, error)

// ErrPeerGone means the instance that had to answer has stopped.
var ErrPeerGone = errors.New("the server instance running this turn has stopped")

type peerTimes struct {
	leaseTTL, leaseRenew time.Duration
	poll                 time.Duration // longest a blocking read waits; also how often a caller checks the peer
	ack                  time.Duration // when an unanswered call is sent again
}

var defaultPeerTimes = peerTimes{leaseTTL: 20 * time.Second, leaseRenew: 5 * time.Second, poll: 2 * time.Second, ack: 5 * time.Second}

// lease is a value this instance keeps alive in Redis: under a key of its own, or as an
// entry of a list.
type lease struct{ list, key, value string }

// heldLease is a lease of this instance. renewing is held while it is written or removed,
// so that a renewal can't bring it back after its release.
type heldLease struct {
	lease
	renewing sync.Mutex
}

type peerMessage struct {
	ID      string `json:"id"`
	From    string `json:"from,omitempty"`
	Method  string `json:"method,omitempty"`
	Payload []byte `json:"payload,omitempty"`
	Cancel  bool   `json:"cancel,omitempty"`
}

type peerReply struct {
	Ack     bool   `json:"ack,omitempty"` // received; the answer follows
	Payload []byte `json:"payload,omitempty"`
	Error   string `json:"error,omitempty"`
}

func newPeers(rc *RedisRESPClient, times peerTimes) *Peers {
	return &Peers{ID: randomPeerID(), rc: rc, times: times,
		handlers: map[string]PeerHandler{}, leases: map[string]*heldLease{}, calls: map[string]context.CancelFunc{}}
}

func randomPeerID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func peerKey(id string) string  { return "yaaf:peer:" + id }
func inboxKey(id string) string { return "yaaf:peer:" + id + ":in" }
func replyKey(id string) string { return "yaaf:peer-reply:" + id }

// Handle registers the function that answers calls to method.
func (p *Peers) Handle(method string, h PeerHandler) {
	p.mu.Lock()
	p.handlers[method] = h
	p.mu.Unlock()
}

func (p *Peers) start(ctx context.Context) error {
	if _, err := p.Lease(ctx, peerKey(p.ID), p.ID); err != nil {
		return err
	}
	go p.renewLeases(ctx)
	go p.receive(ctx)
	return nil
}

// Lease stores a value under key for as long as this instance lives, or until release.
func (p *Peers) Lease(ctx context.Context, key, value string) (release func(), err error) {
	return p.hold(ctx, lease{key: key, value: value})
}

// Announce is Lease for an entry of a list, which Announced reads as a whole. Use a key
// no other instance uses in the list.
func (p *Peers) Announce(ctx context.Context, list, key, value string) (release func(), err error) {
	return p.hold(ctx, lease{list, key, value})
}

func (p *Peers) hold(ctx context.Context, l lease) (release func(), err error) {
	if err := p.putLease(ctx, l); err != nil {
		return nil, err
	}
	id := l.list + "\x00" + l.key
	p.mu.Lock()
	held := &heldLease{lease: l}
	p.leases[id] = held
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		ours := p.leases[id] == held
		if ours {
			delete(p.leases, id)
		}
		p.mu.Unlock()
		if ours {
			held.renewing.Lock()
			defer held.renewing.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = p.dropLease(ctx, l)
		}
	}, nil
}

// announceScript stores ARGV[2] as entry ARGV[1] of a list, good for ARGV[3] ms.
const announceScript = `local t = redis.call('TIME')
local ends = t[1] * 1000 + math.floor(t[2] / 1000) + ARGV[3]
redis.call('HSET', KEYS[1], ARGV[1], string.format('%.0f', ends) .. ' ' .. ARGV[2])
if redis.call('PTTL', KEYS[1]) < tonumber(ARGV[3]) then redis.call('PEXPIRE', KEYS[1], ARGV[3]) end
return 1`

// announcedScript returns a list's entries (or only entry ARGV[1]) that are still good,
// and drops the others.
const announcedScript = `local t = redis.call('TIME')
local now = t[1] * 1000 + math.floor(t[2] / 1000)
local all
if ARGV[1] then
  local v = redis.call('HGET', KEYS[1], ARGV[1])
  all = v and {ARGV[1], v} or {}
else
  all = redis.call('HGETALL', KEYS[1])
end
local out = {}
for i = 1, #all, 2 do
  local gap = string.find(all[i + 1], ' ', 1, true)
  if tonumber(string.sub(all[i + 1], 1, gap - 1)) > now then
    out[#out + 1] = all[i]
    out[#out + 1] = string.sub(all[i + 1], gap + 1)
  else
    redis.call('HDEL', KEYS[1], all[i])
  end
end
return out`

func (p *Peers) putLease(ctx context.Context, l lease) error {
	ttl := strconv.FormatInt(p.times.leaseTTL.Milliseconds(), 10)
	var err error
	if l.list == "" {
		_, err = p.rc.call(ctx, "SET", l.key, l.value, "PX", ttl)
	} else {
		_, err = p.rc.call(ctx, "EVAL", announceScript, "1", l.list, l.key, l.value, ttl)
	}
	return err
}

func (p *Peers) dropLease(ctx context.Context, l lease) error {
	var err error
	if l.list == "" {
		_, err = p.rc.call(ctx, "DEL", l.key)
	} else {
		_, err = p.rc.call(ctx, "HDEL", l.list, l.key)
	}
	return err
}

// Announced returns the entries of a list that live instances keep there. With key, it
// returns only that entry.
func (p *Peers) Announced(ctx context.Context, list string, key ...string) (map[string]string, error) {
	v, err := p.rc.call(ctx, append([]string{"EVAL", announcedScript, "1", list}, key...)...)
	if err != nil {
		return nil, err
	}
	flat, _ := v.([]any)
	out := make(map[string]string, len(flat)/2)
	for i := 0; i+1 < len(flat); i += 2 {
		k, _ := flat[i].(string)
		out[k], _ = flat[i+1].(string)
	}
	return out, nil
}

// Leased returns the value an instance leases under key.
func (p *Peers) Leased(ctx context.Context, key string) (value string, ok bool, err error) {
	v, err := p.rc.call(ctx, "GET", key)
	if err != nil {
		return "", false, err
	}
	value, ok = v.(string)
	return value, ok, nil
}

func (p *Peers) renewLeases(ctx context.Context) {
	t := time.NewTicker(p.times.leaseRenew)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		p.mu.Lock()
		held := make(map[string]*heldLease, len(p.leases))
		for k, v := range p.leases {
			held[k] = v
		}
		p.mu.Unlock()
		// A few at a time, so one slow answer doesn't let the others expire.
		var wg sync.WaitGroup
		slots := make(chan struct{}, 8)
		for id, l := range held {
			wg.Add(1)
			slots <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-slots }()
				l.renewing.Lock()
				defer l.renewing.Unlock()
				p.mu.Lock()
				still := p.leases[id] == l
				p.mu.Unlock()
				if !still {
					return
				}
				rctx, cancel := context.WithTimeout(ctx, p.times.leaseRenew)
				defer cancel()
				if err := p.putLease(rctx, l.lease); err != nil && ctx.Err() == nil {
					log.Printf("peers: renewing a lease: %v", err)
				}
			}()
		}
		wg.Wait()
	}
}

// Call asks another instance to run method and returns its answer.
func (p *Peers) Call(ctx context.Context, peer, method string, payload []byte) ([]byte, error) {
	id := randomPeerID()
	msg := peerMessage{ID: id, From: p.ID, Method: method, Payload: payload}
	// The call may have arrived whatever went wrong here, so tell the peer to stop.
	giveUp := func(err error) error {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = p.send(cctx, peer, peerMessage{ID: id, Cancel: true})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if err := p.send(ctx, peer, msg); err != nil {
		return nil, giveUp(err)
	}
	sent, tries, acked := time.Now(), 1, false
	for {
		raw, err := p.rc.blockingPop(ctx, replyKey(id), p.times.poll)
		if err != nil || ctx.Err() != nil {
			return nil, giveUp(err)
		}
		if raw != "" {
			var rep peerReply
			if err := json.Unmarshal([]byte(raw), &rep); err != nil {
				return nil, err
			}
			if rep.Ack {
				acked = true
				continue
			}
			if rep.Error != "" {
				return nil, errors.New(rep.Error)
			}
			return rep.Payload, nil
		}
		if _, alive, err := p.Leased(ctx, peerKey(peer)); err != nil {
			return nil, giveUp(err)
		} else if !alive {
			return nil, ErrPeerGone
		}
		// A message is lost if the peer's connection broke while it was being
		// delivered. The peer ignores a second copy.
		if !acked && time.Since(sent) > p.times.ack {
			if tries++; tries > 3 {
				return nil, fmt.Errorf("the server instance running this turn did not answer")
			}
			if err := p.send(ctx, peer, msg); err != nil {
				return nil, giveUp(err)
			}
			sent = time.Now()
		}
	}
}

func (p *Peers) send(ctx context.Context, peer string, msg peerMessage) error {
	if _, alive, err := p.Leased(ctx, peerKey(peer)); err != nil {
		return err
	} else if !alive {
		return ErrPeerGone
	}
	return p.push(ctx, inboxKey(peer), msg)
}

// push appends to a list that expires if nobody reads it.
func (p *Peers) push(ctx context.Context, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := p.rc.call(ctx, "RPUSH", key, string(b)); err != nil {
		return err
	}
	_, err = p.rc.call(ctx, "EXPIRE", key, "60")
	return err
}

func (p *Peers) receive(ctx context.Context) {
	for ctx.Err() == nil {
		raw, err := p.rc.blockingPop(ctx, inboxKey(p.ID), p.times.poll)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("peers: %v", err)
				select {
				case <-time.After(time.Second):
				case <-ctx.Done():
				}
			}
			continue
		}
		var msg peerMessage
		if raw == "" || json.Unmarshal([]byte(raw), &msg) != nil {
			continue
		}
		p.mu.Lock()
		stop, known := p.calls[msg.ID]
		h := p.handlers[msg.Method]
		if msg.Cancel {
			if !known { // the call itself may still arrive
				p.calls[msg.ID] = func() {}
				p.forgetCall(msg.ID)
			}
			p.mu.Unlock()
			if known {
				stop()
			}
			continue
		}
		if known {
			p.mu.Unlock()
			continue
		}
		cctx, cancel := context.WithCancel(ctx)
		p.calls[msg.ID] = cancel
		p.mu.Unlock()
		go p.answer(cctx, cancel, h, msg)
	}
}

// forgetCall drops a call once no second copy of it can arrive.
func (p *Peers) forgetCall(id string) {
	time.AfterFunc(time.Minute, func() {
		p.mu.Lock()
		delete(p.calls, id)
		p.mu.Unlock()
	})
}

func (p *Peers) answer(ctx context.Context, cancel context.CancelFunc, h PeerHandler, msg peerMessage) {
	defer p.forgetCall(msg.ID)
	defer cancel()
	reply := func(r peerReply) {
		for try := 0; try < 3; try++ {
			rctx, done := context.WithTimeout(context.Background(), 10*time.Second)
			err := p.push(rctx, replyKey(msg.ID), r)
			done()
			if err == nil {
				return
			}
			log.Printf("peers: answering a call: %v", err)
			time.Sleep(200 * time.Millisecond)
		}
	}
	if h == nil {
		reply(peerReply{Error: "this server instance can't answer " + msg.Method})
		return
	}
	reply(peerReply{Ack: true})
	go p.watchCaller(ctx, cancel, msg.From)
	out, err := h(ctx, msg.Payload)
	if ctx.Err() != nil {
		return // the caller has gone
	}
	if err != nil {
		reply(peerReply{Error: err.Error()})
		return
	}
	reply(peerReply{Payload: out})
}

// watchCaller cancels a call whose caller died: nobody waits for the answer.
func (p *Peers) watchCaller(ctx context.Context, cancel context.CancelFunc, caller string) {
	t := time.NewTicker(p.times.leaseRenew)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if _, alive, err := p.Leased(ctx, peerKey(caller)); err == nil && !alive && caller != "" {
			cancel()
		}
	}
}

// takeSlotScript takes one of ARGV[1] places in a set of leases, or renews the one
// ARGV[2] already has. Places nobody renewed for ARGV[3] ms are free again.
const takeSlotScript = `local t = redis.call('TIME')
local now = t[1] * 1000 + math.floor(t[2] / 1000)
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now)
if redis.call('ZSCORE', KEYS[1], ARGV[2]) or redis.call('ZCARD', KEYS[1]) < tonumber(ARGV[1]) then
  redis.call('ZADD', KEYS[1], now + ARGV[3], ARGV[2])
  redis.call('PEXPIRE', KEYS[1], ARGV[3])
  return 1
end
return 0`

const countSlotsScript = `local t = redis.call('TIME')
return redis.call('ZCOUNT', KEYS[1], t[1] * 1000 + math.floor(t[2] / 1000), '+inf')`

// TakeSlot takes one of limit places shared by all instances under key, and renews it
// until release. ok is false when all are taken.
func (p *Peers) TakeSlot(ctx context.Context, key string, limit int) (release func(), ok bool, err error) {
	member := p.ID + ":" + randomPeerID()
	take := func(ctx context.Context) (bool, error) {
		v, err := p.rc.call(ctx, "EVAL", takeSlotScript, "1", key, strconv.Itoa(limit), member, strconv.FormatInt(p.times.leaseTTL.Milliseconds(), 10))
		return v == int64(1), err
	}
	if ok, err := take(ctx); err != nil || !ok {
		return nil, false, err
	}
	rctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		t := time.NewTicker(p.times.leaseRenew)
		defer t.Stop()
		for {
			select {
			case <-rctx.Done():
				return
			case <-t.C:
				_, _ = take(rctx)
			}
		}
	}()
	return func() {
		cancel()
		<-stopped
		dctx, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		_, _ = p.rc.call(dctx, "ZREM", key, member)
	}, true, nil
}

// SlotsTaken counts the places taken under key.
func (p *Peers) SlotsTaken(ctx context.Context, key string) (int, error) {
	v, err := p.rc.call(ctx, "EVAL", countSlotsScript, "1", key)
	n, _ := v.(int64)
	return int(n), err
}

/* ---- Redis protocol ---- */

type redisError string

func (e redisError) Error() string { return "redis: " + string(e) }

// call runs one command and returns its whole answer: a string, an int64, a []any, or
// nil when there is no value.
func (c *RedisRESPClient) call(ctx context.Context, args ...string) (any, error) {
	return c.roundTrip(ctx, 5*time.Second, args...)
}

// blockingPop takes the first item of a list, waiting up to wait for one ("" if none).
func (c *RedisRESPClient) blockingPop(ctx context.Context, key string, wait time.Duration) (string, error) {
	v, err := c.roundTrip(ctx, wait+5*time.Second, "BLPOP", key, strconv.FormatFloat(wait.Seconds(), 'f', 3, 64))
	if err != nil {
		return "", err
	}
	if item, ok := v.([]any); ok && len(item) == 2 {
		s, _ := item[1].(string)
		return s, nil
	}
	return "", nil
}

func (c *RedisRESPClient) roundTrip(ctx context.Context, timeout time.Duration, args ...string) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
	}
	if _, err := io.WriteString(conn, b.String()); err != nil {
		return nil, err
	}
	return readRESP(bufio.NewReader(conn))
}

// maxRedisReply is Redis's own limit for one string. A longer length is a broken answer.
const maxRedisReply = 512 << 20

func readRESP(r *bufio.Reader) (any, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return nil, errors.New("redis: empty reply")
	}
	kind, rest := line[0], line[1:]
	switch kind {
	case '+':
		return rest, nil
	case '-':
		return nil, redisError(rest)
	case ':':
		return strconv.ParseInt(rest, 10, 64)
	case '$', '*':
		n, err := strconv.Atoi(rest)
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, nil
		}
		if n > maxRedisReply {
			return nil, fmt.Errorf("redis: reply of %d is too long", n)
		}
		if kind == '$' {
			buf := make([]byte, n+2)
			if _, err := io.ReadFull(r, buf); err != nil {
				return nil, err
			}
			return string(buf[:n]), nil
		}
		out := make([]any, 0, min(n, 1024)) // the length is only a claim until the items arrive
		for range n {
			item, err := readRESP(r)
			if err != nil {
				return nil, err
			}
			out = append(out, item)
		}
		return out, nil
	}
	return nil, fmt.Errorf("redis: unexpected reply %q", line)
}
