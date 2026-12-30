package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStudioConfig(t *testing.T) {
	dist := t.TempDir()
	if err := os.WriteFile(filepath.Join(dist, "index.html"), []byte("<html>studio</html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	get := func(cfg StudioConfig, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		WithStudio(http.NotFoundHandler(), dist, cfg).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	off := get(StudioConfig{}, "/studio-config.json")
	if off.Code != http.StatusOK || off.Body.String() != "{}" {
		t.Fatalf("without PostHog: got %d %q, want an empty object", off.Code, off.Body)
	}
	on := get(StudioConfig{PostHog: &PostHogConfig{Key: "phc_test", Host: "https://ph.example"}}, "/studio-config.json")
	if want := `{"posthog":{"key":"phc_test","host":"https://ph.example"}}`; on.Body.String() != want {
		t.Fatalf("with PostHog: got %q, want %q", on.Body, want)
	}
	legal := get(StudioConfig{TermsURL: "https://a.example/terms", PrivacyURL: "https://a.example/privacy"}, "/studio-config.json")
	if want := `{"termsUrl":"https://a.example/terms","privacyUrl":"https://a.example/privacy"}`; legal.Body.String() != want {
		t.Fatalf("with legal links: got %q, want %q", legal.Body, want)
	}
	if ct := on.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type %q", ct)
	}
	if page := get(StudioConfig{}, "/agents/agt_1"); !strings.Contains(page.Body.String(), "studio") {
		t.Fatalf("deep link served %q", page.Body)
	}
}
