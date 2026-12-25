package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/svyourmom/fastfarm/internal/core"
)

// Clustering persistence (docs/PLANS/kubernetes-clustering.md Slice A,
// migration 002): cluster CRUD, node membership with single-control-plane
// enforcement (D4), server-generated join tokens (D3), CP-uploaded
// kubeconfig blobs (D7), and the computed cluster liveness summary (D6).

// maxKubeconfigBytes bounds the CP-uploaded kubeconfig blob (D7).
const maxKubeconfigBytes = 256 * 1024

// clusterColumns is the explicit column list for every clusters SELECT
// (order matters for scanCluster). The kubeconfig BLOB is deliberately not
// listed — it is fetched separately by GetClusterKubeconfig so CRUD paths
// never pull the blob.
const clusterColumns = `id, name, image_id, token, created_at`

// generateClusterToken returns a fresh join token: 32 random bytes, hex
// (D3). Tokens are generated server-side only; callers never supply them.
func generateClusterToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("store: generate cluster token: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// isUniqueViolation reports whether err is a SQLite UNIQUE constraint
// failure, so cluster callers can map it onto core.ErrClusterNameTaken.
func isUniqueViolation(err error) bool {
	var serr *sqlite.Error
	return errors.As(err, &serr) &&
		serr.Code()&0xff == sqlite3.SQLITE_CONSTRAINT &&
		strings.Contains(serr.Error(), "UNIQUE constraint failed")
}

// --- cluster CRUD ----------------------------------------------------------

// CreateCluster inserts a new cluster row. The join token is generated
// server-side (32 random bytes, hex; D3) — any token on the input cluster is
// ignored. An empty ID is replaced with a generated one. A duplicate Name
// fails with core.ErrClusterNameTaken.
func (s *Store) CreateCluster(ctx context.Context, c core.Cluster) (*core.Cluster, error) {
	id := c.ID
	if id == "" {
		var err error
		if id, err = newID(); err != nil {
			return nil, err
		}
	}
	token, err := generateClusterToken()
	if err != nil {
		return nil, err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO clusters (id, name, image_id, token, created_at)
		VALUES (?, ?, ?, ?, ?)`,
		id, c.Name, nullString(c.ImageID), token, nowString())
	if err != nil {
		if isUniqueViolation(err) {
			return nil, fmt.Errorf("store: create cluster %q: %w", c.Name, core.ErrClusterNameTaken)
		}
		return nil, fmt.Errorf("store: create cluster %q: %w", c.Name, err)
	}
	return s.GetClusterByID(ctx, id)
}

// GetClusterByID returns the cluster with the given id, or sql.ErrNoRows
// when unknown. The Token is the full plaintext join token (D3) — deciding
// what to expose is the API layer's job (ClusterDTO carries TokenPrefix).
func (s *Store) GetClusterByID(ctx context.Context, id string) (*core.Cluster, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+clusterColumns+` FROM clusters WHERE id = ?`, id)
	c, err := scanCluster(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sql.ErrNoRows
		}
		return nil, err
	}
	return &c, nil
}

// ListClusters returns all clusters ordered by created_at (id breaks ties).
func (s *Store) ListClusters(ctx context.Context) ([]core.Cluster, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+clusterColumns+` FROM clusters ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("store: list clusters: %w", err)
	}
	defer rows.Close()
	clusters := make([]core.Cluster, 0)
	for rows.Next() {
		c, err := scanCluster(rows)
		if err != nil {
			return nil, err
		}
		clusters = append(clusters, c)
	}
	return clusters, rows.Err()
}

// UpdateCluster applies the non-nil fields of patch to the cluster and
// returns the updated row. A nil patch field leaves the column unchanged;
// ImageID set to "" clears the reference (SQL NULL); RotateToken regenerates
// the join token (D3). Returns sql.ErrNoRows when the cluster does not
// exist; renaming onto a taken name fails with core.ErrClusterNameTaken.
func (s *Store) UpdateCluster(ctx context.Context, id string, patch core.ClusterPatch) (*core.Cluster, error) {
	var sets []string
	var args []any
	add := func(col string, v any) {
		sets = append(sets, col+" = ?")
		args = append(args, v)
	}
	if patch.Name != nil {
		add("name", *patch.Name)
	}
	if patch.ImageID != nil {
		add("image_id", nullString(*patch.ImageID))
	}
	if patch.RotateToken {
		token, err := generateClusterToken()
		if err != nil {
			return nil, err
		}
		add("token", token)
	}
	if len(sets) > 0 {
		q := `UPDATE clusters SET ` + strings.Join(sets, ", ") + ` WHERE id = ?`
		args = append(args, id)
		res, err := s.db.ExecContext(ctx, q, args...)
		if err != nil {
			if isUniqueViolation(err) {
				return nil, fmt.Errorf("store: update cluster %s: %w", id, core.ErrClusterNameTaken)
			}
			return nil, fmt.Errorf("store: update cluster %s: %w", id, err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return nil, err
		} else if n == 0 {
			return nil, sql.ErrNoRows
		}
	}
	return s.GetClusterByID(ctx, id)
}

// DeleteCluster removes the cluster row and unassigns all its members in one
// transaction: members get their cluster columns and k8s state cleared, and
// their pin is cleared when it matches the member's cluster image or the
// cluster's image (the nodes stay otherwise untouched and rejoin the normal
// selection pool). Add-on rows cascade-delete with the cluster (migration
// 004, FK ON DELETE CASCADE).
func (s *Store) DeleteCluster(ctx context.Context, id string) error {
	if err := s.requireCluster(ctx, id); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: delete cluster %s: %w", id, err)
	}
	defer tx.Rollback()

	var imageID sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT image_id FROM clusters WHERE id = ?`, id).Scan(&imageID); err != nil {
		return fmt.Errorf("store: delete cluster %s: %w", id, err)
	}

	// Unassign every member: clear membership + k8s state; drop the pin only
	// when it points at the member's cluster image or this cluster's image.
	// The CASE comparisons against NULL never match, so unset images leave
	// pins alone.
	if _, err := tx.ExecContext(ctx, `
		UPDATE nodes SET
			cluster_id = NULL, cluster_role = NULL, cluster_image_id = NULL,
			k8s_node = NULL, k8s_ready = 0,
			pinned_image_id = CASE WHEN pinned_image_id = ? OR pinned_image_id = cluster_image_id THEN NULL ELSE pinned_image_id END
		WHERE cluster_id = ?`,
		nullString(imageID.String), id); err != nil {
		return fmt.Errorf("store: delete cluster %s: %w", id, err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM clusters WHERE id = ?`, id); err != nil {
		return fmt.Errorf("store: delete cluster %s: %w", id, err)
	}
	return tx.Commit()
}

// scanCluster scans one clusters row (clusterColumns order).
func scanCluster(row rowScanner) (core.Cluster, error) {
	var (
		c         core.Cluster
		imageID   sql.NullString
		createdAt string
	)
	if err := row.Scan(&c.ID, &c.Name, &imageID, &c.Token, &createdAt); err != nil {
		return core.Cluster{}, err
	}
	c.ImageID = imageID.String
	created, err := parseTime(createdAt)
	if err != nil {
		return core.Cluster{}, err
	}
	c.CreatedAt = created
	return c, nil
}

// --- membership -------------------------------------------------------------

// AssignClusterNode assigns the node with the given MAC to the cluster with
// the given role (D4: explicit role). It enforces ErrControlPlaneExists when
// a second control-plane would join, records the effective image in
// nodes.cluster_image_id and pins the node to it (imageID when set — the
// per-node override, Slice B D5 — else the cluster's image; an existing pin
// is kept only when neither is set), and clears stale k8s state so the node
// reports fresh once it boots the cluster image. Re-assigning a node moves or
// refreshes the membership (an existing control-plane re-assigned as
// control-plane is a no-op refresh). Returns sql.ErrNoRows when the cluster
// or node is unknown.
func (s *Store) AssignClusterNode(ctx context.Context, clusterID, mac string, role core.ClusterRole, imageID string) (*core.Node, error) {
	nmac, err := normalizeMAC(mac)
	if err != nil {
		return nil, err
	}
	if !role.Valid() {
		return nil, fmt.Errorf("store: assign node %s to cluster %s: invalid cluster role %q", nmac, clusterID, role)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: assign node %s: %w", nmac, err)
	}
	defer tx.Rollback()

	// The cluster must exist; its image is the pin fallback (D5).
	var clusterImageID sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT image_id FROM clusters WHERE id = ?`, clusterID).Scan(&clusterImageID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sql.ErrNoRows
		}
		return nil, fmt.Errorf("store: assign node %s: %w", nmac, err)
	}

	// Resolve the effective image: the per-node override wins (D5), else the
	// cluster image. The FK on nodes.cluster_image_id / pinned_image_id
	// rejects unknown image IDs (the API layer checks first for clean 400s).
	effectiveImage := imageID
	if effectiveImage == "" {
		effectiveImage = clusterImageID.String
	}

	// Single control-plane per cluster (D4). The node's own current
	// membership is excluded so re-assigning an existing control-plane to
	// control-plane stays a no-op refresh.
	if role == core.RoleControlPlane {
		var n int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM nodes
			WHERE cluster_id = ? AND cluster_role = ? AND mac <> ?`,
			clusterID, string(core.RoleControlPlane), nmac).Scan(&n); err != nil {
			return nil, fmt.Errorf("store: assign node %s: %w", nmac, err)
		}
		if n > 0 {
			return nil, fmt.Errorf("store: assign node %s to cluster %s: %w", nmac, clusterID, core.ErrControlPlaneExists)
		}
	}

	// The node must exist.
	var nodeID string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM nodes WHERE mac = ?`, nmac).Scan(&nodeID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sql.ErrNoRows
		}
		return nil, fmt.Errorf("store: assign node %s: %w", nmac, err)
	}

	// Set membership (recording the effective image for pin rollback on
	// unassign), clear stale k8s state, and pin to the effective image when
	// there is one (COALESCE keeps any existing pin otherwise). A concrete
	// cluster pin also replaces any pending image-name pin.
	if _, err := tx.ExecContext(ctx, `
		UPDATE nodes SET
			cluster_id = ?, cluster_role = ?, cluster_image_id = ?,
			k8s_node = NULL, k8s_ready = 0,
			pinned_image_id = COALESCE(?, pinned_image_id),
			pending_pinned_image = CASE WHEN ? IS NOT NULL THEN '' ELSE pending_pinned_image END
		WHERE id = ?`,
		clusterID, string(role), nullString(effectiveImage), nullString(effectiveImage), nullString(effectiveImage), nodeID); err != nil {
		return nil, fmt.Errorf("store: assign node %s: %w", nmac, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: assign node %s: %w", nmac, err)
	}
	return s.GetNodeByMAC(ctx, nmac)
}

// UnassignClusterNode removes a node's membership from the cluster:
// cluster_id, cluster_role, cluster_image_id, k8s_node and k8s_ready are
// cleared, and the pin is cleared when it matches the member's cluster image
// or the cluster's image (the node rejoins the normal selection pool; a pin
// set independently of the cluster survives). Returns sql.ErrNoRows when the
// cluster is unknown or the node is not a member of it.
func (s *Store) UnassignClusterNode(ctx context.Context, clusterID, mac string) error {
	nmac, err := normalizeMAC(mac)
	if err != nil {
		return err
	}
	// One lookup for both pin-rollback candidates: the member's recorded
	// cluster image (Slice B D5) and the cluster's own image. A missing row
	// means the cluster is unknown or the node is not a member of it.
	var memberImageID, clusterImageID sql.NullString
	if err := s.db.QueryRowContext(ctx, `
		SELECT n.cluster_image_id, c.image_id
		FROM nodes n JOIN clusters c ON c.id = n.cluster_id
		WHERE n.mac = ? AND n.cluster_id = ?`, nmac, clusterID).Scan(&memberImageID, &clusterImageID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return sql.ErrNoRows
		}
		return fmt.Errorf("store: unassign node %s: %w", nmac, err)
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE nodes SET
			cluster_id = NULL, cluster_role = NULL, cluster_image_id = NULL,
			k8s_node = NULL, k8s_ready = 0,
			pinned_image_id = CASE WHEN pinned_image_id = ? OR pinned_image_id = ? THEN NULL ELSE pinned_image_id END
		WHERE mac = ? AND cluster_id = ?`,
		nullString(memberImageID.String), nullString(clusterImageID.String), nmac, clusterID)
	if err != nil {
		return fmt.Errorf("store: unassign node %s: %w", nmac, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ClusterMembers returns the cluster's member nodes with their roles,
// ordered like ListNodes (created_at, id). Returns sql.ErrNoRows when the
// cluster is unknown.
func (s *Store) ClusterMembers(ctx context.Context, clusterID string) ([]core.ClusterMember, error) {
	if err := s.requireCluster(ctx, clusterID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+nodeColumns+` FROM nodes WHERE cluster_id = ? ORDER BY created_at, id`, clusterID)
	if err != nil {
		return nil, fmt.Errorf("store: cluster members %s: %w", clusterID, err)
	}
	defer rows.Close()
	members := make([]core.ClusterMember, 0)
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		members = append(members, core.ClusterMember{Node: *n, Role: n.ClusterRole})
	}
	return members, rows.Err()
}

// livenessAgg folds member rows into a cluster liveness summary (D6). Both
// ClusterLiveness (single cluster) and AllClusterLiveness (batched list
// view) share it so the status rules live in exactly one place.
type livenessAgg struct {
	l            core.ClusterLiveness
	workers      int
	workersReady int
	cpK8sReady   bool
}

// add folds one member row (cluster role, OS status, and live k8s readiness)
// into the summary. OS online alone is not Kubernetes readiness.
func (a *livenessAgg) add(role, status string, k8sReady bool) {
	online := core.NodeStatus(status) == core.StatusOnline
	switch core.ClusterRole(role) {
	case core.RoleControlPlane:
		a.l.NodeCount++
		a.cpK8sReady = online && k8sReady
	case core.RoleWorker:
		a.l.NodeCount++
		a.workers++
		if online && k8sReady {
			a.workersReady++
		}
	}
}

// finalize applies the D6 status rules and returns the summary. A control
// plane counts as online only when its OS heartbeat, live k8s probe, and the
// cluster kubeconfig all agree.
func (a *livenessAgg) finalize(hasKubeconfig bool) core.ClusterLiveness {
	a.l.CPOnline = a.cpK8sReady && hasKubeconfig
	a.l.WorkerReady = a.workersReady
	switch {
	case a.l.NodeCount == 0 || !a.l.CPOnline:
		a.l.Status = core.ClusterProvisioning
	case a.workers == a.workersReady:
		a.l.Status = core.ClusterReady
	default:
		a.l.Status = core.ClusterForming
	}
	return a.l
}

// ClusterLiveness computes the live liveness summary for the cluster (D6):
// member count, whether the control-plane has a live k8s-ready heartbeat and
// kubeconfig, the count of k8s-ready workers, and the computed status.
func (s *Store) ClusterLiveness(ctx context.Context, clusterID string) (core.ClusterLiveness, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT n.cluster_role, n.status, n.k8s_ready,
		        (c.kubeconfig IS NOT NULL AND length(c.kubeconfig) > 0)
		   FROM clusters c
		   LEFT JOIN nodes n ON n.cluster_id = c.id
		  WHERE c.id = ?`, clusterID)
	if err != nil {
		return core.ClusterLiveness{}, fmt.Errorf("store: cluster liveness %s: %w", clusterID, err)
	}
	defer rows.Close()
	var agg livenessAgg
	hasKubeconfig := false
	for rows.Next() {
		var role, status sql.NullString
		var k8sReady sql.NullInt64
		var hasKubeconfigRow int64
		if err := rows.Scan(&role, &status, &k8sReady, &hasKubeconfigRow); err != nil {
			return core.ClusterLiveness{}, err
		}
		hasKubeconfig = hasKubeconfigRow != 0
		if role.Valid && status.Valid { // memberless clusters join with NULL member fields
			agg.add(role.String, status.String, k8sReady.Valid && k8sReady.Int64 != 0)
		}
	}
	if err := rows.Err(); err != nil {
		return core.ClusterLiveness{}, err
	}
	return agg.finalize(hasKubeconfig), nil
}

// AllClusterLiveness computes the liveness summary for every cluster in one
// pass (batching the list view; the D6 rules are shared with ClusterLiveness
// via livenessAgg). The LEFT JOIN keeps memberless clusters present with the
// zero-member summary (provisioning).
func (s *Store) AllClusterLiveness(ctx context.Context) (map[string]core.ClusterLiveness, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT c.id, n.cluster_role, n.status, n.k8s_ready,
		        (c.kubeconfig IS NOT NULL AND length(c.kubeconfig) > 0)
		   FROM clusters c
		   LEFT JOIN nodes n ON n.cluster_id = c.id
		  ORDER BY c.id`)
	if err != nil {
		return nil, fmt.Errorf("store: all cluster liveness: %w", err)
	}
	defer rows.Close()
	aggs := make(map[string]*livenessAgg)
	kubeconfig := make(map[string]bool)
	for rows.Next() {
		var id string
		var role, status sql.NullString
		var k8sReady sql.NullInt64
		var hasKubeconfig int64
		if err := rows.Scan(&id, &role, &status, &k8sReady, &hasKubeconfig); err != nil {
			return nil, err
		}
		agg := aggs[id]
		if agg == nil {
			agg = &livenessAgg{}
			aggs[id] = agg
		}
		kubeconfig[id] = hasKubeconfig != 0
		if role.Valid && status.Valid { // memberless clusters join with NULL member fields
			agg.add(role.String, status.String, k8sReady.Valid && k8sReady.Int64 != 0)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make(map[string]core.ClusterLiveness, len(aggs))
	for id, agg := range aggs {
		out[id] = agg.finalize(kubeconfig[id])
	}
	return out, nil
}

// --- kubeconfig (D7) ---------------------------------------------------------

// SaveClusterKubeconfig stores the kubeconfig blob uploaded by a
// control-plane node (D7), replacing any previous upload. Blobs larger than
// maxKubeconfigBytes are rejected. Returns sql.ErrNoRows when the cluster is
// unknown.
func (s *Store) SaveClusterKubeconfig(ctx context.Context, clusterID string, kubeconfig []byte) error {
	if len(bytes.TrimSpace(kubeconfig)) == 0 {
		return fmt.Errorf("store: save kubeconfig for cluster %s: kubeconfig cannot be empty", clusterID)
	}
	if len(kubeconfig) > maxKubeconfigBytes {
		return fmt.Errorf("store: save kubeconfig for cluster %s: %d bytes exceeds the %d byte limit",
			clusterID, len(kubeconfig), maxKubeconfigBytes)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE clusters SET kubeconfig = ? WHERE id = ?`, kubeconfig, clusterID)
	if err != nil {
		return fmt.Errorf("store: save kubeconfig for cluster %s: %w", clusterID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// GetClusterKubeconfig returns the stored kubeconfig blob, or (nil, nil)
// when the cluster has not uploaded one yet. Returns sql.ErrNoRows when the
// cluster is unknown.
func (s *Store) GetClusterKubeconfig(ctx context.Context, clusterID string) ([]byte, error) {
	var kubeconfig []byte
	if err := s.db.QueryRowContext(ctx,
		`SELECT kubeconfig FROM clusters WHERE id = ?`, clusterID).Scan(&kubeconfig); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sql.ErrNoRows
		}
		return nil, fmt.Errorf("store: get kubeconfig for cluster %s: %w", clusterID, err)
	}
	return kubeconfig, nil
}

// HasClusterKubeconfig reports whether the cluster has a non-empty kubeconfig
// blob without transferring the blob itself (the DTO views only need the
// presence flag). Returns sql.ErrNoRows when the cluster is unknown, matching
// GetClusterKubeconfig.
func (s *Store) HasClusterKubeconfig(ctx context.Context, clusterID string) (bool, error) {
	var n sql.NullInt64
	if err := s.db.QueryRowContext(ctx,
		`SELECT length(kubeconfig) FROM clusters WHERE id = ?`, clusterID).Scan(&n); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, sql.ErrNoRows
		}
		return false, fmt.Errorf("store: check kubeconfig for cluster %s: %w", clusterID, err)
	}
	return n.Int64 > 0, nil
}

// ClusterKubeconfigFlags reports, for every cluster, whether it has a
// non-empty kubeconfig blob — one query for the whole list view (the flag
// never needs the blob itself). Every cluster is present in the map (false
// when unset or empty).
func (s *Store) ClusterKubeconfigFlags(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, (kubeconfig IS NOT NULL AND length(kubeconfig) > 0) FROM clusters`)
	if err != nil {
		return nil, fmt.Errorf("store: cluster kubeconfig flags: %w", err)
	}
	defer rows.Close()
	flags := make(map[string]bool)
	for rows.Next() {
		var id string
		var has int64 // SQLite boolean expression: 0/1 integer
		if err := rows.Scan(&id, &has); err != nil {
			return nil, err
		}
		flags[id] = has != 0
	}
	return flags, rows.Err()
}

// --- k8s state reported by node heartbeats ------------------------------------

// MarkK8sState records the Kubernetes state reported by a cluster node's
// ready heartbeat (ReadyRequest.k8s_node/.k8s_ready — P1 heartbeat-contract
// defect row). It creates nothing — an unknown MAC yields sql.ErrNoRows. An
// empty k8sNode clears the field (e.g. the node stopped running k3s).
func (s *Store) MarkK8sState(ctx context.Context, mac, k8sNode string, k8sReady bool) error {
	nmac, err := normalizeMAC(mac)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE nodes SET k8s_node = ?, k8s_ready = ?
		WHERE mac = ?`,
		nullString(k8sNode), boolInt(k8sReady), nmac)
	if err != nil {
		return fmt.Errorf("store: mark k8s state %s: %w", nmac, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}
