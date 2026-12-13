package main

import (
	"context"
	"errors"
	"log"

	"github.com/svyourmom/fastfarm/internal/core"
)

// TODO(wave2c→2a swap): replace with internal/builder once Track 2A merges.
//
// Track 2A owns internal/builder (the OCI-to-netboot ImageBuilder adapter).
// Until it lands on main, cmd/fastfarm wires this stub so the API's build
// endpoint answers 501-free but honestly: Build reports that the builder is
// not wired, and EnsureDefault warns instead of preparing the default starter
// image. All builder usage in this binary goes through the core.ImageBuilder
// interface, so the swap is a one-line change in main.go plus deleting this
// file.
type stubBuilder struct{}

// ErrNotWired is the descriptive failure Build reports while Track 2A is
// pending.
var ErrNotWired = errors.New("image builder not wired: Wave 2A pending")

var _ core.ImageBuilder = (*stubBuilder)(nil)

// Build always fails with ErrNotWired: the real build pipeline (rootfs
// acquisition, kernel/initrd extraction, squashfs packing) lives in
// internal/builder (Track 2A).
func (b *stubBuilder) Build(_ context.Context, img core.Image, _ func(line string)) error {
	log.Printf("fastfarm: build requested for image %s (%s): %v", img.Name, img.ID, ErrNotWired)
	return ErrNotWired
}

// EnsureDefault warns that the default starter image cannot be prepared yet
// and returns (nil, nil) so startup continues without a default image.
func (b *stubBuilder) EnsureDefault(_ context.Context) (*core.Image, error) {
	log.Printf("fastfarm: warning: default starter image not prepared (image builder not wired: Wave 2A pending)")
	return nil, nil
}
