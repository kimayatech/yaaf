package channels

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/runtime/netguard"
)

// SlackSocketModeClient connects outbound-only to Slack's Socket Mode WebSocket
// (via apps.connections.open with an xapp-... App-Level Token) so enterprise and
// local-dev deployments never need a public inbound webhook URL.
type SlackSocketModeClient struct {
	gateway *Gateway
	ws      string // the workspace whose app this is
	cancel  context.CancelFunc
	done    chan struct{}
}

// StartSlackSocketMode launches a managed background Socket Mode connection using
// the operator workspace's SlackConfig (AppToken required). Calling it again stops
// any prior socket connection cleanly.
func (g *Gateway) StartSlackSocketMode(parent context.Context) error {
	return g.startSlackSocketMode(parent, DefaultWorkspace)
}

func (g *Gateway) startSlackSocketMode(parent context.Context, ws string) error {
	g.stopSlackSocketMode(ws)
	g.mu.Lock()
	defer g.mu.Unlock()
	cfg := g.slack[ws]
	if cfg == nil || strings.TrimSpace(cfg.AppToken) == "" {
		return errors.New("slack appToken (xapp-...) is required for Socket Mode")
	}
	ctx, cancel := context.WithCancel(parent)
	sc := &SlackSocketModeClient{
		gateway: g,
		ws:      ws,
		cancel:  cancel,
		done:    make(chan struct{}),
	}
	g.sockets[ws] = sc
	go sc.run(ctx)
	return nil
}

// StopSlackSocketMode stops the operator workspace's Socket Mode connection.
func (g *Gateway) StopSlackSocketMode() { g.stopSlackSocketMode(DefaultWorkspace) }

func (g *Gateway) stopSlackSocketMode(ws string) {
	g.mu.Lock()
	sc := g.sockets[ws]
	delete(g.sockets, ws)
	g.mu.Unlock()
	if sc != nil {
		sc.Stop()
	}
}

func (c *SlackSocketModeClient) Stop() {
	if c.cancel != nil {
		c.cancel()
	}
	select {
	case <-c.done:
	case <-time.After(3 * time.Second):
	}
}

func (c *SlackSocketModeClient) run(ctx context.Context) {
	defer close(c.done)
	backoff := 250 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return
		}
		started := time.Now()
		err := c.connectOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > time.Minute { // it was connected
			backoff = 250 * time.Millisecond
		}
		if err != nil {
			log.Printf("slack socket mode of workspace %s disconnected: %v (retrying in %s)", c.ws, err, backoff)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < time.Minute { // a revoked token never connects
			backoff *= 2
		}
	}
}

func (c *SlackSocketModeClient) connectOnce(ctx context.Context) error {
	c.gateway.mu.RLock()
	cfg := c.gateway.slack[c.ws]
	c.gateway.mu.RUnlock()
	if cfg == nil || cfg.AppToken == "" {
		return errors.New("slack socket mode not configured")
	}
	apiBase := strings.TrimRight(cfg.APIBaseURL, "/")
	if apiBase == "" {
		apiBase = "https://slack.com/api"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiBase+"/apps.connections.open", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.AppToken)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.gateway.clientFor(c.ws).Do(req)
	if err != nil {
		return fmt.Errorf("apps.connections.open: %w", err)
	}
	defer resp.Body.Close()
	var openResp struct {
		OK    bool   `json:"ok"`
		URL   string `json:"url"`
		Error string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxChannelBody)).Decode(&openResp); err != nil {
		return err
	}
	if !openResp.OK || openResp.URL == "" {
		return fmt.Errorf("apps.connections.open failed: %q", shorten(openResp.Error))
	}

	ws, err := dialRFC6455(ctx, c.gateway.dialerFor(c.ws), openResp.URL)
	if err != nil {
		return fmt.Errorf("dial socket mode ws: %w", err)
	}
	defer ws.Close()

	// Close the socket when the client stops, but end this watcher with the
	// connection too, so reconnects don't leak one goroutine each.
	connDone := make(chan struct{})
	defer close(connDone)
	go func() {
		select {
		case <-ctx.Done():
			_ = ws.Close()
		case <-connDone:
		}
	}()

	handling := make(chan struct{}, maxSocketEvents)
	for {
		opcode, payload, err := ws.readFrame()
		if err != nil {
			return err
		}
		switch opcode {
		case 0x8: // close
			return io.EOF
		case 0x9: // ping -> pong
			_ = ws.writeFrame(0xA, payload)
		case 0x1: // text envelope
			var env struct {
				EnvelopeID string          `json:"envelope_id"`
				Type       string          `json:"type"`
				Payload    json.RawMessage `json:"payload"`
			}
			if err := json.Unmarshal(payload, &env); err != nil {
				continue
			}
			if env.EnvelopeID != "" {
				ack, _ := json.Marshal(map[string]string{"envelope_id": env.EnvelopeID})
				_ = ws.writeFrame(0x1, ack)
			}
			// The agents and links may have changed since the connection opened.
			c.gateway.mu.RLock()
			cfg := c.gateway.slack[c.ws]
			c.gateway.mu.RUnlock()
			if cfg == nil {
				return errors.New("slack was disconnected")
			}
			handle := func(f func()) {
				select {
				case handling <- struct{}{}:
				case <-ctx.Done():
					return
				}
				go func() {
					defer func() { <-handling }()
					f()
				}()
			}
			switch env.Type {
			case "events_api":
				handle(func() {
					if err := c.gateway.dispatchSlackEventPayload(cfg, env.Payload); err != nil && !errors.Is(err, errTooManyMessages) {
						log.Printf("slack event of workspace %s: %v", c.ws, err)
					}
				})
			case "interactive":
				handle(func() { _ = c.gateway.dispatchSlackInteractionPayload(cfg, env.Payload) })
			case "disconnect":
				return errors.New("slack requested socket reconnect")
			}
		}
	}
}

// --- Minimal Zero-Dependency RFC 6455 WebSocket Client ---

const (
	maxSocketEvents  = 32 // handled at once for one connection
	handshakeTimeout = 15 * time.Second
	maxHandshake     = 16 << 10
)

// shorten keeps text from another server out of the way in logs.
func shorten(s string) string {
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}

type wsConn struct {
	conn net.Conn
	r    *bufio.Reader
}

// dialerFor is clientFor for a plain connection.
func (g *Gateway) dialerFor(ws string) *net.Dialer {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return netguard.Dialer(10*time.Second, ws != DefaultWorkspace && !g.allowPrivateURLs, errPrivateChannelURL)
}

func dialRFC6455(ctx context.Context, d *net.Dialer, rawURL string) (_ *wsConn, err error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	host := u.Host
	isTLS := u.Scheme == "wss" || u.Scheme == "https"
	if !strings.Contains(host, ":") {
		if isTLS {
			host += ":443"
		} else {
			host += ":80"
		}
	}
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	conn, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	// Give up on a server that doesn't answer, or when the client is stopped.
	raw := conn
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer func() {
		if !stop() && err == nil {
			err = ctx.Err()
		}
		if err != nil {
			_ = raw.Close()
		}
	}()
	if isTLS {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return nil, err
		}
		conn = tlsConn
	}

	keyBytes := make([]byte, 16)
	_, _ = rand.Read(keyBytes)
	wsKey := base64.StdEncoding.EncodeToString(keyBytes)
	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	handshake := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		path, u.Host, wsKey,
	)
	if _, err := conn.Write([]byte(handshake)); err != nil {
		return nil, err
	}
	r := bufio.NewReader(conn)
	left := maxHandshake
	readLine := func() (string, error) { // at most as long as r's buffer
		b, err := r.ReadSlice('\n')
		if left -= len(b); err == nil && left < 0 {
			err = errors.New("websocket handshake too large")
		}
		return strings.TrimSpace(string(b)), err
	}
	statusLine, err := readLine()
	if err != nil || !strings.Contains(statusLine, "101") {
		return nil, fmt.Errorf("websocket upgrade failed: %q (%v)", shorten(statusLine), err)
	}
	expectedAccept := wsAcceptKey(wsKey)
	gotAccept := ""
	for {
		line, err := readLine()
		if err != nil {
			return nil, err
		}
		if line == "" {
			break
		}
		if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Sec-WebSocket-Accept") {
			gotAccept = strings.TrimSpace(v)
		}
	}
	if gotAccept != expectedAccept {
		return nil, fmt.Errorf("websocket accept mismatch")
	}
	return &wsConn{conn: conn, r: r}, nil
}

func wsAcceptKey(key string) string {
	h := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(h[:])
}

func (w *wsConn) Close() error { return w.conn.Close() }

func (w *wsConn) readFrame() (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(w.r, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode := hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(w.r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(w.r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > 4<<20 {
		return 0, nil, errors.New("websocket frame too large")
	}
	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(w.r, maskKey[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(w.r, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= maskKey[i%4]
		}
	}
	return opcode, payload, nil
}

func (w *wsConn) writeFrame(opcode byte, payload []byte) error {
	var buf bytes.Buffer
	buf.WriteByte(0x80 | (opcode & 0x0F))
	n := len(payload)
	switch {
	case n < 126:
		buf.WriteByte(0x80 | byte(n))
	case n <= 65535:
		buf.WriteByte(0x80 | 126)
		var ext [2]byte
		binary.BigEndian.PutUint16(ext[:], uint16(n))
		buf.Write(ext[:])
	default:
		buf.WriteByte(0x80 | 127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		buf.Write(ext[:])
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	buf.Write(mask[:])
	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i%4]
	}
	buf.Write(masked)
	_, err := w.conn.Write(buf.Bytes())
	return err
}
