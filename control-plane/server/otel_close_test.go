package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
)

func TestOTelHeaderCasingOverride(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "authorization=general,x-tenant=a")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "AUTHORIZATION=traces")
	exp := NewOTelExporterFromEnv()
	defer exp.Close(context.Background())
	if exp.headers["Authorization"] != "traces" || len(exp.headers) != 2 {
		t.Fatalf("traces headers must override general ones whatever the casing: %v", exp.headers)
	}
}

func TestOTelCloseFlushesAndStops(t *testing.T) {
	var posts atomic.Int32
	col := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { posts.Add(1) }))
	defer col.Close()
	exp := NewOTelExporter(col.URL, nil, "svc")
	exp.enqueue([]otlpSpan{{TraceID: "t", SpanID: "s", Name: "x"}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := exp.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if posts.Load() != 1 {
		t.Fatalf("Close sent %d batches, want 1", posts.Load())
	}
	select {
	case <-exp.loopDone:
	default:
		t.Fatal("background loop still running after Close")
	}
	exp.enqueue([]otlpSpan{{TraceID: "t", SpanID: "s2"}})
	exp.mu.Lock()
	n := len(exp.pending)
	exp.mu.Unlock()
	if n != 0 {
		t.Fatal("spans queued after Close")
	}
	if err := exp.Close(ctx); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestOTelChildSpansNeverEndBeforeStart(t *testing.T) {
	start := time.Now()
	rec := RunRecord{ID: "run_1", CreatedAt: start, UpdatedAt: start.Add(time.Second), Status: "completed"}
	events := []protocol.CanonicalEvent{
		{Seq: 1, Type: protocol.EventToolCallStarted, Timestamp: start.Add(500 * time.Millisecond), Payload: map[string]any{"callId": "c1", "toolName": "t"}},
		{Seq: 2, Type: protocol.EventToolCallResult, Timestamp: start.Add(100 * time.Millisecond), Payload: map[string]any{"callId": "c1"}},
		{Seq: 3, Type: protocol.EventApprovalRequired, Timestamp: start.Add(800 * time.Millisecond), Payload: map[string]any{"callId": "c2", "toolName": "t"}},
		{Seq: 4, Type: protocol.EventApprovalResolved, Timestamp: start.Add(200 * time.Millisecond), Payload: map[string]any{"callId": "c2", "approved": true}},
		{Seq: 5, Type: protocol.EventApprovalRequired, Timestamp: start, Payload: map[string]any{"callId": "c2", "toolName": "t"}},
		{Seq: 6, Type: protocol.EventApprovalResolved, Timestamp: start, Payload: map[string]any{"callId": "c2", "approved": false}},
	}
	spans := runSpans(rec, "a", events, false)
	ids := map[string]bool{}
	for _, sp := range spans {
		s, _ := strconv.ParseInt(sp.Start, 10, 64)
		e, _ := strconv.ParseInt(sp.End, 10, 64)
		if e < s {
			t.Errorf("span %s ends before it starts", sp.Name)
		}
		if ids[sp.SpanID] {
			t.Errorf("duplicate span id %s (%s)", sp.SpanID, sp.Name)
		}
		ids[sp.SpanID] = true
	}
}
