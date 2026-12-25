package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestOTelExportsRunTrace(t *testing.T) {
	var mu sync.Mutex
	var bodies [][]byte
	var auth string
	col := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, b)
		auth = r.Header.Get("Authorization")
		mu.Unlock()
	}))
	defer col.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", col.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=Bearer%20abc,X-Key=a+b")
	exp := NewOTelExporterFromEnv()
	if exp == nil || exp.Endpoint() != col.URL+"/v1/traces" {
		t.Fatalf("exporter from env: %+v", exp)
	}
	if exp.headers["X-Key"] != "a+b" {
		t.Fatalf("'+' must stay literal in headers: %q", exp.headers["X-Key"])
	}

	e := newTestEnvWithDemo(t)
	e.srv.OTel = exp
	_, a := e.do(http.MethodPost, "/v1/agents", "", demoAgent("traced"))
	_, run := e.do(http.MethodPost, "/v1/agents/"+a["id"].(string)+"/runs", "", map[string]any{"prompt": "hi"})
	runID := run["id"].(string)
	waitRuns(e, runID)
	time.Sleep(200 * time.Millisecond) // exportRunTrace runs in the background
	exp.Flush(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) == 0 {
		t.Fatal("collector received nothing")
	}
	if auth != "Bearer abc" {
		t.Fatalf("headers not sent: %q", auth)
	}
	var doc struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Spans []otlpSpan `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	if err := json.Unmarshal(bodies[0], &doc); err != nil {
		t.Fatal(err)
	}
	spans := doc.ResourceSpans[0].ScopeSpans[0].Spans
	if len(spans) < 2 {
		t.Fatalf("expected run and tool spans, got %d", len(spans))
	}
	root := spans[0]
	if root.Name != "invoke_agent traced" || root.ParentSpanID != "" || len(root.TraceID) != 32 || root.Status.Code != 1 {
		t.Fatalf("root span %+v", root)
	}
	attrs := map[string]any{}
	for _, at := range root.Attributes {
		for _, v := range at.Value {
			attrs[at.Key] = v
		}
	}
	if attrs["gen_ai.operation.name"] != "invoke_agent" || attrs["yaaf.run.id"] != runID || attrs["gen_ai.request.model"] != "demo" {
		t.Fatalf("root attributes %v", attrs)
	}
	if spans[1].ParentSpanID != root.SpanID || spans[1].TraceID != root.TraceID {
		t.Fatalf("tool span not parented: %+v", spans[1])
	}
}

func TestOTelDisabledWithoutEndpoint(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	if NewOTelExporterFromEnv() != nil {
		t.Fatal("exporter without endpoint")
	}
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://x")
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc")
	if NewOTelExporterFromEnv() != nil {
		t.Fatal("grpc protocol should be refused")
	}
}
