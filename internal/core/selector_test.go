package core

import (
	"testing"
	"time"
)

// --- helpers ---------------------------------------------------------------

var epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func at(days int) time.Time { return epoch.AddDate(0, 0, days) }

// readyImage builds an enabled, build-ready image with the given tags.
func readyImage(id, name, arch string, tags ...string) Image {
	img := Image{
		ID:          id,
		Name:        name,
		Arch:        arch,
		Enabled:     true,
		BuildStatus: BuildReady,
	}
	for _, tg := range tags {
		img.Tags = append(img.Tags, ImageTag{ImageID: id, Tag: tg})
	}
	return img
}

func withRequired(img Image, tags ...string) Image {
	for _, tg := range tags {
		img.Tags = append(img.Tags, ImageTag{ImageID: img.ID, Tag: tg, Required: true})
	}
	return img
}

func TestSelectImagePinned(t *testing.T) {
	gpu := readyImage("img-gpu", "gpu-cuda", "x86_64", "#nvidia")
	gpu.Priority = 5
	cpu := readyImage("img-cpu", "cpu-base", "x86_64", "#x86_64")
	images := []Image{cpu, gpu}

	t.Run("pin selects ready image outright", func(t *testing.T) {
		got, score, reason, ok := SelectImage([]string{"#x86_64"}, "x86_64", images, "img-gpu")
		if !ok || got.ID != "img-gpu" {
			t.Fatalf("SelectImage = (%v, %d, %q, %v), want pinned img-gpu", got, score, reason, ok)
		}
		if reason != ReasonPinned {
			t.Fatalf("reason = %q, want %q", reason, ReasonPinned)
		}
		if score != 0 {
			t.Fatalf("score = %d, want 0 for pin wins", score)
		}
	})

	t.Run("pin wins even when image is disabled or arch-mismatched", func(t *testing.T) {
		weird := readyImage("img-weird", "weird", "arm64", "#nvidia")
		weird.Enabled = false
		got, _, reason, ok := SelectImage(nil, "x86_64", []Image{weird}, "img-weird")
		if !ok || got.ID != "img-weird" || reason != ReasonPinned {
			t.Fatalf("pin override failed: (%v, %q, %v)", got.ID, reason, ok)
		}
	})

	t.Run("pin not ready falls through to scoring", func(t *testing.T) {
		pinned := readyImage("img-gpu", "gpu-cuda", "x86_64", "#nvidia")
		pinned.BuildStatus = BuildPending
		cpu := readyImage("img-cpu", "cpu-base", "x86_64", "#x86_64")
		got, score, reason, ok := SelectImage([]string{"#x86_64"}, "x86_64", []Image{pinned, cpu}, "img-gpu")
		if !ok || got.ID != "img-cpu" {
			t.Fatalf("expected fall-through to cpu image, got (%v, %q, %v)", got.ID, reason, ok)
		}
		if reason != "Score 10 (1 tag + pri 0)" {
			t.Fatalf("reason = %q", reason)
		}
		if score != 10 {
			t.Fatalf("score = %d, want 10", score)
		}
	})

	t.Run("pin id not in image list falls through", func(t *testing.T) {
		cpu := readyImage("img-cpu", "cpu-base", "x86_64", "#x86_64")
		got, _, _, ok := SelectImage([]string{"#x86_64"}, "x86_64", []Image{cpu}, "img-deleted")
		if !ok || got.ID != "img-cpu" {
			t.Fatalf("expected fall-through scoring, got (%v, %v)", got.ID, ok)
		}
	})

	t.Run("empty pin id uses scoring", func(t *testing.T) {
		cpu := readyImage("img-cpu", "cpu-base", "x86_64", "#x86_64")
		got, _, reason, ok := SelectImage([]string{"#x86_64"}, "x86_64", []Image{cpu}, "")
		if !ok || got.ID != "img-cpu" || reason == ReasonPinned {
			t.Fatalf("unexpected result for empty pin: (%v, %q, %v)", got.ID, reason, ok)
		}
	})
}

func TestSelectImageScoring(t *testing.T) {
	tests := []struct {
		name       string
		nodeTags   []string
		arch       string
		images     []Image
		wantID     string
		wantScore  int
		wantReason string
		wantOK     bool
	}{
		{
			name:       "score formula matched*10 + priority",
			nodeTags:   []string{"#nvidia", "#cuda"},
			arch:       "x86_64",
			images:     []Image{withPriority(readyImage("gpu", "gpu-cuda", "x86_64", "#nvidia", "#cuda"), 10)},
			wantID:     "gpu",
			wantScore:  30,
			wantReason: "Score 30 (2 tags + pri 10)",
			wantOK:     true,
		},
		{
			name:       "single matched tag pluralized correctly",
			nodeTags:   []string{"#x86_64"},
			arch:       "x86_64",
			images:     []Image{readyImage("cpu", "cpu-base", "x86_64", "#x86_64")},
			wantID:     "cpu",
			wantScore:  10,
			wantReason: "Score 10 (1 tag + pri 0)",
			wantOK:     true,
		},
		{
			name:     "highest score wins over lower",
			nodeTags: []string{"#nvidia", "#x86_64"},
			arch:     "x86_64",
			images: []Image{
				readyImage("cpu", "cpu-base", "x86_64", "#x86_64"),
				withPriority(readyImage("gpu", "gpu-cuda", "x86_64", "#nvidia", "#cuda"), 20),
			},
			wantID:     "gpu",
			wantScore:  30,
			wantReason: "Score 30 (1 tag + pri 20)", // only #nvidia of its tags matches
			wantOK:     true,
		},
		{
			name:     "required tag missing excludes image",
			nodeTags: []string{"#x86_64"},
			arch:     "x86_64",
			images: []Image{
				readyImage("generic", "generic", "x86_64", "#x86_64"),
				withRequired(readyImage("gpu", "gpu-cuda", "x86_64", "#nvidia", "#cuda"), "#nvidia"),
			},
			wantID:     "generic",
			wantScore:  10,
			wantReason: "Score 10 (1 tag + pri 0)",
			wantOK:     true,
		},
		{
			name:     "required tag present keeps image eligible",
			nodeTags: []string{"#nvidia", "#x86_64"},
			arch:     "x86_64",
			images: []Image{
				readyImage("generic", "generic", "x86_64", "#x86_64"),
				withPriority(withRequired(readyImage("gpu", "gpu-cuda", "x86_64", "#nvidia", "#cuda"), "#nvidia"), 5),
			},
			wantID:     "gpu",
			wantScore:  25,
			wantReason: "Score 25 (2 tags + pri 5)",
			wantOK:     true,
		},
		{
			name:     "arch mismatch excludes image",
			nodeTags: []string{"#arm64"},
			arch:     "x86_64",
			images: []Image{
				readyImage("arm", "arm-image", "arm64", "#arm64"),
			},
			wantOK: false,
		},
		{
			name:     "disabled image excluded",
			nodeTags: []string{"#x86_64"},
			arch:     "x86_64",
			images: []Image{
				func() Image {
					img := readyImage("off", "disabled-image", "x86_64", "#x86_64")
					img.Enabled = false
					return img
				}(),
			},
			wantOK: false,
		},
		{
			name:     "non-ready build statuses excluded",
			nodeTags: []string{"#x86_64"},
			arch:     "x86_64",
			images: []Image{
				func() Image {
					img := readyImage("pend", "pending-image", "x86_64", "#x86_64")
					img.BuildStatus = BuildPending
					return img
				}(),
				func() Image {
					img := readyImage("bld", "building-image", "x86_64", "#x86_64")
					img.BuildStatus = BuildBuilding
					return img
				}(),
				func() Image {
					img := readyImage("fail", "failed-image", "x86_64", "#x86_64")
					img.BuildStatus = BuildFailed
					return img
				}(),
			},
			wantOK: false,
		},
		{
			name:     "zero matched tags excluded unless default",
			nodeTags: []string{"#nvidia"},
			arch:     "x86_64",
			images: []Image{
				readyImage("nomatch", "no-match", "x86_64", "#cuda"),
			},
			wantOK: false,
		},
		{
			name:       "default image selected as fallback when nothing matches",
			nodeTags:   []string{"#nvidia"},
			arch:       "x86_64",
			images:     []Image{withDefault(readyImage("def", "default", "x86_64"))},
			wantID:     "def",
			wantScore:  0,
			wantReason: ReasonFallbackDefault,
			wantOK:     true,
		},
		{
			name:       "default image with matching tags scores normally",
			nodeTags:   []string{"#x86_64"},
			arch:       "x86_64",
			images:     []Image{withDefault(readyImage("def", "default", "x86_64", "#x86_64"))},
			wantID:     "def",
			wantScore:  10,
			wantReason: "Score 10 (1 tag + pri 0)",
			wantOK:     true,
		},
		{
			name:     "tie on score broken by higher matched_tags",
			nodeTags: []string{"#a", "#b"},
			arch:     "x86_64",
			images: []Image{
				// matched 1 + pri 10 = 20
				withPriority(readyImage("one", "one-tag", "x86_64", "#a"), 10),
				// matched 2 + pri 0 = 20, but more matched tags wins
				readyImage("two", "two-tags", "x86_64", "#a", "#b"),
			},
			wantID:     "two",
			wantScore:  20,
			wantReason: "Score 20 (2 tags + pri 0)",
			wantOK:     true,
		},
		{
			name:     "tie on everything broken by most recent UpdatedAt",
			nodeTags: []string{"#x86_64"},
			arch:     "x86_64",
			images: []Image{
				func() Image {
					img := readyImage("old", "old-image", "x86_64", "#x86_64")
					img.UpdatedAt = at(1)
					return img
				}(),
				func() Image {
					img := readyImage("new", "new-image", "x86_64", "#x86_64")
					img.UpdatedAt = at(10)
					return img
				}(),
			},
			wantID:     "new",
			wantScore:  10,
			wantReason: "Score 10 (1 tag + pri 0)",
			wantOK:     true,
		},
		{
			name:     "final tie broken by is_default preference",
			nodeTags: []string{"#x86_64"},
			arch:     "x86_64",
			images: []Image{
				func() Image {
					img := readyImage("plain", "plain-image", "x86_64", "#x86_64")
					img.UpdatedAt = at(5)
					return img
				}(),
				func() Image {
					img := readyImage("deflt", "default-image", "x86_64", "#x86_64")
					img.UpdatedAt = at(5)
					img.IsDefault = true
					return img
				}(),
			},
			wantID:     "deflt",
			wantScore:  10,
			wantReason: "Score 10 (1 tag + pri 0)",
			wantOK:     true,
		},
		{
			name:     "full tie resolves to first input image (deterministic)",
			nodeTags: []string{"#x86_64"},
			arch:     "x86_64",
			images: []Image{
				readyImage("first", "first-image", "x86_64", "#x86_64"),
				readyImage("second", "second-image", "x86_64", "#x86_64"),
			},
			wantID:     "first",
			wantScore:  10,
			wantReason: "Score 10 (1 tag + pri 0)",
			wantOK:     true,
		},
		{
			name:     "negative priority can drop below default fallback",
			nodeTags: []string{"#x86_64"},
			arch:     "x86_64",
			images: []Image{
				withPriority(readyImage("low", "low-pri", "x86_64", "#x86_64"), -50),
				withDefault(readyImage("def", "default", "x86_64")),
			},
			wantID:     "def",
			wantScore:  0,
			wantReason: ReasonFallbackDefault,
			wantOK:     true,
		},
		{
			name:       "node tag matching is case-insensitive",
			nodeTags:   []string{"#NVIDIA", " #cuda "},
			arch:       "x86_64",
			images:     []Image{readyImage("gpu", "gpu-cuda", "x86_64", "#nvidia", "#cuda")},
			wantID:     "gpu",
			wantScore:  20,
			wantReason: "Score 20 (2 tags + pri 0)",
			wantOK:     true,
		},
		{
			name:     "no images at all",
			nodeTags: []string{"#x86_64"},
			arch:     "x86_64",
			images:   nil,
			wantOK:   false,
		},
		{
			name:       "empty node tags still allow default fallback",
			nodeTags:   nil,
			arch:       "x86_64",
			images:     []Image{withDefault(readyImage("def", "default", "x86_64"))},
			wantID:     "def",
			wantScore:  0,
			wantReason: ReasonFallbackDefault,
			wantOK:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, score, reason, ok := SelectImage(tt.nodeTags, tt.arch, tt.images, "")
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v (got %v)", ok, tt.wantOK, got)
			}
			if !tt.wantOK {
				if reason != ReasonNoEligibleImage {
					t.Fatalf("reason = %q, want %q", reason, ReasonNoEligibleImage)
				}
				if score != 0 || got.ID != "" {
					t.Fatalf("expected zero result, got (%v, %d)", got.ID, score)
				}
				return
			}
			if got.ID != tt.wantID {
				t.Fatalf("selected %q, want %q", got.ID, tt.wantID)
			}
			if score != tt.wantScore {
				t.Fatalf("score = %d, want %d", score, tt.wantScore)
			}
			if reason != tt.wantReason {
				t.Fatalf("reason = %q, want %q", reason, tt.wantReason)
			}
		})
	}
}

func withPriority(img Image, pri int) Image {
	img.Priority = pri
	return img
}

func withDefault(img Image) Image {
	img.IsDefault = true
	return img
}

// TestBetterCandidateTieBreaks unit-tests the tie-break chain directly,
// including the priority branch that SelectImage cannot reach arithmetically
// (equal score + equal matched implies equal priority under
// score = matched*10 + priority).
func TestBetterCandidateTieBreaks(t *testing.T) {
	mk := func(id string, matched, priority int, updated time.Time, isDefault bool) candidate {
		img := readyImage(id, id, "x86_64")
		img.Priority = priority
		img.UpdatedAt = updated
		img.IsDefault = isDefault
		return candidate{img: img, matched: matched, score: matched*tagWeight + priority}
	}

	tests := []struct {
		name string
		a, b candidate
		want bool
	}{
		{"higher score wins", mk("a", 1, 0, epoch, false), mk("b", 0, 5, epoch, false), true},
		{"lower score loses", mk("a", 0, 0, epoch, false), mk("b", 1, 0, epoch, false), false},
		{"equal score higher matched wins", mk("a", 2, 0, epoch, false), mk("b", 1, 10, epoch, false), true},
		{"equal score lower matched loses", mk("a", 1, 10, epoch, false), mk("b", 2, 0, epoch, false), false},
		// The priority branch below is arithmetically unreachable through
		// SelectImage (equal score + equal matched implies equal priority), so
		// it is exercised white-box with hand-built inconsistent scores.
		{"equal score and matched: higher priority wins",
			withPriorityCandidate(mk("a", 1, 0, epoch, false), 5), withPriorityCandidate(mk("b", 1, 0, epoch, false), 3), true},
		{"equal score and matched: lower priority loses",
			withPriorityCandidate(mk("a", 1, 0, epoch, false), 3), withPriorityCandidate(mk("b", 1, 0, epoch, false), 5), false},
		{"newer UpdatedAt wins", mk("a", 1, 0, at(10), false), mk("b", 1, 0, at(1), false), true},
		{"older UpdatedAt loses", mk("a", 1, 0, at(1), false), mk("b", 1, 0, at(10), false), false},
		{"equal times: default preferred", mk("a", 1, 0, epoch, true), mk("b", 1, 0, epoch, false), true},
		{"equal times: non-default loses to default", mk("a", 1, 0, epoch, false), mk("b", 1, 0, epoch, true), false},
		{"identical candidates: no preference (input order decides)",
			mk("a", 1, 0, epoch, false), mk("b", 1, 0, epoch, false), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := betterCandidate(tt.a, tt.b); got != tt.want {
				t.Fatalf("betterCandidate(%v, %v) = %v, want %v", tt.a.img.ID, tt.b.img.ID, got, tt.want)
			}
		})
	}
}

// withPriorityCandidate returns a copy of c with the image priority changed
// but the score field left as-is, producing the inconsistent (equal score,
// equal matched, different priority) state needed to exercise the priority
// tie-break branch of betterCandidate.
func withPriorityCandidate(c candidate, pri int) candidate {
	c.img.Priority = pri
	return c
}

func TestPreviewSelection(t *testing.T) {
	gpu := readyImage("img-gpu", "gpu-cuda", "x86_64", "#nvidia")
	cpu := readyImage("img-cpu", "cpu-base", "x86_64", "#x86_64")
	def := readyImage("img-def", "default", "x86_64")
	def.IsDefault = true
	images := []Image{gpu, cpu, def}

	nodes := []PreviewNode{
		{
			Node: Node{
				ID: "node-1", MAC: "aa:bb:cc:dd:ee:01", Hostname: "n1",
				Arch: "x86_64", LastBootedImageID: "img-cpu",
			},
			Tags: []string{"#nvidia", "#x86_64"},
		},
		{
			Node: Node{
				ID: "node-2", MAC: "aa:bb:cc:dd:ee:02",
				Arch: "x86_64", PinnedImageID: "img-def",
				LastBootedImageID: "img-gpu",
			},
			Tags: []string{"#x86_64"},
		},
		{
			// No tags, no last boot: default fallback, Changed vs empty current.
			Node: Node{ID: "node-3", MAC: "aa:bb:cc:dd:ee:03", Arch: "x86_64"},
			Tags: nil,
		},
		{
			// Last booted an image that no longer exists in the list.
			Node: Node{ID: "node-4", MAC: "aa:bb:cc:dd:ee:04", Arch: "x86_64", LastBootedImageID: "img-deleted"},
			Tags: []string{"#x86_64"},
		},
	}

	got := PreviewSelection(nodes, images, at(3))

	if !got.GeneratedAt.Equal(at(3)) {
		t.Fatalf("GeneratedAt = %v, want %v", got.GeneratedAt, at(3))
	}
	if len(got.Rows) != len(nodes) {
		t.Fatalf("rows = %d, want %d", len(got.Rows), len(nodes))
	}

	r1 := got.Rows[0]
	if r1.NodeID != "node-1" || r1.MAC != "aa:bb:cc:dd:ee:01" || r1.Hostname != "n1" {
		t.Fatalf("row 1 identity wrong: %+v", r1)
	}
	if r1.CurrentImage != "cpu-base" {
		t.Fatalf("row 1 CurrentImage = %q, want cpu-base", r1.CurrentImage)
	}
	if r1.NextImage != "gpu-cuda" || r1.NextImageID != "img-gpu" {
		t.Fatalf("row 1 next = (%q, %q), want gpu-cuda/img-gpu", r1.NextImage, r1.NextImageID)
	}
	if r1.Score != 10 || r1.Reason != "Score 10 (1 tag + pri 0)" {
		t.Fatalf("row 1 score/reason = (%d, %q)", r1.Score, r1.Reason)
	}
	if !r1.Changed {
		t.Fatal("row 1 Changed = false, want true (next differs from current)")
	}

	r2 := got.Rows[1]
	if r2.CurrentImage != "gpu-cuda" {
		t.Fatalf("row 2 CurrentImage = %q, want gpu-cuda", r2.CurrentImage)
	}
	if r2.NextImage != "default" || r2.NextImageID != "img-def" {
		t.Fatalf("row 2 next = (%q, %q), want pinned default", r2.NextImage, r2.NextImageID)
	}
	if r2.Reason != ReasonPinned || r2.Score != 0 {
		t.Fatalf("row 2 reason/score = (%q, %d), want Pinned/0", r2.Reason, r2.Score)
	}
	if !r2.Changed {
		t.Fatal("row 2 Changed = false, want true")
	}

	r3 := got.Rows[2]
	if r3.CurrentImage != "" {
		t.Fatalf("row 3 CurrentImage = %q, want empty", r3.CurrentImage)
	}
	if r3.NextImage != "default" || r3.Reason != ReasonFallbackDefault {
		t.Fatalf("row 3 next/reason = (%q, %q)", r3.NextImage, r3.Reason)
	}
	if r3.NodeTags == nil {
		t.Fatal("row 3 NodeTags = nil, want non-nil empty slice")
	}
	// NextImage "default" != CurrentImage "" → Changed per the literal contract.
	if !r3.Changed {
		t.Fatal("row 3 Changed = false, want true (next differs from empty current)")
	}

	r4 := got.Rows[3]
	if r4.CurrentImage != "" {
		t.Fatalf("row 4 CurrentImage = %q, want empty (deleted image unresolved)", r4.CurrentImage)
	}
	if r4.NextImage != "cpu-base" {
		t.Fatalf("row 4 NextImage = %q, want cpu-base", r4.NextImage)
	}
	if !r4.Changed {
		t.Fatal("row 4 Changed = false, want true")
	}
}

func TestPreviewSelectionNoEligible(t *testing.T) {
	// Only an arm64 image exists; the node is x86_64 with a last-booted image.
	arm := readyImage("img-arm", "arm-only", "arm64", "#arm64")
	nodes := []PreviewNode{
		{
			Node: Node{ID: "n1", MAC: "aa:bb:cc:dd:ee:ff", Arch: "x86_64", LastBootedImageID: "img-gone"},
			Tags: []string{"#x86_64"},
		},
	}
	got := PreviewSelection(nodes, []Image{arm}, epoch)
	row := got.Rows[0]
	if row.NextImage != "" || row.NextImageID != "" {
		t.Fatalf("expected no next image, got %+v", row)
	}
	if row.Reason != ReasonNoEligibleImage || row.Score != 0 {
		t.Fatalf("reason/score = (%q, %d)", row.Reason, row.Score)
	}
	// Literal contract: Changed = NextImage != CurrentImage ("" != "" is false
	// here because the last-booted image could not be resolved).
	if row.Changed {
		t.Fatal("Changed = true, want false when both next and current are empty")
	}
}

func TestPreviewSelectionTagsNotMutated(t *testing.T) {
	def := readyImage("img-def", "default", "x86_64")
	def.IsDefault = true
	tags := []string{"#x86_64"}
	nodes := []PreviewNode{{Node: Node{ID: "n1", MAC: "m", Arch: "x86_64"}, Tags: tags}}
	got := PreviewSelection(nodes, []Image{def}, epoch)

	// Mutating the DTO's tags must not affect the caller's slice.
	got.Rows[0].NodeTags[0] = "#hacked"
	if tags[0] != "#x86_64" {
		t.Fatal("PreviewSelection aliased the caller's tag slice")
	}
}

func TestSelectDesiredImage(t *testing.T) {
	pending := readyImage("pending", "pending-gpu", "x86_64", "#nvidia", "#cuda")
	pending.BuildStatus = BuildPending
	ready := readyImage("ready", "ready-cpu", "x86_64", "#x86_64")
	defaultReady := withDefault(readyImage("default", "default", "x86_64"))

	t.Run("pinned pending image wins over ready default", func(t *testing.T) {
		got, _, reason, ok := SelectDesiredImage(nil, "x86_64", []Image{defaultReady, pending}, "pending")
		if !ok || got.ID != "pending" || reason != ReasonPinned {
			t.Fatalf("SelectDesiredImage = (%v, %q, %v), want pinned pending", got, reason, ok)
		}
	})

	t.Run("tag matched pending image beats lower scoring ready image", func(t *testing.T) {
		got, score, _, ok := SelectDesiredImage([]string{"#nvidia", "#cuda", "#x86_64"}, "x86_64", []Image{ready, pending}, "")
		if !ok || got.ID != "pending" || score != 20 {
			t.Fatalf("SelectDesiredImage = (%v, %d, %v), want pending score 20", got, score, ok)
		}
	})

	t.Run("failed pinned image falls back to ready default", func(t *testing.T) {
		failed := pending
		failed.ID = "failed"
		failed.BuildStatus = BuildFailed
		got, _, _, ok := SelectDesiredImage(nil, "x86_64", []Image{failed, defaultReady}, "failed")
		if !ok || got.ID != "default" {
			t.Fatalf("SelectDesiredImage = (%v, %v), want ready default", got, ok)
		}
	})

	t.Run("failed matched image falls back to ready default", func(t *testing.T) {
		failed := pending
		failed.ID = "failed"
		failed.BuildStatus = BuildFailed
		got, _, _, ok := SelectDesiredImage([]string{"#nvidia", "#cuda"}, "x86_64", []Image{failed, defaultReady}, "")
		if !ok || got.ID != "default" {
			t.Fatalf("SelectDesiredImage = (%v, %v), want ready default", got, ok)
		}
	})

	t.Run("higher scoring ready image beats pending image", func(t *testing.T) {
		highReady := ready
		highReady.Tags = []ImageTag{{ImageID: highReady.ID, Tag: "#nvidia"}, {ImageID: highReady.ID, Tag: "#cuda"}}
		highReady.Priority = 1
		got, score, _, ok := SelectDesiredImage([]string{"#nvidia", "#cuda", "#x86_64"}, "x86_64", []Image{pending, highReady}, "")
		if !ok || got.ID != "ready" || score != 21 {
			t.Fatalf("SelectDesiredImage = (%v, %d, %v), want ready score 21", got, score, ok)
		}
	})
}

func TestPreviewDesiredSelectionIncludesQueueState(t *testing.T) {
	pending := readyImage("pending", "pending-image", "x86_64", "#x86_64")
	pending.BuildStatus = BuildPending
	nodes := []PreviewNode{{Node: Node{ID: "n1", MAC: "m", Arch: "x86_64"}, Tags: []string{"#x86_64"}}}
	got := PreviewDesiredSelection(nodes, []Image{pending}, map[string]bool{"pending": true}, epoch)
	row := got.Rows[0]
	if row.NextImageStatus != BuildPending || !row.NextImageQueued {
		t.Fatalf("preview queue state = (%q, %v), want (pending, true): %+v", row.NextImageStatus, row.NextImageQueued, row)
	}
}
