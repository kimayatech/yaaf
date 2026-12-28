package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/fleet"
	"github.com/kimayatech/yaaf/runtime/version"
)

// handleFleetClusters serves:
//   - GET  /v1/fleet/clusters  (viewer+)
//   - POST /v1/fleet/clusters  (admin) — deploy or register a cluster (guided BYOC or control-plane-executed)
func (s *Server) handleFleetClusters(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		p, ok := s.authorize(w, r, enterprise.RoleViewer)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"clusters": s.Fleet.ListClustersForTenant(s.ownTenant(p)),
			// The version agent planes should run.
			"version": version.Version,
		})

	case http.MethodPost:
		p, ok := s.authorize(w, r, enterprise.RoleAdmin)
		if !ok {
			return
		}
		var req fleet.DeployClusterRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		tenant := s.ownTenant(p)
		req.TenantID = tenant
		if tenant != defaultTenant {
			req.CheckLimit = func() error { return s.checkClusterLimit(tenant) }
		}
		if !s.isOperator(p) {
			// Generated cluster IDs prevent cross-tenant slug collisions and probing.
			req.ClusterID = strings.ReplaceAll(newRandID("cls"), "_", "-")
			if (req.Target == fleet.TargetBedrockAgentCore || req.Target == fleet.TargetAzureFoundry) && strings.TrimSpace(req.Credentials) == "" {
				writeErr(w, http.StatusBadRequest, "credentials are required for workspace cloud runtime deployments")
				return
			}
		}
		if req.ControlPlaneURL == "" {
			req.ControlPlaneURL = s.requestOrigin(r)
		}
		cluster, job, joinToken, err := s.Fleet.DeployCluster(req, p.Subject, s.Vault)
		if s.Fleet.Deploying() {
			s.stayAwake()
		}
		if err != nil {
			switch {
			case errors.Is(err, fleet.ErrOperatorOnly):
				writeErr(w, http.StatusForbidden, err.Error())
				return
			case errors.Is(err, fleet.ErrClusterLimit):
				writeErr(w, http.StatusConflict, err.Error())
				return
			}
			writeFleetErr(w, http.StatusBadRequest, err)
			return
		}
		s.Governance.RecordAudit(p, "fleet.cluster.deployed", cluster.ID, map[string]any{
			"name":         cluster.Name,
			"target":       req.Target,
			"mode":         req.Mode,
			"region":       cluster.Region,
			"deploymentId": job.ID,
			"dryRun":       req.DryRun,
		})
		resp := map[string]any{
			"cluster":    cluster,
			"deployment": job,
		}
		if joinToken != "" {
			resp["joinToken"] = joinToken
		}
		writeJSON(w, http.StatusCreated, resp)

	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// checkClusterLimit refuses another cluster for tenant's organization once its
// workspaces together have as many as its organization may have.
func (s *Server) checkClusterLimit(tenant string) error {
	workspaces := []string{tenant}
	if org := s.workspaceRecord(tenant).OrgID; org != "" && org != enterprise.DefaultOrgID {
		workspaces = workspaces[:0]
		for _, ws := range s.Governance.ListWorkspacesForOrg(org) {
			workspaces = append(workspaces, ws.ID)
		}
	}
	_, limits := s.tenantLimits(tenant)
	limit := *limits.MaxClusters
	if limit < 0 {
		return nil
	}
	total := 0
	for _, id := range workspaces {
		n, err := s.Fleet.CountClustersOwnedBy(id)
		if err != nil {
			return err
		}
		total += n
	}
	if total >= limit {
		return fmt.Errorf("%w (at most %d per organization)", fleet.ErrClusterLimit, limit)
	}
	return nil
}

// handleFleetDeployments serves GET /v1/fleet/deployments and GET /v1/fleet/deployments/{id}.
func (s *Server) handleFleetDeployments(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	tenant := s.ownTenant(p)
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/fleet/deployments"), "/")
	if rest == "" {
		writeJSON(w, http.StatusOK, map[string]any{"deployments": s.Fleet.ListDeploymentsForTenant(tenant)})
		return
	}
	job, ok := s.Fleet.GetDeploymentForTenant(tenant, rest)
	if !ok {
		writeErr(w, http.StatusNotFound, "deployment not found")
		return
	}
	writeJSON(w, http.StatusOK, job)
}

// handleFleetVertexSetup serves GET /v1/fleet/vertex-setup (admin): what an
// admin needs to know about this control plane to prepare Google Cloud for it.
func (s *Server) handleFleetVertexSetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleAdmin)
	if !ok {
		return
	}
	setup := s.Fleet.VertexSetup(r.Context())
	if !s.isOperator(p) {
		// Non-operator tenants bring their own GCP service account; never expose
		// the control plane's host GCP identity or project ID.
		setup.ServiceAccount = ""
		setup.ProjectID = ""
	}
	writeJSON(w, http.StatusOK, setup)
}

// handleFleetClusterLifecycleAction extends /v1/fleet/clusters/{clusterId}/... with:
//   - DELETE /v1/fleet/clusters/{clusterId}
//   - POST   /v1/fleet/clusters/{clusterId}/drain
//   - POST   /v1/fleet/clusters/{clusterId}/rotate-token
func (s *Server) handleFleetClusterLifecycleAction(w http.ResponseWriter, r *http.Request, parts []string) bool {
	clusterID := parts[0]

	if len(parts) == 1 && r.Method == http.MethodDelete {
		p, ok := s.authorize(w, r, enterprise.RoleAdmin)
		if !ok {
			return true
		}
		if !s.Fleet.ClusterOwnedByTenant(s.ownTenant(p), clusterID) {
			if clusterID == "local" {
				writeErr(w, http.StatusForbidden, "cannot delete the embedded local cluster")
			} else {
				writeErr(w, http.StatusNotFound, "cluster not found")
			}
			return true
		}
		cluster, _ := s.Fleet.GetClusterForTenant(s.ownTenant(p), clusterID)
		if err := s.Fleet.DeleteCluster(clusterID); err != nil {
			writeFleetErr(w, http.StatusBadRequest, err)
			return true
		}
		if s.Vault != nil {
			// Cloud runtime credentials stored at deploy time go with the cluster.
			s.Vault.DeleteWorkspaceSecret(fleet.CredentialsSecretName(cluster.TenantID, clusterID))
		}
		s.Governance.ForgetCluster(clusterID)
		s.Governance.RecordAudit(p, "fleet.cluster.deleted", clusterID, nil)
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": clusterID})
		return true
	}

	if len(parts) == 2 && parts[1] == "drain" && r.Method == http.MethodPost {
		p, ok := s.authorize(w, r, enterprise.RoleAdmin)
		if !ok {
			return true
		}
		if !s.Fleet.ClusterOwnedByTenant(s.ownTenant(p), clusterID) {
			if clusterID == "local" {
				writeErr(w, http.StatusForbidden, "only operators can drain the embedded local cluster")
			} else {
				writeErr(w, http.StatusNotFound, "cluster not found")
			}
			return true
		}
		var body struct {
			Draining bool `json:"draining"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return true
		}
		updated, err := s.Fleet.SetDraining(clusterID, body.Draining)
		if err != nil {
			writeErr(w, http.StatusNotFound, err.Error())
			return true
		}
		s.Governance.RecordAudit(p, "fleet.cluster.drain", clusterID, map[string]any{"draining": body.Draining})
		writeJSON(w, http.StatusOK, updated)
		return true
	}

	if len(parts) == 2 && parts[1] == "rotate-token" && r.Method == http.MethodPost {
		p, ok := s.authorize(w, r, enterprise.RoleAdmin)
		if !ok {
			return true
		}
		if !s.Fleet.ClusterOwnedByTenant(s.ownTenant(p), clusterID) {
			if clusterID == "local" {
				writeErr(w, http.StatusForbidden, "the embedded local cluster has no join token")
			} else {
				writeErr(w, http.StatusNotFound, "cluster not found")
			}
			return true
		}
		tok, err := s.Fleet.RotateClusterToken(clusterID)
		if err != nil {
			writeFleetErr(w, http.StatusNotFound, err)
			return true
		}
		s.Governance.RecordAudit(p, "fleet.cluster.token_rotated", clusterID, nil)
		writeJSON(w, http.StatusOK, map[string]any{"clusterId": clusterID, "joinToken": tok})
		return true
	}

	return false
}

// writeFleetErr answers a fleet error: a token-store failure is logged and
// answered 503 without its details; anything else gets status and its text.
func writeFleetErr(w http.ResponseWriter, status int, err error) {
	if errors.Is(err, fleet.ErrTokenStore) {
		log.Printf("fleet: %v", err)
		writeErr(w, http.StatusServiceUnavailable, "the cluster token store is unavailable; try again")
		return
	}
	if errors.Is(err, fleet.ErrVertex) {
		status = http.StatusBadGateway
	}
	writeErr(w, status, err.Error())
}
