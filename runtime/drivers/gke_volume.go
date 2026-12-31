package drivers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/protocol"
)

// A thread can keep its workspace on a volume of its own. The agent plane still gets a copy
// of what is worth one, for yaaf's file tools and for the case that the volume is lost.

const (
	threadVolumeDir = "/yaaf-thread" // beside /workspace, on the same volume
	volumeSelector  = "app.kubernetes.io/component=thread-volume"
	volumeUsed      = "yaaf.dev/last-used"
)

// MinThreadVolumeDays is longer than a run can take, because a volume counts as used when a
// run's sandbox starts.
const MinThreadVolumeDays = int(MaxRunTime/(24*time.Hour)) + 1

var volumeSize = regexp.MustCompile(`^[1-9][0-9]*(\.[0-9]+)?(Mi|Gi|Ti|M|G|T)$`)

// ValidVolumeSize reports whether Kubernetes would take a size.
func ValidVolumeSize(s string) bool { return volumeSize.MatchString(s) }

// hasVolume reports whether a command's sandbox gets the thread's volume. A setup doesn't.
func (d *GKEgVisorDriver) hasVolume(cmd protocol.StartRunCommand) bool {
	return d.Cfg.ThreadVolumeSize != "" && cmd.FilesURL != "" && (cmd.Environment == nil || cmd.Environment.Script == "")
}

func volumeName(threadID string) string {
	sum := sha256.Sum256([]byte(threadID))
	return "yaaf-thread-" + hex.EncodeToString(sum[:12])
}

// addVolume has a pod keep the workspace on the thread's volume.
func addVolume(cmd protocol.StartRunCommand, pod, container map[string]any) {
	volumes := pod["volumes"].([]map[string]any)
	volumes[0] = map[string]any{"name": "workspace", "persistentVolumeClaim": map[string]any{"claimName": volumeName(cmd.ThreadID)}}
	mounts := container["volumeMounts"].([]map[string]any)
	// In a folder, because a new volume can hold a lost+found that the agent can't read.
	mounts[0]["subPath"] = "workspace"
	container["volumeMounts"] = append(mounts, map[string]any{"name": "workspace", "mountPath": threadVolumeDir, "subPath": "yaaf"})
	container["env"] = append(container["env"].([]map[string]any), map[string]any{"name": protocol.ThreadVolumeVar, "value": threadVolumeDir})
	// Otherwise Kubernetes goes through all files each time.
	pod["securityContext"].(map[string]any)["fsGroupChangePolicy"] = "OnRootMismatch"
}

// kubectlOutput runs a command and returns what it printed, or what went wrong.
func (d *GKEgVisorDriver) kubectlOutput(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, d.Cfg.KubectlBin, append(d.kubectlArgs(), append(args, "-n", d.Cfg.Namespace)...)...)
	var out, errs bytes.Buffer
	c.Stdin, c.Stdout, c.Stderr = bytes.NewReader(stdin), &out, &errs
	if err := c.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(errs.String()))
	}
	return out.Bytes(), nil
}

type volumeClaim struct {
	Metadata struct {
		Name              string
		Annotations       map[string]string
		CreationTimestamp time.Time
		DeletionTimestamp *time.Time
	}
	Status struct{ Phase string }
}

// ensureVolume makes sure that the thread has a volume, and notes that it is in use.
func (d *GKEgVisorDriver) ensureVolume(ctx context.Context, cmd protocol.StartRunCommand) error {
	name, now := volumeName(cmd.ThreadID), time.Now().UTC().Format(time.RFC3339)
	for deadline := time.Now().Add(time.Minute); ; {
		out, err := d.kubectlOutput(ctx, nil, "annotate", "pvc", name, volumeUsed+"="+now, "--overwrite", "-o", "json")
		var claim volumeClaim
		switch {
		case err != nil && strings.Contains(err.Error(), "NotFound"):
			err := d.createVolume(ctx, name, now, cmd)
			if err != nil && strings.Contains(err.Error(), "AlreadyExists") {
				continue
			}
			return err
		case err != nil:
			return err
		case json.Unmarshal(out, &claim) == nil && claim.Metadata.DeletionTimestamp == nil:
			return nil
		case time.Now().After(deadline):
			return fmt.Errorf("the volume %s is still being deleted", name)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (d *GKEgVisorDriver) createVolume(ctx context.Context, name, now string, cmd protocol.StartRunCommand) error {
	size := d.Cfg.ThreadVolumeSize
	if e := cmd.Environment; e != nil && e.Resources.DiskGB > 0 {
		size = strconv.Itoa(e.Resources.DiskGB) + "Gi"
	}
	claim := map[string]any{
		"accessModes": []string{"ReadWriteOnce"},
		"resources":   map[string]any{"requests": map[string]string{"storage": size}},
	}
	if d.Cfg.ThreadVolumeClass != "" {
		claim["storageClassName"] = d.Cfg.ThreadVolumeClass
	}
	b, err := json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": map[string]any{
			"name": name, "namespace": d.Cfg.Namespace,
			"labels":      map[string]string{"app.kubernetes.io/part-of": "yaaf", "app.kubernetes.io/component": "thread-volume"},
			"annotations": map[string]string{volumeUsed: now},
		},
		"spec": claim,
	})
	if err != nil {
		return err
	}
	_, err = d.kubectlOutput(ctx, b, "create", "-f", "-")
	if err == nil {
		go d.removeIdleVolumes()
	}
	return err
}

// DeleteVolume removes a thread's volume for good.
func (d *GKEgVisorDriver) DeleteVolume(ctx context.Context, threadID string) error {
	if d.Cfg.ThreadVolumeSize == "" {
		return nil
	}
	if _, err := d.kubectlOutput(ctx, nil, "delete", "pvc", volumeName(threadID), "--ignore-not-found=true", "--wait=false"); err != nil {
		return fmt.Errorf("delete the thread's volume: %w", err)
	}
	return nil
}

// removeIdleVolumes deletes the volumes of threads that had no turn for long. The agent
// plane's copy of their files stays.
func (d *GKEgVisorDriver) removeIdleVolumes() {
	d.pruning.Lock()
	defer d.pruning.Unlock()
	if time.Since(d.pruned) < time.Hour {
		return
	}
	d.pruned = time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	out, err := d.kubectlOutput(ctx, nil, "get", "pvc", "-l", volumeSelector, "-o", "json")
	var list struct{ Items []volumeClaim }
	if err == nil {
		err = json.Unmarshal(out, &list)
	}
	if err != nil {
		log.Printf("gke-gvisor: looking for the volumes of idle threads: %v", err)
		return
	}
	for _, name := range idleVolumes(list.Items, time.Now().AddDate(0, 0, -d.Cfg.ThreadVolumeDays)) {
		if _, err := d.kubectlOutput(ctx, nil, "delete", "pvc", name, "--ignore-not-found=true", "--wait=false"); err != nil {
			log.Printf("gke-gvisor: deleting the volume %s of an idle thread: %v", name, err)
			return
		}
	}
}

func idleVolumes(claims []volumeClaim, since time.Time) (names []string) {
	for _, c := range claims {
		used, err := time.Parse(time.RFC3339, c.Metadata.Annotations[volumeUsed])
		if err != nil {
			used = c.Metadata.CreationTimestamp
		}
		if used.Before(since) && c.Metadata.DeletionTimestamp == nil {
			names = append(names, c.Metadata.Name)
		}
	}
	return names
}

// volumeProblem explains a pod that didn't start because its volume isn't there.
func (d *GKEgVisorDriver) volumeProblem(threadID string) string {
	var claim volumeClaim
	out, err := d.kubectlOutput(context.Background(), nil, "get", "pvc", volumeName(threadID), "-o", "json")
	if err != nil || json.Unmarshal(out, &claim) != nil || claim.Status.Phase == "Bound" {
		return ""
	}
	return fmt.Sprintf(" The thread's volume %s is %s. Check the cluster's storage class.", claim.Metadata.Name, strings.ToLower(claim.Status.Phase))
}
