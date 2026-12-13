package gitsync

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

// ManifestFile is the fixed file name that marks a directory as an image
// definition directory inside a synced repository (docs/DESIGN_SPEC.md
// §"Git-Backed Definitions").
const ManifestFile = "image.yaml"

// imageDef is one discovered image definition: the parsed manifest plus the
// locations of the directory that holds it. Root is the walked repository
// root (absolute), Dir is the absolute definition directory, and RelDir is
// the definition directory relative to Root (slash-separated; "." for the
// repository root itself).
type imageDef struct {
	Root     string
	Dir      string
	RelDir   string
	Manifest *Manifest
}

// DiscoverImages walks root and parses every image.yaml it finds (skipping
// .git directories at any depth). Each image.yaml's parent directory is one
// image definition; definitions may nest arbitrarily. Results are sorted by
// RelDir so sync order is deterministic, and a nil slice is returned (never
// an error) when the tree contains no definitions.
//
// Any parse error aborts discovery: the caller records it as the repo's
// LastError and applies nothing, which keeps the invariant that a stored
// LastCommit always means "every definition at this commit applied cleanly".
func DiscoverImages(root string) ([]imageDef, error) {
	var defs []imageDef
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return fs.SkipDir
			}
			return nil
		}
		if d.Name() != ManifestFile {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		m, err := ParseManifestFile(path)
		if err != nil {
			return fmt.Errorf("gitsync: %s: %w", filepath.ToSlash(rel), err)
		}
		defs = append(defs, imageDef{
			Root:     root,
			Dir:      filepath.Dir(path),
			RelDir:   filepath.ToSlash(filepath.Dir(rel)),
			Manifest: m,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(defs, func(i, j int) bool { return defs[i].RelDir < defs[j].RelDir })
	return defs, nil
}

// ResolveSourcePath resolves a manifest source.containerfile value against
// the definition's directory and verifies it stays inside root and points at
// an existing regular file. It returns the cleaned absolute path, or an error
// when the file is missing or would escape root (path-traversal guard for
// hostile or typo'd definitions).
func ResolveSourcePath(root, imageDir, rel string) (string, error) {
	abs, err := filepath.Abs(filepath.Join(imageDir, rel))
	if err != nil {
		return "", fmt.Errorf("gitsync: resolve containerfile %q: %w", rel, err)
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("gitsync: resolve root %q: %w", root, err)
	}
	if abs != rootAbs && !hasPathPrefix(abs, rootAbs) {
		return "", fmt.Errorf("gitsync: containerfile %q escapes the repository", rel)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("gitsync: containerfile %q: %w", rel, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("gitsync: containerfile %q is a directory", rel)
	}
	return abs, nil
}

// hasPathPrefix reports whether child is inside parent (a path component
// boundary match, so "/data/repo2" is not inside "/data/repo").
func hasPathPrefix(child, parent string) bool {
	if !filepath.IsAbs(child) || !filepath.IsAbs(parent) {
		return false
	}
	return len(child) > len(parent) && child[:len(parent)] == parent &&
		child[len(parent)] == filepath.Separator
}
