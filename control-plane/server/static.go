package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// StudioConfig is what Studio reads from /studio-config.json before anyone signs in, so
// it must hold nothing secret.
type StudioConfig struct {
	// PostHog turns on usage analytics in Studio. Nil, the default, sends nothing.
	PostHog *PostHogConfig `json:"posthog,omitempty"`
	// TermsURL and PrivacyURL are linked under the sign-in form. Empty leaves the link out.
	TermsURL   string `json:"termsUrl,omitempty"`
	PrivacyURL string `json:"privacyUrl,omitempty"`
}

// PostHogConfig is a PostHog project token, which is public by design, and its API host.
type PostHogConfig struct {
	Key  string `json:"key"`
	Host string `json:"host"`
}

// isAPIPath reports whether the control plane answers p, rather than Studio. Unknown
// well-known addresses are its too: clients probe them and must get a 404, not a page.
func isAPIPath(p string) bool {
	return strings.HasPrefix(p, "/v1/") || strings.HasPrefix(p, "/scim/") || p == "/healthz" || p == mcpPath || strings.HasPrefix(p, mcpPath+"/") ||
		strings.HasPrefix(p, "/oauth/") || strings.HasPrefix(p, "/.well-known/")
}

// WithStudio serves a built Studio (studio/dist) alongside the API on one origin, which
// SSO sessions need. API paths go to the control plane; client-side routes without a
// file on disk get index.html so deep links work.
func WithStudio(api http.Handler, distDir string, cfg StudioConfig) http.Handler {
	files := http.FileServer(http.Dir(distDir))
	index := filepath.Join(distDir, "index.html")
	config, _ := json.Marshal(cfg)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isAPIPath(r.URL.Path) {
			api.ServeHTTP(w, r)
			return
		}
		clean := path.Clean("/" + r.URL.Path)
		// Nobody may show Studio inside their own page and trick a click out of it, on the
		// consent page above all.
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		w.Header().Set("X-Frame-Options", "DENY")
		if clean == "/studio-config.json" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-cache")
			_, _ = w.Write(config)
			return
		}
		if clean != "/" && path.Ext(clean) == "" {
			if _, err := os.Stat(filepath.Join(distDir, filepath.FromSlash(clean))); os.IsNotExist(err) {
				w.Header().Set("Cache-Control", "no-cache")
				http.ServeFile(w, r, index)
				return
			}
		}
		if strings.HasPrefix(clean, "/assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else if clean == "/yaaf-widget.js" {
			// Allow cross-origin host pages (including COEP: require-corp sites) to embed the widget script.
			w.Header().Set("Cross-Origin-Resource-Policy", "cross-origin")
			w.Header().Set("Cache-Control", "public, max-age=300")
		}
		files.ServeHTTP(w, r)
	})
}
