// Package helmchart names the published chart that installs an agent plane, and the
// release each cluster gets. The control plane and the CLI both install it.
package helmchart

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Ref is where releases publish deploy/helm/yaaf-dataplane, under the yaaf version.
const Ref = "oci://ghcr.io/kimayatech/charts/yaaf-dataplane"

// ReleaseName is the Helm release of a cluster's agent plane. Helm allows 53 characters.
func ReleaseName(clusterID string) string {
	name := "yaaf-dataplane-" + clusterID
	if len(name) <= 53 {
		return name
	}
	sum := sha256.Sum256([]byte(clusterID))
	return strings.TrimRight(name[:44], "-") + "-" + hex.EncodeToString(sum[:4])
}
