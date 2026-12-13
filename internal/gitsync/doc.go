// Package gitsync implements Track 2B: declarative Git image-repository sync
// (docs/WORK_PLAN.md §4, docs/DESIGN_SPEC.md §"Git-Backed Definitions").
//
// It keeps the FastFarm images table in step with one or more Git
// repositories of declarative image definitions:
//
//   - manifest.go parses and validates the per-image image.yaml schema
//     (name, arch, priority, source.containerfile | source.oci_ref, tags,
//     required_tags, kernel_args) as documented in docs/DESIGN_SPEC.md.
//   - git.go wraps the git CLI behind a small injectable runner so the sync
//     engine is testable against local bare repositories (and never touches
//     the network in tests).
//   - discover.go finds image definitions (directories containing an
//     image.yaml) inside a synced work tree.
//   - service.go ties it together: a per-repo Service shallow-clones or
//     fetches each configured core.GitRepo, upserts the discovered images
//     (source=git) into core.Store, records LastCommit/LastSyncedAt/LastError,
//     and on commit change queues builds (core.ImageBuilder or an injected
//     trigger) plus core.EventBuild activity events. A poller (Start/Stop)
//     re-syncs each repo at its PollIntervalSec; Sync is the manual/webhook
//     entry point used by the Wave 2C API layer.
package gitsync
