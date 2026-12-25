package server

import (
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// WithStudio serves a built Studio (studio/dist) alongside the API on one origin, which
// SSO sessions need. API paths go to the control plane; client-side routes without a
// file on disk get index.html so deep links work.
func WithStudio(api http.Handler, distDir string) http.Handler {
	files := http.FileServer(http.Dir(distDir))
	index := filepath.Join(distDir, "index.html")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/") || r.URL.Path == "/healthz" {
			api.ServeHTTP(w, r)
			return
		}
		clean := path.Clean("/" + r.URL.Path)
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
