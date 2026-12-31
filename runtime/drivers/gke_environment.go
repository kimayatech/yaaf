package drivers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/protocol"
)

// Pods with an environment have a label, by which a network policy of their own selects
// them: they reach yaaf's proxies and nothing else, not even DNS.
const (
	closedLabel = "yaaf.dev/network"
	closedValue = "proxy-only"
	// defaultDiskGB is also the most that an ordinary pod can have on GKE Autopilot.
	defaultDiskGB = 10
)

// sandboxImage returns the image of a sandbox, and whether yaaf has to be added to it.
func (d *GKEgVisorDriver) sandboxImage(cmd protocol.StartRunCommand, own string) (image string, custom bool) {
	if cmd.Environment != nil && cmd.Environment.Image != "" {
		return cmd.Environment.Image, true
	}
	return own, false
}

// addEnvironment changes a pod for its environment. An image that isn't yaaf's gets yaaf's
// programs from an init container.
func (d *GKEgVisorDriver) addEnvironment(cmd protocol.StartRunCommand, pod, container map[string]any, custom bool) {
	env := cmd.Environment
	mounts := container["volumeMounts"].([]map[string]any)
	volumes := pod["volumes"].([]map[string]any)
	// /workspace, /env and /tmp, where pip and npm download to, share the disk.
	size := strconv.Itoa(cmp.Or(env.Resources.DiskGB, defaultDiskGB)) + "Gi"
	if d.hasVolume(cmd) { // which has the size that was asked for
		size = strconv.Itoa(defaultDiskGB) + "Gi"
	}
	disk := map[string]any{"sizeLimit": size}
	volumes[0]["emptyDir"], volumes[1]["emptyDir"] = disk, disk
	mounts = append(mounts, map[string]any{"name": "environment", "mountPath": protocol.EnvironmentDir})
	volumes = append(volumes, map[string]any{"name": "environment", "emptyDir": disk})
	if custom {
		own := d.Cfg.HarnessImages[cmd.Agent.Runtime.Harness]
		command := slices.Clone(d.Cfg.HarnessEntrypoints[cmd.Agent.Runtime.Harness])
		if len(command) > 0 && command[0] == "node" {
			command[0] = "/yaaf/node/node"
		}
		container["command"] = append([]string{sandboxBin}, command...)
		mounts = append(mounts, map[string]any{"name": "yaaf", "mountPath": "/yaaf", "readOnly": true})
		volumes = append(volumes, map[string]any{"name": "yaaf", "emptyDir": map[string]any{}})
		init := map[string]any{
			"name":  "yaaf",
			"image": own,
			"command": []string{"sh", "-c",
				`cp -dR /yaaf/. /yaaf-copy/ && mkdir -p /yaaf-copy/node && cp "$(command -v node)" /yaaf-copy/node/node`},
			"securityContext": container["securityContext"],
			"resources": map[string]any{
				"requests": map[string]string{"cpu": d.Cfg.CPURequest, "memory": d.Cfg.MemoryRequest},
				"limits":   map[string]string{"cpu": d.Cfg.CPULimit, "memory": d.Cfg.MemoryLimit},
			},
			"volumeMounts": []map[string]any{{"name": "yaaf", "mountPath": "/yaaf-copy"}},
		}
		if d.Cfg.ImagePullPolicy != "" {
			init["imagePullPolicy"] = d.Cfg.ImagePullPolicy
		}
		// The policy for yaaf's own images may be Never, which can't hold for others.
		delete(container, "imagePullPolicy")
		pod["initContainers"] = []map[string]any{init}
	}
	resources := container["resources"].(map[string]any)
	requests := maps.Clone(resources["requests"].(map[string]string))
	limits := maps.Clone(resources["limits"].(map[string]string))
	if cpu := env.Resources.CPU; cpu > 0 {
		v := strconv.Itoa(int(cpu*1000)) + "m"
		requests["cpu"], limits["cpu"] = v, v
	}
	if m := env.Resources.MemoryMB; m > 0 {
		v := strconv.Itoa(m) + "Mi"
		requests["memory"], limits["memory"] = v, v
	}
	// Without a request the pod can land on a node that doesn't have the disk, and GKE
	// Autopilot allows it 1 GB.
	requests["ephemeral-storage"], limits["ephemeral-storage"] = size, size
	container["resources"] = map[string]any{"requests": requests, "limits": limits}
	container["volumeMounts"], pod["volumes"] = mounts, volumes
	// The proxies are given by address. A name could carry data out through DNS.
	pod["dnsPolicy"] = "None"
	pod["dnsConfig"] = map[string]any{"nameservers": []string{"127.0.0.1"}}
	pod["enableServiceLinks"] = false
}

// closedCommand gives a pod without DNS the addresses of the proxies in place of their
// names, and tells its programs the way out.
func closedCommand(ctx context.Context, cmd protocol.StartRunCommand) (protocol.StartRunCommand, error) {
	addrs := map[string]string{}
	for _, raw := range []string{cmd.MCPProxyURL, cmd.ProviderEnv["ANTHROPIC_BASE_URL"]} {
		host, port, err := net.SplitHostPort(hostPort(raw))
		if err != nil || net.ParseIP(host) != nil {
			continue
		}
		ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
		if err != nil {
			return cmd, fmt.Errorf("look up the address of yaaf's proxies for the sandbox: %w", err)
		}
		addrs["http://"+hostPort(raw)] = "http://" + net.JoinHostPort(ips[0].String(), port)
	}
	reach := func(s string) string {
		for name, ip := range addrs {
			if rest, ok := strings.CutPrefix(s, name); ok {
				return ip + rest
			}
		}
		return s
	}
	cmd.MCPProxyURL, cmd.FilesURL, cmd.MessagesURL = reach(cmd.MCPProxyURL), reach(cmd.FilesURL), reach(cmd.MessagesURL)
	cmd.Git = gitAt(cmd.Git, reach)
	e := *cmd.Environment
	e.ArchiveURL = reach(e.ArchiveURL)
	cmd.Environment = &e
	env := map[string]string{}
	for k, v := range cmd.ProviderEnv {
		env[k] = reach(v)
	}
	cmd.ProviderEnv = env
	maps.Copy(env, environmentEnv(cmd))
	return cmd, nil
}

// SetupEnvironment runs the setup in a pod, whose yaaf-sandbox sends the result to
// cmd.Environment.ArchiveURL.
func (d *GKEgVisorDriver) SetupEnvironment(ctx context.Context, cmd protocol.StartRunCommand, say func(line string)) error {
	failure := ""
	err := d.ExecuteTurn(ctx, cmd, func(ev protocol.CanonicalEvent) {
		switch ev.Type {
		case protocol.EventEnvironmentSetup:
			line, _ := ev.Payload["line"].(string)
			say(line)
		case protocol.EventRunFailed:
			failure, _ = ev.Payload["error"].(string)
		}
	})
	if failure != "" {
		return errors.New(failure)
	}
	return err
}

// watchImage ends a pod's context if its image can't be pulled, or yaaf can't start in it.
// kubectl run would wait for it until its time is over.
func (d *GKEgVisorDriver) watchImage(ctx context.Context, pod string) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			out, err := exec.CommandContext(ctx, d.Cfg.KubectlBin, append(d.kubectlArgs(), "get", "pod", pod, "-n", d.Cfg.Namespace, "-o", "json", "--ignore-not-found=true", "--request-timeout=10s")...).Output()
			if err != nil || len(out) == 0 {
				continue
			}
			started, problem := podProblem(out)
			if problem != nil {
				cancel(problem)
			}
			if started || problem != nil {
				return
			}
		}
	}()
	return ctx, func() { cancel(nil) }
}

// podProblem looks for what keeps a pod from ever starting.
func podProblem(raw []byte) (started bool, problem error) {
	type status struct {
		Image string
		State struct {
			Running    *struct{}
			Waiting    *struct{ Reason, Message string }
			Terminated *struct {
				Reason, Message string
				ExitCode        int
			}
		}
	}
	var pod struct {
		Status struct{ InitContainerStatuses, ContainerStatuses []status }
	}
	if json.Unmarshal(raw, &pod) != nil {
		return false, nil
	}
	for _, c := range append(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses...) {
		if w := c.State.Waiting; w != nil {
			switch w.Reason {
			case "ErrImagePull", "ImagePullBackOff", "InvalidImageName", "ErrImageNeverPull":
				return false, fmt.Errorf("the cluster can't pull the image %s: %s", c.Image, w.Message)
			case "CreateContainerError", "RunContainerError", "CreateContainerConfigError":
				return false, fmt.Errorf("the cluster can't start the image %s: %s", c.Image, w.Message)
			}
		}
	}
	for _, c := range pod.Status.InitContainerStatuses {
		if e := c.State.Terminated; e != nil && e.ExitCode != 0 {
			return false, fmt.Errorf("yaaf's files couldn't be copied into the sandbox: exit code %d (%s %s)", e.ExitCode, e.Reason, e.Message)
		}
	}
	for _, c := range pod.Status.ContainerStatuses {
		started = started || c.State.Running != nil || c.State.Terminated != nil
	}
	return started, nil
}

// BuildClosedNetworkPolicy is for the sandboxes with an environment: they reach the agent
// plane's proxies and nothing else.
func (d *GKEgVisorDriver) BuildClosedNetworkPolicy() map[string]any {
	policy := d.BuildSandboxNetworkPolicy()
	policy["metadata"].(map[string]any)["name"] = "yaaf-sandbox-proxy-only"
	spec := policy["spec"].(map[string]any)
	spec["podSelector"] = map[string]any{"matchLabels": map[string]string{
		"app.kubernetes.io/component": "agent-sandbox",
		closedLabel:                   closedValue,
	}}
	spec["egress"] = spec["egress"].([]map[string]any)[1:2] // the rule for the proxies
	return policy
}
