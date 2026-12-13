package gitsync

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/svyourmom/fastfarm/internal/core"
	"gopkg.in/yaml.v3"
)

// Manifest is a parsed and validated image.yaml: one declarative image
// definition inside a synced Git repository (docs/DESIGN_SPEC.md
// §"Git-Backed Definitions").
//
// Exactly one of Containerfile / OCIRef is set (enforced by validation).
// Tags and RequiredTags are normalized per the tagger conventions in
// internal/core/tagger.go: lowercased, "#"-prefixed, trimmed, deduplicated
// (first occurrence wins), never nil.
type Manifest struct {
	// Name is the unique image name (images.name). Required.
	Name string

	// Arch is the target architecture: "x86_64" or "arm64" (lowercased on
	// parse). Required.
	Arch string

	// Priority is the selection tie-breaker weight (images.priority),
	// defaulting to 0 when omitted.
	Priority int

	// Containerfile is the source.containerfile value, relative to the
	// directory holding image.yaml (e.g. "./Containerfile"). Empty when the
	// definition uses OCIRef instead.
	Containerfile string

	// OCIRef is the source.oci_ref value (e.g.
	// "ghcr.io/svyourmom/hpc-cuda:24.04"). Empty when the definition uses
	// Containerfile instead.
	OCIRef string

	// Tags holds the normalized optional tag set (image.yaml "tags").
	Tags []string

	// RequiredTags holds the normalized eligibility-gating tag set
	// (image.yaml "required_tags").
	RequiredTags []string

	// KernelArgs is the image.yaml "kernel_args" string (may be empty).
	KernelArgs string
}

// manifestYAML mirrors the image.yaml schema. Pointers distinguish "absent"
// from "zero value" only where needed; validation enforces the semantic rules
// (name required, arch whitelist, exactly one source, ...). Unknown keys are
// ignored so definitions stay forward-compatible.
type manifestYAML struct {
	Name         string   `yaml:"name"`
	Arch         string   `yaml:"arch"`
	Priority     int      `yaml:"priority"`
	KernelArgs   string   `yaml:"kernel_args"`
	Tags         []string `yaml:"tags"`
	RequiredTags []string `yaml:"required_tags"`
	Source       *struct {
		Containerfile string `yaml:"containerfile"`
		OCIRef        string `yaml:"oci_ref"`
	} `yaml:"source"`
}

// ErrNoSource is reported when an image.yaml defines neither
// source.containerfile nor source.oci_ref.
var ErrNoSource = errors.New("gitsync: image.yaml: source.containerfile or source.oci_ref is required")

// ErrBothSources is reported when an image.yaml defines both
// source.containerfile and source.oci_ref.
var ErrBothSources = errors.New("gitsync: image.yaml: source.containerfile and source.oci_ref are mutually exclusive")

// ParseManifestFile reads and parses the image.yaml at path.
func ParseManifestFile(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("gitsync: read %s: %w", path, err)
	}
	m, err := ParseManifest(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return m, nil
}

// ParseManifest parses and validates image.yaml content. It is pure: it
// performs no filesystem access, so the same bytes always yield the same
// result. Validation rules (docs/DESIGN_SPEC.md §"Custom Image Properties"):
//
//   - name: required, non-empty after trimming.
//   - arch: required, one of "x86_64" or "arm64" (case-insensitive; stored
//     lowercased).
//   - priority: optional integer, default 0.
//   - source: exactly one of source.containerfile / source.oci_ref, each a
//     non-empty string.
//   - tags / required_tags: optional string lists, normalized to lowercase,
//     "#"-prefixed, trimmed values; empty entries are dropped and duplicates
//     removed (first occurrence wins).
//   - kernel_args: optional string, default "".
func ParseManifest(data []byte) (*Manifest, error) {
	var doc manifestYAML
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("gitsync: parse image.yaml: %w", err)
	}

	m := &Manifest{
		Name:         strings.TrimSpace(doc.Name),
		Priority:     doc.Priority,
		KernelArgs:   doc.KernelArgs,
		Tags:         normalizeTagList(doc.Tags),
		RequiredTags: normalizeTagList(doc.RequiredTags),
	}
	if m.Name == "" {
		return nil, errors.New("gitsync: parse image.yaml: name is required")
	}

	m.Arch = strings.ToLower(strings.TrimSpace(doc.Arch))
	switch m.Arch {
	case "x86_64", "arm64":
	default:
		return nil, fmt.Errorf("gitsync: parse image.yaml %q: arch %q is invalid (must be x86_64 or arm64)", m.Name, doc.Arch)
	}

	if doc.Source == nil {
		return nil, fmt.Errorf("gitsync: parse image.yaml %q: %w", m.Name, ErrNoSource)
	}
	m.Containerfile = strings.TrimSpace(doc.Source.Containerfile)
	m.OCIRef = strings.TrimSpace(doc.Source.OCIRef)
	if m.Containerfile == "" && m.OCIRef == "" {
		return nil, fmt.Errorf("gitsync: parse image.yaml %q: %w", m.Name, ErrNoSource)
	}
	if m.Containerfile != "" && m.OCIRef != "" {
		return nil, fmt.Errorf("gitsync: parse image.yaml %q: %w", m.Name, ErrBothSources)
	}
	return m, nil
}

// normalizeTagList lowercases, trims and "#"-prefixes each raw tag, drops
// entries that are empty after trimming, and deduplicates preserving first
// occurrence order. The result is never nil.
func normalizeTagList(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, t := range raw {
		t = normalizeTag(t)
		if t == "" {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

// normalizeTag trims and lowercases a raw tag and ensures the "#"-prefix
// convention from internal/core/tagger.go ("NVIDIA" → "#nvidia"). Empty (or
// whitespace-only) input yields "".
func normalizeTag(raw string) string {
	t := strings.ToLower(strings.TrimSpace(raw))
	if t == "" {
		return ""
	}
	if !strings.HasPrefix(t, "#") {
		t = "#" + t
	}
	return t
}

// ImageTags maps the manifest tag sets onto core.ImageTag rows for the given
// image id: every tag in Tags is optional (Required=false) unless it also
// appears in RequiredTags, which forces Required=true. Order is deterministic
// (Tags order first, then any RequiredTags-only entries).
func (m *Manifest) ImageTags(imageID string) []core.ImageTag {
	required := make(map[string]struct{}, len(m.RequiredTags))
	for _, t := range m.RequiredTags {
		required[t] = struct{}{}
	}
	tags := make([]core.ImageTag, 0, len(m.Tags)+len(m.RequiredTags))
	seen := make(map[string]struct{}, len(m.Tags)+len(m.RequiredTags))
	for _, t := range m.Tags {
		_, req := required[t]
		seen[t] = struct{}{}
		tags = append(tags, core.ImageTag{ImageID: imageID, Tag: t, Required: req})
	}
	for _, t := range m.RequiredTags {
		if _, dup := seen[t]; dup {
			continue
		}
		tags = append(tags, core.ImageTag{ImageID: imageID, Tag: t, Required: true})
	}
	return tags
}
