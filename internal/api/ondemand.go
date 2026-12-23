package api

import (
	"context"
	"database/sql"
	"errors"
	"log"

	"github.com/svyourmom/fastfarm/internal/core"
)

const buildWaitRetrySec = 30

// ensureDesiredBuild sends one pending image through the shared queue. A
// missing queue makes the image unbuildable for boot purposes, allowing the
// caller to fall back to a ready image rather than waiting forever.
func (s *Server) ensureDesiredBuild(ctx context.Context, img core.Image, reason string) (enqueued, skipped bool, err error) {
	if s.buildQueue == nil {
		return false, true, nil
	}
	return s.buildQueue.EnsurePending(ctx, img.ID, reason)
}

// ensureImageDemand is used by cluster mutations, where the cluster image is
// itself an explicit demand even before any member has checked in.
func (s *Server) ensureImageDemand(ctx context.Context, imageID, reason string) error {
	if s.buildQueue == nil || imageID == "" {
		return nil
	}
	_, _, err := s.buildQueue.EnsurePending(ctx, imageID, reason)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // the image was deleted between validation and the trigger
	}
	return err
}

// ensureNodeDemand evaluates the node's current desired image after a pin or
// manual-tag mutation and queues it only when that image is still pending.
func (s *Server) ensureNodeDemand(ctx context.Context, node core.Node, reason string) error {
	if s.buildQueue == nil || node.Status == core.StatusDisabled || (node.Arch == "" && node.PinnedImageID == "") {
		return nil
	}
	images, err := s.st.ListImages(ctx)
	if err != nil {
		return err
	}
	desired, _, _, ok := core.SelectDesiredImage(s.nodeTagsOf(ctx, node.ID), node.Arch, images, node.PinnedImageID)
	if !ok || desired.BuildStatus != core.BuildPending {
		return nil
	}
	_, _, err = s.ensureDesiredBuild(ctx, desired, reason)
	return err
}

// resolvePendingPinsAndQueue binds image-name pins left by an inventory import
// and queues the image when at least one non-disabled node is waiting for it.
// Explicit pins are protected by the store's conditional update. Disabled
// nodes still receive the binding, but do not create build demand.
func (s *Server) resolvePendingPinsAndQueue(ctx context.Context, img core.Image) error {
	bound, err := s.st.ResolvePendingPinsForImage(ctx, img.Name, img.ID)
	if err != nil || bound == 0 || img.BuildStatus != core.BuildPending {
		return err
	}
	nodes, err := s.st.ListNodes(ctx)
	if err != nil {
		return err
	}
	activeDemand := false
	for _, node := range nodes {
		if node.PinnedImageID == img.ID && node.Status != core.StatusDisabled {
			activeDemand = true
			break
		}
	}
	if !activeDemand {
		return nil
	}
	_, _, err = s.ensureDesiredBuild(ctx, img, "pending inventory pin resolved")
	if errors.Is(err, sql.ErrNoRows) {
		return nil // the image was deleted after binding
	}
	return err
}

// ResolvePendingPinsForImages applies all images returned by a Git sync before
// the caller reconciles the remaining node and cluster demand.
func (s *Server) ResolvePendingPinsForImages(ctx context.Context, images []core.Image) error {
	var firstErr error
	for _, img := range images {
		if err := s.resolvePendingPinsAndQueue(ctx, img); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// ReconcilePendingBuilds reconciles demand after a lazy Git sync. Existing
// nodes contribute their desired pending images, and explicit cluster image
// references contribute as well. Unused repository examples remain pending.
func (s *Server) ReconcilePendingBuilds(ctx context.Context) {
	if err := s.reconcilePendingBuilds(ctx); err != nil {
		log.Printf("api: reconcile pending image builds: %v", err)
	}
}

func (s *Server) reconcilePendingBuilds(ctx context.Context) error {
	if s.buildQueue == nil {
		return nil
	}
	images, err := s.st.ListImages(ctx)
	if err != nil {
		return err
	}
	byID := make(map[string]core.Image, len(images))
	for _, img := range images {
		byID[img.ID] = img
	}

	// Preserve deterministic demand order while deduplicating images needed by
	// several nodes or clusters.
	order := make([]string, 0)
	seen := make(map[string]bool)
	reasons := make(map[string]string)
	add := func(img core.Image, reason string) {
		if img.BuildStatus != core.BuildPending || seen[img.ID] {
			return
		}
		seen[img.ID] = true
		order = append(order, img.ID)
		reasons[img.ID] = reason
	}

	nodes, err := s.st.ListNodes(ctx)
	if err != nil {
		return err
	}
	for _, node := range nodes {
		// Tag scoring needs a discovered architecture. A pre-seeded node still
		// contributes an explicit pin, which is an operator demand independent
		// of its not-yet-reported hardware architecture.
		if node.Status == core.StatusDisabled || (node.Arch == "" && node.PinnedImageID == "") {
			continue
		}
		desired, _, _, ok := core.SelectDesiredImage(s.nodeTagsOf(ctx, node.ID), node.Arch, images, node.PinnedImageID)
		if ok {
			add(desired, "node "+node.MAC+" reconciliation")
		}
	}
	clusters, err := s.st.ListClusters(ctx)
	if err != nil {
		return err
	}
	for _, cluster := range clusters {
		if img, ok := byID[cluster.ImageID]; ok {
			add(img, "cluster "+cluster.Name+" reconciliation")
		}
	}

	var firstErr error
	for _, id := range order {
		_, _, err := s.buildQueue.EnsurePending(ctx, id, reasons[id])
		if err != nil && !errors.Is(err, sql.ErrNoRows) && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// readyImageSubset preserves ListImages ordering for the frozen ready-image
// selector fallback.
func readyImageSubset(images []core.Image) []core.Image {
	ready := make([]core.Image, 0, len(images))
	for _, img := range images {
		if img.BuildStatus == core.BuildReady {
			ready = append(ready, img)
		}
	}
	return ready
}
