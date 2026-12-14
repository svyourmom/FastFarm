package builder

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/svyourmom/fastfarm/internal/core"
)

// buildah.go implements rootfs acquisition from a Containerfile via
// rootless buildah (docs/DESIGN_SPEC.md §4 "OCI-to-SquashFS Build
// Pipeline" step 1, Containerfile branch): the Containerfile is built into
// a local tag, the resulting working container is mounted, and its rootfs
// is copied into the staging directory with symlinks preserved.

// acquireContainerfile builds img.ContainerfilePath with buildah and
// copies the resulting container rootfs into rootfsDir (created under
// stagingDir). The working container is always torn down (umount + rm),
// even when the build context is cancelled.
func (b *Builder) acquireContainerfile(ctx context.Context, img core.Image, stagingDir, rootfsDir string, lg *buildLog) error {
	cfPath := img.ContainerfilePath
	if fi, err := os.Stat(cfPath); err != nil {
		return fmt.Errorf("builder: containerfile %s: %w", cfPath, err)
	} else if fi.IsDir() {
		return fmt.Errorf("builder: containerfile %s is a directory", cfPath)
	}
	// The build context is the Containerfile's directory: COPY/ADD
	// instructions resolve against it, matching buildah/BuildKit semantics.
	contextDir := filepath.Dir(cfPath)
	tag := "localhost/fastfarm-build-" + img.ID

	// --isolation=chroot + --network=host: buildah runs as root in the
	// FastFarm container, so it resolves the rootful netavark backend when
	// creating build containers; the netavark binary is installed by the root
	// Dockerfile (the buildah apk does not pull it in). --network=host keeps
	// the build on the host network namespace so netavark is only located,
	// never used to set up a bridge, and --isolation=chroot avoids needing an
	// OCI runtime. The root Dockerfile pins the same defaults in
	// /etc/containers/containers.conf + BUILDAH_ISOLATION as defense in depth.
	budArgs := []string{"bud", "--isolation=chroot", "--network=host"}
	if a, ok := ociArch(img.Arch); ok {
		budArgs = append(budArgs, "--platform", "linux/"+a)
	}
	budArgs = append(budArgs, "-t", tag, "-f", cfPath, contextDir)
	if _, err := runLogged(ctx, b.runner, "buildah", budArgs, lg); err != nil {
		return fmt.Errorf("builder: buildah build %s: %w", cfPath, err)
	}

	out, err := runLogged(ctx, b.runner, "buildah", []string{"from", tag}, lg)
	if err != nil {
		return fmt.Errorf("builder: buildah from %s: %w", tag, err)
	}
	ctr := lastNonEmptyLine(string(out))
	if ctr == "" {
		return fmt.Errorf("builder: buildah from %s: no container name in output", tag)
	}

	// Always tear the working container down. Cleanup runs on a detached
	// context so a cancelled build does not leak the container.
	cleanupCtx := context.WithoutCancel(ctx)
	defer func() {
		_ = b.runner.Run(cleanupCtx, "buildah", "umount", ctr)
		_ = b.runner.Run(cleanupCtx, "buildah", "rm", ctr)
	}()

	mout, err := runLogged(ctx, b.runner, "buildah", []string{"mount", ctr}, lg)
	if err != nil {
		return fmt.Errorf("builder: buildah mount %s: %w", ctr, err)
	}
	mountPoint := lastNonEmptyLine(string(mout))
	if mountPoint == "" {
		return fmt.Errorf("builder: buildah mount %s: no mountpoint in output", ctr)
	}

	lg.line("copying container rootfs from %s", mountPoint)
	if err := copyRootFS(mountPoint, rootfsDir); err != nil {
		return fmt.Errorf("builder: copy rootfs from %s: %w", mountPoint, err)
	}
	return nil
}

// lastNonEmptyLine returns the last non-blank line of s, trimmed. Tools
// like `buildah from` / `buildah mount` print progress before the value we
// need, so the last meaningful line is the answer.
func lastNonEmptyLine(s string) string {
	last := ""
	for _, l := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(l); t != "" {
			last = t
		}
	}
	return last
}
