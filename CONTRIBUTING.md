# Contributing to FastFarm

Thank you for helping build FastFarm. We follow a **Documentation-Driven Development** workflow so the user experience stays simple, predictable, and zero-friction.

## Core Rules

1. **Docs Are the Contract**: `docs/GETTING_STARTED.md`, `docs/CUSTOM_IMAGES.md`, and `docs/DESIGN_SPEC.md` define FastFarm's expected defaults, custom image rules, API endpoints, and Web UI flows. Any pull request that changes user-facing behavior or image contracts must update the relevant doc in the same PR.
2. **Zero-Friction Defaults**: Keep `docker compose up` working out of the box with no required login, manual DB setup, or mandatory interface config.
3. **Keep Boundaries Clean**: Put pure logic (state transitions, tag matching, scoring) in `internal/core/` with unit tests, and isolate I/O (TFTP, SQLite, OCI builds, Git sync) behind small interfaces in their respective packages.

## Ways to Contribute

### 1. Community Image Recipes (No Go Required)
Author an image recipe in a Git repository — your own, or a community one like [svyourmom/fastfarm-images](https://github.com/svyourmom/fastfarm-images) connected via the Images page's Git sync — conforming to [docs/CUSTOM_IMAGES.md](docs/CUSTOM_IMAGES.md), containing:
- `image.yaml` — Image name, arch, `#tags`, optional `required_tags`, priority, and kernel args.
- `Containerfile` — Reproducible OCI build that satisfies the netboot initramfs, `fastfarm-ready`, and SSH contracts in `docs/CUSTOM_IMAGES.md`.

### 2. Backend & Web UI
- Check open GitHub Issues tagged with the active milestone (`M1`–`M4`).
- Write unit tests for any changes to `internal/core/` (especially tag extraction and image selection scoring).
- Run `go test ./...` and `go vet ./...` before opening a PR.

## Pull Request Process

1. Fork the repository and create a feature branch from `main`.
2. Keep PRs focused on a single feature, bug fix, or image recipe.
3. Fill out the PR template checklist, including doc updates if applicable.
