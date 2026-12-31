package broker

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/protocol"
)

// RedisRESPClient is a lightweight, zero-dependency Go RESP2 client for
// multi-replica SSE event pub/sub and per-thread distributed turn locking.
type RedisRESPClient struct {
	addr string
}

func NewRedisRESPClient(addr string) *RedisRESPClient {
	if addr == "" {
		addr = "127.0.0.1:6379"
	}
	return &RedisRESPClient{addr: addr}
}

func (c *RedisRESPClient) Ping(ctx context.Context) error {
	resp, err := c.do(ctx, "PING")
	if err != nil {
		return err
	}
	if !strings.Contains(strings.ToUpper(resp), "PONG") {
		return fmt.Errorf("unexpected redis ping response: %q", resp)
	}
	return nil
}

// IncrWithTTL atomically increments a Redis counter key and sets an expiry on first creation.
// Used for cross-replica per-end-user rate limiting.
func (c *RedisRESPClient) IncrWithTTL(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	resp, err := c.do(ctx, "INCR", key)
	if err != nil {
		return 0, err
	}
	resp = strings.TrimSpace(resp)
	if !strings.HasPrefix(resp, ":") {
		return 0, fmt.Errorf("unexpected redis INCR response: %q", resp)
	}
	n, err := strconv.ParseInt(resp[1:], 10, 64)
	if err != nil {
		return 0, err
	}
	if n == 1 && ttl > 0 {
		secs := int64(ttl.Seconds())
		if secs < 1 {
			secs = 1
		}
		_, _ = c.do(ctx, "EXPIRE", key, strconv.FormatInt(secs, 10))
	}
	return n, nil
}

// PublishEvent publishes a canonical event JSON payload to Redis channel yaaf:thread:<threadId>.
// Decr atomically decrements a Redis counter key (used to give back a
// rate-limit slot that a rejected request reserved).
func (c *RedisRESPClient) Decr(ctx context.Context, key string) error {
	resp, err := c.do(ctx, "DECR", key)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(strings.TrimSpace(resp), ":") {
		return fmt.Errorf("unexpected redis DECR response: %q", resp)
	}
	return nil
}

func (c *RedisRESPClient) PublishEvent(ctx context.Context, ev protocol.CanonicalEvent) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = c.do(ctx, "PUBLISH", "yaaf:thread:"+ev.ThreadID, string(b))
	return err
}

// SubscribeAllThreads opens a persistent Redis PSUBSCRIBE yaaf:thread:* connection
// and invokes onEvent for every canonical event published by any Control Plane replica.
func (c *RedisRESPClient) SubscribeAllThreads(ctx context.Context, readyCh chan<- struct{}, onEvent func(protocol.CanonicalEvent)) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	if _, err := conn.Write([]byte("*2\r\n$10\r\nPSUBSCRIBE\r\n$13\r\nyaaf:thread:*\r\n")); err != nil {
		return err
	}
	r := bufio.NewReader(conn)
	signaled := false
	for {
		items, err := readRESPArray(r)
		if err != nil {
			return err
		}
		if len(items) >= 3 && strings.EqualFold(items[0], "psubscribe") && !signaled {
			signaled = true
			if readyCh != nil {
				close(readyCh)
			}
			continue
		}
		if len(items) >= 4 && strings.EqualFold(items[0], "pmessage") {
			var ev protocol.CanonicalEvent
			if json.Unmarshal([]byte(items[3]), &ev) == nil {
				onEvent(ev)
			}
		}
	}
}

// maxRedisBulk is Redis's own limit for one string. A longer length is a broken message.
const maxRedisBulk = 512 << 20

func readRESPArray(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("expected RESP array, got %q", line)
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil || n < 0 {
		return nil, fmt.Errorf("invalid RESP array len %q", line)
	}
	out := make([]string, 0, min(n, 4)) // a pmessage has 4 items; the length is only a claim until they arrive
	for i := 0; i < n; i++ {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimSpace(hdr)
		switch {
		case strings.HasPrefix(hdr, "$"):
			sz, err := strconv.Atoi(hdr[1:])
			if err != nil || sz > maxRedisBulk {
				return nil, fmt.Errorf("invalid RESP string len %q", hdr)
			}
			if sz < 0 {
				out = append(out, "")
				continue
			}
			buf := make([]byte, sz+2)
			if _, err := io.ReadFull(r, buf); err != nil {
				return nil, err
			}
			out = append(out, string(buf[:sz]))
		case strings.HasPrefix(hdr, ":"), strings.HasPrefix(hdr, "+"):
			out = append(out, hdr[1:])
		default:
			out = append(out, hdr)
		}
	}
	return out, nil
}

func (c *RedisRESPClient) do(ctx context.Context, args ...string) (string, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	}

	var b strings.Builder
	b.WriteString(fmt.Sprintf("*%d\r\n", len(args)))
	for _, arg := range args {
		b.WriteString(fmt.Sprintf("$%d\r\n%s\r\n", len(arg), arg))
	}
	if _, err := conn.Write([]byte(b.String())); err != nil {
		return "", err
	}
	r := bufio.NewReader(conn)
	line, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(line), nil
}
