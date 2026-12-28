package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/kimayatech/yaaf/runtime/helmchart"
)

type clusterRecord struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Region     string    `json:"region"`
	Driver     string    `json:"driver"`
	Provider   string    `json:"provider"`
	Mode       string    `json:"mode"`
	Providers  *[]string `json:"providers"`
	Version    string    `json:"version"`
	UpgradeTo  string    `json:"upgradeTo"`
	Status     string    `json:"status"`
	Namespace  string    `json:"namespace"`
	LastSeenAt time.Time `json:"lastSeenAt"`
}

const clusterUsage = "usage: yaaf cluster create <name> | list | status <id> | upgrade <id> | delete <id>"

func runCluster(args []string) error {
	if len(args) == 0 {
		return errors.New(clusterUsage)
	}
	cmds := map[string]func([]string) error{
		"create": clusterCreate, "list": clusterList, "status": clusterStatus,
		"upgrade": clusterUpgrade, "delete": clusterDelete,
	}
	run, ok := cmds[args[0]]
	if !ok {
		return fmt.Errorf("unknown command %q; %s", args[0], clusterUsage)
	}
	return run(args[1:])
}

func (c *apiClient) clusters() ([]clusterRecord, error) {
	var out struct {
		Clusters []clusterRecord `json:"clusters"`
	}
	err := c.do(http.MethodGet, "/v1/fleet/clusters", nil, &out)
	return out.Clusters, err
}

func (c *apiClient) cluster(id string) (clusterRecord, error) {
	all, err := c.clusters()
	if err != nil {
		return clusterRecord{}, err
	}
	for _, cl := range all {
		if cl.ID == id {
			return cl, nil
		}
	}
	return clusterRecord{}, fmt.Errorf("no cluster %q (see `yaaf cluster list`)", id)
}

// clusterCreate registers a cluster and shows the command that installs its agent plane,
// or with -apply runs Helm against the current kubectl context.
func clusterCreate(args []string) error {
	fs := flag.NewFlagSet("cluster create", flag.ContinueOnError)
	target := fs.String("target", "kubernetes", "kubernetes, gke-gvisor (sandboxed with gVisor) or docker")
	region := fs.String("region", "", "where the cluster is, such as us-east-1 (shown in Studio)")
	namespace := fs.String("namespace", "yaaf", "Kubernetes namespace to install in")
	apply := fs.Bool("apply", false, "install now with Helm, in the current kubectl context")
	name, err := parseWithLeadingArg(fs, args)
	if err != nil {
		return err
	}
	if name == "" || fs.NArg() > 1 {
		return errors.New("usage: yaaf cluster create <name> [-target kubernetes|gke-gvisor|docker] [-region r] [-namespace yaaf] [-apply]")
	}
	switch *target {
	case "kubernetes", "gke-gvisor", "docker":
	default:
		return fmt.Errorf("-target %q: use kubernetes, gke-gvisor or docker here, and Studio for cloud runtimes", *target)
	}
	if *apply {
		if *target == "docker" {
			return errors.New("-apply uses Helm, so it needs -target kubernetes or gke-gvisor")
		}
		if err := haveHelm(); err != nil {
			return err
		}
	}
	c := newAPIClient()
	var res struct {
		Cluster    clusterRecord `json:"cluster"`
		JoinToken  string        `json:"joinToken"`
		Deployment struct {
			Commands map[string]string `json:"commands"`
		} `json:"deployment"`
	}
	if err := c.do(http.MethodPost, "/v1/fleet/clusters", map[string]any{
		"name": name, "target": *target, "mode": "guided", "region": *region, "namespace": *namespace, "controlPlaneUrl": c.base,
	}, &res); err != nil {
		return err
	}
	cl := res.Cluster
	fmt.Printf("Registered cluster %s (%s)\n", cl.ID, cl.Name)
	if *apply {
		version, err := c.version()
		if err == nil {
			err = helmInstall(c, cl, *namespace, version, res.JoinToken)
		}
		if err != nil {
			return fmt.Errorf("%w\nThe cluster is registered but not installed. Remove it with `yaaf cluster delete %s` before you try again", err, cl.ID)
		}
		if cl, err = waitOnline(c, cl.ID); err != nil {
			return err
		}
		fmt.Printf("%s is online\n", cl.ID)
	} else {
		kind := "helm"
		if *target == "docker" {
			kind = "docker"
		}
		fmt.Printf("\nInstall it with these commands. The token is shown only once.\n\nexport YAAF_CLUSTER_TOKEN=%s\n%s\n\n", res.JoinToken, res.Deployment.Commands[kind])
	}
	if *target != "docker" {
		fmt.Printf("Give it a model key. It stays in your cluster:\n\nkubectl -n %s create secret generic yaaf-provider-keys --from-literal=ANTHROPIC_API_KEY=\"$ANTHROPIC_API_KEY\"\nkubectl -n %s rollout restart deployment yaaf-dataplane-%s\n\n", *namespace, *namespace, cl.ID)
	} else {
		fmt.Printf("Give it a model key by adding -e ANTHROPIC_API_KEY to the docker command. The key stays on that host.\n\n")
	}
	fmt.Printf("Run an agent there by setting runtime.clusterId to %q in its file. Check on the cluster with `yaaf cluster status %s`.\n", cl.ID, cl.ID)
	return nil
}

func clusterList(args []string) error {
	c := newAPIClient()
	all, err := c.clusters()
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tSTATUS\tDRIVER\tREGION\tVERSION")
	for _, cl := range all {
		version := cl.Version
		if cl.UpgradeTo != "" {
			version = strings.TrimSpace(version + " (upgrade to " + cl.UpgradeTo + ")")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", cl.ID, cl.Name, cl.Status, cl.Driver, cl.Region, version)
	}
	return tw.Flush()
}

func clusterStatus(args []string) error {
	fs := flag.NewFlagSet("cluster status", flag.ContinueOnError)
	wait := fs.Bool("wait", false, "wait up to 5 minutes for it to be online")
	id, err := parseWithLeadingArg(fs, args)
	if err != nil {
		return err
	}
	if id == "" {
		return errors.New("usage: yaaf cluster status <id> [-wait]")
	}
	c := newAPIClient()
	cl, err := c.cluster(id)
	if err == nil && *wait && cl.Status != "online" {
		cl, err = waitOnline(c, id)
	}
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	row := func(k, v string) {
		if v != "" {
			fmt.Fprintf(tw, "%s\t%s\n", k, v)
		}
	}
	row("ID", cl.ID)
	row("Name", cl.Name)
	row("Status", cl.Status)
	row("Driver", cl.Driver)
	row("Region", cl.Region)
	row("Namespace", cl.Namespace)
	row("Version", cl.Version)
	if cl.Providers != nil {
		keys := strings.Join(*cl.Providers, ", ")
		if keys == "" {
			keys = "none; agents need one, unless they use the demo harness"
		}
		row("Model keys", keys)
	}
	if !cl.LastSeenAt.IsZero() {
		row("Last seen", cl.LastSeenAt.Local().Format(time.RFC1123))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if cl.UpgradeTo != "" {
		fmt.Printf("\nThe control plane runs %s. Upgrade this cluster with `yaaf cluster upgrade %s`.\n", cl.UpgradeTo, cl.ID)
	}
	return nil
}

func clusterUpgrade(args []string) error {
	fs := flag.NewFlagSet("cluster upgrade", flag.ContinueOnError)
	namespace := fs.String("namespace", "", "namespace it is installed in (default: the one it was created with)")
	apply := fs.Bool("apply", false, "run Helm now, in the current kubectl context")
	id, err := parseWithLeadingArg(fs, args)
	if err != nil {
		return err
	}
	if id == "" {
		return errors.New("usage: yaaf cluster upgrade <id> [-namespace n] [-apply]")
	}
	c := newAPIClient()
	cl, err := c.cluster(id)
	if err != nil {
		return err
	}
	if cl.Mode != "byoc" {
		return fmt.Errorf("%s isn't an agent plane you installed, so there is nothing to upgrade", id)
	}
	if cl.Status == "online" && cl.UpgradeTo == "" {
		fmt.Printf("%s already runs the control plane's version, %s\n", id, cl.Version)
		return nil
	}
	version := cl.UpgradeTo
	if version == "" {
		if version, err = c.version(); err != nil {
			return err
		}
	}
	if *namespace == "" {
		if *namespace = cl.Namespace; *namespace == "" {
			*namespace = "yaaf"
		}
	}
	helm := []string{
		"upgrade", helmchart.ReleaseName(id), helmchart.Ref, "--version", version,
		"--namespace", *namespace, "--reset-then-reuse-values", "--set-string", "image.tag=" + version,
	}
	if !*apply {
		fmt.Printf("If you installed it with Helm (3.14 or later), run:\n\nhelm %s\n\nIf it runs in Docker, start it again with the image ghcr.io/kimayatech/yaaf-dataplane:%s.\n", strings.Join(helm, " "), version)
		return nil
	}
	if err := haveHelm(); err != nil {
		return err
	}
	if err := runHelm("", helm...); err != nil {
		return err
	}
	fmt.Printf("Upgraded %s to %s. Check it with `yaaf cluster status %s -wait`.\n", id, version, id)
	return nil
}

func clusterDelete(args []string) error {
	fs := flag.NewFlagSet("cluster delete", flag.ContinueOnError)
	yes := fs.Bool("yes", false, "don't ask")
	id, err := parseWithLeadingArg(fs, args)
	if err != nil {
		return err
	}
	if id == "" {
		return errors.New("usage: yaaf cluster delete <id> [-yes]")
	}
	c := newAPIClient()
	cl, err := c.cluster(id)
	if err != nil {
		return err
	}
	if !*yes {
		fmt.Fprintf(os.Stderr, "Delete cluster %s (%s)? Its token stops working, and agents set to run on it need another cluster. [y/N] ", cl.ID, cl.Name)
		answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
			return errors.New("not deleted")
		}
	}
	if err := c.do(http.MethodDelete, "/v1/fleet/clusters/"+url.PathEscape(id), nil, nil); err != nil {
		return err
	}
	fmt.Printf("Deleted %s\n", id)
	if cl.Mode == "byoc" && cl.Provider != "docker" {
		ns := cl.Namespace
		if ns == "" {
			ns = "yaaf"
		}
		fmt.Printf("To remove it from Kubernetes too: helm uninstall %s --namespace %s\n", helmchart.ReleaseName(id), ns)
	}
	return nil
}

// version is the control plane's version, which agent planes should match.
func (c *apiClient) version() (string, error) {
	var h struct {
		Version string `json:"version"`
	}
	if err := c.do(http.MethodGet, "/v1/fleet/clusters", nil, &h); err != nil {
		return "", err
	}
	if h.Version == "" {
		return "", errors.New("the control plane doesn't say which version it runs; upgrade it first")
	}
	return h.Version, nil
}

func waitOnline(c *apiClient, id string) (clusterRecord, error) {
	fmt.Fprintf(os.Stderr, "Waiting for %s to connect…\n", id)
	deadline := time.Now().Add(5 * time.Minute)
	for {
		cl, err := c.cluster(id)
		if err != nil || cl.Status == "online" {
			return cl, err
		}
		if time.Now().After(deadline) {
			return cl, fmt.Errorf("%s is still %s after 5 minutes; look at its logs with `kubectl logs deploy/%s`", id, cl.Status, "yaaf-dataplane-"+id)
		}
		time.Sleep(3 * time.Second)
	}
}

func haveHelm() error {
	if _, err := exec.LookPath("helm"); err != nil {
		return errors.New("-apply needs Helm (https://helm.sh/docs/intro/install); without -apply you get the command to run yourself")
	}
	return nil
}

func helmInstall(c *apiClient, cl clusterRecord, namespace, version, token string) error {
	// The token goes through stdin, not the command line, where other users of this
	// machine could read it. JSON is YAML.
	values, err := json.Marshal(map[string]any{
		"cluster":      map[string]string{"id": cl.ID, "name": cl.Name, "region": cl.Region, "driver": cl.Driver},
		"controlPlane": map[string]string{"url": c.base, "clusterToken": token},
		"image":        map[string]string{"tag": version},
	})
	if err != nil {
		return err
	}
	return runHelm(string(values), "upgrade", "--install", helmchart.ReleaseName(cl.ID), helmchart.Ref,
		"--version", version, "--namespace", namespace, "--create-namespace", "--values", "-")
}

func runHelm(stdin string, args ...string) error {
	cmd := exec.Command("helm", args...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("helm: %w", err)
	}
	return nil
}
