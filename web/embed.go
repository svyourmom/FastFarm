// Package web exposes FastFarm's embedded Web UI (the built SPA in web/dist)
// to internal/api (Wave 2C) via net/http.
//
// The committed web/dist/index.html placeholder keeps `go build ./...` working
// before the UI has been compiled; run `make ui-build` to replace it with the
// real Vite build output before shipping a container/binary that serves the UI.
package web

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var dist embed.FS

// FS returns the built UI as an fs.FS rooted at the contents of dist/
// (index.html at the root), suitable for http.FS plus an SPA fallback in
// internal/api's static handler.
//
// It panics only if the embed directive ever stops matching (dist/ missing),
// which is a build-time error, not a runtime one.
func FS() fs.FS {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		panic("web: embedded dist missing: " + err.Error())
	}
	return sub
}
