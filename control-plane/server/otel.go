package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// OTelExporter sends one trace per run to an OTLP/HTTP (JSON) endpoint, using
// the OpenTelemetry GenAI semantic conventions. It batches in memory and
// drops spans (with a log line) rather than slow runs down.
type OTelExporter struct {
	endpoint string
	headers  map[string]string
	service  string
	client   *http.Client

	mu      sync.Mutex
	pending []otlpSpan
	flushCh chan struct{}
	dropped int
	closed  bool

	stop      chan struct{} // closed by Close to end loop
	loopDone  chan struct{} // closed when loop has returned
	closeOnce sync.Once
}

const (
	otelMaxPending = 5000
	otelBatch      = 200
	otelInterval   = 5 * time.Second
)

// NewOTelExporterFromEnv reads the standard OTEL_EXPORTER_OTLP_* variables.
// It returns nil when no endpoint is set or the protocol isn't http/json.
func NewOTelExporterFromEnv() *OTelExporter {
	endpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"))
	if endpoint == "" {
		base := strings.TrimRight(strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")), "/")
		if base == "" {
			return nil
		}
		endpoint = base + "/v1/traces"
	}
	proto := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"))
	if proto == "" {
		proto = strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL"))
	}
	if proto != "" && proto != "http/json" {
		log.Printf("otel: protocol %q is not supported; yaaf exports http/json (set OTEL_EXPORTER_OTLP_PROTOCOL=http/json)", proto)
		return nil
	}
	headers := map[string]string{}
	for _, raw := range []string{os.Getenv("OTEL_EXPORTER_OTLP_HEADERS"), os.Getenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS")} {
		for _, kv := range strings.Split(raw, ",") {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || strings.TrimSpace(k) == "" {
				continue
			}
			k, v = strings.TrimSpace(k), strings.TrimSpace(v)
			// The spec percent-decodes; '+' stays a literal plus.
			if dk, err := url.PathUnescape(k); err == nil {
				k = dk
			}
			if dv, err := url.PathUnescape(v); err == nil {
				v = dv
			}
			// Header names are case-insensitive: canonicalize so the
			// traces-specific variable (read second) reliably overrides the
			// general one whatever casing each uses.
			headers[http.CanonicalHeaderKey(k)] = v
		}
	}
	service := strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME"))
	if service == "" {
		service = "yaaf-controlplane"
	}
	return NewOTelExporter(endpoint, headers, service)
}

// Endpoint is the URL traces are posted to.
func (e *OTelExporter) Endpoint() string { return e.endpoint }

// NewOTelExporter returns an exporter posting to endpoint (a full
// .../v1/traces URL) and starts its background flusher.
func NewOTelExporter(endpoint string, headers map[string]string, service string) *OTelExporter {
	e := &OTelExporter{
		endpoint: endpoint,
		headers:  headers,
		service:  service,
		client:   &http.Client{Timeout: 10 * time.Second},
		flushCh:  make(chan struct{}, 1),
		stop:     make(chan struct{}),
		loopDone: make(chan struct{}),
	}
	canonical := make(map[string]string, len(headers))
	for k, v := range headers {
		canonical[http.CanonicalHeaderKey(k)] = v
	}
	e.headers = canonical
	go e.loop()
	return e
}

func (e *OTelExporter) loop() {
	defer close(e.loopDone)
	t := time.NewTicker(otelInterval)
	defer t.Stop()
	for {
		select {
		case <-e.stop:
			return
		case <-t.C:
		case <-e.flushCh:
		}
		e.Flush(context.Background())
	}
}

// Close stops the background flusher and sends what is still pending,
// within ctx. Spans enqueued after Close are dropped.
func (e *OTelExporter) Close(ctx context.Context) error {
	e.closeOnce.Do(func() {
		e.mu.Lock()
		e.closed = true
		e.mu.Unlock()
		close(e.stop)
	})
	select {
	case <-e.loopDone:
	case <-ctx.Done():
		return ctx.Err()
	}
	e.Flush(ctx)
	return ctx.Err()
}

func (e *OTelExporter) enqueue(spans []otlpSpan) {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	room := otelMaxPending - len(e.pending)
	if room < len(spans) {
		e.dropped += len(spans) - max(room, 0)
		spans = spans[:max(room, 0)]
	}
	e.pending = append(e.pending, spans...)
	full := len(e.pending) >= otelBatch
	e.mu.Unlock()
	if full {
		select {
		case e.flushCh <- struct{}{}:
		default:
		}
	}
}

// Flush sends everything pending.
func (e *OTelExporter) Flush(ctx context.Context) {
	for {
		e.mu.Lock()
		n := min(len(e.pending), otelBatch)
		batch := append([]otlpSpan(nil), e.pending[:n]...)
		// Zero the drained slots so their attributes can be collected, and
		// drop the backing array once everything is sent.
		clear(e.pending[:n])
		e.pending = e.pending[n:]
		if len(e.pending) == 0 {
			e.pending = nil
		}
		dropped := e.dropped
		e.dropped = 0
		e.mu.Unlock()
		if dropped > 0 {
			log.Printf("otel: dropped %d spans (exporter backlog full)", dropped)
		}
		if n == 0 {
			return
		}
		err := e.post(ctx, batch)
		if refused := (*spansRefused)(nil); errors.As(err, &refused) {
			log.Printf("otel: exporting to %s: %v", e.endpoint, err)
			continue
		}
		if err != nil {
			log.Printf("otel: exporting %d spans to %s: %v (dropped)", n, e.endpoint, err)
			return
		}
	}
}

func (e *OTelExporter) post(ctx context.Context, spans []otlpSpan) error {
	_, err := postSpans(ctx, e.client, e.endpoint, e.headers, e.service, spans)
	return err
}

// postSpans sends spans to an OTLP/HTTP endpoint and reports the HTTP status.
func postSpans(ctx context.Context, client *http.Client, endpoint string, headers map[string]string, service string, spans []otlpSpan) (int, error) {
	body := map[string]any{
		"resourceSpans": []any{map[string]any{
			"resource": map[string]any{"attributes": []otlpAttr{
				strAttr("service.name", service),
				strAttr("telemetry.sdk.name", "yaaf"),
				strAttr("telemetry.sdk.language", "go"),
			}},
			"scopeSpans": []any{map[string]any{
				"scope": map[string]any{"name": "yaaf.control-plane"},
				"spans": spans,
			}},
		}},
	}
	b, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("collector answered %d", resp.StatusCode)
	}
	return resp.StatusCode, refusedIn(answer, len(spans))
}

// spansRefused is the error for a request that the collector accepted except for some of
// its spans. Sending them again wouldn't help, and later requests aren't affected.
type spansRefused struct {
	refused, of int64
	reason      string
}

func (e *spansRefused) Error() string {
	msg := fmt.Sprintf("collector refused %d of %d spans", e.refused, e.of)
	if e.reason != "" {
		msg += fmt.Sprintf(": %q", truncate(e.reason, 200)) // quoted: the text ends up in our log
	}
	return msg
}

// refusedIn reads the partialSuccess of a collector's answer.
func refusedIn(answer []byte, sent int) error {
	var a struct {
		PartialSuccess struct {
			RejectedSpans json.RawMessage `json:"rejectedSpans"` // a number, or a string holding one
			ErrorMessage  string          `json:"errorMessage"`
		} `json:"partialSuccess"`
	}
	if json.Unmarshal(answer, &a) != nil {
		return nil
	}
	n, err := strconv.ParseInt(strings.Trim(string(a.PartialSuccess.RejectedSpans), `"`), 10, 64)
	if err != nil || n <= 0 {
		return nil
	}
	return &spansRefused{refused: n, of: int64(sent), reason: a.PartialSuccess.ErrorMessage}
}

// OTLP JSON shapes.
type otlpAttr struct {
	Key   string         `json:"key"`
	Value map[string]any `json:"value"`
}

type otlpStatus struct {
	Code    int    `json:"code"` // 1 ok, 2 error
	Message string `json:"message,omitempty"`
}

type otlpSpan struct {
	TraceID      string     `json:"traceId"`
	SpanID       string     `json:"spanId"`
	ParentSpanID string     `json:"parentSpanId,omitempty"`
	Name         string     `json:"name"`
	Kind         int        `json:"kind"` // 1 internal, 3 client
	Start        string     `json:"startTimeUnixNano"`
	End          string     `json:"endTimeUnixNano"`
	Attributes   []otlpAttr `json:"attributes"`
	Status       otlpStatus `json:"status"`
}

func strAttr(k, v string) otlpAttr { return otlpAttr{Key: k, Value: map[string]any{"stringValue": v}} }
func intAttr(k string, v int64) otlpAttr {
	return otlpAttr{Key: k, Value: map[string]any{"intValue": strconv.FormatInt(v, 10)}}
}
func floatAttr(k string, v float64) otlpAttr {
	return otlpAttr{Key: k, Value: map[string]any{"doubleValue": v}}
}
func boolAttr(k string, v bool) otlpAttr {
	return otlpAttr{Key: k, Value: map[string]any{"boolValue": v}}
}

func nanos(t time.Time) string { return strconv.FormatInt(t.UnixNano(), 10) }

// notBefore returns end, or start when end is earlier (clock skew between
// workers and the control plane), so no span ends before it starts.
func notBefore(end, start time.Time) time.Time {
	if end.Before(start) {
		return start
	}
	return end
}

// otelID derives a stable hex id of n bytes from parts.
func otelID(n int, parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:n])
}

// otelRedact reports whether YAAF_OTEL_REDACT asks to leave end-user ids, account ids and
// error text out of exported spans.
func otelRedact() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("YAAF_OTEL_REDACT")))
	return v == "1" || v == "true"
}

// genAIProvider maps a harness to the gen_ai.provider.name value.
func genAIProvider(harness string) string {
	switch harness {
	case spec.HarnessClaudeAgentSDK:
		return "anthropic"
	case spec.HarnessOpenAIAgents:
		return "openai"
	case spec.HarnessGoogleADK, spec.HarnessAntigravitySDK:
		return "gcp.gemini"
	case spec.HarnessDemo:
		return "yaaf.demo"
	}
	return harness
}

// runSpans builds a trace for a finished run: an invoke_agent span with an
// execute_tool child per tool call and a child per approval wait.
func runSpans(rec RunRecord, agentName string, events []protocol.CanonicalEvent, redact bool) []otlpSpan {
	traceID := otelID(16, "trace", rec.ID)
	rootID := otelID(8, "span", rec.ID)
	end := rec.UpdatedAt
	if end.Before(rec.CreatedAt) {
		end = rec.CreatedAt
	}
	status := otlpStatus{Code: 1}
	if rec.Status == "failed" {
		status = otlpStatus{Code: 2, Message: truncate(rec.Error, 512)}
		if redact {
			status.Message = "run failed"
		}
	}
	attrs := []otlpAttr{
		strAttr("gen_ai.operation.name", "invoke_agent"),
		strAttr("gen_ai.provider.name", genAIProvider(rec.Harness)),
		strAttr("gen_ai.request.model", rec.Model),
		strAttr("gen_ai.agent.id", rec.AgentID),
		strAttr("gen_ai.agent.name", agentName),
		strAttr("gen_ai.conversation.id", rec.ThreadID),
		intAttr("gen_ai.usage.input_tokens", rec.InputTokens),
		intAttr("gen_ai.usage.output_tokens", rec.OutputTokens),
		strAttr("yaaf.run.id", rec.ID),
		strAttr("yaaf.harness", rec.Harness),
		intAttr("yaaf.agent.version", int64(rec.Version)),
		strAttr("yaaf.tenant.id", rec.TenantID),
		strAttr("yaaf.cluster.id", rec.ClusterID),
		strAttr("yaaf.run.status", rec.Status),
		boolAttr("yaaf.run.eval", rec.IsEval),
		floatAttr("yaaf.cost_usd", rec.CostUSD),
	}
	if rec.EndUserID != "" && !redact {
		attrs = append(attrs, strAttr("yaaf.end_user.id", rec.EndUserID))
	}
	if rec.AccountID != "" && !redact {
		attrs = append(attrs, strAttr("yaaf.account.id", rec.AccountID))
	}
	if status.Code == 2 {
		attrs = append(attrs, strAttr("error.type", "run_failed"))
	}
	spans := []otlpSpan{{
		TraceID: traceID, SpanID: rootID, Name: strings.TrimSpace("invoke_agent " + agentName), Kind: 1,
		Start: nanos(rec.CreatedAt), End: nanos(end), Attributes: attrs, Status: status,
	}}

	type open struct {
		start time.Time
		name  string
	}
	tools := map[string]open{}
	approvals := map[string]open{}
	str := func(m map[string]any, k string) string { v, _ := m[k].(string); return v }
	for _, ev := range events {
		callID := str(ev.Payload, "callId")
		switch ev.Type {
		case protocol.EventToolCallStarted:
			tools[callID] = open{ev.Timestamp, str(ev.Payload, "toolName")}
		case protocol.EventToolCallResult:
			o, ok := tools[callID]
			if !ok {
				o = open{ev.Timestamp, str(ev.Payload, "toolName")}
			}
			delete(tools, callID)
			isErr, _ := ev.Payload["isError"].(bool)
			st := otlpStatus{Code: 1}
			if isErr {
				st = otlpStatus{Code: 2, Message: "tool returned an error"}
			}
			spans = append(spans, otlpSpan{
				TraceID: traceID, SpanID: otelID(8, "tool", rec.ID, callID, o.name, strconv.FormatInt(ev.Seq, 10)), ParentSpanID: rootID,
				Name: "execute_tool " + o.name, Kind: 1, Start: nanos(o.start), End: nanos(notBefore(ev.Timestamp, o.start)),
				Attributes: []otlpAttr{
					strAttr("gen_ai.operation.name", "execute_tool"),
					strAttr("gen_ai.tool.name", o.name),
					strAttr("gen_ai.tool.call.id", callID),
				},
				Status: st,
			})
		case protocol.EventApprovalRequired:
			approvals[callID] = open{ev.Timestamp, str(ev.Payload, "toolName")}
		case protocol.EventApprovalResolved:
			o, ok := approvals[callID]
			if !ok {
				continue
			}
			delete(approvals, callID)
			approved, _ := ev.Payload["approved"].(bool)
			spans = append(spans, otlpSpan{
				TraceID: traceID, SpanID: otelID(8, "approval", rec.ID, callID, strconv.FormatInt(ev.Seq, 10)), ParentSpanID: rootID,
				Name: "approval " + o.name, Kind: 1, Start: nanos(o.start), End: nanos(notBefore(ev.Timestamp, o.start)),
				Attributes: []otlpAttr{strAttr("gen_ai.tool.name", o.name), strAttr("gen_ai.tool.call.id", callID), boolAttr("yaaf.approval.approved", approved)},
				Status:     otlpStatus{Code: 1},
			})
		}
	}
	return spans
}

// exportRunTrace queues a finished run's trace, if an exporter is configured.
func (s *Server) exportRunTrace(rec RunRecord) {
	if s.OTel == nil {
		return
	}
	s.OTel.enqueue(s.runTrace(rec, otelRedact()))
}

// runTrace is the trace of a finished run.
func (s *Server) runTrace(rec RunRecord, redact bool) []otlpSpan {
	name := ""
	if a, ok := s.Store.GetAgent(rec.AgentID); ok {
		if sp, ok := a.Versions[rec.Version]; ok {
			name = sp.Metadata.Name
		} else {
			name = a.ActiveSpec().Metadata.Name
		}
	}
	return runSpans(rec, name, s.Store.ListRunEvents(rec.ThreadID, rec.ID), redact)
}
