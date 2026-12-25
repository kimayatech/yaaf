package simulators

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/runtime/drivers"
	"github.com/kimayatech/yaaf/runtime/engineworker"
)

// Vertex imitates Vertex AI Agent Engine: it creates, calls and deletes
// engines like Google's API, and runs yaaf's real engine worker behind them.
type Vertex struct {
	*httptest.Server
	mu      sync.Mutex
	engines map[string]time.Time // resource name -> when its deployment is done
	turns   int
}

// StartVertex serves the API. Workers come from the repository at repoRoot.
func StartVertex(repoRoot string) *Vertex {
	v := &Vertex{engines: map[string]time.Time{}}
	worker := engineworker.Handler(&drivers.ProcessDriver{Entrypoints: drivers.WorkerEntrypoints(repoRoot)})
	fail := func(w http.ResponseWriter, code int, msg string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": msg}})
	}
	v.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/v1beta1/")
		name, method, _ := strings.Cut(path, ":")
		name, _, isOperation := strings.Cut(name, "/operations/")
		v.mu.Lock()
		ready, exists := v.engines[name]
		v.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/reasoningEngines"):
			v.mu.Lock()
			name = fmt.Sprintf("%s/%d", path, 1000+len(v.engines))
			v.engines[name] = time.Now().Add(time.Second)
			v.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"name": name + "/operations/1"})
		case !exists:
			fail(w, http.StatusNotFound, "engine not found")
		case r.Method == http.MethodGet && isOperation:
			_ = json.NewEncoder(w).Encode(map[string]any{"done": time.Now().After(ready)})
		case r.Method == http.MethodDelete:
			v.mu.Lock()
			delete(v.engines, name)
			v.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"name": name + "/operations/2"})
		case r.Method == http.MethodPost && method == "streamQuery":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				fail(w, http.StatusBadRequest, err.Error())
				return
			}
			if bytes.Contains(body, []byte("yaaf_command")) {
				v.mu.Lock()
				v.turns++
				v.mu.Unlock()
			}
			call := r.Clone(r.Context())
			call.URL.Path, call.Body = engineworker.StreamPath, io.NopCloser(bytes.NewReader(body))
			worker.ServeHTTP(w, call)
		default:
			fail(w, http.StatusNotFound, "unknown call")
		}
	}))
	return v
}

// CreateEngine adds an engine that is ready, under projects/<project>/locations/<region>,
// and returns its resource name.
func (v *Vertex) CreateEngine(parent string) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	name := fmt.Sprintf("%s/reasoningEngines/%d", parent, 1000+len(v.engines))
	v.engines[name] = time.Now()
	return name
}

// Turns counts the agent turns that ran on its engines.
func (v *Vertex) Turns() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.turns
}

// Engines counts the engines that exist.
func (v *Vertex) Engines() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.engines)
}
