// Package engineworker runs yaaf's harness workers inside Vertex AI Agent
// Engine. It implements Google's container contract
// (https://docs.cloud.google.com/gemini-enterprise-agent-platform/scale/runtime/runtime-contract):
// the vertex-agent-engine driver calls the engine's streamQuery method, and
// each call runs one agent turn.
package engineworker

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/drivers"
)

// StreamPath is where Agent Engine forwards streamQuery calls.
const StreamPath = "/api/stream_reasoning_engine"

const maxRequestBytes = 32 << 20

type streamRequest struct {
	ClassMethod string `json:"class_method"`
	Input       struct {
		// Command is a protocol.WorkerCommand encoded as JSON.
		Command string `json:"yaaf_command"`
	} `json:"input"`
}

// Handler runs turns with driver. Agent Engine authenticates callers with IAM
// before a request gets here.
func Handler(driver drivers.RuntimeDriver) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("POST "+StreamPath, func(w http.ResponseWriter, r *http.Request) { stream(driver, w, r) })
	return mux
}

func stream(driver drivers.RuntimeDriver, w http.ResponseWriter, r *http.Request) {
	var req streamRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes)).Decode(&req); err != nil {
		http.Error(w, "invalid request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.ClassMethod != "" && req.ClassMethod != "stream_query" {
		http.Error(w, "unknown class_method "+req.ClassMethod+": this engine runs yaaf agents through stream_query", http.StatusBadRequest)
		return
	}
	var wire protocol.WorkerCommand
	if json.Unmarshal([]byte(req.Input.Command), &wire) != nil || wire.Type != protocol.CmdStartRun || wire.StartRun == nil {
		http.Error(w, "input.yaaf_command must be a start_run command: "+drivers.EngineProbeReply, http.StatusBadRequest)
		return
	}
	cmd := *wire.StartRun

	// Everything a turn writes here is scratch. The thread's files stay with the
	// agent plane, behind its workspace tools.
	root, err := os.MkdirTemp("", "yaaf-turn-*")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer os.RemoveAll(root)
	cmd.WorkspaceDir = filepath.Join(root, "workspace")
	home := filepath.Join(root, "home")
	for _, dir := range []string{cmd.WorkspaceDir, home} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	cmd.NativeStatePath = filepath.Join(root, "native-state.json")
	env := map[string]string{}
	for k, v := range cmd.ProviderEnv {
		env[k] = v
	}
	env["HOME"] = home
	env["CLAUDE_CONFIG_DIR"] = filepath.Join(home, ".claude")
	cmd.ProviderEnv = env

	w.Header().Set("Content-Type", "application/x-ndjson")
	flusher, _ := w.(http.Flusher)
	var mu sync.Mutex
	failed := false
	enc := json.NewEncoder(w) // one JSON value per line
	write := func(v any) {
		_ = enc.Encode(v)
		if flusher != nil {
			flusher.Flush()
		}
	}
	err = driver.ExecuteTurn(r.Context(), cmd, func(ev protocol.CanonicalEvent) {
		mu.Lock()
		defer mu.Unlock()
		failed = failed || ev.Type == protocol.EventRunFailed
		write(ev)
	})
	if err != nil {
		log.Printf("run %s: %v", cmd.RunID, err)
		mu.Lock()
		defer mu.Unlock()
		// The worker's own run.failed says more than its exit status.
		if !failed {
			write(map[string]string{"errorCode": "500", "errorMessage": err.Error()})
		}
	}
}
