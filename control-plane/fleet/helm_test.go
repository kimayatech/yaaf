package fleet

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/kimayatech/yaaf/runtime/helmchart"
	"github.com/kimayatech/yaaf/runtime/version"
)

func helmBin(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("helm")
	if err != nil {
		if os.Getenv("YAAF_REQUIRE_HELM") != "" {
			t.Fatal("helm is required but not installed")
		}
		t.Skip("helm is not installed")
	}
	return bin
}

type kubeObject struct {
	Kind     string
	Metadata struct {
		Name      string
		Namespace string
	}
	Spec map[string]any
}

func decodeObjects(t *testing.T, manifest string) map[string]kubeObject {
	t.Helper()
	out := map[string]kubeObject{}
	dec := yaml.NewDecoder(strings.NewReader(manifest))
	for {
		var o kubeObject
		err := dec.Decode(&o)
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("decode manifest: %v\n%s", err, manifest)
		}
		if o.Kind != "" {
			if strings.HasSuffix(o.Metadata.Name, "-proxy-only") {
				o.Kind += " proxy-only"
			}
			if _, dup := out[o.Kind]; dup {
				t.Errorf("more than one %s rendered", o.Kind)
			}
			out[o.Kind] = o
		}
	}
}

// containerOf returns the args and plain env values of a Deployment's only container.
func containerOf(t *testing.T, o kubeObject) (image string, args []string, env map[string]string) {
	t.Helper()
	b, _ := yaml.Marshal(o.Spec)
	var spec struct {
		Template struct {
			Spec struct {
				Containers []struct {
					Image string
					Args  []string
					Env   []struct{ Name, Value string }
				}
			}
		}
	}
	if err := yaml.Unmarshal(b, &spec); err != nil {
		t.Fatal(err)
	}
	cs := spec.Template.Spec.Containers
	if len(cs) != 1 {
		t.Fatalf("want one container, got %d", len(cs))
	}
	env = map[string]string{}
	for _, e := range cs[0].Env {
		env[e.Name] = e.Value
	}
	return cs[0].Image, cs[0].Args, env
}

func checkAgentPlane(t *testing.T, manifest, namespace, driver, runtimeClass, tag string) {
	t.Helper()
	objs := decodeObjects(t, manifest)
	for _, kind := range []string{"ServiceAccount", "Secret", "Deployment", "Namespace", "Role", "RoleBinding", "NetworkPolicy", "NetworkPolicy proxy-only"} {
		if _, ok := objs[kind]; !ok {
			t.Errorf("no %s rendered", kind)
		}
	}
	// A Service or HPA would mean the control plane was installed.
	for _, kind := range []string{"Service", "HorizontalPodAutoscaler"} {
		if _, ok := objs[kind]; ok {
			t.Errorf("%s rendered for an agent plane", kind)
		}
	}
	// Sandboxes with an environment reach the proxies and nothing else, and the other
	// policy, which would allow more, leaves them out.
	selector := func(kind string) string { return fmt.Sprint(objs[kind].Spec["podSelector"]) }
	if egress := fmt.Sprint(objs["NetworkPolicy proxy-only"].Spec["egress"]); strings.Contains(egress, "ipBlock") || strings.Contains(egress, "port:53") || !strings.Contains(egress, "port:8092") {
		t.Errorf("sandboxes with an environment may reach %s", egress)
	}
	if !strings.Contains(selector("NetworkPolicy proxy-only"), "yaaf.dev/network:proxy-only") || !strings.Contains(selector("NetworkPolicy"), "NotIn") {
		t.Errorf("the policies are for %s and %s", selector("NetworkPolicy proxy-only"), selector("NetworkPolicy"))
	}
	d := objs["Deployment"]
	if d.Metadata.Name != "yaaf-dataplane-prod" || d.Metadata.Namespace != namespace {
		t.Errorf("deployment is %s/%s", d.Metadata.Namespace, d.Metadata.Name)
	}
	image, args, env := containerOf(t, d)
	if image != "ghcr.io/kimayatech/yaaf-dataplane:"+tag {
		t.Errorf("image %s", image)
	}
	want := "-control-plane|https://cp.example.com|-cluster-id|prod|-cluster-name|Prod, {east}|-region|us-east-1|-driver|" + driver
	if got := strings.Join(args, "|"); got != want {
		t.Errorf("args\n got %s\nwant %s", got, want)
	}
	if env["YAAF_SANDBOX_RUNTIME_CLASS"] != runtimeClass {
		t.Errorf("runtime class %q, want %q", env["YAAF_SANDBOX_RUNTIME_CLASS"], runtimeClass)
	}
	if env["YAAF_SANDBOX_NAMESPACE"] != objs["Namespace"].Metadata.Name || objs["Role"].Metadata.Namespace != objs["Namespace"].Metadata.Name {
		t.Error("sandbox namespace, Role and agent plane disagree")
	}
	if env["YAAF_SANDBOX_IMAGE_CLAUDE"] != "ghcr.io/kimayatech/yaaf-worker-claude:"+tag {
		t.Errorf("worker image %s", env["YAAF_SANDBOX_IMAGE_CLAUDE"])
	}
}

// Renders the chart with the values and the copy-paste command a Fleet deploy
// generates: both must install an agent plane and no control plane.
func TestFleetDeployInstallsAgentPlane(t *testing.T) {
	helm := helmBin(t)
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	kc := "clusters:\n- name: c\n  cluster: {server: https://k8s.example.com}\nusers:\n- name: u\n  user: {token: t}\n"
	for target, runtimeClass := range map[string]string{TargetGKEgVisor: "gvisor", TargetKubernetes: "none"} {
		t.Run(target, func(t *testing.T) {
			m := NewManager("", nil, nil, nil)
			m.SetRepoRoot(root)
			var fromValues string
			m.SetKubeExecutor(func(ctx context.Context, inv KubeDeployInvocation, _ func(string)) error {
				out, err := exec.CommandContext(ctx, helm, "template", "r", inv.ChartPath, "--namespace", inv.Namespace, "-f", inv.ValuesPath).CombinedOutput()
				fromValues = string(out)
				return err
			})
			_, job, token, err := m.DeployCluster(DeployClusterRequest{
				Name: "Prod, {east}", ClusterID: "prod", Target: target, Mode: DeployModeControlPlane, Region: "us-east-1",
				Namespace: "agents", ControlPlaneURL: "https://cp.example.com", ImageTag: "1.2.3", Kubeconfig: kc, DryRun: true,
			}, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			if job.Status != "succeeded" {
				t.Fatalf("deployment %s: %s\n%s", job.Status, job.Error, fromValues)
			}
			checkAgentPlane(t, fromValues, "agents", target, runtimeClass, "1.2.3")

			// The command shown in Studio, as a dry run without a cluster.
			published := helmchart.Ref + " --version " + version.Version
			if !strings.Contains(job.Commands["helm"], published) {
				t.Fatalf("command doesn't install %s:\n%s", published, job.Commands["helm"])
			}
			script := strings.Replace(job.Commands["helm"], "helm upgrade --install", "helm template", 1)
			script = strings.Replace(script, published, "./deploy/helm/yaaf-dataplane", 1)
			cmd := exec.Command("sh", "-c", script)
			cmd.Dir = root
			cmd.Env = append(os.Environ(), "YAAF_CLUSTER_TOKEN="+token)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v\n%s\n%s", err, script, out)
			}
			checkAgentPlane(t, string(out), "agents", target, runtimeClass, "1.2.3")
			if !strings.Contains(string(out), token) {
				t.Error("join token missing from the rendered Secret")
			}
		})
	}
}

// Both charts turn thread volumes on with one value: the setting, and the right to make them.
func TestThreadVolumesInTheCharts(t *testing.T) {
	helm := helmBin(t)
	for chart, args := range map[string][]string{
		"yaaf":           {"--set", "controlPlane.driver=gke-gvisor"},
		"yaaf-dataplane": {"--set", "cluster.id=c,controlPlane.url=https://cp.example.com,controlPlane.clusterToken=t"},
	} {
		for size, want := range map[string]bool{"": false, "20Gi": true} {
			args := append([]string{"template", "r", "../../deploy/helm/" + chart, "--set", "sandbox.threadVolumes.size=" + size, "--set", "sandbox.threadVolumes.storageClassName=fast"}, args...)
			out, err := exec.Command(helm, args...).CombinedOutput()
			if err != nil {
				t.Fatalf("%s: %v\n%s", chart, err, out)
			}
			for _, part := range []string{"persistentvolumeclaims", "name: YAAF_THREAD_VOLUME_SIZE\n              value: \"20Gi\"", "value: \"fast\"", "name: YAAF_THREAD_VOLUME_DAYS\n              value: \"30\""} {
				if got := strings.Contains(string(out), part); got != want {
					t.Errorf("%s with size %q has %q: %v", chart, size, part, got)
				}
			}
		}
	}
}

func TestInstallCommandsMatchTarget(t *testing.T) {
	for target, want := range map[string]string{TargetKubernetes: "helm", TargetGKEgVisor: "helm", TargetDocker: "docker"} {
		cmds := buildInstallCommands(DeployClusterRequest{Target: target, Namespace: "yaaf"}, "c", driverForTarget(target), "")
		if len(cmds) != 2 || cmds[want] == "" || cmds["cli"] == "" {
			t.Errorf("%s: commands %v, want %s and cli", target, cmds, want)
		}
	}
	docker := buildInstallCommands(DeployClusterRequest{Target: TargetDocker}, "c", "docker", "")["docker"]
	if !strings.Contains(docker, "-driver process") {
		t.Errorf("the data plane image has no docker CLI, so its command can't use that driver:\n%s", docker)
	}
}

func TestHelmReleaseName(t *testing.T) {
	if got := helmReleaseName("prod"); got != "yaaf-dataplane-prod" {
		t.Fatal(got)
	}
	a, b := helmReleaseName(strings.Repeat("a", 47)+"b"), helmReleaseName(strings.Repeat("a", 47)+"c")
	if len(a) > 53 || a == b {
		t.Fatalf("long IDs need short, distinct names: %s %s", a, b)
	}
}

func TestDeployWarnsAboutLoopbackControlPlane(t *testing.T) {
	for url, warn := range map[string]bool{"http://localhost:8080": true, "http://127.0.0.1:8080": true, "https://cp.example.com": false} {
		m := NewManager("", nil, nil, nil)
		_, job, _, err := m.DeployCluster(DeployClusterRequest{Name: "x", Target: TargetKubernetes, ControlPlaneURL: url}, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(strings.Join(job.Logs, "\n"), "WARNING"); got != warn {
			t.Errorf("%s: warning %v, want %v", url, got, warn)
		}
	}
}
