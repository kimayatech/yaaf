package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// Each workspace can send its runs' traces to an OpenTelemetry endpoint of its own. This
// is separate from the server's exporter (OTEL_EXPORTER_OTLP_*), which gets every
// workspace's traces.

// traceExport is a workspace's export settings. All of it lives in one vault entry: the
// headers hold credentials, and one entry means they can never be paired with an
// endpoint they weren't saved for.
type traceExport struct {
	Endpoint  string            `json:"endpoint"` // the full .../v1/traces URL
	Headers   map[string]string `json:"headers,omitempty"`
	Enabled   bool              `json:"enabled"`
	Redact    bool              `json:"redact"` // leave out end-user ids and error text
	UpdatedAt time.Time         `json:"updatedAt"`
	UpdatedBy string            `json:"updatedBy,omitempty"`
}

// traceExportView is what the API shows: header names without their values.
type traceExportView struct {
	Endpoint    string          `json:"endpoint"`
	HeaderNames []string        `json:"headerNames"`
	Enabled     bool            `json:"enabled"`
	Redact      bool            `json:"redact"`
	UpdatedAt   time.Time       `json:"updatedAt"`
	UpdatedBy   string          `json:"updatedBy,omitempty"`
	LastAttempt *traceExportTry `json:"lastAttempt,omitempty"`
	// DroppedAt is when a trace was last dropped because too many were waiting.
	DroppedAt *time.Time `json:"droppedAt,omitempty"`
}

// traceExportTry is the outcome of a delivery, so that admins who can't read the
// server's log see why nothing arrives.
type traceExportTry struct {
	OK    bool      `json:"ok"`
	Error string    `json:"error,omitempty"`
	At    time.Time `json:"at"`
}

// savedTraceExportTry is how an outcome is stored. Settings is the UpdatedAt of the
// settings it was sent with: after a change, an outcome of the old ones means nothing.
type savedTraceExportTry struct {
	traceExportTry
	TenantID string    `json:"tenantId"`
	Settings time.Time `json:"settings"`
}

// traceExportLimits allow more than the webhooks' limits: every run of a workspace is
// sent, and it takes this many more hanging endpoints to delay the other workspaces.
var traceExportLimits = poolLimits{workers: 32, perHookWorkers: 2, queue: 8192, perHookQueue: 128}

const (
	// workspace id -> savedTraceExportTry. Drops have their own entry: they happen while
	// other traces are still going out, whose outcomes would replace them.
	stateTraceExportTry  = "trace_export_try"
	stateTraceExportDrop = "trace_export_drop"

	// traceExportService is the service.name of exported traces.
	traceExportService = "yaaf"

	// While nothing changes, the outcome is saved at most this often.
	traceExportTryEvery = time.Minute

	maxTraceHeaders     = 20
	maxTraceHeaderBytes = 8 << 10
)

// traceExportSecretName is the vault entry of a workspace's settings. Vault.PurgeTenant
// deletes it with the workspace.
func traceExportSecretName(tenant string) string { return "__otel:" + tenant + ":export" }

func (s *Server) traceExportOf(ctx context.Context, tenant string) (traceExport, bool, error) {
	var c traceExport
	if s.Vault == nil {
		return c, false, nil
	}
	raw, ok, err := s.Vault.GetWorkspaceSecret(ctx, traceExportSecretName(tenant))
	if err != nil || !ok {
		return c, false, err
	}
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return c, false, fmt.Errorf("trace export settings: %w", err)
	}
	return c, true, nil
}

// handleTraceExport serves GET, PUT and DELETE /v1/trace-export.
func (s *Server) handleTraceExport(w http.ResponseWriter, r *http.Request) {
	p, ok := s.authorize(w, r, enterprise.RoleAdmin)
	if !ok {
		return
	}
	if s.Vault == nil {
		writeErr(w, http.StatusInternalServerError, "vault not configured")
		return
	}
	tenant := s.ownTenant(p)
	cur, exists, err := s.traceExportOf(r.Context(), tenant)
	if err != nil && r.Method != http.MethodDelete {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	switch r.Method {
	case http.MethodGet:
		if !exists {
			writeJSON(w, http.StatusOK, map[string]any{"traceExport": nil})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"traceExport": s.viewTraceExport(tenant, cur)})
	case http.MethodPut:
		var req struct {
			Endpoint string             `json:"endpoint"`
			Headers  *map[string]string `json:"headers"` // write-only; left out keeps the saved ones
			Enabled  *bool              `json:"enabled"`
			Redact   *bool              `json:"redact"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		next := cur
		if !exists {
			next.Enabled = true
		}
		if strings.TrimSpace(req.Endpoint) != "" || !exists {
			if next.Endpoint, err = s.tracesURL(req.Endpoint); err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		if req.Headers != nil {
			if next.Headers, err = cleanTraceHeaders(*req.Headers); err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
		} else if len(cur.Headers) > 0 && !sameOrigin(cur.Endpoint, next.Endpoint) {
			// Saved credentials only ever go to the host they were entered for.
			writeErr(w, http.StatusBadRequest, "the endpoint is on another host: send headers again, or {} for none")
			return
		}
		if req.Enabled != nil {
			next.Enabled = *req.Enabled
		}
		if req.Redact != nil {
			next.Redact = *req.Redact
		}
		next.UpdatedAt, next.UpdatedBy = time.Now().UTC(), p.Subject
		b, err := json.Marshal(next)
		if err == nil {
			err = s.Vault.StoreWorkspaceSecret(traceExportSecretName(tenant), string(b), "trace export settings")
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "saving trace export settings: "+err.Error())
			return
		}
		view := s.viewTraceExport(tenant, next)
		s.Governance.RecordAudit(p, "trace_export.updated", tenant, map[string]any{
			"endpoint": withoutQuery(next.Endpoint), "headers": view.HeaderNames, "enabled": next.Enabled, "redact": next.Redact,
		})
		writeJSON(w, http.StatusOK, map[string]any{"traceExport": view})
	case http.MethodDelete:
		removed, err := s.Vault.RemoveWorkspaceSecret(traceExportSecretName(tenant))
		if err == nil {
			err = s.forgetTraceExportTry(tenant)
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if removed {
			s.Governance.RecordAudit(p, "trace_export.deleted", tenant, nil)
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleTraceExportTest serves POST /v1/trace-export/test, which sends a trace with one
// span to the saved endpoint, also while the export is paused.
func (s *Server) handleTraceExportTest(w http.ResponseWriter, r *http.Request) {
	p, ok := s.authorize(w, r, enterprise.RoleAdmin)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	tenant := s.ownTenant(p)
	c, exists, err := s.traceExportOf(r.Context(), tenant)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !exists {
		writeErr(w, http.StatusNotFound, "no trace export is set up for this workspace")
		return
	}
	now := time.Now()
	id := newRandID("test")
	span := otlpSpan{
		TraceID: otelID(16, "trace", id), SpanID: otelID(8, "span", id), Name: "yaaf test", Kind: 1,
		Start: nanos(now.Add(-time.Millisecond)), End: nanos(now),
		Attributes: []otlpAttr{strAttr("yaaf.tenant.id", tenant), boolAttr("yaaf.test", true)},
		Status:     otlpStatus{Code: 1},
	}
	status, err := s.sendSpans(r.Context(), c, []otlpSpan{span})
	s.noteTraceExport(stateTraceExportTry, tenant, c, err, true)
	res := map[string]any{"delivered": err == nil, "status": status, "traceId": span.TraceID}
	if err != nil {
		res["error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) viewTraceExport(tenant string, c traceExport) traceExportView {
	v := traceExportView{
		Endpoint: c.Endpoint, HeaderNames: []string{}, Enabled: c.Enabled, Redact: c.Redact,
		UpdatedAt: c.UpdatedAt, UpdatedBy: c.UpdatedBy,
	}
	for name := range c.Headers {
		v.HeaderNames = append(v.HeaderNames, name)
	}
	sort.Strings(v.HeaderNames)
	if t, ok := s.lastTraceExportTry(stateTraceExportTry, tenant); ok && t.Settings.Equal(c.UpdatedAt) {
		v.LastAttempt = &t.traceExportTry
	}
	if t, ok := s.lastTraceExportTry(stateTraceExportDrop, tenant); ok && t.Settings.Equal(c.UpdatedAt) {
		v.DroppedAt = &t.At
	}
	return v
}

// tracesURL checks an endpoint and returns the URL traces are posted to. Like
// OTEL_EXPORTER_OTLP_ENDPOINT it may be a base URL, which gets /v1/traces added.
func (s *Server) tracesURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if err := s.validateWebhookURL(raw); err != nil {
		return "", errors.New(strings.Replace(err.Error(), "webhookUrl", "endpoint", 1))
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("endpoint must be an absolute URL")
	}
	if u.Scheme != "https" && !s.AllowPrivateWebhooks {
		return "", errors.New("endpoint must be an https URL")
	}
	u.Fragment, u.RawFragment = "", ""
	if !strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/v1/traces") {
		u = u.JoinPath("v1", "traces")
	}
	return u.String(), nil
}

func sameOrigin(a, b string) bool {
	x, errX := url.Parse(a)
	y, errY := url.Parse(b)
	return errX == nil && errY == nil && x.Scheme == y.Scheme && strings.EqualFold(x.Host, y.Host)
}

// withoutQuery drops the part of a URL that some vendors put a key in.
func withoutQuery(raw string) string {
	base, _, _ := strings.Cut(raw, "?")
	return base
}

var headerNameRe = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")

// Headers that belong to the connection or the body we send.
var reservedTraceHeaders = map[string]bool{
	"Host": true, "Content-Type": true, "Content-Length": true, "Content-Encoding": true, "Transfer-Encoding": true,
	"Connection": true, "Keep-Alive": true, "Te": true, "Trailer": true, "Upgrade": true, "Expect": true,
}

func cleanTraceHeaders(in map[string]string) (map[string]string, error) {
	if len(in) > maxTraceHeaders {
		return nil, fmt.Errorf("at most %d headers", maxTraceHeaders)
	}
	out, size := make(map[string]string, len(in)), 0
	for k, v := range in {
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		// Values stay out of these messages: they are credentials.
		if !headerNameRe.MatchString(k) {
			return nil, fmt.Errorf("%q is not a valid header name", k)
		}
		k = http.CanonicalHeaderKey(k)
		if reservedTraceHeaders[k] {
			return nil, fmt.Errorf("the %s header can't be set", k)
		}
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("the %s header is there twice", k)
		}
		if v == "" || strings.ContainsFunc(v, func(r rune) bool { return (r < ' ' && r != '\t') || r == 0x7f }) {
			return nil, fmt.Errorf("the %s header needs a value on one line", k)
		}
		out[k] = v
		size += len(k) + len(v)
	}
	if size > maxTraceHeaderBytes {
		return nil, fmt.Errorf("headers are larger than %d bytes", maxTraceHeaderBytes)
	}
	return out, nil
}

// tenant is the workspace a run belongs to.
func (rec RunRecord) tenant() string {
	if rec.TenantID == "" {
		return defaultTenant
	}
	return rec.TenantID
}

func (s *Server) tracePool() *webhookPool {
	s.tracePoolOnce.Do(func() {
		s.traces = newPool("trace export", traceExportLimits, func(ctx context.Context, j webhookJob) (int, error) {
			return s.deliverRunTrace(ctx, j.hook.ID, *j.run)
		})
		s.traces.noRetry = func(j webhookJob) {
			if c, ok, err := s.traceExportOf(context.Background(), j.hook.ID); err == nil && ok {
				s.noteTraceExport(stateTraceExportDrop, j.hook.ID, c, nil, false)
			}
		}
	})
	return s.traces
}

// queueRunTrace sends a finished run's trace to its workspace's endpoint, if it has one.
// Deliveries share the webhooks' rules for retries and fairness between workspaces, in a
// pool of their own.
func (s *Server) queueRunTrace(rec RunRecord) {
	tenant := rec.tenant()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, ok, err := s.traceExportOf(ctx, tenant)
	if err != nil {
		log.Printf("trace export of %s: %v", tenant, err)
		return
	}
	if !ok || !c.Enabled {
		return
	}
	queued := s.tracePool().enqueue(webhookJob{
		hook: enterprise.Webhook{ID: tenant, TenantID: tenant},
		ev:   WebhookEvent{ID: rec.ID, Type: "trace"},
		run:  &rec,
	}, false)
	if !queued {
		s.noteTraceExport(stateTraceExportDrop, tenant, c, nil, false)
	}
	s.stayAwake()
}

// deliverRunTrace reads the settings again, so a retry follows a change to them.
func (s *Server) deliverRunTrace(ctx context.Context, tenant string, rec RunRecord) (int, error) {
	c, ok, err := s.traceExportOf(ctx, tenant)
	if err != nil {
		return 0, err
	}
	if !ok || !c.Enabled {
		return 0, nil
	}
	status, err := s.sendSpans(ctx, c, s.runTrace(rec, c.Redact || otelRedact()))
	s.noteTraceExport(stateTraceExportTry, tenant, c, err, false)
	return status, err
}

// sendSpans posts spans to a workspace's endpoint, through the client that refuses
// private addresses.
func (s *Server) sendSpans(ctx context.Context, c traceExport, spans []otlpSpan) (status int, err error) {
	if _, err := s.tracesURL(c.Endpoint); err != nil { // the server's policy may have changed
		return 0, err
	}
	var refused *spansRefused // over all requests
	for sent := 0; sent < len(spans); sent += otelBatch {
		batch := spans[sent:min(sent+otelBatch, len(spans))]
		status, err = postSpans(ctx, s.webhookClient(), c.Endpoint, c.Headers, traceExportService, batch)
		if some := (*spansRefused)(nil); errors.As(err, &some) {
			if refused == nil {
				refused = &spansRefused{of: int64(len(spans)), reason: some.reason}
			}
			refused.refused += some.refused
			continue
		}
		if err != nil {
			// The transport's error repeats the URL, which can hold a key.
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err
			}
			return status, err
		}
	}
	if refused != nil {
		return status, refused
	}
	return status, nil
}

// noteTraceExport saves the outcome of a delivery with settings c, or a drop, for the
// workspace's admins. Unless always is set, it skips an outcome like the one saved a moment ago.
func (s *Server) noteTraceExport(kind, tenant string, c traceExport, sendErr error, always bool) {
	t := savedTraceExportTry{TenantID: tenant, Settings: c.UpdatedAt}
	t.OK, t.At = sendErr == nil, time.Now().UTC()
	if sendErr != nil {
		t.Error = truncate(sendErr.Error(), 300)
	}
	if prev, ok := s.lastTraceExportTry(kind, tenant); ok {
		same := prev.Settings.Equal(t.Settings) && prev.OK == t.OK && prev.Error == t.Error
		if prev.Settings.After(t.Settings) || (same && !always && t.At.Sub(prev.At) < traceExportTryEvery) {
			return
		}
	}
	if s.Governance.WorkspaceDeleted(tenant) {
		return
	}
	p := s.runPersistence()
	if p == nil {
		s.traceTries.Store(kind+":"+tenant, t)
		return
	}
	b, err := json.Marshal(t)
	if err == nil {
		err = p.SaveState(kind, tenant, b)
	}
	if err != nil {
		log.Printf("trace export of %s: saving the outcome: %v", tenant, err)
	}
}

func (s *Server) lastTraceExportTry(kind, tenant string) (savedTraceExportTry, bool) {
	var t savedTraceExportTry
	if p := s.runPersistence(); p != nil { // other instances deliver too
		raw, ok, err := p.GetState(kind, tenant)
		ok = err == nil && ok && json.Unmarshal(raw, &t) == nil
		return t, ok
	}
	v, ok := s.traceTries.Load(kind + ":" + tenant)
	if ok {
		t = v.(savedTraceExportTry)
	}
	return t, ok
}

func (s *Server) forgetTraceExportTry(tenant string) error {
	for _, kind := range []string{stateTraceExportTry, stateTraceExportDrop} {
		s.traceTries.Delete(kind + ":" + tenant)
		if p := s.runPersistence(); p != nil {
			if err := p.DeleteState(kind, tenant); err != nil {
				return err
			}
		}
	}
	return nil
}
