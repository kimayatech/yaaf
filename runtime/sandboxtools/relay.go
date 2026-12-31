package sandboxtools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/protocol"
)

// MaxRequest bounds one request from a worker, here and at the agent plane.
const MaxRequest = 4 << 20

// Relay stands between a worker and the agent plane's tools, whose address is plane. It adds
// the tools of box, which run here. Everything else goes to the agent plane as it is. Before
// one of box's tools runs, the agent plane applies the agent's tool rules to the call, and
// waits for a person's approval if they ask for that.
func Relay(box *Box, plane, token string) http.Handler {
	return &relay{box: box, plane: plane, token: token, client: &http.Client{
		Transport: &http.Transport{}, // directly, whatever proxy the image is set up with
	}}
}

type relay struct {
	box          *Box
	plane, token string
	client       *http.Client
}

type rpc struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

func (r *relay) ServeHTTP(w http.ResponseWriter, q *http.Request) {
	// Every program in the sandbox can reach this address. The tools check nothing but the
	// rules, so ask for the token that the agent plane would ask for.
	if q.Header.Get("Authorization") != "Bearer "+r.token {
		http.Error(w, "invalid session token", http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, q.Body, MaxRequest))
	if err != nil {
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
		return
	}
	var req rpc
	if q.Method == http.MethodPost && json.Unmarshal(body, &req) == nil {
		switch req.Method {
		case "tools/list":
			r.list(w, q, req, body)
			return
		case "tools/call":
			var call struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			if json.Unmarshal(req.Params, &call) == nil && Has(call.Name) {
				r.call(w, q, req, call.Name, call.Arguments)
				return
			}
		}
	}
	resp, err := r.send(q.Context(), q.Method, r.plane, body, q.Header)
	if err != nil {
		http.Error(w, "the agent plane can't be reached: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, v := range resp.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush() // the agent plane sends a space now and then: see KeepAlive
			}
		}
		if err == io.EOF {
			return
		}
		if err != nil {
			panic(http.ErrAbortHandler) // so that the worker doesn't take this for the end
		}
	}
}

func (r *relay) send(ctx context.Context, method, url string, body []byte, header http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for _, k := range []string{"Content-Type", "Accept", "Mcp-Session-Id", "Mcp-Protocol-Version"} {
		if v := header.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	return r.client.Do(req)
}

// list adds the tools to the agent plane's. They take the place of those with the same name.
func (r *relay) list(w http.ResponseWriter, q *http.Request, req rpc, body []byte) {
	resp, err := r.send(q.Context(), http.MethodPost, r.plane, body, q.Header)
	if err != nil {
		http.Error(w, "the agent plane can't be reached: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	var list struct {
		Result struct {
			Tools []json.RawMessage `json:"tools"`
		} `json:"result"`
		Error json.RawMessage `json:"error"`
	}
	if err != nil {
		http.Error(w, "the agent plane can't be reached: "+err.Error(), http.StatusBadGateway)
		return
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(answer, &list) != nil || list.Error != nil {
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(answer)
		return
	}
	tools := slices.DeleteFunc(list.Result.Tools, func(raw json.RawMessage) bool {
		var t Tool
		return json.Unmarshal(raw, &t) == nil && Has(t.Name)
	})
	for _, t := range r.box.Tools() {
		raw, _ := json.Marshal(t)
		tools = append(tools, raw)
	}
	reply(w, req, map[string]any{"tools": tools})
}

func (r *relay) call(w http.ResponseWriter, q *http.Request, req rpc, name string, args map[string]any) {
	stop := KeepAlive(w, protocol.KeepAlive)
	defer stop()
	text, failed := "", true
	if verdict, err := r.ask(q.Context(), name, args); err != nil {
		text = "The call was not made, because its rules could not be checked: " + err.Error()
	} else if !verdict.Allowed {
		text = verdict.Message
	} else {
		if verdict.Args != nil {
			args = verdict.Args
		}
		text, failed = r.box.Call(q.Context(), name, args)
	}
	stop()
	reply(w, req, Result(text, failed))
}

// Result is a tool's answer in MCP.
func Result(text string, failed bool) map[string]any {
	return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": failed}
}

func reply(w http.ResponseWriter, req rpc, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rpc{JSONRPC: "2.0", ID: req.ID, Result: result})
}

// ask has the agent plane apply the rules to a call. That can take as long as a person does.
func (r *relay) ask(ctx context.Context, name string, args map[string]any) (protocol.Verdict, error) {
	var v protocol.Verdict
	body, err := json.Marshal(protocol.ToolCheck{Tools: []string{name}, Args: args})
	if err != nil {
		return v, err
	}
	resp, err := r.send(ctx, http.MethodPost, strings.TrimSuffix(r.plane, "/mcp")+protocol.AuthorizePath, body, http.Header{"Content-Type": {"application/json"}})
	if err != nil {
		return v, err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return v, err
	}
	if resp.StatusCode != http.StatusOK {
		return v, fmt.Errorf("the agent plane answered %d: %s", resp.StatusCode, bytes.TrimSpace(answer))
	}
	if err := json.Unmarshal(answer, &v); err != nil {
		return v, errors.New("the agent plane's answer makes no sense")
	}
	return v, nil
}

// KeepAlive sends a space now and then until stop is called: JSON allows it in front of
// the result. Defer stop, or a panic leaves it writing to a finished response, and call it
// again before the result. The caller must not write to w before that. started says whether anything
// was sent, and with it status 200.
func KeepAlive(w http.ResponseWriter, every time.Duration) (stop func() (started bool)) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return func() bool { return false }
	}
	quit, done, started := make(chan struct{}), make(chan struct{}), false
	go func() {
		defer close(done)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-quit:
				return
			case <-t.C:
				if !started {
					w.Header().Set("Content-Type", "application/json")
					started = true
				}
				_, _ = w.Write([]byte(" "))
				flusher.Flush()
			}
		}
	}()
	var once sync.Once
	return func() bool {
		once.Do(func() { close(quit) })
		<-done
		return started
	}
}
