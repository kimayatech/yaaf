// Package egress is the way out of a sandbox that has no other: an HTTP proxy that lets
// each run reach the hosts of its sandbox environment, and never a private address.
package egress

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kimayatech/yaaf/runtime/netguard"
	"github.com/kimayatech/yaaf/spec"
)

const (
	// maxOpen is how many connections one sandbox may have at a time.
	maxOpen = 256
	// maxReported is how many refused hosts are reported for one sandbox.
	maxReported = 20
	user        = "yaaf"
)

var (
	errPrivate = errors.New("it has a private address, or is the machine that yaaf runs on")
	// idleTunnel ends a tunnel on which nothing moves.
	idleTunnel = 10 * time.Minute
)

// Proxy serves the sandboxes that are registered with it.
type Proxy struct {
	public way // to public addresses only
	named  way // to hosts that an environment names

	mu       sync.RWMutex
	sessions map[string]*session
}

// way is a way out. Each has connections of its own, so that one that was made for an
// environment which names a private host isn't used for another.
type way struct {
	dial      func(ctx context.Context, network, addr string) (net.Conn, error)
	transport *http.Transport
}

type session struct {
	rules   spec.SandboxNetwork
	refused func(host string)
	ctx     context.Context
	end     context.CancelFunc
	slots   chan struct{}

	mu       sync.Mutex
	reported map[string]bool
}

// New returns a proxy. With private, environments may name hosts with a private address,
// such as a company's own package registry. This machine and cloud metadata stay out of reach.
func New(private bool) *Proxy {
	return &Proxy{public: newWay(false), named: newWay(private), sessions: map[string]*session{}}
}

// Transport returns one that reaches public addresses only or, with private, also private
// ones. This machine and cloud metadata stay out of reach.
func Transport(private bool) *http.Transport { return newWay(private).transport }

func newWay(private bool) way {
	d := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	d.Control = func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		if ip := net.ParseIP(host); !reachable(ip, private) || netguard.IsOwnAddress(ip) {
			return errPrivate
		}
		return nil
	}
	return way{
		dial: d.DialContext,
		transport: &http.Transport{
			DialContext:           d.DialContext,
			ResponseHeaderTimeout: 2 * time.Minute,
			MaxIdleConns:          64,
			IdleConnTimeout:       30 * time.Second,
			DisableCompression:    true, // pass on what the server sent
		},
	}
}

// Metadata services outside of the link-local range: AWS over IPv6, and Azure.
var metadata = []net.IP{net.ParseIP("fd00:ec2::254"), net.ParseIP("168.63.129.16")}

func reachable(ip net.IP, private bool) bool {
	for _, m := range metadata {
		if m.Equal(ip) {
			return false
		}
	}
	return netguard.IsPublicIP(ip) || (private && ip.IsPrivate())
}

// Register lets a sandbox out with the token it returns, until end is called. That also
// closes its connections. refused, if set, is called once for each host that was refused.
func (p *Proxy) Register(rules spec.SandboxNetwork, refused func(host string)) (token string, end func()) {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	token = "yaaf_net_" + hex.EncodeToString(b)
	s := &session{rules: rules, refused: refused, reported: map[string]bool{}, slots: make(chan struct{}, maxOpen)}
	s.ctx, s.end = context.WithCancel(context.Background())
	p.mu.Lock()
	p.sessions[token] = s
	p.mu.Unlock()
	return token, func() {
		p.mu.Lock()
		delete(p.sessions, token)
		p.mu.Unlock()
		s.end()
	}
}

// Transport makes requests of yaaf's own for an agent. Both its environment's network and its
// own rules have to allow a host, and only the environment can name one with a private address.
func (p *Proxy) Transport(environment, own spec.SandboxNetwork) http.RoundTripper {
	return guarded{p, environment, own}
}

type guarded struct {
	p                *Proxy
	environment, own spec.SandboxNetwork
}

func (g guarded) RoundTrip(r *http.Request) (*http.Response, error) {
	defaultPort := 443
	if r.URL.Scheme == "http" {
		defaultPort = 80
	}
	host, port, err := splitHost(r.URL.Host, defaultPort)
	if err != nil {
		return nil, err
	}
	if !g.environment.Allows(host, port) || !g.own.Allows(host, port) {
		return nil, fmt.Errorf("%s isn't among the hosts that this agent may reach", r.URL.Host)
	}
	out := g.p.public
	if g.environment.Names(host, port) {
		out = g.p.named
	}
	resp, err := out.transport.RoundTrip(r)
	if errors.Is(err, errPrivate) {
		return nil, fmt.Errorf("%s can't be reached: %w", r.URL.Host, errPrivate)
	}
	return resp, err
}

// URL is what a sandbox sets as its proxy. addr is the host and port that it reaches this
// proxy at.
func URL(addr, token string) string { return "http://" + user + ":" + token + "@" + addr }

// Wants reports whether a request is for a proxy, and not for the server that got it.
func Wants(r *http.Request) bool { return r.Method == http.MethodConnect || r.URL.Host != "" }

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s := p.session(r)
	if s == nil {
		w.Header().Set("Proxy-Authenticate", `Basic realm="yaaf"`)
		http.Error(w, "this proxy is for yaaf's sandboxes", http.StatusProxyAuthRequired)
		return
	}
	target, defaultPort := r.URL.Host, 80
	if r.Method == http.MethodConnect {
		target, defaultPort = r.Host, 443
	} else if r.URL.Scheme != "http" {
		http.Error(w, "use CONNECT for "+r.URL.Scheme, http.StatusBadRequest)
		return
	}
	host, port, err := splitHost(target, defaultPort)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.rules.Allows(host, port) {
		name := host
		if port != 80 && port != 443 {
			name = net.JoinHostPort(host, strconv.Itoa(port))
		}
		s.report(name)
		http.Error(w, fmt.Sprintf("yaaf: %s isn't among the hosts that this agent's sandbox environment allows", name), http.StatusForbidden)
		return
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		http.Error(w, "yaaf: this sandbox has too many connections open", http.StatusTooManyRequests)
		return
	}
	out := p.public
	if s.rules.Names(host, port) {
		out = p.named
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	if r.Method == http.MethodConnect {
		out.tunnel(w, r, s, addr)
		return
	}
	out.forward(w, r, s, addr)
}

func (p *Proxy) session(r *http.Request) *session {
	// BasicAuth reads the Authorization header, which is for the server behind the proxy.
	auth := http.Request{Header: http.Header{"Authorization": r.Header.Values("Proxy-Authorization")}}
	_, token, ok := auth.BasicAuth()
	if !ok {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.sessions[token]
}

func splitHost(target string, defaultPort int) (host string, port int, err error) {
	host, port = target, defaultPort
	if h, p, err := net.SplitHostPort(target); err == nil {
		host = h
		if port, err = strconv.Atoi(p); err != nil || port < 1 || port > 65535 {
			return "", 0, fmt.Errorf("%q has no valid port", target)
		}
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if host == "" {
		return "", 0, errors.New("the request names no host")
	}
	return host, port, nil
}

func (s *session) report(host string) {
	s.mu.Lock()
	tell := s.refused != nil && !s.reported[host] && len(s.reported) < maxReported
	if tell {
		s.reported[host] = true
	}
	s.mu.Unlock()
	if tell {
		s.refused(host)
	}
}

// fail answers for a server that can't be reached.
func (s *session) fail(w http.ResponseWriter, addr string, err error) {
	if errors.Is(err, errPrivate) {
		s.report(addr)
		http.Error(w, fmt.Sprintf("yaaf: %s can't be reached from a sandbox: %v", addr, errPrivate), http.StatusForbidden)
		return
	}
	http.Error(w, fmt.Sprintf("yaaf: %s can't be reached: %v", addr, err), http.StatusBadGateway)
}

func (o way) tunnel(w http.ResponseWriter, r *http.Request, s *session, addr string) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	up, err := o.dial(ctx, "tcp", addr)
	if err != nil {
		s.fail(w, addr, err)
		return
	}
	defer up.Close()
	down, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "this connection can't be a tunnel", http.StatusInternalServerError)
		return
	}
	defer down.Close()
	defer context.AfterFunc(s.ctx, func() { up.Close(); down.Close() })()
	_ = down.SetDeadline(time.Time{})
	if _, err := io.WriteString(down, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	idle := time.AfterFunc(idleTunnel, func() { up.Close(); down.Close() })
	defer idle.Stop()
	var both sync.WaitGroup
	both.Go(func() { pass(up, buf.Reader, idle) })
	both.Go(func() { pass(down, up, idle) })
	both.Wait()
}

// pass copies one direction of a tunnel, and then ends it. The other can go on.
func pass(to net.Conn, from io.Reader, idle *time.Timer) {
	b := make([]byte, 32<<10)
	for {
		n, err := from.Read(b)
		if n > 0 {
			idle.Reset(idleTunnel)
			if _, werr := to.Write(b[:n]); werr != nil {
				_ = to.Close()
				return
			}
		}
		if err != nil {
			break
		}
	}
	if c, ok := to.(interface{ CloseWrite() error }); ok {
		_ = c.CloseWrite()
	} else {
		_ = to.Close()
	}
}

// Headers that are for the next hop only.
var hopHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func dropHopHeaders(h http.Header) {
	for _, v := range h.Values("Connection") {
		for _, name := range strings.Split(v, ",") {
			h.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range hopHeaders {
		h.Del(name)
	}
}

func (o way) forward(w http.ResponseWriter, r *http.Request, s *session, addr string) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	out := r.Clone(ctx)
	out.RequestURI = ""
	// The server that was checked, whatever the Host header says.
	out.URL.Host, out.Host = addr, r.URL.Host
	dropHopHeaders(out.Header)
	resp, err := o.transport.RoundTrip(out)
	if err != nil {
		s.fail(w, addr, err)
		return
	}
	defer resp.Body.Close()
	dropHopHeaders(resp.Header)
	for k, v := range resp.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(resp.StatusCode)
	flush := http.NewResponseController(w)
	b := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(b)
		if n > 0 {
			if _, werr := w.Write(b[:n]); werr != nil {
				return
			}
			_ = flush.Flush()
		}
		if err == io.EOF {
			return
		}
		if err != nil {
			panic(http.ErrAbortHandler) // so that the client sees a cut-off answer
		}
	}
}
