package builder

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/svyourmom/fastfarm/internal/core"
)

// oci.go implements rootfs acquisition from an OCI registry reference via
// skopeo (docs/DESIGN_SPEC.md §4 "OCI-to-SquashFS Build Pipeline" step 1)
// plus the stdlib-only extraction of the resulting OCI layout into a
// rootfs directory.
//
// Acquisition copies the image into an OCI layout directory
// (`skopeo copy docker://<ref> oci:<staging>/oci`), which allows random
// access to layer blobs by digest; the layout is then unpacked in manifest
// layer order with Docker/OCI whiteout semantics applied. Only gzip and
// uncompressed layers are supported (Go stdlib has no zstd decoder); the
// Wave 3 runtime image ships the real skopeo/buildah/mksquashfs binaries,
// while tests inject a fake CommandRunner (see runner.go).

// acquireOCI pulls img.OCIRef into rootfsDir (created under stagingDir) and
// returns the image's registry digest (best effort: "" when skopeo inspect
// fails, which never aborts the build).
func (b *Builder) acquireOCI(ctx context.Context, img core.Image, stagingDir, rootfsDir string, lg *buildLog) (digest string, err error) {
	ref := normalizeOCIRef(img.OCIRef)

	// Registry digest is optional metadata; a failure here only loses the
	// oci_digest column value, never the build.
	if out, err := b.runner.Output(ctx, "skopeo", "inspect", ref); err != nil {
		lg.line("warning: skopeo inspect %s failed: %v", ref, err)
	} else if d, perr := parseInspectDigest(out); perr != nil {
		lg.line("warning: cannot parse skopeo inspect output: %v", perr)
	} else {
		digest = d
	}

	ociDir := filepath.Join(stagingDir, "oci")
	args := []string{"copy"}
	if a, ok := ociArch(img.Arch); ok {
		args = append(args, "--override-arch", a)
	}
	// --dest-decompress stores the OCI layout with uncompressed layers:
	// the stdlib-only extractor has no zstd decoder, and many published
	// images ship zstd-compressed layers (docs/DESIGN_SPEC.md §4).
	args = append(args, "--dest-decompress")
	args = append(args, ref, "oci:"+ociDir)
	if _, err := runLogged(ctx, b.runner, "skopeo", args, lg); err != nil {
		return "", fmt.Errorf("builder: pull %s: %w", ref, err)
	}
	if err := extractOCILayout(ociDir, rootfsDir, img.Arch); err != nil {
		return "", err
	}
	// The layout duplicates the rootfs; drop it before packing to save
	// space (best effort).
	_ = os.RemoveAll(ociDir)
	return digest, nil
}

// normalizeOCIRef prefixes bare references (name[:tag]) with the docker://
// transport; already-qualified references (docker://, oci:) are returned
// unchanged.
func normalizeOCIRef(ref string) string {
	if strings.Contains(ref, "://") || strings.HasPrefix(ref, "oci:") {
		return ref
	}
	return "docker://" + ref
}

// ociArch maps a FastFarm image arch (nodes report x86_64/arm64) to the OCI
// architecture used by skopeo --override-arch. The second return value is
// false when the arch is unknown or empty (no override is passed).
func ociArch(arch string) (string, bool) {
	switch strings.ToLower(arch) {
	case "x86_64", "amd64":
		return "amd64", true
	case "aarch64", "arm64":
		return "arm64", true
	case "arm", "armv7l", "armhf":
		return "arm", true
	case "i386", "386":
		return "386", true
	}
	return "", false
}

// parseInspectDigest extracts the repo digest from `skopeo inspect` JSON.
func parseInspectDigest(out []byte) (string, error) {
	var insp struct {
		Digest string `json:"Digest"`
	}
	if err := json.Unmarshal(out, &insp); err != nil {
		return "", err
	}
	if insp.Digest == "" {
		return "", errors.New("empty Digest field")
	}
	return insp.Digest, nil
}

// --- OCI layout extraction -------------------------------------------------

// ociIndex is the OCI image-layout index.json (or a manifest list).
type ociIndex struct {
	Manifests []ociDescriptor `json:"manifests"`
}

// ociDescriptor is one index/manifest-list entry.
type ociDescriptor struct {
	MediaType string       `json:"mediaType"`
	Digest    string       `json:"digest"`
	Platform  *ociPlatform `json:"platform,omitempty"`
}

// ociPlatform is the platform block of an index entry.
type ociPlatform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
}

// ociManifest is a schema-2 / OCI image manifest.
type ociManifest struct {
	MediaType string               `json:"mediaType"`
	Layers    []ociLayerDescriptor `json:"layers"`
}

// ociLayerDescriptor is one layer entry of an image manifest.
type ociLayerDescriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
}

// maxManifestNesting bounds index → manifest-list recursion depth so a
// malformed layout cannot loop forever.
const maxManifestNesting = 4

// extractOCILayout unpacks the OCI layout rooted at dir into destRoot,
// applying every manifest layer (after resolving image indexes and
// manifest lists against arch) in order with whiteout semantics.
func extractOCILayout(dir, destRoot, arch string) error {
	if err := os.MkdirAll(destRoot, 0o755); err != nil {
		return fmt.Errorf("builder: create rootfs dir: %w", err)
	}
	idx, err := readOCIRaw[ociIndex](dir, "index.json")
	if err != nil {
		return fmt.Errorf("builder: read OCI layout %s: %w", dir, err)
	}
	if len(idx.Manifests) == 0 {
		return fmt.Errorf("builder: OCI layout %s has no manifests", dir)
	}
	manifest, err := resolveManifest(dir, idx.Manifests[0], arch, 0)
	if err != nil {
		return err
	}
	for i, layer := range manifest.Layers {
		blob, err := blobPath(dir, layer.Digest)
		if err != nil {
			return fmt.Errorf("builder: layer %d: %w", i, err)
		}
		if err := applyLayerFile(blob, destRoot); err != nil {
			return fmt.Errorf("builder: apply layer %d (%s): %w", i, layer.Digest, err)
		}
	}
	return nil
}

// resolveManifest loads the manifest described by desc, descending through
// manifest lists / nested indexes until an image manifest (with layers) is
// reached. When a list offers several platforms, the entry matching arch
// (OCI spelling, e.g. amd64/arm64) is preferred; otherwise the first entry
// wins deterministically.
func resolveManifest(dir string, desc ociDescriptor, arch string, depth int) (*ociManifest, error) {
	if depth > maxManifestNesting {
		return nil, errors.New("builder: OCI manifest nesting too deep")
	}
	p, err := blobPath(dir, desc.Digest)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("builder: read manifest blob: %w", err)
	}
	// Manifest lists / nested indexes carry no layers; try them as indexes.
	var maybeIndex ociIndex
	if json.Unmarshal(raw, &maybeIndex) == nil && len(maybeIndex.Manifests) > 0 {
		pick := maybeIndex.Manifests[0]
		if want, ok := ociArch(arch); ok {
			for _, m := range maybeIndex.Manifests {
				if m.Platform != nil && m.Platform.OS == "linux" && m.Platform.Architecture == want {
					pick = m
					break
				}
			}
		}
		return resolveManifest(dir, pick, arch, depth+1)
	}
	var m ociManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("builder: parse manifest %s: %w", desc.Digest, err)
	}
	return &m, nil
}

// blobPath maps a "algo:hex" digest to its blob file inside the layout.
func blobPath(dir, digest string) (string, error) {
	algo, hexPart, ok := strings.Cut(digest, ":")
	if !ok || algo == "" || hexPart == "" {
		return "", fmt.Errorf("builder: malformed digest %q", digest)
	}
	return filepath.Join(dir, "blobs", algo, hexPart), nil
}

// readOCIRaw unmarshals a JSON file from the OCI layout directory.
func readOCIRaw[T any](dir, name string) (*T, error) {
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return nil, err
	}
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("builder: parse %s: %w", name, err)
	}
	return &v, nil
}

// applyLayerFile unpacks one (optionally gzip-compressed) layer tar into
// destRoot. Compression is sniffed from the blob's magic bytes: gzip is
// decoded with the stdlib, plain tars are accepted, and zstd-compressed
// layers fail with an explicit message (no stdlib zstd decoder).
func applyLayerFile(blobPath, destRoot string) error {
	f, err := os.Open(blobPath)
	if err != nil {
		return err
	}
	defer f.Close()

	br := bufio.NewReader(f)
	magic, err := br.Peek(4)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	var r io.Reader = br
	if len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return fmt.Errorf("decompress gzip: %w", err)
		}
		defer gz.Close()
		r = gz
	} else if len(magic) >= 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd {
		return errors.New("zstd-compressed layers are not supported by the stdlib-only builder; republish the image with gzip layers")
	}
	return applyLayer(r, destRoot)
}

// applyLayer extracts a layer tar stream into destRoot, honouring Docker
// whiteout semantics:
//
//   - ".wh.<name>" removes <name> from the merged rootfs.
//   - ".wh..wh..opq" marks its directory opaque: all previously extracted
//     children of that directory are removed before later entries apply.
//
// Entries whose paths escape destRoot (tar-slip) or whose files would be
// written through a symlink planted by an earlier entry are rejected.
func applyLayer(r io.Reader, destRoot string) error {
	tr := tar.NewReader(r)
	seen := make(map[string]string) // in-layer name → extracted target (hardlink source)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(filepath.FromSlash(hdr.Name))

		// Whiteouts carry no payload; they mutate the merged tree.
		if base := filepath.Base(name); base == ".wh..wh..opq" {
			if err := clearDir(filepath.Join(destRoot, filepath.Dir(name))); err != nil {
				return err
			}
			continue
		} else if strings.HasPrefix(base, ".wh.") {
			victim := filepath.Join(destRoot, filepath.Dir(name), strings.TrimPrefix(base, ".wh."))
			if err := os.RemoveAll(victim); err != nil {
				return err
			}
			continue
		}

		target, err := resolveSafeTarget(destRoot, name)
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			mode := fs.FileMode(hdr.Mode).Perm()
			if mode == 0 {
				mode = 0o755
			}
			if err := os.MkdirAll(target, mode); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := extractRegular(tr, target, hdr.FileInfo().Mode().Perm()); err != nil {
				return err
			}
		case tar.TypeSymlink:
			// Replace any existing entry so the symlink itself is (re)created.
			_ = os.Remove(target)
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		case tar.TypeLink:
			// Hardlinks inside the layer: re-link against the already
			// extracted target when we have seen the source entry.
			srcName := filepath.Clean(filepath.FromSlash(hdr.Linkname))
			src, ok := seen[srcName]
			if !ok {
				// Hardlink to an entry not seen in this layer: skip it
				// (best effort, matches the layer's own resilience).
				continue
			}
			_ = os.Remove(target)
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := os.Link(src, target); err != nil {
				return err
			}
		default:
			// Devices, fifos, etc. cannot be recreated safely here and are
			// not needed for a netboot rootfs.
			continue
		}
		seen[name] = target
	}
}

// extractRegular writes one regular-file entry to target with the given
// permission bits.
func extractRegular(r io.Reader, target string, mode fs.FileMode) error {
	if mode == 0 {
		mode = 0o644
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	// Never write through a symlink left by an earlier entry.
	if fi, err := os.Lstat(target); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		_ = os.Remove(target)
	}
	f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.Copy(f, r); err != nil {
		return err
	}
	return os.Chmod(target, mode)
}

// resolveSafeTarget joins destRoot with a cleaned layer-relative path and
// verifies that no existing intermediate component is a symlink (tar-slip
// guard: a planted symlink must not redirect writes outside destRoot).
func resolveSafeTarget(destRoot, name string) (string, error) {
	if name == "." || name == ".." || filepath.IsAbs(name) ||
		strings.HasPrefix(name, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("builder: unsafe path in image layer: %q", name)
	}
	target := destRoot
	parts := strings.Split(name, string(filepath.Separator))
	for i, p := range parts {
		target = filepath.Join(target, p)
		fi, err := os.Lstat(target)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue // remainder will be created by the entry handler
			}
			return "", err
		}
		if fi.Mode()&os.ModeSymlink != 0 && i < len(parts)-1 {
			return "", fmt.Errorf("builder: refusing to write through symlink %q in image layer", target)
		}
	}
	return target, nil
}

// clearDir removes every child of dir (opaque whiteout ".wh..wh..opq").
func clearDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}
