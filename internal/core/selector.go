package core

import (
	"fmt"
	"strings"
	"time"
)

// Deterministic image selection (docs/DESIGN_SPEC.md §4 "Selection
// Algorithm", docs/WORK_PLAN.md §4 Track 1A).
//
// Pipeline:
//  1. Manual pin: if pinnedImageID is set and that image exists with
//     build_status ready, it wins outright (reason "Pinned"). The pin is an
//     explicit operator override, so enabled/arch/required-tag gating does
//     not apply to it.
//  2. Tag scoring: candidates must be enabled, build_status ready, arch
//     match, and carry every required tag present in the node's tags.
//     score = (matched_tags × 10) + priority. Images with matched_tags == 0
//     are excluded unless they are the is_default image.
//  3. Tie-breaking, in order: highest score → highest matched_tags → highest
//     priority → most recently updated (UpdatedAt) → prefer is_default.
//     Fully identical candidates resolve to the first one in the input slice,
//     so selection is deterministic for a given input.
//
// Note on the priority tie-breaker: score = matched×10 + priority means equal
// score AND equal matched arithmetically implies equal priority, so that
// branch is unreachable through SelectImage today. It is implemented anyway
// because the spec lists the full chain and future scoring changes must keep
// the tie-breakers intact.
//
// Image.IsDiagnostics is v2-reserved (warning-mode force-select); MVP
// selection neither requires nor rejects it — a diagnostics-flagged image is
// selectable like any other in MVP.
//
// All functions here are pure: no I/O, no store access.

// Selection outcome reasons (subset of the examples frozen in dto.go's
// PreviewRowDTO.Reason comment). Exported so API/UI tracks can compare or
// log them without duplicating literals.
const (
	// ReasonPinned is returned when the node's pinned image (build_status
	// ready) was selected outright.
	ReasonPinned = "Pinned"

	// ReasonFallbackDefault is returned when the winning image matched zero
	// node tags and was selected solely because it is the is_default image.
	ReasonFallbackDefault = "Fallback default"

	// ReasonNoEligibleImage is returned when no image passed eligibility.
	ReasonNoEligibleImage = "No eligible image"
)

// tagWeight is the per-matched-tag score multiplier (DESIGN_SPEC §4:
// score = matched_tags × 10 + priority).
const tagWeight = 10

// candidate is one eligible image plus its tag-match evaluation.
type candidate struct {
	img     Image
	matched int // number of image tags present on the node
	score   int // matched×10 + priority
}

// SelectImage picks the image a node should boot, purely from the node's
// effective tags, architecture, the candidate image list, and the node's pin.
//
// It returns the selected Image, its score (0 when won by pin), a human
// readable reason, and ok=false when nothing is eligible. nodeTags are
// compared case-insensitively (trimmed); the arch must match exactly.
func SelectImage(nodeTags []string, arch string, images []Image, pinnedImageID string) (Image, int, string, bool) {
	return selectImage(nodeTags, arch, images, pinnedImageID, false)
}

// SelectDesiredImage picks the image a node wants next, including images that
// are pending or currently building. It uses the same precedence and scoring
// as SelectImage, but failed images are never desired so callers can fall back
// to a ready image instead of retrying a broken build.
func SelectDesiredImage(nodeTags []string, arch string, images []Image, pinnedImageID string) (Image, int, string, bool) {
	return selectImage(nodeTags, arch, images, pinnedImageID, true)
}

func selectImage(nodeTags []string, arch string, images []Image, pinnedImageID string, desired bool) (Image, int, string, bool) {
	// 1. Manual pin — explicit operator override; enabled/arch/required-tag
	// gating does not apply. Failed images are never selected.
	if pinnedImageID != "" {
		for _, img := range images {
			if img.ID == pinnedImageID {
				if selectableBuildStatus(img.BuildStatus, desired) {
					return img, 0, ReasonPinned, true
				}
				break // pinned image exists but is ineligible: fall through to scoring
			}
		}
	}

	// 2/3. Tag scoring + deterministic tie-breaking.
	cands := eligibleCandidates(nodeTags, arch, images, desired)
	if len(cands) == 0 {
		return Image{}, 0, ReasonNoEligibleImage, false
	}
	best := cands[0]
	for _, c := range cands[1:] {
		if betterCandidate(c, best) {
			best = c
		}
	}
	return best.img, best.score, selectionReason(best), true
}

func selectableBuildStatus(status BuildStatus, desired bool) bool {
	if status == BuildReady {
		return true
	}
	return desired && (status == BuildPending || status == BuildBuilding)
}

// PreviewNode is the per-node input for PreviewSelection: the node row plus
// its effective tag set (auto + manual), which lives outside the Node struct.
type PreviewNode struct {
	Node Node
	Tags []string
}

// PreviewSelection computes the selection outcome for each node against the
// given image list and assembles a SelectionPreviewDTO. Rows preserve input
// order; GeneratedAt is the caller-supplied timestamp (kept as a parameter so
// the function stays pure and testable).
//
// CurrentImage is resolved by looking up node.LastBootedImageID in images;
// it is "" when the node never booted or the image was deleted. Changed is
// literally NextImage != CurrentImage per the frozen dto.go contract.
//
// Node lifecycle state is intentionally not consulted here: the disabled →
// iPXE exit override is a PXE-track concern (docs/WORK_PLAN.md §4 Track 1D).
func PreviewSelection(nodes []PreviewNode, images []Image, generatedAt time.Time) SelectionPreviewDTO {
	return previewSelection(nodes, images, generatedAt, SelectImage, nil)
}

// PreviewDesiredSelection computes desired-image selection outcomes and marks
// images waiting in the in-memory build queue. The existing PreviewSelection
// helper retains its signature for bootable-only callers.
func PreviewDesiredSelection(nodes []PreviewNode, allImages []Image, queued map[string]bool, generatedAt time.Time) SelectionPreviewDTO {
	return previewSelection(nodes, allImages, generatedAt, SelectDesiredImage, queued)
}

type imageSelector func(nodeTags []string, arch string, images []Image, pinnedImageID string) (Image, int, string, bool)

func previewSelection(nodes []PreviewNode, images []Image, generatedAt time.Time, selectImage imageSelector, queued map[string]bool) SelectionPreviewDTO {
	dto := SelectionPreviewDTO{
		GeneratedAt: generatedAt,
		Rows:        make([]PreviewRowDTO, 0, len(nodes)),
	}
	for _, pn := range nodes {
		row := PreviewRowDTO{
			NodeID:   pn.Node.ID,
			MAC:      pn.Node.MAC,
			Hostname: pn.Node.Hostname,
			NodeTags: cloneTags(pn.Tags),
		}
		if pn.Node.LastBootedImageID != "" {
			for _, img := range images {
				if img.ID == pn.Node.LastBootedImageID {
					row.CurrentImage = img.Name
					break
				}
			}
		}
		sel, score, reason, ok := selectImage(pn.Tags, pn.Node.Arch, images, pn.Node.PinnedImageID)
		if ok {
			row.NextImage = sel.Name
			row.NextImageID = sel.ID
			row.NextImageStatus = sel.BuildStatus
			row.NextImageQueued = queued[sel.ID]
		}
		row.Score = score
		row.Reason = reason
		row.Changed = row.NextImage != row.CurrentImage
		dto.Rows = append(dto.Rows, row)
	}
	return dto
}

// eligibleCandidates filters images to those the node may select and scores
// each one. An image is eligible when it is enabled, build-ready, arch-matched,
// and carries every required tag among nodeTags; additionally it must match at
// least one node tag unless it is the is_default image.
func eligibleCandidates(nodeTags []string, arch string, images []Image, desired bool) []candidate {
	cands := make([]candidate, 0, len(images))
	for _, img := range images {
		if !img.Enabled || !selectableBuildStatus(img.BuildStatus, desired) {
			continue
		}
		if img.Arch != arch {
			continue
		}
		matched := 0
		eligible := true
		for _, it := range img.Tags {
			present := tagPresent(nodeTags, it.Tag)
			if it.Required && !present {
				eligible = false
				break
			}
			if present {
				matched++
			}
		}
		if !eligible {
			continue
		}
		if matched == 0 && !img.IsDefault {
			continue
		}
		cands = append(cands, candidate{
			img:     img,
			matched: matched,
			score:   matched*tagWeight + img.Priority,
		})
	}
	return cands
}

// betterCandidate implements the spec'd tie-break chain: highest score →
// highest matched_tags → highest priority → most recently updated → prefer
// is_default. Identical candidates return false, so the first input occurrence
// wins (deterministic).
func betterCandidate(a, b candidate) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	if a.matched != b.matched {
		return a.matched > b.matched
	}
	if a.priorityOf() != b.priorityOf() {
		return a.priorityOf() > b.priorityOf()
	}
	if !a.img.UpdatedAt.Equal(b.img.UpdatedAt) {
		return a.img.UpdatedAt.After(b.img.UpdatedAt)
	}
	if a.img.IsDefault != b.img.IsDefault {
		return a.img.IsDefault
	}
	return false
}

// priorityOf exposes the candidate's image priority for tie-breaking.
func (c candidate) priorityOf() int { return c.img.Priority }

// selectionReason renders the human-readable reason for a scored winner.
// A winner with zero matched tags is always the is_default image (non-defaults
// with no match are excluded), so it is reported as "Fallback default".
func selectionReason(c candidate) string {
	if c.matched == 0 {
		return ReasonFallbackDefault
	}
	tagWord := "tags"
	if c.matched == 1 {
		tagWord = "tag"
	}
	return fmt.Sprintf("Score %d (%d %s + pri %d)", c.score, c.matched, tagWord, c.img.Priority)
}

// tagPresent reports whether tag appears in tags, compared case-insensitively
// after trimming whitespace (tags are normalized lowercase #-prefixed on both
// sides; leniency only guards against casing drift in operator-entered tags).
func tagPresent(tags []string, tag string) bool {
	tag = strings.TrimSpace(tag)
	for _, t := range tags {
		if strings.EqualFold(strings.TrimSpace(t), tag) {
			return true
		}
	}
	return false
}

// cloneTags returns a non-nil copy so preview rows serialize node_tags as []
// rather than null and callers cannot mutate the input slice through the DTO.
func cloneTags(tags []string) []string {
	out := make([]string, len(tags))
	copy(out, tags)
	return out
}
