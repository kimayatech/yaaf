package drivers

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/gitproxy"
	"github.com/kimayatech/yaaf/runtime/version"
	"github.com/kimayatech/yaaf/spec"
)

// GKEgVisorConfig configures Kubernetes sandbox execution on GKE Autopilot/Standard with gVisor.
type GKEgVisorConfig struct {
	Namespace          string              // e.g. "yaaf-sandboxes"
	RuntimeClass       string              // defaults to "gvisor"; set to "none" to omit runtimeClassName
	ImagePullPolicy    string              // optional (e.g. "IfNotPresent" or "Never" for local clusters)
	HarnessImages      map[string]string   // harness -> container image
	HarnessEntrypoints map[string][]string // harness -> worker command when exec'ing into a warm pod
	WarmPoolSize       int                 // >0 pre-boots idle hardened pods per harness for sub-second claims
	ServiceAccount     string              // minimal SA with automount=false
	MCPProxyURL        string              // in-cluster MCP proxy URL (e.g. http://yaaf-mcp-proxy.yaaf-system.svc:8090/mcp)
	AdvertiseHost      string              // host sandbox pods use to reach this data plane's proxies (e.g. its pod IP)
	CPURequest         string              // e.g. "250m"
	CPULimit           string              // e.g. "1000m"
	MemoryRequest      string              // e.g. "512Mi"
	MemoryLimit        string              // e.g. "2Gi"
	KubectlBin         string              // defaults to "kubectl"
	KubectlContext     string              // optional --context flag for kubectl
	// ProxyPorts are the TCP ports of the agent plane's LLM and MCP proxies,
	// the only ports the sandbox NetworkPolicy lets pods reach on the
	// control-plane and data-plane pods. Defaults to
	// DefaultSandboxLLMProxyPort and DefaultSandboxMCPProxyPort (plus the
	// port of MCPProxyURL, when set).
	ProxyPorts []int
	// ThreadVolumeSize gives each thread a volume of this size for its workspace, such as
	// "20Gi". Empty means none: the files are copied to each pod and back.
	ThreadVolumeSize  string
	ThreadVolumeClass string // storage class; empty means the cluster's default
	ThreadVolumeDays  int    // delete the volume of a thread without turns after this; default 30
}

// Fixed ports the agent plane's proxies bind under the gke-gvisor driver, so
// the sandbox NetworkPolicy can admit only them.
const (
	DefaultSandboxLLMProxyPort = 8091
	DefaultSandboxMCPProxyPort = 8092
)

// GKEgVisorDriver launches ephemeral, hardened gVisor sandbox pods per agent turn
// (or claims pre-booted pods from WarmPool) while enforcing zero-secret isolation.
type GKEgVisorDriver struct {
	Cfg      GKEgVisorConfig
	WarmPool *WarmPodPool

	pruning sync.Mutex
	pruned  time.Time // when volumes of idle threads were last looked for
}

func NewGKEgVisorDriver(cfg GKEgVisorConfig) *GKEgVisorDriver {
	if cfg.Namespace == "" {
		cfg.Namespace = "yaaf-sandboxes"
	}
	if cfg.RuntimeClass == "" {
		cfg.RuntimeClass = "gvisor"
	}
	if cfg.CPURequest == "" {
		cfg.CPURequest = "250m"
	}
	if cfg.CPULimit == "" {
		cfg.CPULimit = "1000m"
	}
	if cfg.MemoryRequest == "" {
		cfg.MemoryRequest = "512Mi"
	}
	if cfg.MemoryLimit == "" {
		cfg.MemoryLimit = "2Gi"
	}
	if cfg.ThreadVolumeDays <= 0 {
		cfg.ThreadVolumeDays = 30
	}
	if cfg.ThreadVolumeSize != "" {
		cfg.WarmPoolSize = 0 // a pod gets its volumes when it is made
	}
	if cfg.KubectlBin == "" {
		cfg.KubectlBin = "kubectl"
	}
	if len(cfg.ProxyPorts) == 0 {
		cfg.ProxyPorts = []int{DefaultSandboxLLMProxyPort, DefaultSandboxMCPProxyPort}
	}
	// Start from the default image per harness and overlay the configured
	// ones, so overriding one harness's image keeps the others working.
	images := map[string]string{
		spec.HarnessClaudeAgentSDK: "ghcr.io/kimayatech/yaaf-worker-claude:" + version.Version,
		spec.HarnessOpenAIAgents:   "ghcr.io/kimayatech/yaaf-worker-openai:" + version.Version,
		spec.HarnessPi:             "ghcr.io/kimayatech/yaaf-worker-pi:" + version.Version,
		spec.HarnessGoogleADK:      "ghcr.io/kimayatech/yaaf-worker-python:" + version.Version,
		spec.HarnessAntigravitySDK: "ghcr.io/kimayatech/yaaf-worker-antigravity:" + version.Version,
	}
	for h, img := range cfg.HarnessImages {
		if img != "" {
			images[h] = img
		}
	}
	cfg.HarnessImages = images

	entrypoints := map[string][]string{
		spec.HarnessClaudeAgentSDK: {"node", "/yaaf/workers/worker-claude/dist/index.js"},
		spec.HarnessOpenAIAgents:   {"node", "/yaaf/workers/worker-openai/dist/index.js"},
		spec.HarnessPi:             {"node", "/yaaf/workers/worker-pi/dist/index.js"},
		spec.HarnessGoogleADK:      {"python3", "/yaaf/workers/worker-python/worker.py"},
		spec.HarnessAntigravitySDK: {"python3", "/yaaf/workers/worker-antigravity/worker.py"},
	}
	for h, ep := range cfg.HarnessEntrypoints {
		if len(ep) > 0 {
			entrypoints[h] = ep
		}
	}
	cfg.HarnessEntrypoints = entrypoints

	drv := &GKEgVisorDriver{Cfg: cfg}
	if cfg.WarmPoolSize > 0 {
		drv.WarmPool = NewWarmPodPool(cfg.WarmPoolSize, &KubePodLifecycle{Driver: drv})
	}
	return drv
}

func (d *GKEgVisorDriver) Name() string { return "gke-gvisor" }

// RemoteFiles reports that sandboxes have their own disk, so the thread's files are sent
// to them and back.
func (d *GKEgVisorDriver) RemoteFiles() bool { return true }

// podNativeDir is where a pod keeps the harness's session state and Claude's config.
const podNativeDir = "/tmp/yaaf-native"

// BuildSandboxPodSpec generates a hardened Kubernetes Pod manifest running under gVisor.
func (d *GKEgVisorDriver) BuildSandboxPodSpec(cmd protocol.StartRunCommand) (map[string]any, error) {
	image, ok := d.Cfg.HarnessImages[cmd.Agent.Runtime.Harness]
	if !ok {
		return nil, fmt.Errorf("no gke-gvisor container image registered for harness %q", cmd.Agent.Runtime.Harness)
	}
	image, custom := d.sandboxImage(cmd, image)
	podName := "yaaf-sbx-" + strings.ToLower(strings.ReplaceAll(cmd.RunID, "_", "-"))
	if len(podName) > 63 {
		podName = podName[:63]
	}

	envList := []map[string]any{
		{"name": "HOME", "value": "/tmp"},
		{"name": "YAAF_SANDBOX_ISOLATED", "value": "true"},
		{"name": "YAAF_RUNTIME_CLASS", "value": d.Cfg.RuntimeClass},
	}
	keys := make([]string, 0, len(cmd.ProviderEnv))
	for k := range cmd.ProviderEnv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := cmd.ProviderEnv[k]
		// The run's session token is not put in the pod spec: it would sit on
		// kubectl's command line (--overrides) and in the Pod object. Workers
		// read it from the start_run command on stdin instead.
		if cmd.SessionToken != "" && strings.Contains(v, cmd.SessionToken) {
			continue
		}
		if cmd.Environment != nil && strings.Contains(v, cmd.Environment.Token) {
			continue
		}
		envList = append(envList, map[string]any{"name": k, "value": v})
	}

	container := map[string]any{
		"name":       "worker",
		"image":      image,
		"stdin":      true,
		"stdinOnce":  true,
		"workingDir": "/workspace",
		"env":        envList,
		"securityContext": map[string]any{
			"allowPrivilegeEscalation": false,
			"readOnlyRootFilesystem":   true,
			"capabilities": map[string]any{
				"drop": []string{"ALL"},
			},
		},
		"resources": map[string]any{
			"requests": map[string]string{
				"cpu":    d.Cfg.CPURequest,
				"memory": d.Cfg.MemoryRequest,
			},
			"limits": map[string]string{
				"cpu":    d.Cfg.CPULimit,
				"memory": d.Cfg.MemoryLimit,
			},
		},
		"volumeMounts": []map[string]any{
			{"name": "workspace", "mountPath": "/workspace"},
			{"name": "tmp", "mountPath": "/tmp"},
		},
	}
	if d.Cfg.ImagePullPolicy != "" {
		container["imagePullPolicy"] = d.Cfg.ImagePullPolicy
	}
	podSpecObj := map[string]any{
		"restartPolicy":                "Never",
		"automountServiceAccountToken": false,
		"securityContext": map[string]any{
			"runAsNonRoot": true,
			"runAsUser":    10001,
			"runAsGroup":   10001,
			"fsGroup":      10001,
			"seccompProfile": map[string]any{
				"type": "RuntimeDefault",
			},
		},
		"containers": []map[string]any{container},
		"volumes": []map[string]any{
			{"name": "workspace", "emptyDir": map[string]any{"sizeLimit": "3Gi"}},
			{"name": "tmp", "emptyDir": map[string]any{"sizeLimit": "512Mi"}},
		},
	}
	if cmd.Agent.Runtime.LongRunning {
		podSpecObj["activeDeadlineSeconds"] = int64(MaxRunTime/time.Second) + 900
	} else if limit := cmd.Agent.Policies.Budgets.SandboxTimeoutSec; limit > 0 {
		// In case the agent plane is gone, or can't reach the cluster, when the turn ends.
		podSpecObj["activeDeadlineSeconds"] = int64(limit) + 900
	}
	if d.Cfg.RuntimeClass != "" && !strings.EqualFold(d.Cfg.RuntimeClass, "none") {
		podSpecObj["runtimeClassName"] = d.Cfg.RuntimeClass
	}
	if d.Cfg.ServiceAccount != "" {
		podSpecObj["serviceAccountName"] = d.Cfg.ServiceAccount
	}

	labels := map[string]string{
		"app.kubernetes.io/part-of":   "yaaf",
		"app.kubernetes.io/component": "agent-sandbox",
		"yaaf.dev/harness":            cmd.Agent.Runtime.Harness,
		"yaaf.dev/run-id":             cmd.RunID,
	}
	if cmd.Environment != nil {
		labels[closedLabel] = closedValue
		d.addEnvironment(cmd, podSpecObj, container, custom)
	}
	if d.hasVolume(cmd) {
		addVolume(cmd, podSpecObj, container)
	}
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      podName,
			"namespace": d.Cfg.Namespace,
			"labels":    labels,
		},
		"spec": podSpecObj,
	}, nil
}

// sandboxProxyPorts lists the proxy ports sandboxes may reach, sorted and
// without duplicates or invalid entries.
func (d *GKEgVisorDriver) sandboxProxyPorts() []int {
	ports := append([]int(nil), d.Cfg.ProxyPorts...)
	if len(ports) == 0 {
		ports = []int{DefaultSandboxLLMProxyPort, DefaultSandboxMCPProxyPort}
	}
	if d.Cfg.MCPProxyURL != "" {
		if u, err := url.Parse(d.Cfg.MCPProxyURL); err == nil {
			if n, err := strconv.Atoi(u.Port()); err == nil {
				ports = append(ports, n)
			}
		}
	}
	seen := map[int]bool{}
	out := make([]int, 0, len(ports))
	for _, p := range ports {
		if p > 0 && p <= 65535 && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Ints(out)
	return out
}

// BuildSandboxNetworkPolicy blocks GKE metadata server (169.254.169.254) and cluster-internal
// lateral movement, allowing egress ONLY to DNS, the yaaf LLM and MCP proxies (on their
// fixed ports), and public HTTPS LLM APIs.
func (d *GKEgVisorDriver) BuildSandboxNetworkPolicy() map[string]any {
	proxyPorts := []map[string]any{}
	for _, p := range d.sandboxProxyPorts() {
		proxyPorts = append(proxyPorts, map[string]any{"protocol": "TCP", "port": p})
	}
	return map[string]any{
		"apiVersion": "networking.k8s.io/v1",
		"kind":       "NetworkPolicy",
		"metadata": map[string]any{
			"name":      "yaaf-sandbox-egress-isolation",
			"namespace": d.Cfg.Namespace,
		},
		"spec": map[string]any{
			"podSelector": map[string]any{
				"matchLabels": map[string]string{
					"app.kubernetes.io/component": "agent-sandbox",
				},
				"matchExpressions": []map[string]any{
					{"key": closedLabel, "operator": "NotIn", "values": []string{closedValue}},
				},
			},
			"policyTypes": []string{"Ingress", "Egress"},
			"ingress":     []any{}, // Deny all inbound connections to sandboxes
			"egress": []map[string]any{
				{
					// Allow DNS resolution
					"ports": []map[string]any{
						{"protocol": "UDP", "port": 53},
						{"protocol": "TCP", "port": 53},
					},
				},
				{
					// Allow reaching ONLY yaaf's LLM and MCP proxies: their fixed
					// ports on the control-plane or data-plane pods in yaaf-system
					// (the same rule as the Helm chart's default).
					"to": []map[string]any{
						{
							"namespaceSelector": map[string]any{
								"matchLabels": map[string]string{"kubernetes.io/metadata.name": "yaaf-system"},
							},
							"podSelector": map[string]any{
								"matchExpressions": []map[string]any{
									{"key": "app.kubernetes.io/component", "operator": "In", "values": []string{"control-plane", "data-plane"}},
								},
							},
						},
					},
					"ports": proxyPorts,
				},
				{
					// Allow public HTTPS (LLM APIs) while strictly blocking RFC1918 & GCP Metadata 169.254.169.254
					"to": []map[string]any{
						{
							"ipBlock": map[string]any{
								"cidr": "0.0.0.0/0",
								"except": []string{
									"10.0.0.0/8",
									"172.16.0.0/12",
									"192.168.0.0/16",
									"169.254.0.0/16",
								},
							},
						},
					},
					"ports": []map[string]any{
						{"protocol": "TCP", "port": 443},
					},
				},
			},
		},
	}
}

// sandboxCommand rewrites a start_run command for a sandbox pod: proxy URLs
// on this data plane's loopback become AdvertiseHost (or the configured
// in-cluster MCP proxy), and the workspace is the pod's /workspace mount.
func (d *GKEgVisorDriver) sandboxCommand(cmd protocol.StartRunCommand) protocol.StartRunCommand {
	if d.Cfg.MCPProxyURL != "" {
		cmd.MCPProxyURL = d.Cfg.MCPProxyURL
	} else if d.Cfg.AdvertiseHost != "" {
		cmd.MCPProxyURL = rewriteLoopbackHost(cmd.MCPProxyURL, d.Cfg.AdvertiseHost)
	}
	if cmd.FilesURL != "" {
		cmd.FilesURL = strings.TrimSuffix(cmd.MCPProxyURL, "/mcp") + cmd.FilesURL[strings.LastIndex(cmd.FilesURL, "/"):]
	}
	if cmd.MessagesURL != "" {
		cmd.MessagesURL = strings.TrimSuffix(cmd.MCPProxyURL, "/mcp") + cmd.MessagesURL[strings.LastIndex(cmd.MessagesURL, "/"):]
	}
	cmd.Git = gitAt(cmd.Git, func(string) string { return strings.TrimSuffix(cmd.MCPProxyURL, "/mcp") + gitproxy.Path })
	env := make(map[string]string, len(cmd.ProviderEnv)+1)
	for k, v := range cmd.ProviderEnv {
		if d.Cfg.AdvertiseHost != "" {
			v = rewriteLoopbackHost(v, d.Cfg.AdvertiseHost)
		}
		env[k] = v
	}
	cmd.WorkspaceDir = "/workspace"
	if cmd.Environment != nil {
		e := *cmd.Environment
		if e.ArchiveURL != "" {
			e.ArchiveURL = strings.TrimSuffix(cmd.MCPProxyURL, "/mcp") + e.ArchiveURL[strings.LastIndex(e.ArchiveURL, "/"):]
		}
		cmd.Environment = &e
	}
	if cmd.NativeStatePath != "" {
		cmd.NativeStatePath = podNativeDir + "/session.json"
		env["CLAUDE_CONFIG_DIR"] = podNativeDir + "/home/.claude"
	}
	cmd.ProviderEnv = env
	return cmd
}

// rewriteLoopbackHost replaces a loopback or wildcard host in an http(s) URL
// with host, keeping the port, path and query. Values that are not such URLs
// are returned unchanged. IPv6 hosts are bracketed by net.JoinHostPort.
func rewriteLoopbackHost(raw, host string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return raw
	}
	h := strings.ToLower(u.Hostname())
	ip := net.ParseIP(h)
	if h != "localhost" && (ip == nil || !(ip.IsLoopback() || ip.IsUnspecified())) {
		return raw
	}
	if p := u.Port(); p != "" {
		u.Host = net.JoinHostPort(host, p)
	} else if strings.Contains(host, ":") {
		u.Host = "[" + host + "]"
	} else {
		u.Host = host
	}
	return u.String()
}

// BuildWarmPodSpec creates a hardened standby pod manifest for the warm pod pool.
// The pod runs an idle sleep loop with the exact same gVisor/non-root/readOnlyRootFilesystem
// security boundaries until claimed by ExecuteTurn via kubectl exec.
func (d *GKEgVisorDriver) BuildWarmPodSpec(harness string) (string, map[string]any, error) {
	image, ok := d.Cfg.HarnessImages[harness]
	if !ok {
		return "", nil, fmt.Errorf("no gke-gvisor container image registered for harness %q", harness)
	}
	var rb [4]byte
	_, _ = rand.Read(rb[:])
	shortHarness := strings.NewReplacer("-", "", "_", "").Replace(strings.ToLower(harness))
	if len(shortHarness) > 16 {
		shortHarness = shortHarness[:16]
	}
	podName := fmt.Sprintf("yaaf-warm-%s-%s", shortHarness, hex.EncodeToString(rb[:]))
	pod, err := d.BuildSandboxPodSpec(protocol.StartRunCommand{
		RunID: podName,
		Agent: spec.AgentSpec{Runtime: spec.RuntimeSpec{Harness: harness}},
	})
	if err != nil {
		return "", nil, err
	}
	meta := pod["metadata"].(map[string]any)
	meta["name"] = podName
	labels := meta["labels"].(map[string]string)
	labels["yaaf.dev/warm-pool"] = "true"
	delete(labels, "yaaf.dev/run-id")

	podSpec := pod["spec"].(map[string]any)
	// Bound warm pod lifetime so an orphaned standby pod can never live forever.
	podSpec["activeDeadlineSeconds"] = int64(3600)
	containers := podSpec["containers"].([]map[string]any)
	containers[0]["image"] = image
	containers[0]["stdin"] = false
	containers[0]["stdinOnce"] = false
	containers[0]["command"] = []string{"sh", "-c", "trap 'exit 0' TERM INT; while true; do sleep 3600; done"}
	return podName, pod, nil
}

// KubePodLifecycle implements PodLifecycle for WarmPodPool using kubectl.
type KubePodLifecycle struct {
	Driver *GKEgVisorDriver
}

func (k *KubePodLifecycle) kubectlArgs(rest ...string) []string {
	args := []string{}
	if k.Driver.Cfg.KubectlContext != "" {
		args = append(args, "--context", k.Driver.Cfg.KubectlContext)
	}
	return append(args, rest...)
}

func (k *KubePodLifecycle) SpawnWarmPod(ctx context.Context, harness string) (WarmPod, error) {
	podName, manifest, err := k.Driver.BuildWarmPodSpec(harness)
	if err != nil {
		return WarmPod{}, err
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return WarmPod{}, err
	}
	apply := exec.CommandContext(ctx, k.Driver.Cfg.KubectlBin, k.kubectlArgs("apply", "-f", "-")...)
	apply.Stdin = bytes.NewReader(raw)
	if out, err := apply.CombinedOutput(); err != nil {
		return WarmPod{}, fmt.Errorf("apply warm pod %s: %w (%s)", podName, err, strings.TrimSpace(string(out)))
	}
	waitCmd := exec.CommandContext(ctx, k.Driver.Cfg.KubectlBin, k.kubectlArgs(
		"wait", "--for=condition=Ready", "pod/"+podName, "-n", k.Driver.Cfg.Namespace, "--timeout=90s",
	)...)
	if out, err := waitCmd.CombinedOutput(); err != nil {
		_ = k.DeletePod(context.Background(), WarmPod{Name: podName, Harness: harness, Namespace: k.Driver.Cfg.Namespace})
		return WarmPod{}, fmt.Errorf("wait warm pod %s ready: %w (%s)", podName, err, strings.TrimSpace(string(out)))
	}
	return WarmPod{
		Name:      podName,
		Harness:   harness,
		Namespace: k.Driver.Cfg.Namespace,
		CreatedAt: time.Now().UTC(),
	}, nil
}

func (k *KubePodLifecycle) DeletePod(ctx context.Context, pod WarmPod) error {
	ns := pod.Namespace
	if ns == "" {
		ns = k.Driver.Cfg.Namespace
	}
	del := exec.CommandContext(ctx, k.Driver.Cfg.KubectlBin, k.kubectlArgs(
		"delete", "pod", pod.Name, "-n", ns, "--ignore-not-found=true", "--grace-period=0", "--force",
	)...)
	_, err := del.CombinedOutput()
	return err
}

// ExecuteTurn claims a pre-booted warm pod when WarmPool is enabled (sub-second startup,
// recycled immediately after the turn), or falls back to launching an ephemeral gVisor pod
// via kubectl run --overrides, streaming NDJSON events over stdio.
func (d *GKEgVisorDriver) ExecuteTurn(ctx context.Context, cmd protocol.StartRunCommand, onEvent func(protocol.CanonicalEvent)) error {
	// Rewrite URLs before building the pod spec or exec payload, so the worker
	// receives the addresses the sandbox can actually reach.
	cmd = d.sandboxCommand(cmd)
	if cmd.Environment != nil {
		var err error
		if cmd, err = closedCommand(ctx, cmd); err != nil {
			return err
		}
	}

	// A warm pod lives for an hour at most, and has no environment.
	if d.WarmPool != nil && !cmd.Agent.Runtime.LongRunning && cmd.Environment == nil {
		if ep := d.Cfg.HarnessEntrypoints[cmd.Agent.Runtime.Harness]; len(ep) > 0 {
			if pod, _, err := d.WarmPool.Claim(ctx, cmd.Agent.Runtime.Harness); err == nil {
				emitted := false
				err := d.executeInWarmPod(ctx, pod, ep, cmd, func(ev protocol.CanonicalEvent) {
					emitted = true
					onEvent(ev)
				})
				_ = d.WarmPool.Recycle(context.Background(), pod)
				if err == nil || emitted || ctx.Err() != nil {
					return err
				}
				// Warm pod failed before emitting any events (e.g. evicted while idle
				// or pods/exec transient error); fall back to a fresh cold sandbox pod.
			}
		}
	}

	if d.hasVolume(cmd) {
		if err := d.ensureVolume(ctx, cmd); err != nil {
			return fmt.Errorf("the thread's volume: %w", err)
		}
	}
	podSpec, err := d.BuildSandboxPodSpec(cmd)
	if err != nil {
		return err
	}

	overrides, err := json.Marshal(podSpec)
	if err != nil {
		return err
	}
	meta := podSpec["metadata"].(map[string]any)
	podName := meta["name"].(string)
	image, _ := d.sandboxImage(cmd, d.Cfg.HarnessImages[cmd.Agent.Runtime.Harness])

	args := append(d.kubectlArgs(),
		"run", podName,
		"-n", d.Cfg.Namespace,
		"--rm", "-i",
		"--restart=Never",
		"--image="+image,
		"--overrides="+string(overrides),
	)
	sctx := ctx
	if cmd.Environment != nil {
		var watched func()
		sctx, watched = d.watchImage(ctx, podName)
		defer watched()
	}
	if cmd.Environment != nil || d.hasVolume(cmd) {
		// Its image may be large, and a new volume takes a while.
		args = append(args, "--pod-running-timeout="+maxStart.String())
	}
	proc := exec.CommandContext(sctx, d.Cfg.KubectlBin, args...)
	deletePod := func(args ...string) error {
		return d.kubectl(append([]string{"delete", "pod", podName, "-n", d.Cfg.Namespace, "--wait=false"}, args...)...)
	}
	if cmd.Agent.Runtime.LongRunning {
		// The run's last pod may still be there, and has the same name.
		if err := d.kubectl("delete", "pod", podName, "-n", d.Cfg.Namespace, "--ignore-not-found=true", "--grace-period=0", "--force", "--timeout=25s"); err != nil {
			return fmt.Errorf("remove the run's last pod: %w", err)
		}
	}
	// The pod's yaaf-sandbox gets SIGTERM, ends the worker and saves the files. The pod may
	// not exist yet: kubectl run would still create it then, and the turn would go on.
	stop := func(ended <-chan struct{}) error {
		giveUp := time.Now().Add(10 * time.Second)
		for {
			err := deletePod("--request-timeout=5s")
			if err == nil || time.Now().After(giveUp) {
				return err
			}
			select {
			case <-ended:
				return nil
			case <-time.After(300 * time.Millisecond):
			}
		}
	}
	err = streamWorker(sctx, proc, cmd, stop, stopGrace, onEvent)
	if cause := context.Cause(sctx); ctx.Err() == nil && cause != nil {
		_ = deletePod("--ignore-not-found=true", "--grace-period=0", "--force")
		return cause
	}
	if ctx.Err() != nil {
		_ = deletePod("--ignore-not-found=true", "--grace-period=0", "--force")
	}
	if err != nil {
		why := ""
		if d.hasVolume(cmd) {
			why = d.volumeProblem(cmd.ThreadID)
		}
		return fmt.Errorf("gke-gvisor pod %s failed: %w%s", podName, err, why)
	}
	return nil
}

// stopGrace is how long a stopped turn's pod has to save the thread's files. Kubernetes
// kills it after 30 seconds.
const stopGrace = 35 * time.Second

func (d *GKEgVisorDriver) kubectlArgs() []string {
	if d.Cfg.KubectlContext != "" {
		return []string{"--context", d.Cfg.KubectlContext}
	}
	return nil
}

// kubectl runs a command to end a turn, so not under the turn's own context.
func (d *GKEgVisorDriver) kubectl(args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, d.Cfg.KubectlBin, append(d.kubectlArgs(), args...)...).Run()
}

func (d *GKEgVisorDriver) executeInWarmPod(
	ctx context.Context,
	pod WarmPod,
	entrypoint []string,
	cmd protocol.StartRunCommand,
	onEvent func(protocol.CanonicalEvent),
) error {
	ns := pod.Namespace
	if ns == "" {
		ns = d.Cfg.Namespace
	}
	// Through yaaf-sandbox, like the images' own entrypoint. Images from before it was
	// added start the worker directly.
	args := append(d.kubectlArgs(), "exec", "-i", "-n", ns, pod.Name, "--",
		"sh", "-c", `if [ -x "$0" ]; then exec "$0" "$@"; fi; exec "$@"`, sandboxBin)
	args = append(args, entrypoint...)
	proc := exec.CommandContext(ctx, d.Cfg.KubectlBin, args...)
	// Ending kubectl exec, or deleting the pod, gives the turn's processes no signal.
	stop := func(<-chan struct{}) error {
		return d.kubectl("exec", "-n", ns, pod.Name, "--", "sh", "-c",
			`found=1; for p in /proc/[0-9]*; do [ "$(readlink "$p/exe")" = "$0" ] && kill -TERM "${p#/proc/}" && found=0; done; exit $found`, sandboxBin)
	}
	if err := streamWorker(ctx, proc, cmd, stop, stopGrace, onEvent); err != nil {
		return fmt.Errorf("gke-gvisor warm pod %s failed: %w", pod.Name, err)
	}
	return nil
}

// sandboxBin is yaaf-sandbox in the worker images.
const sandboxBin = "/yaaf/bin/yaaf-sandbox"
