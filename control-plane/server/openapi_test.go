package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestOpenAPIRoutesExist keeps docs/openapi.yaml honest: every documented
// path and method must reach a handler (not the mux's 404 or a 405).
func TestOpenAPIRoutesExist(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		OpenAPI string                          `yaml:"openapi"`
		Paths   map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("openapi.yaml does not parse: %v", err)
	}
	if !strings.HasPrefix(doc.OpenAPI, "3.") || len(doc.Paths) < 10 {
		t.Fatalf("unexpected document: openapi=%q paths=%d", doc.OpenAPI, len(doc.Paths))
	}
	e := newTestEnv(t)
	methods := map[string]string{"get": http.MethodGet, "post": http.MethodPost, "put": http.MethodPut, "delete": http.MethodDelete, "patch": http.MethodPatch}
	for path, ops := range doc.Paths {
		concrete := path
		for _, p := range []string{"{agentId}", "{runId}", "{threadId}", "{callId}", "{webhookId}", "{evalId}", "{scheduleId}", "{jobId}", "{artifactName}", "{invitationId}", "{organizationId}", "{appId}", "{sandboxEnvironmentId}", "{gitAccessId}", "{triggerId}", "{workId}"} {
			concrete = strings.ReplaceAll(concrete, p, "doc_missing")
		}
		for op := range ops {
			method, ok := methods[op]
			if !ok {
				continue
			}
			if path == "/v1/threads/{threadId}/stream" {
				continue // an SSE stream on a missing thread still answers 404 JSON; covered elsewhere
			}
			resp, out := e.do(method, concrete, "", map[string]any{})
			msg, _ := out["error"].(string)
			raw, _ := out["_raw"].(string)
			if resp.StatusCode == http.StatusMethodNotAllowed || strings.Contains(raw, "404 page not found") ||
				strings.HasPrefix(msg, "unknown ") && strings.HasSuffix(msg, " route") {
				t.Errorf("%s %s is documented but not served: %d %v", method, path, resp.StatusCode, out)
			}
		}
	}
}
