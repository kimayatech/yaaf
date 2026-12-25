package drivers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/sigv4"
)

// HyperscalerConfig configures managed agent runtimes from AWS, GCP, or Azure.
type HyperscalerConfig struct {
	// AWS Bedrock AgentCore Runtime
	AWSRegion           string // e.g. "us-east-1"
	AWSRuntimeARN       string // e.g. "arn:aws:bedrock-agentcore:us-east-1:123456789012:runtime/yaaf-worker"
	AWSEndpointOverride string // optional custom endpoint / VPC endpoint / E2E simulator
	AWSBearerToken      string // optional bearer token
	AWSAccessKey        string // optional SigV4 access key ID
	AWSSecretKey        string // optional SigV4 secret access key
	AWSSessionToken     string // optional STS session token

	// GCP Vertex AI Agent Engine (Reasoning Engine)
	GCPProject           string
	GCPLocation          string // e.g. "us-central1"
	GCPReasoningEngineID string
	GCPEndpointOverride  string
	GCPAccessToken       string
	// GCPTokenSource supplies a fresh access token per run; it wins over GCPAccessToken.
	GCPTokenSource func(ctx context.Context) (string, error)

	// WorkerProxyURL is the public base URL of this plane's LLM and MCP proxies
	// (/llm/ and /mcp below it), which workers in the cloud call back on.
	WorkerProxyURL string

	// Azure AI Foundry Agent Service
	AzureEndpoint   string // e.g. "https://<project>.services.ai.azure.com"
	AzureAgentID    string
	AzureAPIKey     string
	AzureAPIVersion string // defaults to "2025-05-01"
}

// --- 1. AWS Bedrock AgentCore Runtime Driver ---

type BedrockAgentCoreDriver struct {
	Cfg        HyperscalerConfig
	HTTPClient *http.Client
}

func NewBedrockAgentCoreDriver(cfg HyperscalerConfig) *BedrockAgentCoreDriver {
	if cfg.AWSRegion == "" {
		cfg.AWSRegion = "us-east-1"
	}
	return &BedrockAgentCoreDriver{
		Cfg:        cfg,
		HTTPClient: &http.Client{Timeout: 0},
	}
}

func (d *BedrockAgentCoreDriver) Name() string { return "aws-bedrock-agentcore" }

func (d *BedrockAgentCoreDriver) EndpointURL() string {
	base := d.Cfg.AWSEndpointOverride
	if base == "" {
		base = fmt.Sprintf("https://bedrock-agentcore.%s.amazonaws.com", d.Cfg.AWSRegion)
	}
	return fmt.Sprintf("%s/runtimes/%s/invocations", strings.TrimRight(base, "/"), url.PathEscape(d.Cfg.AWSRuntimeARN))
}

func (d *BedrockAgentCoreDriver) ExecuteTurn(ctx context.Context, cmd protocol.StartRunCommand, onEvent func(protocol.CanonicalEvent)) error {
	payload, err := json.Marshal(protocol.WorkerCommand{Type: protocol.CmdStartRun, StartRun: &cmd})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.EndpointURL(), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/x-ndjson")
	// AgentCore maps runtimeSessionId directly to an isolated microVM session!
	req.Header.Set("X-Amzn-Bedrock-AgentCore-Runtime-Session-Id", cmd.ThreadID)
	if d.Cfg.AWSAccessKey != "" && d.Cfg.AWSSecretKey != "" {
		sigv4.SignRequest(req, payload, d.Cfg.AWSRegion, "bedrock-agentcore",
			d.Cfg.AWSAccessKey, d.Cfg.AWSSecretKey, d.Cfg.AWSSessionToken, time.Now().UTC())
	} else if d.Cfg.AWSBearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+d.Cfg.AWSBearerToken)
	}
	return streamHyperscalerEvents(d.HTTPClient, req, cmd, onEvent)
}

// --- 2. GCP Vertex AI Agent Engine Driver ---

type VertexAgentEngineDriver struct {
	Cfg        HyperscalerConfig
	HTTPClient *http.Client
}

func NewVertexAgentEngineDriver(cfg HyperscalerConfig) *VertexAgentEngineDriver {
	if cfg.GCPLocation == "" {
		cfg.GCPLocation = "us-central1"
	}
	return &VertexAgentEngineDriver{
		Cfg:        cfg,
		HTTPClient: &http.Client{Timeout: 0},
	}
}

func (d *VertexAgentEngineDriver) Name() string { return "gcp-vertex-agent-engine" }

func (d *VertexAgentEngineDriver) EndpointURL() string {
	base := d.Cfg.GCPEndpointOverride
	if base == "" {
		base = fmt.Sprintf("https://%s-aiplatform.googleapis.com", d.Cfg.GCPLocation)
	}
	return fmt.Sprintf("%s/v1beta1/projects/%s/locations/%s/reasoningEngines/%s:streamQuery",
		strings.TrimRight(base, "/"), d.Cfg.GCPProject, d.Cfg.GCPLocation, d.Cfg.GCPReasoningEngineID)
}

// EngineProbeReply is in the answer a yaaf engine gives to a call without a
// command, which tells it apart from other engines.
const EngineProbeReply = "call this engine through yaaf's vertex-agent-engine driver"

func (d *VertexAgentEngineDriver) ExecuteTurn(ctx context.Context, cmd protocol.StartRunCommand, onEvent func(protocol.CanonicalEvent)) error {
	if d.Cfg.WorkerProxyURL != "" {
		cmd = commandForHostedWorker(cmd, d.Cfg.WorkerProxyURL)
	}
	token := d.Cfg.GCPAccessToken
	if d.Cfg.GCPTokenSource != nil {
		var err error
		if token, err = d.Cfg.GCPTokenSource(ctx); err != nil {
			return fmt.Errorf("get a Google Cloud access token: %w", err)
		}
	}
	command, err := json.Marshal(protocol.WorkerCommand{Type: protocol.CmdStartRun, StartRun: &cmd})
	if err != nil {
		return err
	}
	// The command travels as a string: Agent Engine parses input and turns
	// every whole number in it into a float (1 becomes 1.0).
	payload, err := json.Marshal(map[string]any{
		"class_method": "stream_query",
		"input":        map[string]any{"yaaf_command": string(command)},
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.EndpointURL(), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/x-ndjson")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return streamHyperscalerEvents(d.HTTPClient, req, cmd, onEvent)
}

// commandForHostedWorker rewrites a run for a worker on another network: proxy
// URLs on this machine become paths under publicBase, and paths on this disk
// are dropped, since the worker's host sets its own.
func commandForHostedWorker(cmd protocol.StartRunCommand, publicBase string) protocol.StartRunCommand {
	rewrite := func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil || u.Path == "" || rewriteLoopbackHost(raw, "public.invalid") == raw {
			return raw
		}
		return strings.TrimRight(publicBase, "/") + u.EscapedPath()
	}
	cmd.MCPProxyURL = rewrite(cmd.MCPProxyURL)
	env := make(map[string]string, len(cmd.ProviderEnv))
	for k, v := range cmd.ProviderEnv {
		env[k] = rewrite(v)
	}
	cmd.ProviderEnv = env
	cmd.WorkspaceDir = ""
	cmd.NativeStatePath = ""
	return cmd
}

// --- 3. Azure AI Foundry Agent Service Driver ---

type AzureFoundryDriver struct {
	Cfg        HyperscalerConfig
	HTTPClient *http.Client
}

func NewAzureFoundryDriver(cfg HyperscalerConfig) *AzureFoundryDriver {
	if cfg.AzureAPIVersion == "" {
		cfg.AzureAPIVersion = "2025-05-01"
	}
	return &AzureFoundryDriver{
		Cfg:        cfg,
		HTTPClient: &http.Client{Timeout: 0},
	}
}

func (d *AzureFoundryDriver) Name() string { return "azure-ai-foundry" }

func (d *AzureFoundryDriver) EndpointURL() string {
	return fmt.Sprintf("%s/agents/%s/runs?api-version=%s",
		strings.TrimRight(d.Cfg.AzureEndpoint, "/"), url.PathEscape(d.Cfg.AzureAgentID), url.QueryEscape(d.Cfg.AzureAPIVersion))
}

func (d *AzureFoundryDriver) ExecuteTurn(ctx context.Context, cmd protocol.StartRunCommand, onEvent func(protocol.CanonicalEvent)) error {
	body := map[string]any{
		"stream":       true,
		"thread_id":    cmd.ThreadID,
		"yaaf_command": protocol.WorkerCommand{Type: protocol.CmdStartRun, StartRun: &cmd},
	}
	payload, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.EndpointURL(), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/x-ndjson")
	if d.Cfg.AzureAPIKey != "" {
		req.Header.Set("api-key", d.Cfg.AzureAPIKey)
	}
	return streamHyperscalerEvents(d.HTTPClient, req, cmd, onEvent)
}

// streamHyperscalerEvents reads either SSE (`data: {...}`) or NDJSON (`{...}`) canonical events
// emitted by a yaaf worker container hosted inside a hyperscaler managed agent runtime.
func streamHyperscalerEvents(client *http.Client, req *http.Request, cmd protocol.StartRunCommand, onEvent func(protocol.CanonicalEvent)) error {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("hyperscaler invoke failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("hyperscaler runtime returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	finished := false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if line == "" || line == "[DONE]" {
				continue
			}
		}
		var ev protocol.CanonicalEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if ev.Type == "" {
			// Not one of ours. Agent Engine reports a failure mid-stream this way.
			var failure struct {
				ErrorCode    any    `json:"errorCode"`
				ErrorMessage string `json:"errorMessage"`
			}
			if json.Unmarshal([]byte(line), &failure) == nil && failure.ErrorMessage != "" {
				return fmt.Errorf("hyperscaler runtime failed: %s", failure.ErrorMessage)
			}
			continue
		}
		if ev.Type == protocol.EventRunCompleted || ev.Type == protocol.EventRunFailed {
			finished = true
		}
		if ev.RunID == "" {
			ev.RunID = cmd.RunID
		}
		if ev.ThreadID == "" {
			ev.ThreadID = cmd.ThreadID
		}
		if ev.Harness == "" {
			ev.Harness = cmd.Agent.Runtime.Harness
		}
		if ev.Model == "" {
			ev.Model = cmd.Agent.Runtime.Model
		}
		onEvent(ev)
	}
	if err := sc.Err(); err != nil {
		return err
	}
	if !finished {
		return fmt.Errorf("hyperscaler runtime closed the stream before the run finished")
	}
	return nil
}
