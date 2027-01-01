package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/plugins"
	"github.com/svyourmom/fastfarm/internal/pxe"
	"github.com/svyourmom/fastfarm/internal/unlocker"
)

// Discovery asset paths served under /assets/discovery/ (legacy flat
// host-arch bundle), /assets/discovery-x86_64/ and /assets/discovery-arm64/
// (per-arch bundles staged in /data/discovery/<arch>; pxe.HealthConfig uses
// the same names).
const (
	discoveryAssetKernel = "vmlinuz"
	discoveryAssetInitrd = "initrd.img"
)

// assetFiles is the whitelist of streamable image asset file names. Anything
// else under /assets/{image_id}/ is rejected (path-traversal guard on top of
// the mux's segment matching and path cleaning).
var assetFiles = map[string]bool{
	"vmlinuz":         true,
	"initrd.img":      true,
	"rootfs.squashfs": true,
}

// handleCheckin answers POST /api/v1/checkin (docs/DESIGN_SPEC.md §3):
// register/refresh the node from the Discovery OS hardware report, persist
// the report, extract + store auto tags, run deterministic image selection,
// transition the node to booting when legal, and reply with the assigned
// image's absolute artifact URLs.
func (s *Server) handleCheckin(w http.ResponseWriter, r *http.Request) {
	var req core.CheckinRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	mac, ok := normalizeMAC(req.MAC)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid mac address %q", req.MAC)
		return
	}
	if strings.TrimSpace(req.Arch) == "" {
		writeError(w, http.StatusBadRequest, "arch is required")
		return
	}
	ctx := r.Context()

	// Register unknown MACs / refresh last_seen for known ones. Status is
	// never downgraded by the store; disabled nodes leave the boot flow.
	node, err := s.st.UpsertDiscoveredNode(ctx, mac, req.SystemUUID, req.Arch)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	// A manual reboot into Discovery has already made any queued in-band request
	// and Kubernetes telemetry from the previous boot stale. Clear both before
	// the rest of the check-in flow changes status.
	s.clearStaleRebootRequest(ctx, node)
	s.clearStaleK8sState(ctx, node)
	s.clearStaleNvUnlockState(ctx, node)
	if node.Status == core.StatusDisabled {
		writeError(w, http.StatusConflict, "node %s is disabled", node.MAC)
		return
	}

	// Persist the hardware snapshot and refresh auto tags.
	if err := s.st.SaveHardwareReport(ctx, node.ID, req.HardwareReport); err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	// Clock telemetry (docs/DESIGN_SPEC.md §9.8): Discovery reports its own
	// epoch time + tz + RTC mode; best effort, never fails the boot flow.
	s.captureClock(ctx, mac, req.NodeTimeMS, req.ClockTZ, req.RTCUtc)
	autoTags := core.ExtractTags(req.HardwareReport)
	if err := s.st.ReplaceAutoTags(ctx, node.ID, autoTags); err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	effectiveTags := s.mergeTags(r.Context(), node.ID, autoTags)

	// Select the desired image across all build states. A pending/building
	// winner is built on demand and suppresses assignment until a later
	// check-in; ready images (including stale Git artifacts) boot immediately.
	// The report's arch is authoritative for this boot.
	images, err := s.st.ListImages(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	desired, _, desiredReason, desiredOK := core.SelectDesiredImage(effectiveTags, req.Arch, images, node.PinnedImageID)
	sel := desired
	selected := desiredOK && desired.BuildStatus == core.BuildReady
	reason := desiredReason
	waiting := false
	if desiredOK && !selected {
		switch desired.BuildStatus {
		case core.BuildPending:
			_, skipped, ensureErr := s.ensureDesiredBuild(ctx, desired, "Discovery check-in for "+node.MAC)
			if ensureErr != nil {
				writeError(w, http.StatusInternalServerError, "%v", ensureErr)
				return
			}
			waiting = !skipped
		case core.BuildBuilding:
			waiting = s.buildQueue != nil
		}
	}
	if !desiredOK || (!selected && !waiting) {
		// Failed, foreign-architecture, disabled, or otherwise unbuildable
		// desired images fall back to the best currently bootable image.
		sel, _, reason, selected = core.SelectImage(effectiveTags, req.Arch, readyImageSubset(images), node.PinnedImageID)
	}
	if waiting {
		selected = false
		reason = "waiting for " + desired.Name
	}

	// discovering → booting after assignment (lifecycle-legal moves only).
	status := node.Status
	if selected && node.Status != core.StatusBooting && core.CanTransition(node.Status, core.StatusBooting) {
		booting := core.StatusBooting
		updated, err := s.st.UpdateNode(ctx, node.ID, core.NodePatch{Status: &booting})
		if err != nil && !notFound(w, err) {
			return
		}
		if err == nil {
			node = updated
			status = node.Status
		}
	}

	// Only nodes that ended up booting get an image assignment; a node that
	// could not legally move to booting (or found no eligible image) is told
	// nothing to boot with.
	var assignment *core.ImageAssignmentDTO
	if selected && status == core.StatusBooting {
		base := s.baseURLFor(r)
		asset := func(file string) string {
			return pxe.JoinURL(base, "/assets/"+sel.ID+"/"+file)
		}
		assignment = &core.ImageAssignmentDTO{
			ID:         sel.ID,
			Name:       sel.Name,
			KernelURL:  asset("vmlinuz"),
			InitrdURL:  asset("initrd.img"),
			RootfsURL:  asset("rootfs.squashfs"),
			KernelArgs: sel.KernelArgs,
		}
	}

	s.checkins.Add(1)
	eventImage := selectedImageName(sel, selected)
	if waiting {
		eventImage = desired.Name
	}
	msg := fmt.Sprintf("checkin from %s (%s), %d tags", node.MAC, req.Arch, len(effectiveTags))
	if selected {
		msg += fmt.Sprintf(": selected %s (%s)", sel.Name, reason)
	} else {
		msg += ": " + reason
	}
	logf("boot: %s (remote=%s)", msg, r.RemoteAddr)
	s.publish(core.Event{
		Type:    core.EventCheckin,
		Time:    s.now(),
		NodeID:  node.ID,
		MAC:     node.MAC,
		Image:   eventImage,
		Message: msg,
	})
	s.emitNodeHook(plugins.HookNodeDiscovered, *node)

	writeJSON(w, http.StatusOK, core.CheckinResponse{
		NodeID: node.ID,
		MAC:    node.MAC,
		Status: status,
		Tags:   effectiveTags,
		Image:  assignment,
	})
}

// clearStaleRebootRequest clears a request that was not delivered by the ready
// heartbeat, for example because the node manually rebooted into Discovery or
// PXE. Failures are logged without preventing the boot flow from continuing.
func (s *Server) clearStaleRebootRequest(ctx context.Context, node *core.Node) {
	if node == nil || !node.RebootRequested {
		return
	}
	requested := false
	updated, err := s.st.UpdateNode(ctx, node.ID, core.NodePatch{RebootRequested: &requested})
	if err != nil {
		logf("boot: clear stale reboot request for %s: %v", node.MAC, err)
		return
	}
	*node = *updated
}

// clearStaleK8sState removes telemetry from the previous online boot when a
// node returns through PXE or Discovery. It is deliberately independent of the
// reboot-request flag: a manual reboot need not have left a queued request.
func (s *Server) clearStaleK8sState(ctx context.Context, node *core.Node) {
	if node == nil || (node.K8sNode == "" && !node.K8sReady) {
		return
	}
	if err := s.st.MarkK8sState(ctx, node.MAC, "", false); err != nil {
		logf("boot: clear stale k8s state for %s: %v", node.MAC, err)
		return
	}
	node.K8sNode = ""
	node.K8sReady = false
}

// clearStaleNvUnlockState removes volatile per-boot UEFI unlocker verdicts
// when a node returns through PXE or Discovery.
func (s *Server) clearStaleNvUnlockState(ctx context.Context, node *core.Node) {
	if node == nil || (node.NvUnlockStatus == "" && node.NvUnlockDetail == "") {
		return
	}
	if err := s.st.MarkNvUnlockState(ctx, node.MAC, "", ""); err != nil {
		logf("boot: clear stale nv-unlock state for %s: %v", node.MAC, err)
		return
	}
	node.NvUnlockStatus = ""
	node.NvUnlockDetail = ""
}

// handleReady answers POST /api/v1/nodes/{mac}/ready (boot-completion
// callback + 30s heartbeat): records the live IP, flips the node online when
// the lifecycle allows it, records the booted image, and publishes an online
// event on the first transition.
func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	mac, ok := normalizeMAC(r.PathValue("mac"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid mac address %q", r.PathValue("mac"))
		return
	}
	var req core.ReadyRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.IP) == "" {
		writeError(w, http.StatusBadRequest, "ip is required")
		return
	}
	ctx := r.Context()

	prev, err := s.st.GetNodeByMAC(ctx, mac)
	if notFound(w, err) {
		return
	}

	// Lifecycle gate: online → online is a no-op refresh (re-arming
	// last_seen_at); anything else must be a legal move to online.
	if prev.Status != core.StatusOnline {
		if err := core.ValidateTransition(prev.Status, core.StatusOnline); err != nil {
			writeError(w, http.StatusConflict, "%v", err)
			return
		}
	}

	node, err := s.st.MarkHeartbeat(ctx, mac, req.IP)
	if notFound(w, err) {
		return
	}

	// Record the booted image (best effort: an unknown image name never
	// fails the heartbeat).
	if imgName := strings.TrimSpace(req.Image); imgName != "" {
		if img, err := s.st.GetImageByName(ctx, imgName); err == nil && img.ID != prev.LastBootedImageID {
			updated, err := s.st.UpdateNode(ctx, node.ID, core.NodePatch{LastBootedID: &img.ID})
			if err == nil {
				node = updated
			}
		}
	}

	// Cluster k8s state (Slice A): additive optional ReadyRequest fields —
	// old agents omit both and keep the pre-clustering behavior. Best effort:
	// the heartbeat itself must not fail on a k8s-state write error.
	if req.K8sNode != "" || req.K8sReady {
		if err := s.st.MarkK8sState(ctx, mac, req.K8sNode, req.K8sReady); err != nil {
			logf("boot: mark k8s state for %s: %s", sanitizeLogText(mac), sanitizeLogText(err.Error()))
		} else {
			node.K8sNode = req.K8sNode
			node.K8sReady = req.K8sReady
			if prev.K8sNode != node.K8sNode || prev.K8sReady != node.K8sReady {
				logf("cluster: node %s k8s_node=%s k8s_ready=%t->%t", sanitizeLogText(mac), sanitizeLogText(node.K8sNode), prev.K8sReady, node.K8sReady)
			}
		}
	}

	// Clock telemetry (docs/DESIGN_SPEC.md §9.8): additive optional
	// ReadyRequest fields — old agents omit all three and keep the
	// pre-time-management behavior. Best effort, same posture as the k8s
	// state above.
	s.captureClock(ctx, mac, req.NodeTimeMS, req.ClockTZ, req.RTCUtc)

	// NVIDIA UEFI unlocker verdict (docs/PLANS/nv-uefi-unlocker.md): additive
	// optional ReadyRequest fields; best effort.
	if req.NvUnlockStatus != "" || req.NvUnlockDetail != "" {
		if normStatus, ok := unlocker.NormalizeUnlockStatus(req.NvUnlockStatus); ok && normStatus != "" {
			detail := unlocker.SanitizeUnlockDetail(req.NvUnlockDetail)
			if err := s.st.MarkNvUnlockState(ctx, mac, normStatus, detail); err != nil {
				logf("boot: mark nv-unlock state for %s: %s", sanitizeLogText(mac), sanitizeLogText(err.Error()))
			} else {
				node.NvUnlockStatus = normStatus
				node.NvUnlockDetail = detail
				if prev.NvUnlockStatus != node.NvUnlockStatus || prev.NvUnlockDetail != node.NvUnlockDetail {
					logf("unlocker: node %s verdict=%s (%s)", sanitizeLogText(mac), sanitizeLogText(node.NvUnlockStatus), sanitizeLogText(node.NvUnlockDetail))
				}
			}
		}
	}

	// Deliver the one-shot in-band reboot request on this heartbeat. The store
	// clears the persisted flag atomically; assigning consumed to the response
	// also prevents a concurrent consumer from causing a duplicate delivery.
	consumed, err := s.st.ConsumeNodeReboot(ctx, node.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	node.RebootRequested = consumed
	if consumed {
		logf("boot: delivered in-band reboot request to %s", sanitizeLogText(node.MAC))
		s.publish(core.Event{
			Type:    core.EventBoot,
			Time:    s.now(),
			NodeID:  node.ID,
			MAC:     node.MAC,
			Message: fmt.Sprintf("delivered reboot request to %s", node.MAC),
		})
	}

	s.readyCallbacks.Add(1)
	if prev.Status != core.StatusOnline || prev.IPAddress != req.IP || node.LastBootedImageID != prev.LastBootedImageID {
		logf("boot: ready %s ip=%s image=%s status=%s->%s (remote=%s)",
			sanitizeLogText(node.MAC), sanitizeLogText(req.IP), sanitizeLogText(req.Image), sanitizeLogText(string(prev.Status)), sanitizeLogText(string(node.Status)), sanitizeLogText(r.RemoteAddr))
	}
	if prev.Status != core.StatusOnline {
		if node.Status == core.StatusOnline {
			s.emitNodeHook(plugins.HookNodeOnline, *node)
		}
		s.publish(core.Event{
			Type:    core.EventOnline,
			Time:    s.now(),
			NodeID:  node.ID,
			MAC:     node.MAC,
			Image:   req.Image,
			Message: fmt.Sprintf("node %s online at %s", node.MAC, req.IP),
		})
	}

	writeJSON(w, http.StatusOK, node)
}

// handleIPXEScript answers GET /boot/{mac}.ipxe with the dynamic iPXE boot
// script for the node (docs/DESIGN_SPEC.md §7). The mux cannot express the
// literal ".ipxe" suffix after a wildcard segment, so the catch-all
// GET /boot/{file...} is registered and the suffix stripped here.
//
//   - unknown MAC   → Discovery OS script (node registration happens at
//     checkin, where the full hardware report — including arch — is known);
//   - disabled node → exit script (fall through to local disk);
//   - selected image → image script with absolute artifact URLs, node moves
//     to booting when the lifecycle allows;
//   - no image       → Discovery OS script.
func (s *Server) handleIPXEScript(w http.ResponseWriter, r *http.Request) {
	file := r.PathValue("file")
	if !strings.HasSuffix(file, ".ipxe") {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	macRaw := strings.TrimSuffix(file, ".ipxe")
	mac, ok := normalizeMAC(macRaw)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid mac address %q", macRaw)
		return
	}
	ctx := r.Context()
	base := s.baseURLFor(r)
	// ?arch= carries the client architecture reported by autoexec.ipxe
	// (${buildarch}, promoted from i386 under Legacy BIOS — see
	// pxe.RenderAutoexec). It is empty on legacy autoexec scripts and
	// direct requests, which keep the pre-mixed-arch flat-bundle
	// fallback (resolveDiscovery).
	requestedArch := r.URL.Query().Get("arch")

	node, err := s.st.GetNodeByMAC(ctx, mac)
	if errors.Is(err, sql.ErrNoRows) {
		// Unknown MAC: serve the Discovery OS. The node row is created at
		// checkin (the store's upsert does not rewrite arch/system_uuid on
		// conflict, and the hardware report is the only source for them).
		disc, ok := s.resolveDiscovery(requestedArch, base)
		if !ok {
			s.serveArchMissing(w, r, mac, requestedArch)
			return
		}
		logf("boot: GET /boot/%s -> discovery (unknown MAC %s arch=%q remote=%s)", file, mac, requestedArch, r.RemoteAddr)
		s.publish(core.Event{
			Type:    core.EventDiscovery,
			Time:    s.now(),
			MAC:     mac,
			Message: fmt.Sprintf("unknown MAC %s booted into Discovery OS", mac),
		})
		s.serveIPXEScript(w, pxe.RenderScript(pxe.ScriptDiscovery, disc, pxe.ImageParams{}))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}

	// A pre-seeded row has no architecture until Discovery reports it. Serve
	// Discovery using the client-reported architecture, never an image selected
	// with an empty architecture. Disabled is excluded first: the common path
	// below renders ScriptExit, so it can never turn into Discovery OS.
	if node.Status != core.StatusDisabled && node.Arch == "" {
		disc, ok := s.resolveDiscovery(requestedArch, base)
		if !ok {
			s.serveArchMissing(w, r, mac, requestedArch)
			return
		}
		s.clearStaleRebootRequest(ctx, node)
		s.clearStaleK8sState(ctx, node)
		s.clearStaleNvUnlockState(ctx, node)
		logf("boot: GET /boot/%s -> discovery (pre-seeded MAC %s arch=%q remote=%s)", file, mac, requestedArch, r.RemoteAddr)
		s.publish(core.Event{
			Type:    core.EventDiscovery,
			Time:    s.now(),
			NodeID:  node.ID,
			MAC:     mac,
			Message: fmt.Sprintf("pre-seeded MAC %s booted into Discovery OS", mac),
		})
		s.serveIPXEScript(w, pxe.RenderScript(pxe.ScriptDiscovery, disc, pxe.ImageParams{}))
		return
	}

	// Known node: choose the desired image across pending/building/ready
	// states. Ready artifacts boot immediately; a pending or building winner
	// gets a bounded wait-and-retry script instead of the wrong OS.
	var sel core.Image
	selected := false
	reason := core.ReasonNoEligibleImage
	var waitImage *core.Image
	if node.Status != core.StatusDisabled {
		images, err := s.st.ListImages(ctx)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
		desired, _, desiredReason, desiredOK := core.SelectDesiredImage(s.nodeTagsOf(ctx, node.ID), node.Arch, images, node.PinnedImageID)
		if desiredOK {
			switch desired.BuildStatus {
			case core.BuildReady:
				sel, selected, reason = desired, true, desiredReason
			case core.BuildPending:
				_, skipped, ensureErr := s.ensureDesiredBuild(ctx, desired, "PXE boot for "+node.MAC)
				if ensureErr != nil {
					writeError(w, http.StatusInternalServerError, "%v", ensureErr)
					return
				}
				if !skipped {
					waitImage = &desired
					reason = "waiting for " + desired.Name
				}
			case core.BuildBuilding:
				if s.buildQueue != nil {
					waitImage = &desired
					reason = "waiting for " + desired.Name
				}
			}
		}
		if waitImage == nil && !selected {
			// Failed and foreign-architecture desired images never trap a
			// node in a retry loop: use the best ready fallback instead.
			sel, _, reason, selected = core.SelectImage(s.nodeTagsOf(ctx, node.ID), node.Arch, readyImageSubset(images), node.PinnedImageID)
		}
	}

	kind := pxe.ResolveKind(node.Status, selected)
	if waitImage != nil {
		kind = pxe.ScriptBuildWait
	}
	var imgParams pxe.ImageParams
	if kind == pxe.ScriptImage && selected {
		kargs := joinKernelArgs(sel.KernelArgs, "FF_SERVER="+base, "FF_IMAGE="+sel.Name, "FF_MAC="+mac)
		unlockerParams := s.resolveNodeUnlocker(ctx, node, base)
		if unlockerParams != nil {
			kargs = joinKernelArgs(kargs, "FF_NV_UNLOCK=1")
		}
		imgParams = pxe.ImageParams{
			KernelURL:  pxe.JoinURL(base, "/assets/"+sel.ID+"/vmlinuz"),
			InitrdURL:  pxe.JoinURL(base, "/assets/"+sel.ID+"/initrd.img"),
			RootfsURL:  pxe.JoinURL(base, "/assets/"+sel.ID+"/rootfs.squashfs"),
			KernelArgs: kargs,
			Unlocker:   unlockerParams,
		}
		// offline/discovering → booting on PXE (lifecycle-legal moves only).
		if node.Status != core.StatusBooting && core.CanTransition(node.Status, core.StatusBooting) {
			booting := core.StatusBooting
			if updated, err := s.st.UpdateNode(ctx, node.ID, core.NodePatch{Status: &booting}); err == nil {
				node = updated
			}
		}
	}

	// Known node falling back to Discovery: resolve the bundle against
	// the node's own architecture (the hardware report is authoritative
	// for registered nodes, so ?arch= is ignored here).
	var disc pxe.DiscoveryParams
	if kind == pxe.ScriptDiscovery {
		var ok bool
		disc, ok = s.resolveDiscovery(node.Arch, base)
		if !ok {
			s.serveArchMissing(w, r, mac, node.Arch)
			return
		}
	}
	if kind == pxe.ScriptDiscovery || kind == pxe.ScriptImage || kind == pxe.ScriptExit || kind == pxe.ScriptBuildWait {
		s.clearStaleRebootRequest(ctx, node)
		s.clearStaleK8sState(ctx, node)
		s.clearStaleNvUnlockState(ctx, node)
	}

	eventImage := selectedImageName(sel, selected)
	if waitImage != nil {
		eventImage = waitImage.Name
	}
	logf("boot: GET /boot/%s -> %s (mac=%s image=%q reason=%q remote=%s)",
		file, kind, node.MAC, eventImage, reason, r.RemoteAddr)
	s.publish(core.Event{
		Type:    core.EventBoot,
		Time:    s.now(),
		NodeID:  node.ID,
		MAC:     node.MAC,
		Image:   eventImage,
		Message: fmt.Sprintf("serving %s script to %s (%s)", kind, node.MAC, reason),
	})
	if kind == pxe.ScriptImage {
		s.emitNodeHook(plugins.HookNodeBooting, *node)
	}
	if kind == pxe.ScriptBuildWait {
		retryURL := pxe.JoinURL(base, "/boot/"+mac+".ipxe")
		// Forward only the one supported, normalized architecture parameter.
		// Raw query strings are client-controlled and must never be interpolated
		// into an iPXE chain command.
		if norm, ok := core.NormalizeArch(requestedArch); requestedArch != "" && ok {
			retryURL += "?arch=" + norm
		}
		s.serveIPXEScript(w, pxe.RenderBuildWait(waitImage.Name, retryURL, buildWaitRetrySec))
		return
	}
	s.serveIPXEScript(w, pxe.RenderScript(kind, disc, imgParams))
}

// serveIPXEScript writes a rendered iPXE script.
func (s *Server) serveIPXEScript(w http.ResponseWriter, script string) {
	s.ipxeServed.Add(1)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = fmt.Fprint(w, script)
}

// serveArchMissing serves the unsupported/unstaged-architecture diagnostic
// (pxe.RenderArchMissing) and publishes EventError (mixed-arch PXE D4): the
// client either reported an arch FastFarm cannot boot (true 32-bit x86,
// arm32, unknown) or a supported arch with no Discovery bundle staged on
// this host.
func (s *Server) serveArchMissing(w http.ResponseWriter, r *http.Request, mac, requestedArch string) {
	staged := s.availableDiscoveryArches()
	logf("boot: GET /boot/%s -> arch_missing (arch=%q staged=[%s] remote=%s)",
		strings.TrimSuffix(r.PathValue("file"), ".ipxe"), requestedArch, strings.Join(staged, ","), r.RemoteAddr)
	s.publish(core.Event{
		Type:    core.EventError,
		Time:    s.now(),
		MAC:     mac,
		Message: fmt.Sprintf("no bootable image for architecture %q; staged discovery arches: [%s]", requestedArch, strings.Join(staged, ", ")),
	})
	s.serveIPXEScript(w, pxe.RenderArchMissing(requestedArch, staged))
}

// discoveryKernelArgs returns the Discovery OS kernel command line for an
// arch. x86_64 keeps the serial console + earlyprintk=efi of the original
// single-arch release; arm64 uses PL011 (ttyAMA0) — the console every
// supported arm64 board exposes — and no earlyprintk (x86-only). FF_SERVER
// tells the booted Discovery OS where to call back (Wave 3.5 boot chain).
func discoveryKernelArgs(arch, baseURL string) string {
	if arch == core.ArchARM64 {
		return "console=tty0 console=ttyAMA0,115200 FF_SERVER=" + baseURL
	}
	return "console=tty0 console=ttyS0,115200 earlyprintk=efi FF_SERVER=" + baseURL
}

// resolveDiscovery picks the Discovery OS bundle and kernel args for a
// client that requested requestedArch (docs/PLANS/mixed-arch-pxe.md D4):
//
//   - empty (legacy autoexec.ipxe, curl, the E2E harness): the flat
//     /assets/discovery/ bundle with the x86_64 kernel args — exactly the
//     pre-mixed-arch behavior;
//   - unsupported arch (core.NormalizeArch rejects: true 32-bit x86,
//     arm32, unknown): ok=false, the caller serves pxe.RenderArchMissing;
//   - supported arch: the per-arch bundle /assets/discovery-<arch>/ when
//     staged; else the legacy flat bundle when the arch matches this host's
//     (local docker builds, pre-Track-B upgrades); else ok=false.
//
// The flat-bundle existence is NOT checked for the empty-arch fallback:
// legacy clients always got the flat paths (a missing bundle 404s at asset
// fetch time, as before).
func (s *Server) resolveDiscovery(requestedArch, base string) (pxe.DiscoveryParams, bool) {
	arch, supported := core.NormalizeArch(requestedArch)
	if !supported {
		if requestedArch != "" {
			return pxe.DiscoveryParams{}, false
		}
		// Legacy fallback: no ?arch= at all. Serve the flat bundle
		// exactly as before, with the x86_64 kernel args (test/e2e pins
		// that literal; legacy autoexec clients are overwhelmingly
		// x86_64).
		logf("boot: boot request without ?arch=; serving legacy flat Discovery bundle (x86_64 kernel args)")
		return pxe.DiscoveryParams{
			BaseURL:    base,
			KernelPath: "/assets/discovery/" + discoveryAssetKernel,
			InitrdPath: "/assets/discovery/" + discoveryAssetInitrd,
			KernelArgs: discoveryKernelArgs(core.ArchX86_64, base),
		}, true
	}
	// Per-arch bundle staged by the entrypoint.
	if s.discoveryBundleReady(arch) {
		return pxe.DiscoveryParams{
			BaseURL:    base,
			KernelPath: "/assets/discovery-" + arch + "/" + discoveryAssetKernel,
			InitrdPath: "/assets/discovery-" + arch + "/" + discoveryAssetInitrd,
			KernelArgs: discoveryKernelArgs(arch, base),
		}, true
	}
	// Legacy flat bundle on a host-arch match (pre-Track-B hosts, local
	// docker builds, the E2E harness): the flat bundle on this host IS
	// the host-arch bundle.
	if arch == core.HostArch() && s.legacyDiscoveryReady() {
		return pxe.DiscoveryParams{
			BaseURL:    base,
			KernelPath: "/assets/discovery/" + discoveryAssetKernel,
			InitrdPath: "/assets/discovery/" + discoveryAssetInitrd,
			KernelArgs: discoveryKernelArgs(arch, base),
		}, true
	}
	return pxe.DiscoveryParams{}, false
}

// discoveryBundleReady reports whether a complete Discovery bundle for the
// arch is staged under <discoveryDir>/<arch>/.
func (s *Server) discoveryBundleReady(arch string) bool {
	return s.discoveryFileExists(filepath.Join(s.discoveryDir, arch, discoveryAssetKernel)) &&
		s.discoveryFileExists(filepath.Join(s.discoveryDir, arch, discoveryAssetInitrd))
}

// legacyDiscoveryReady reports whether the pre-mixed-arch flat Discovery
// bundle is staged under <discoveryDir>/.
func (s *Server) legacyDiscoveryReady() bool {
	return s.discoveryFileExists(filepath.Join(s.discoveryDir, discoveryAssetKernel)) &&
		s.discoveryFileExists(filepath.Join(s.discoveryDir, discoveryAssetInitrd))
}

func (s *Server) discoveryFileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// availableDiscoveryArches lists the architectures with a complete
// Discovery bundle staged on this host — per-arch directories plus the
// legacy flat bundle's host arch — in core.SupportedArches order. Drives
// the arch-missing diagnostic.
func (s *Server) availableDiscoveryArches() []string {
	seen := make(map[string]bool, len(core.SupportedArches))
	var out []string
	add := func(arch string) {
		if !seen[arch] {
			seen[arch] = true
			out = append(out, arch)
		}
	}
	for _, arch := range core.SupportedArches {
		if s.discoveryBundleReady(arch) {
			add(arch)
		}
	}
	if s.legacyDiscoveryReady() {
		if host, ok := core.NormalizeArch(core.HostArch()); ok {
			add(host)
		}
	}
	return out
}

// joinKernelArgs joins non-empty kernel-argument fragments into one
// space-separated list (iPXE kernel lines are space-separated; empty
// fragments are dropped so callers can pass optional pieces).
func joinKernelArgs(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " ")
}

// handleSSHPubkey answers GET /boot/ssh_pubkey with the operator's SSH
// public key (the ssh_pubkey setting) as plain text. fastfarm-ready.sh
// fetches it at boot when no key was passed via kernel args or staged in
// the initramfs. 404 when no key is configured, so the fetcher can treat
// the absence as "nothing to inject" (wget fails silently on 404).
func (s *Server) handleSSHPubkey(w http.ResponseWriter, r *http.Request) {
	key, err := s.st.GetSetting(r.Context(), core.SettingSSHPubkey)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	if strings.TrimSpace(key) == "" {
		logf("boot: GET /boot/ssh_pubkey -> 404 (unset, remote=%s)", r.RemoteAddr)
		writeError(w, http.StatusNotFound, "no ssh public key configured")
		return
	}
	logf("boot: GET /boot/ssh_pubkey -> 200 (remote=%s)", r.RemoteAddr)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = fmt.Fprint(w, key)
}

// handleAsset streams image build artifacts (vmlinuz, initrd.img,
// rootfs.squashfs) and the Discovery OS bundles over HTTP with full Range
// support (http.ServeContent answers 206 Partial Content for Range requests
// and plain 200 otherwise). The Discovery roots are "discovery" (legacy
// flat host-arch bundle), "discovery-x86_64" and "discovery-arm64" (the
// per-arch bundles staged under <discoveryDir>/<arch>/).
func (s *Server) handleAsset(w http.ResponseWriter, r *http.Request) {
	imageID := r.PathValue("image_id")
	file := r.PathValue("file")

	var filePath string
	var root string
	if imageID == "unlocker" {
		if s.unlocker == nil {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		p, ok := s.unlocker.AssetPath(file)
		if !ok {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		filePath = p
		root = s.unlocker.AssetsDir()
	} else {
		if !assetFiles[file] {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		switch imageID {
		case "discovery":
			filePath = filepath.Join(s.discoveryDir, file)
			root = s.discoveryDir
		case "discovery-" + core.ArchX86_64, "discovery-" + core.ArchARM64:
			filePath = filepath.Join(s.discoveryDir, strings.TrimPrefix(imageID, "discovery-"), file)
			root = s.discoveryDir
		default:
			img, err := s.st.GetImageByID(r.Context(), imageID)
			if notFound(w, err) {
				return
			}
			filePath = s.imagePath(img, file)
			root = s.imageDir
		}
	}

	// Traversal guard: the cleaned target must stay under its expected root.
	clean := filepath.Clean(filePath)
	if !strings.HasPrefix(clean, filepath.Clean(root)+string(os.PathSeparator)) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}

	f, err := os.Open(clean)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			logf("boot: GET /assets/%s/%s -> 404 (remote=%s)", imageID, file, r.RemoteAddr)
			writeError(w, http.StatusNotFound, "asset %s/%s not found", imageID, file)
			return
		}
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	logf("boot: GET /assets/%s/%s (%d bytes, remote=%s)", imageID, file, st.Size(), r.RemoteAddr)
	http.ServeContent(w, r, path.Base(clean), st.ModTime(), f)
}

// mergeTags combines freshly extracted auto tags with the node's manual tags
// (deduplicated, auto first).
func (s *Server) mergeTags(ctx context.Context, nodeID string, autoTags []string) []string {
	seen := make(map[string]struct{}, len(autoTags))
	out := make([]string, 0, len(autoTags))
	for _, t := range autoTags {
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	for _, t := range s.nodeTagsOf(ctx, nodeID) {
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

// selectedImageName extracts the selected image's name for event payloads
// ("").
func selectedImageName(sel core.Image, selected bool) string {
	if !selected {
		return ""
	}
	return sel.Name
}
