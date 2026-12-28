// Cluster handlers (docs/PLANS/kubernetes-clustering.md Slice A). Two faces:
//
//   - the management API for the Web UI (/api/v1/clusters*), which never
//     serves the full join token — only its last-4 prefix (D3);
//   - the node-facing, MAC-keyed endpoints (cluster-config fetch and
//     kubeconfig upload), which follow the /boot/ssh_pubkey trust model.
//
// Slice A notes:
//   - No cluster-scoped Live Feed events: core.EventType is frozen and has no
//     cluster variant; node online/offline transitions (already published by
//     handleReady) remain the feed's source of cluster liveness.
//   - The kubeconfig-upload route path is frozen without a MAC segment, so
//     the caller MAC travels as a ?mac= query parameter (the codebase has no
//     header-based identity precedent; the path-MAC model is unchanged).
package api

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/k8saddons"
	"github.com/svyourmom/fastfarm/internal/plugins"
)

// maxKubeconfigBytes mirrors the store's blob limit (D7); the handler checks
// up front so oversized uploads get a clean 400 instead of a wrapped store
// error. Keep in sync with internal/store/clusters.go.
const maxKubeconfigBytes = 256 * 1024

// maxAddonValuesBytes mirrors the store's add-on values limit (Slice B D6);
// same clean-400 rationale as maxKubeconfigBytes. Keep in sync with
// internal/store/cluster_addons.go.
const maxAddonValuesBytes = 32 * 1024

// --- management API (Web UI) ---------------------------------------------------

// handleListClusters answers GET /api/v1/clusters. Liveness, kubeconfig
// presence, image names, GPU member counts, and add-on rows are batch-fetched
// (six queries total) rather than one round of lookups per cluster.
func (s *Server) handleListClusters(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	clusters, err := s.st.ListClusters(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	liveness, err := s.st.AllClusterLiveness(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	kubeconfigFlags, err := s.st.ClusterKubeconfigFlags(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	images, err := s.st.ListImages(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	gpuCounts, err := s.st.AllClusterGPUCounts(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	allAddons, err := s.st.AllClusterAddons(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	imageNames := make(map[string]string, len(images))
	for _, img := range images {
		imageNames[img.ID] = img.Name
	}
	dtos := make([]core.ClusterDTO, 0, len(clusters))
	for _, c := range clusters {
		dtos = append(dtos, renderClusterDTO(c, liveness[c.ID], imageNames[c.ImageID], kubeconfigFlags[c.ID], gpuCounts[c.ID], allAddons[c.ID]))
	}
	writeJSON(w, http.StatusOK, core.ClusterListResponse{Clusters: dtos})
}

// handleCreateCluster answers POST /api/v1/clusters: creates a cluster with a
// server-generated join token (D3 — any client-supplied token is ignored by
// the store). The #k8s image tag is UI guidance, not API-enforced.
func (s *Server) handleCreateCluster(w http.ResponseWriter, r *http.Request) {
	var req core.CreateClusterRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	if req.ImageID != "" {
		if _, err := s.st.GetImageByID(ctx, req.ImageID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				writeError(w, http.StatusBadRequest, "image %q not found", req.ImageID)
				return
			}
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
	}
	created, err := s.st.CreateCluster(ctx, core.Cluster{Name: name, ImageID: req.ImageID})
	if err != nil {
		if errors.Is(err, core.ErrClusterNameTaken) {
			writeError(w, http.StatusConflict, "cluster name %q is already in use", name)
			return
		}
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	logf("cluster: created %s name=%s", sanitizeLogText(created.ID), sanitizeLogText(created.Name))
	if err := s.ensureImageDemand(ctx, created.ImageID, "cluster image selected"); err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	dto, err := s.clusterDTO(ctx, *created)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusCreated, dto)
}

// handleGetCluster answers GET /api/v1/clusters/{id}.
func (s *Server) handleGetCluster(w http.ResponseWriter, r *http.Request) {
	cluster, err := s.st.GetClusterByID(r.Context(), r.PathValue("id"))
	if notFound(w, err) {
		return
	}
	dto, err := s.clusterDTO(r.Context(), *cluster)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handleUpdateCluster answers PATCH /api/v1/clusters/{id}: rename, re-point
// the image (empty string clears the reference), and/or rotate the join token
// (D3). Nil fields are left unchanged.
func (s *Server) handleUpdateCluster(w http.ResponseWriter, r *http.Request) {
	var req core.UpdateClusterRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	patch := core.ClusterPatch{RotateToken: req.RotateToken != nil && *req.RotateToken}
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" {
			writeError(w, http.StatusBadRequest, "name cannot be empty")
			return
		}
		patch.Name = &name
	}
	if req.ImageID != nil {
		if *req.ImageID != "" {
			if _, err := s.st.GetImageByID(ctx, *req.ImageID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					writeError(w, http.StatusBadRequest, "image %q not found", *req.ImageID)
					return
				}
				writeError(w, http.StatusInternalServerError, "%v", err)
				return
			}
		}
		patch.ImageID = req.ImageID
	}
	updated, err := s.st.UpdateCluster(ctx, r.PathValue("id"), patch)
	if err != nil {
		switch {
		case errors.Is(err, sql.ErrNoRows):
			writeError(w, http.StatusNotFound, "not found")
		case errors.Is(err, core.ErrClusterNameTaken):
			taken := ""
			if patch.Name != nil {
				taken = *patch.Name
			}
			writeError(w, http.StatusConflict, "cluster name %q is already in use", taken)
		default:
			writeError(w, http.StatusInternalServerError, "%v", err)
		}
		return
	}
	logf("cluster: updated %s name=%s token_rotated=%t", sanitizeLogText(updated.ID), sanitizeLogText(updated.Name), patch.RotateToken)
	if err := s.ensureImageDemand(ctx, updated.ImageID, "cluster image updated"); err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	dto, err := s.clusterDTO(ctx, *updated)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handleDeleteCluster answers DELETE /api/v1/clusters/{id}: removes the
// cluster and unassigns its members (clearing pins that match the cluster
// image).
func (s *Server) handleDeleteCluster(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.st.DeleteCluster(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	s.clearClusterLogState(id)
	logf("cluster: deleted %s", sanitizeLogText(id))
	w.WriteHeader(http.StatusNoContent)
}

// handleListClusterNodes answers GET /api/v1/clusters/{id}/nodes: the
// membership table (MAC + role + node liveness summary + effective boot
// image, Slice B D5).
func (s *Server) handleListClusterNodes(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	clusterID := r.PathValue("id")
	members, err := s.st.ClusterMembers(ctx, clusterID)
	if notFound(w, err) {
		return
	}
	// The cluster image is the fallback for members without a per-node
	// override (COALESCE semantics, mirrored from the store).
	cluster, err := s.st.GetClusterByID(ctx, clusterID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	imageNames := map[string]string{}
	dtos := make([]core.ClusterNodeDTO, 0, len(members))
	for _, m := range members {
		nodeDTO, err := s.nodeDTO(ctx, m.Node, false)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
		dto := core.ClusterNodeDTO{
			MAC:          m.Node.MAC,
			Role:         m.Role,
			Node:         &nodeDTO,
			ClockWarning: core.ClockSkewWarning(m.Node.ClockOffsetMS),
		}
		// Effective boot image (Slice B D5): the member's override when
		// set, else the cluster image.
		imageID := m.Node.ClusterImageID
		if imageID == "" {
			imageID = cluster.ImageID
		}
		if imageID != "" {
			name, ok := imageNames[imageID]
			if !ok {
				name = ""
				if img, err := s.st.GetImageByID(ctx, imageID); err == nil {
					name = img.Name
				} else if !errors.Is(err, sql.ErrNoRows) {
					writeError(w, http.StatusInternalServerError, "%v", err)
					return
				}
				imageNames[imageID] = name
			}
			dto.ImageID = imageID
			dto.ImageName = name
		}
		dtos = append(dtos, dto)
	}
	writeJSON(w, http.StatusOK, core.ClusterNodesResponse{Nodes: dtos})
}

// handleAssignClusterNode answers POST /api/v1/clusters/{id}/nodes: assigns a
// node with an explicit role (D4), pinning it to the cluster image (D5). The
// store enforces the single-control-plane constraint (409). Answers 200, not
// 201: assignment is idempotent — re-assigning an existing member refreshes
// its role and pin rather than creating a new resource.
func (s *Server) handleAssignClusterNode(w http.ResponseWriter, r *http.Request) {
	var req core.ClusterNodeRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	mac, ok := normalizeMAC(req.MAC)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid mac address %q", req.MAC)
		return
	}
	if !req.Role.Valid() {
		writeError(w, http.StatusBadRequest, "invalid cluster role %q (want %q or %q)",
			req.Role, core.RoleControlPlane, core.RoleWorker)
		return
	}
	ctx := r.Context()
	clusterID := r.PathValue("id")
	// Guard against pinning a node to a wrong-architecture cluster image:
	// SelectImage intentionally ignores image.arch on manual pins, so reject
	// arch mismatches at assignment time. Fail closed: every lookup error is
	// surfaced (404 for a missing row, 500 otherwise) instead of being
	// swallowed, which would silently downgrade the guard to "allow".
	// A per-node override (Slice B D5, e.g. a CPU control-plane image for a
	// cluster of GPU workers) is validated the same way as the cluster image.
	cluster, err := s.st.GetClusterByID(ctx, clusterID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "not found")
		} else {
			writeError(w, http.StatusInternalServerError, "%v", err)
		}
		return
	}
	effectiveImageID := req.ImageID
	if effectiveImageID == "" {
		effectiveImageID = cluster.ImageID
	}
	imgName := ""
	if effectiveImageID != "" {
		img, err := s.st.GetImageByID(ctx, effectiveImageID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				writeError(w, http.StatusNotFound, "image %q not found", effectiveImageID)
			} else {
				writeError(w, http.StatusInternalServerError, "%v", err)
			}
			return
		}
		imgName = img.Name
		if img.Arch != "" {
			target, err := s.st.GetNodeByMAC(ctx, mac)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					writeError(w, http.StatusNotFound, "not found")
				} else {
					writeError(w, http.StatusInternalServerError, "%v", err)
				}
				return
			}
			if target.Arch != "" {
				imgArch, okI := core.NormalizeArch(img.Arch)
				nodeArch, okN := core.NormalizeArch(target.Arch)
				if okI && okN && imgArch != nodeArch {
					writeError(w, http.StatusBadRequest,
						"node %s (%s) does not match image %q architecture (%s)",
						mac, nodeArch, img.Name, imgArch)
					return
				}
			}
		}
	}
	node, err := s.st.AssignClusterNode(ctx, clusterID, mac, req.Role, req.ImageID)
	if err != nil {
		switch {
		case errors.Is(err, sql.ErrNoRows):
			writeError(w, http.StatusNotFound, "not found")
		case errors.Is(err, core.ErrControlPlaneExists):
			writeError(w, http.StatusConflict, "cluster already has a control-plane node")
		default:
			writeError(w, http.StatusInternalServerError, "%v", err)
		}
		return
	}
	logf("cluster: assigned %s cluster=%s role=%s image=%s", sanitizeLogText(mac), sanitizeLogText(clusterID), sanitizeLogText(string(req.Role)), sanitizeLogText(imgName))
	if err := s.ensureImageDemand(ctx, effectiveImageID, "cluster node assigned"); err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	s.emitNodeHook(plugins.HookClusterAssigned, *node)
	nodeDTO, err := s.nodeDTO(r.Context(), *node, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	// K8s clock-skew preflight (docs/DESIGN_SPEC.md §9.2): warn the
	// operator when the member's reported clock drifts significantly —
	// etcd quorum and TLS certificate validation degrade well before a
	// full second of drift. Surfaced in the response and the server log;
	// the assignment itself is never blocked on it.
	clockWarning := core.ClockSkewWarning(node.ClockOffsetMS)
	if clockWarning != "" {
		logf("cluster: clock-skew preflight %s: %v", node.MAC, clockWarning)
	}
	writeJSON(w, http.StatusOK, core.ClusterNodeDTO{
		MAC:          node.MAC,
		Role:         node.ClusterRole,
		Node:         &nodeDTO,
		ImageID:      node.ClusterImageID,
		ImageName:    imgName,
		ClockWarning: clockWarning,
	})
}

// handleUnassignClusterNode answers DELETE /api/v1/clusters/{id}/nodes/{mac}:
// removes the membership, clears the pin when it matches the cluster image
// (the node rejoins normal selection), and clears its k8s state.
func (s *Server) handleUnassignClusterNode(w http.ResponseWriter, r *http.Request) {
	mac, ok := normalizeMAC(r.PathValue("mac"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid mac address %q", r.PathValue("mac"))
		return
	}
	ctx := r.Context()
	clusterID := r.PathValue("id")
	role := core.ClusterRole("")
	imageName := ""
	// Best-effort prior state makes the lifecycle log useful without changing
	// the unassign contract or exposing any cluster token.
	if node, err := s.st.GetNodeByMAC(ctx, mac); err == nil {
		role = node.ClusterRole
		imageID := node.ClusterImageID
		if imageID == "" {
			if cluster, err := s.st.GetClusterByID(ctx, clusterID); err == nil {
				imageID = cluster.ImageID
			}
		}
		if imageID != "" {
			if img, err := s.st.GetImageByID(ctx, imageID); err == nil {
				imageName = img.Name
			}
		}
	}
	if err := s.st.UnassignClusterNode(ctx, clusterID, mac); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	s.clearNodeClusterLogState(clusterID, mac)
	logf("cluster: unassigned %s cluster=%s role=%s image=%s", sanitizeLogText(mac), sanitizeLogText(clusterID), sanitizeLogText(string(role)), sanitizeLogText(imageName))
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) clearClusterLogState(clusterID string) {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	for mac, state := range s.clusterConfigLog {
		if strings.HasPrefix(state, clusterID+"|") {
			delete(s.clusterConfigLog, mac)
		}
	}
	for key := range s.addonManifestLog {
		if strings.HasPrefix(key, clusterID+"|") {
			delete(s.addonManifestLog, key)
		}
	}
}

func (s *Server) clearNodeClusterLogState(clusterID, mac string) {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	delete(s.clusterConfigLog, mac)
	delete(s.addonManifestLog, clusterID+"|"+mac)
}

// clearNodeLogState removes all polling and ingest state for a deleted node.
func (s *Server) clearNodeLogState(mac string) {
	s.logMu.Lock()
	delete(s.clusterConfigLog, mac)
	for key := range s.addonManifestLog {
		if strings.HasSuffix(key, "|"+mac) {
			delete(s.addonManifestLog, key)
		}
	}
	s.logMu.Unlock()
	s.clearNodeLogRateState(mac)
}

// handleGetClusterKubeconfig answers GET /api/v1/clusters/{id}/kubeconfig:
// the UI download of the CP-uploaded kubeconfig (D7). 409 until the
// control-plane node has uploaded one.
func (s *Server) handleGetClusterKubeconfig(w http.ResponseWriter, r *http.Request) {
	kubeconfig, err := s.st.GetClusterKubeconfig(r.Context(), r.PathValue("id"))
	if notFound(w, err) {
		return
	}
	if len(kubeconfig) == 0 {
		writeError(w, http.StatusConflict,
			"kubeconfig has not been uploaded yet (the control-plane node uploads it once k3s is up)")
		return
	}
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("Content-Disposition", `attachment; filename="`+r.PathValue("id")+`-kubeconfig.yaml"`)
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(kubeconfig); err != nil {
		logf("api: write kubeconfig: %v", err)
	}
}

// --- node-facing (MAC-keyed, /boot/ssh_pubkey trust model) ---------------------

// handleClusterConfig answers GET /api/v1/nodes/{mac}/cluster-config (D2):
// the node-facing cluster config the k8s agent polls after boot. Unlike
// ClusterDTO it carries the full join token — only assigned nodes fetch it.
// 404 when the node is unassigned. cp_endpoint is included only once the
// cluster's control-plane has heartbeated (is online with a live IP).
func (s *Server) handleClusterConfig(w http.ResponseWriter, r *http.Request) {
	mac, ok := normalizeMAC(r.PathValue("mac"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid mac address %q", r.PathValue("mac"))
		return
	}
	ctx := r.Context()
	node, err := s.st.GetNodeByMAC(ctx, mac)
	if notFound(w, err) {
		return
	}
	if node.ClusterID == "" {
		writeError(w, http.StatusNotFound, "node %s is not assigned to a cluster", mac)
		return
	}
	cluster, err := s.st.GetClusterByID(ctx, node.ClusterID)
	if notFound(w, err) {
		return
	}
	dto := core.ClusterAssignmentDTO{
		ID:    cluster.ID,
		Name:  cluster.Name,
		Role:  node.ClusterRole,
		Token: cluster.Token,
	}
	// https://<cp-ip>:6443 once the CP is online with a live IP; workers
	// re-poll while it is absent (k3s retries natively).
	if members, err := s.st.ClusterMembers(ctx, cluster.ID); err == nil {
		for _, m := range members {
			if m.Role == core.RoleControlPlane && m.Node.Status == core.StatusOnline && m.Node.IPAddress != "" {
				dto.CPEndpoint = "https://" + m.Node.IPAddress + ":6443"
				break
			}
		}
	}
	hasCP := dto.CPEndpoint != ""
	signature := cluster.ID + "|" + string(node.ClusterRole) + "|" + strconv.FormatBool(hasCP)
	s.logMu.Lock()
	if s.clusterConfigLog == nil {
		s.clusterConfigLog = make(map[string]string)
	}
	previous, seen := s.clusterConfigLog[mac]
	changed := !seen || previous != signature
	if changed {
		s.clusterConfigLog[mac] = signature
	}
	s.logMu.Unlock()
	if changed {
		logf("cluster: config %s cluster=%s role=%s has_cp=%t", sanitizeLogText(mac), sanitizeLogText(cluster.ID), sanitizeLogText(string(node.ClusterRole)), hasCP)
	}
	writeJSON(w, http.StatusOK, dto)
}

// handleUploadClusterKubeconfig answers POST /api/v1/clusters/{id}/kubeconfig
// (D7): the control-plane node uploads its k3s kubeconfig once it exists.
// The caller MAC travels as ?mac= (the route path is frozen without a MAC
// segment); the server verifies it belongs to this cluster's control-plane
// member before storing the blob.
func (s *Server) handleUploadClusterKubeconfig(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	mac, ok := normalizeMAC(r.URL.Query().Get("mac"))
	if !ok {
		writeError(w, http.StatusBadRequest, "mac query parameter is required and must be a valid MAC address")
		return
	}
	ctx := r.Context()
	if _, err := s.st.GetClusterByID(ctx, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	node, err := s.st.GetNodeByMAC(ctx, mac)
	if notFound(w, err) {
		return
	}
	if node.ClusterID != id || node.ClusterRole != core.RoleControlPlane {
		writeError(w, http.StatusForbidden, "node %s is not the control-plane of cluster %s", mac, id)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxKubeconfigBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "read body: %v", err)
		return
	}
	if len(bytes.TrimSpace(body)) == 0 {
		logf("cluster: kubeconfig upload rejected for %s from %s: empty body", id, mac)
		writeError(w, http.StatusBadRequest, "kubeconfig body cannot be empty")
		return
	}
	if len(body) > maxKubeconfigBytes {
		logf("cluster: kubeconfig upload rejected for %s from %s: %d bytes exceeds limit", id, mac, len(body))
		writeError(w, http.StatusBadRequest, "kubeconfig exceeds the %d byte limit", maxKubeconfigBytes)
		return
	}
	// Defensively rewrite k3s's default loopback server URL to the CP's LAN IP
	// so downloaded kubeconfigs work off-node even if an agent uploaded the
	// raw /etc/rancher/k3s/k3s.yaml file.
	if node.IPAddress != "" {
		body = bytes.ReplaceAll(body,
			[]byte("https://127.0.0.1:6443"),
			[]byte("https://"+node.IPAddress+":6443"))
	}
	if err := s.st.SaveClusterKubeconfig(ctx, id, body); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	logf("cluster: kubeconfig uploaded for %s from %s (%d bytes)", id, mac, len(body))
	w.WriteHeader(http.StatusNoContent)
}

// --- shared rendering ------------------------------------------------------------

// clusterDTO renders a single cluster row: it fetches the cluster's liveness,
// image name, kubeconfig presence, GPU member counts, and add-on rows from
// the store, then delegates to renderClusterDTO. The list view uses the
// batched path in handleListClusters instead.
func (s *Server) clusterDTO(ctx context.Context, c core.Cluster) (core.ClusterDTO, error) {
	live, err := s.st.ClusterLiveness(ctx, c.ID)
	if err != nil {
		return core.ClusterDTO{}, err
	}
	imageName := ""
	if c.ImageID != "" {
		if img, err := s.st.GetImageByID(ctx, c.ImageID); err == nil {
			imageName = img.Name
		}
	}
	hasKubeconfig, err := s.st.HasClusterKubeconfig(ctx, c.ID)
	if err != nil {
		return core.ClusterDTO{}, err
	}
	addons, err := s.st.ListClusterAddons(ctx, c.ID)
	if err != nil {
		return core.ClusterDTO{}, err
	}
	gpuCounts, err := s.st.AllClusterGPUCounts(ctx)
	if err != nil {
		return core.ClusterDTO{}, err
	}
	return renderClusterDTO(c, live, imageName, hasKubeconfig, gpuCounts[c.ID], addons), nil
}

// renderClusterDTO renders a cluster row with its computed liveness (D6),
// image name, token prefix (last 4 chars, D3 — the full token never reaches
// the UI), kubeconfig presence, GPU member counts (Slice B D4), and the
// add-on view (Slice B: catalog defaults synthesized for rows without config
// yet). It performs no store calls; the list view supplies batch-fetched
// values, single-row views fetch per cluster.
func renderClusterDTO(c core.Cluster, live core.ClusterLiveness, imageName string, hasKubeconfig bool, gpu core.ClusterGPUCounts, addons []core.ClusterAddon) core.ClusterDTO {
	dto := core.ClusterDTO{
		ID:            c.ID,
		Name:          c.Name,
		Status:        live.Status,
		ImageID:       c.ImageID,
		ImageName:     imageName,
		NodeCount:     live.NodeCount,
		CPOnline:      live.CPOnline,
		WorkerReady:   live.WorkerReady,
		HasKubeconfig: hasKubeconfig,
		NvidiaNodes:   gpu.Nvidia,
		AMDNodes:      gpu.AMD,
		Addons:        clusterAddonViews(c.ID, addons),
		CreatedAt:     c.CreatedAt,
	}
	if len(c.Token) > 4 {
		dto.TokenPrefix = c.Token[len(c.Token)-4:]
	}
	return dto
}

// --- cluster add-ons (Slice B, docs/PLANS/kubernetes-gpu-operators.md) ------------

// addonDTO renders one stored add-on row for the wire.
func addonDTO(a core.ClusterAddon) core.ClusterAddonDTO {
	return core.ClusterAddonDTO{
		AddonID:       a.AddonID,
		Enabled:       a.Enabled,
		DriverMode:    a.DriverMode,
		ChartVersion:  a.ChartVersion,
		ValuesYAML:    a.ValuesYAML,
		Status:        a.Status,
		StatusMessage: a.StatusMessage,
		GPUCapacity:   a.GPUCapacity,
		UpdatedAt:     a.UpdatedAt,
	}
}

// clusterAddonViews renders the cluster's add-on view: every catalog entry in
// canonical order (core.AllClusterAddonIDs), with catalog defaults synthesized
// for add-ons that have no stored row yet (the store omits those; Slice B
// Track 0 contract — "returns both catalog entries with defaults even before
// first edit").
func clusterAddonViews(clusterID string, stored []core.ClusterAddon) []core.ClusterAddonDTO {
	byID := make(map[core.ClusterAddonID]core.ClusterAddon, len(stored))
	for _, a := range stored {
		byID[a.AddonID] = a
	}
	out := make([]core.ClusterAddonDTO, 0, len(core.AllClusterAddonIDs))
	for _, id := range core.AllClusterAddonIDs {
		a, ok := byID[id]
		if !ok {
			a = core.ClusterAddon{
				ClusterID:  clusterID,
				AddonID:    id,
				DriverMode: core.DefaultDriverMode(id),
				Status:     core.AddonDisabled,
			}
		}
		out = append(out, addonDTO(a))
	}
	return out
}

// handleListClusterAddons answers GET /api/v1/clusters/{id}/addons with the
// cluster's add-on view as a bare JSON array (the frozen Slice B contract has
// no list-response envelope; the UI reads ClusterAddonDTO[] directly).
func (s *Server) handleListClusterAddons(w http.ResponseWriter, r *http.Request) {
	stored, err := s.st.ListClusterAddons(r.Context(), r.PathValue("id"))
	if notFound(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, clusterAddonViews(r.PathValue("id"), stored))
}

// handleUpdateClusterAddon answers PUT /api/v1/clusters/{id}/addons/{addon_id}
// with the updated add-on config. Nil request fields leave the stored value
// unchanged; the store re-arms status on any real config change (pending when
// the add-on ends up enabled, disabled otherwise — D1/D6). Validation mirrors
// the store's write rules up front so bad input gets a clean 400 instead of a
// wrapped 500.
func (s *Server) handleUpdateClusterAddon(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	addonID := core.ClusterAddonID(r.PathValue("addon_id"))
	if !addonID.Valid() {
		writeError(w, http.StatusBadRequest, "unknown add-on %q", r.PathValue("addon_id"))
		return
	}
	var req core.UpdateClusterAddonRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.DriverMode != nil && !req.DriverMode.ValidFor(addonID) {
		writeError(w, http.StatusBadRequest, "driver mode %q is not valid for add-on %s", *req.DriverMode, addonID)
		return
	}
	if req.ValuesYAML != nil && strings.TrimSpace(*req.ValuesYAML) != "" {
		if len(*req.ValuesYAML) > maxAddonValuesBytes {
			writeError(w, http.StatusBadRequest, "values_yaml exceeds the %d byte limit", maxAddonValuesBytes)
			return
		}
		var doc map[string]any
		if err := yaml.Unmarshal([]byte(*req.ValuesYAML), &doc); err != nil {
			writeError(w, http.StatusBadRequest, "values_yaml is not valid YAML: %v", err)
			return
		}
		if doc == nil {
			writeError(w, http.StatusBadRequest, "values_yaml must be a YAML mapping")
			return
		}
	}
	patch := core.ClusterAddonPatch{
		Enabled:      req.Enabled,
		DriverMode:   req.DriverMode,
		ChartVersion: req.ChartVersion,
		ValuesYAML:   req.ValuesYAML,
	}
	updated, err := s.st.UpsertClusterAddon(r.Context(), id, addonID, patch)
	if notFound(w, err) {
		return
	}
	logf("cluster: addon %s/%s updated enabled=%t", sanitizeLogText(id), sanitizeLogText(string(addonID)), updated.Enabled)
	writeJSON(w, http.StatusOK, addonDTO(*updated))
}

// requireClusterCP verifies the ?mac= caller is the cluster's control-plane
// member — the kubeconfig-upload trust model (Slice A D7): unknown cluster or
// unknown MAC → 404, a member that is not this cluster's CP → 403. It reports
// whether the request may proceed (having answered with an error otherwise).
func (s *Server) requireClusterCP(w http.ResponseWriter, r *http.Request) bool {
	id := r.PathValue("id")
	mac, ok := normalizeMAC(r.URL.Query().Get("mac"))
	if !ok {
		writeError(w, http.StatusBadRequest, "mac query parameter is required and must be a valid MAC address")
		return false
	}
	ctx := r.Context()
	if _, err := s.st.GetClusterByID(ctx, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "not found")
			return false
		}
		writeError(w, http.StatusInternalServerError, "%v", err)
		return false
	}
	node, err := s.st.GetNodeByMAC(ctx, mac)
	if notFound(w, err) {
		return false
	}
	if node.ClusterID != id || node.ClusterRole != core.RoleControlPlane {
		writeError(w, http.StatusForbidden, "node %s is not the control-plane of cluster %s", mac, id)
		return false
	}
	return true
}

// handleGetClusterAddonManifests answers GET
// /api/v1/clusters/{id}/addons/manifests?mac= for the CP k8s-agent (Slice B
// D1): the rendered add-on bundle as text/yaml with ETag: "<sha256>".
//
//   - 204 No Content when no add-ons are enabled: the agent removes
//     fastfarm-addons.yaml so k3s's helm-controller uninstalls the releases.
//   - 304 Not Modified on an If-None-Match hit with the current digest
//     (quoted, unquoted, and weak W/ forms all accepted).
//   - 403 when the caller MAC is not the cluster's control-plane member.
func (s *Server) handleGetClusterAddonManifests(w http.ResponseWriter, r *http.Request) {
	if !s.requireClusterCP(w, r) {
		return
	}
	mac, _ := normalizeMAC(r.URL.Query().Get("mac"))
	manifestKey := r.PathValue("id") + "|" + mac
	stored, err := s.st.ListClusterAddons(r.Context(), r.PathValue("id"))
	if notFound(w, err) {
		return
	}
	var enabled []core.ClusterAddon
	for _, a := range stored {
		if a.Enabled {
			enabled = append(enabled, a)
		}
	}
	manifest, digest, err := k8saddons.Render(enabled)
	if err != nil {
		// The store validates on write; a render error here means a row the
		// renderer cannot honor (fail loud, D2 backstop).
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	if manifest == "" {
		s.logMu.Lock()
		if s.addonManifestLog == nil {
			s.addonManifestLog = make(map[string]string)
		}
		previous := s.addonManifestLog[manifestKey]
		transition := strings.HasPrefix(previous, "200:")
		s.addonManifestLog[manifestKey] = "204"
		s.logMu.Unlock()
		if transition {
			logf("cluster: addons manifests %s mac=%s status=204", sanitizeLogText(r.PathValue("id")), sanitizeLogText(mac))
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if etagMatches(r.Header.Get("If-None-Match"), digest) {
		// A 304 still proves the current manifest digest. Record that state
		// without logging so a later 200 -> 204 transition is not lost after a
		// server restart or the first request carrying an ETag.
		s.logMu.Lock()
		if s.addonManifestLog == nil {
			s.addonManifestLog = make(map[string]string)
		}
		s.addonManifestLog[manifestKey] = "200:" + digest
		s.logMu.Unlock()
		w.WriteHeader(http.StatusNotModified)
		return
	}
	signature := "200:" + digest
	s.logMu.Lock()
	if s.addonManifestLog == nil {
		s.addonManifestLog = make(map[string]string)
	}
	previous, seen := s.addonManifestLog[manifestKey]
	changed := !seen || previous != signature
	s.addonManifestLog[manifestKey] = signature
	s.logMu.Unlock()
	if changed {
		logf("cluster: addons manifests %s mac=%s status=200 digest=%s", sanitizeLogText(r.PathValue("id")), sanitizeLogText(mac), sanitizeLogText(digest))
	}
	w.Header().Set("ETag", "\""+digest+"\"")
	w.Header().Set("Content-Type", "text/yaml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, manifest)
}

// etagMatches reports whether an If-None-Match header value references the
// current digest. Accepts the forms a reconcile loop actually sends: the raw
// digest, the quoted ETag we serve, a weak W/ prefix, and comma-separated
// candidate lists.
func etagMatches(header, digest string) bool {
	if header == "" {
		return false
	}
	for _, candidate := range strings.Split(header, ",") {
		c := strings.TrimSpace(candidate)
		c = strings.TrimPrefix(c, "W/")
		c = strings.Trim(c, "\"")
		if strings.EqualFold(c, digest) {
			return true
		}
	}
	return false
}

// handleUpdateClusterAddonStatus answers POST
// /api/v1/clusters/{id}/addons/status?mac= — the CP k8s-agent posts the
// observed HelmChart states and allocatable GPU counts (Slice B D1). Reports
// for add-ons that are disabled or have no row yet (a config change raced the
// report) are skipped rather than failing the whole batch; unknown add-on IDs
// or statuses are a caller bug and fail with 400.
func (s *Server) handleUpdateClusterAddonStatus(w http.ResponseWriter, r *http.Request) {
	if !s.requireClusterCP(w, r) {
		return
	}
	var req core.AddonStatusUpdateRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	for _, report := range req.Addons {
		if !report.AddonID.Valid() {
			writeError(w, http.StatusBadRequest, "unknown add-on %q in status report", report.AddonID)
			return
		}
		if !report.Status.Valid() {
			writeError(w, http.StatusBadRequest, "invalid status %q for add-on %s", report.Status, report.AddonID)
			return
		}
	}
	ctx := r.Context()
	id := r.PathValue("id")
	stored, err := s.st.ListClusterAddons(ctx, id)
	if notFound(w, err) {
		return
	}
	prior := make(map[core.ClusterAddonID]core.ClusterAddon, len(stored))
	for _, addon := range stored {
		prior[addon.AddonID] = addon
	}
	for _, report := range req.Addons {
		if err := s.st.UpdateClusterAddonStatus(ctx, id, report); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue // disabled/unknown add-on: stale report, drop it
			}
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
		capacity := report.GPUCapacity
		if capacity < 0 {
			capacity = 0
		}
		previous, ok := prior[report.AddonID]
		if !ok || previous.Status != report.Status || previous.StatusMessage != report.StatusMessage || previous.GPUCapacity != capacity {
			logf("cluster: addon %s/%s status=%s message=%q gpu_capacity=%d", sanitizeLogText(id), sanitizeLogText(string(report.AddonID)), sanitizeLogText(string(report.Status)), sanitizeLogText(report.StatusMessage), capacity)
			prior[report.AddonID] = core.ClusterAddon{AddonID: report.AddonID, Status: report.Status, StatusMessage: report.StatusMessage, GPUCapacity: capacity}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
