package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/runtime/netguard"
)

// maxRunsInMemory bounds the run map. When it is full the oldest finished runs are
// dropped from memory first; with a Persistence configured they stay readable there.
const maxRunsInMemory = 10_000

// putRun stores a copy of rec, evicting the oldest finished runs past the bound, and
// persists it when Governance has a Persistence.
func (s *Server) putRun(rec *RunRecord) {
	s.runsMu.Lock()
	cp := *rec
	s.runs[rec.ID] = &cp
	if len(s.runs) > maxRunsInMemory {
		s.evictRunsLocked()
	}
	s.runsMu.Unlock()
	s.persistRun(cp)
}

// getRun returns a copy of the run, reading through to the Persistence on a miss so a
// run started on another replica, or before a restart, is still found.
func (s *Server) getRun(id string) (RunRecord, bool) {
	s.runsMu.RLock()
	rec, ok := s.runs[id]
	var cp RunRecord
	if ok {
		cp = *rec
	}
	s.runsMu.RUnlock()
	if ok {
		return cp, true
	}
	p := s.runPersistence()
	if p == nil {
		return RunRecord{}, false
	}
	b, found, err := p.GetState(enterprise.StateRun, id)
	if err != nil || !found {
		return RunRecord{}, false
	}
	if err := json.Unmarshal(b, &cp); err != nil {
		return RunRecord{}, false
	}
	return cp, true
}

// updateRun applies fn to the stored run under the lock and persists the result.
func (s *Server) updateRun(id string, fn func(*RunRecord)) (RunRecord, bool) {
	s.runsMu.Lock()
	rec, ok := s.runs[id]
	if !ok {
		s.runsMu.Unlock()
		// Not in memory (another replica or evicted): update the persisted copy.
		cp, found := s.getRun(id)
		if !found {
			return RunRecord{}, false
		}
		fn(&cp)
		s.persistRun(cp)
		return cp, true
	}
	fn(rec)
	cp := *rec
	s.runsMu.Unlock()
	s.persistRun(cp)
	return cp, true
}

// listRuns returns copies of every run: the persisted history merged with the
// in-memory runs, which win on conflicts because they are newest.
func (s *Server) listRuns() []RunRecord {
	byID := map[string]RunRecord{}
	started := time.Now()
	stored := false
	if p := s.runPersistence(); p != nil {
		if all, err := p.ListState(enterprise.StateRun); err == nil {
			stored = true
			for id, b := range all {
				var rec RunRecord
				if json.Unmarshal(b, &rec) == nil {
					byID[id] = rec
				}
			}
		}
	}
	s.runsMu.Lock()
	for id, rec := range s.runs {
		if _, ok := byID[id]; stored && !ok && rec.Status != "running" && started.Sub(rec.CreatedAt) > time.Minute {
			delete(s.runs, id) // another instance deleted it
			continue
		}
		byID[id] = *rec
	}
	s.runsMu.Unlock()
	out := make([]RunRecord, 0, len(byID))
	for _, rec := range byID {
		out = append(out, rec)
	}
	return out
}

func (s *Server) evictRunsLocked() {
	type entry struct {
		id      string
		rec     *RunRecord
		running bool
	}
	all := make([]entry, 0, len(s.runs))
	for id, rec := range s.runs {
		all = append(all, entry{id, rec, rec.Status == "running"})
	}
	// Finished runs first, oldest first; running runs last.
	sort.Slice(all, func(i, j int) bool {
		if all[i].running != all[j].running {
			return !all[i].running
		}
		return all[i].rec.CreatedAt.Before(all[j].rec.CreatedAt)
	})
	drop := len(s.runs) - maxRunsInMemory
	for i := 0; i < drop && i < len(all); i++ {
		delete(s.runs, all[i].id)
	}
}

func (s *Server) runPersistence() enterprise.Persistence {
	if s.Governance == nil {
		return nil
	}
	return s.Governance.Persistence()
}

func (s *Server) persistRun(rec RunRecord) {
	p := s.runPersistence()
	if p == nil || s.Governance.WorkspaceDeleted(rec.TenantID) {
		return
	}
	b, err := json.Marshal(rec)
	if err == nil {
		err = p.SaveState(enterprise.StateRun, rec.ID, b)
	}
	if err != nil {
		log.Printf("runs: persisting %s: %v", rec.ID, err)
	}
}

// validateWebhookURL accepts absolute http(s) URLs with a host. Unless
// AllowPrivateWebhooks is set, it also refuses loopback, link-local and private
// addresses, so a run's completion callback can't be pointed at the control plane's
// own network (SSRF). webhookClient re-checks the resolved address when it dials.
func (s *Server) validateWebhookURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return errors.New("webhookUrl must be an absolute http or https URL")
	}
	if s.AllowPrivateWebhooks {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".internal") {
		return errors.New("webhookUrl may not point at a local or internal host")
	}
	if ip := net.ParseIP(host); ip != nil && isPrivateIP(ip) {
		return errors.New("webhookUrl may not point at a private, loopback or link-local address")
	}
	return nil
}

// Non-public ranges the net.IP helpers don't cover. IPv4-mapped IPv6
// addresses need no entry: isPrivateIP checks them as IPv4.
var (
	// "This network" (0/8), carrier-grade NAT (used by some clouds for
	// metadata), IETF protocol assignments, benchmarking, and the reserved
	// 240/4 block, which includes the 255.255.255.255 broadcast address.
	extraBlockedV4 = mustCIDRs("0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "198.18.0.0/15", "240.0.0.0/4")
	// NAT64 prefixes, which embed (possibly private) IPv4 addresses.
	extraBlockedV6 = mustCIDRs("64:ff9b::/96", "64:ff9b:1::/48")
)

func mustCIDRs(cidrs ...string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic(err)
		}
		out = append(out, n)
	}
	return out
}

func isPrivateIP(ip net.IP) bool {
	blocked := extraBlockedV6
	if v4 := ip.To4(); v4 != nil {
		ip, blocked = v4, extraBlockedV4
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() {
		return true
	}
	for _, n := range blocked {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// webhookClient posts run callbacks. Unless AllowPrivateWebhooks is set, its dialer
// refuses private and loopback addresses after DNS resolution, so a public hostname
// that resolves to an internal address is refused too.
func (s *Server) webhookClient() *http.Client {
	s.webhookMu.Lock()
	defer s.webhookMu.Unlock()
	// One client per setting, so deliveries reuse connections instead of
	// leaving a transport (and its idle connections) behind each time.
	if c := s.webhookClients[s.AllowPrivateWebhooks]; c != nil {
		return c
	}
	if s.webhookClients == nil {
		s.webhookClients = map[bool]*http.Client{}
	}
	c := s.newWebhookClient()
	s.webhookClients[s.AllowPrivateWebhooks] = c
	return c
}

func (s *Server) newWebhookClient() *http.Client {
	return newGuardedClient(s.AllowPrivateWebhooks, "webhook", 10*time.Second)
}

var errNotAllowed = errors.New("is not allowed")

// newGuardedClient returns a client for URLs that users choose (webhooks,
// connection tests). Unless allowPrivate is set, its dialer refuses private,
// loopback and link-local addresses after DNS resolution, so a public name
// that resolves to an internal address is refused too. It never follows
// redirects, which could otherwise lead it to such an address, and never uses
// an environment proxy, so the check applies to the target itself.
func newGuardedClient(allowPrivate bool, purpose string, timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	if !allowPrivate {
		dialer.Control = func(network, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if ip := net.ParseIP(host); ip == nil || isPrivateIP(ip) {
				return fmt.Errorf("%s address %s %w", purpose, host, errNotAllowed)
			}
			return nil
		}
	}
	tr := &http.Transport{
		Proxy:               nil,
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     30 * time.Second,
		DialContext:         dialer.DialContext,
	}
	return &http.Client{
		Timeout:       timeout,
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// probeClient is the guarded client for connection tests of MCP servers and
// model providers. allowPrivate lifts the address check, for
// AllowPrivateProbes or a provider's built-in local default.
func (s *Server) probeClient(allowPrivate bool) *http.Client {
	allow := allowPrivate || s.AllowPrivateProbes
	s.webhookMu.Lock()
	defer s.webhookMu.Unlock()
	if c := s.probeClients[allow]; c != nil {
		return c
	}
	if s.probeClients == nil {
		s.probeClients = map[bool]*http.Client{}
	}
	c := newGuardedClient(allow, "probe", 10*time.Second)
	s.probeClients[allow] = c
	return c
}

// parseProbeURL accepts an absolute http(s) URL with a host and without
// credentials or a fragment (which could hide part of the target, such as a
// path appended after it). With noQuery, a query string is refused too.
func parseProbeURL(raw string, noQuery bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("valid http(s) URL is required")
	}
	if u.User != nil {
		return nil, errors.New("URL must not contain credentials; use the API key or auth settings")
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, errors.New("URL must not contain a fragment (#)")
	}
	if noQuery && (u.RawQuery != "" || u.ForceQuery) {
		return nil, errors.New("URL must not contain a query string")
	}
	return u, nil
}

// validateTenantEndpointURL validates an admin-configured model provider or MCP
// server URL. Non-operator tenants cannot save loopback, link-local, RFC1918,
// or internal cloud metadata endpoints unless allowPrivate is set.
func validateTenantEndpointURL(raw string, noQuery, allowPrivate bool) error {
	u, err := parseProbeURL(raw, noQuery)
	if err != nil {
		return err
	}
	if allowPrivate {
		return nil
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".internal") || host == "metadata.google.internal" {
		return errors.New("endpoint URL must be a public address")
	}
	if ip := net.ParseIP(host); ip != nil && !netguard.IsPublicIP(ip) {
		return errors.New("endpoint URL must be a public address")
	}
	return nil
}
