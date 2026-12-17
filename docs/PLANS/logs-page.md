# Plan — Logs Page (`/logs`) + Server/Subprocess Log Capture

**Status**: ✅ **Completed** — implemented and merged to `main` (in-memory log ring, `/api/v1/logs` + SSE tailing, and `/logs` page).
**Date**: 2026-12-13
**Related**: docs/UI_LAYOUT.md §2.2 (nav slot #6 + Log Export roadmap bullet)

## 1. Motivation

Field report (2026-12-13): the Default Starter Image showed "Missing" with no
diagnosable reason. Root cause was `buildah bud` exiting 125 inside the runtime
container — but buildah's stderr was **silently discarded**:

- `runLogged` (internal/builder/log.go) captures the `$ cmd` line plus the
  combined stdout/stderr of every external binary into a `buildLog`;
- `EnsureDefault` constructs it with `newBuildLog(nil)`
  (internal/builder/default_image.go:72), so nothing streams anywhere;
- on failure the buildLog dies with the error; cmd/fastfarm/main.go logs a
  single wrapped one-liner (`... exit status 125`);
- the Web UI showed a bare ✗ (health payload carries no failure reason).

Broader need: lightweight troubleshooting/tuning — see what the server is
doing right now, without shelling into `docker logs`.

## 2. Scope

### Track A — Log ring + stdlib-log tee (backend)

- New `internal/logring`: bounded, thread-safe ring buffer (default **2000
  lines**). Entry: `{Seq uint64, Time time.Time, Text string}`; `Seq` is a
  monotonic counter assigned at insert. Implements `io.Writer` (splits on
  newlines, buffers partial lines across Write calls). Query API:
  `After(seq uint64, limit int) (lines []core.LogLine, nextSeq uint64,
  evicted uint64)` — `evicted` counts lines dropped since process start so
  the UI can say "showing newest N (M older lines evicted)".
- Contract additions (frozen style): `core.LogLine` DTO + `LogRing` port
  (internal/core/dto.go, ports.go); `LogsResponse` API DTO.
- `cmd/fastfarm/main.go`: `log.SetOutput(io.MultiWriter(os.Stderr, ring))` —
  captures all ~13 existing stdlib `log` call sites and any future ones with
  zero per-call-site changes; stderr output is unchanged (`docker logs` keeps
  working exactly as today). Ring wired into the API server via
  `WithLogRing(...)` (same option pattern as `WithHealth`).

### Track B — Subprocess output capture (backend; the buildah fix)

- **EnsureDefault**: pass an `onLog` that tees every buildLog line to the
  server logger (`log.Printf("default-image: %s", line)`). All buildah /
  skopeo / mksquashfs command lines and their combined output then flow into
  the ring — visible in `docker logs` and on the Logs page while the build
  runs and afterwards. A repeat of the exit-125 failure would show buildah's
  actual stderr.
- **User image builds** (`Build`): keep the Web UI build monitor as-is;
  additionally tee `$ cmd` lines always, and full subprocess output **on
  failure** (avoids flooding the server log with successful multi-minute
  build progress).
- **Failure surfacing**: on `EnsureDefault` error, also call
  `health.RecordError(...)` so the reason appears in the PXE page's
  "Recent errors" ring instead of logs-only.
- **Accepted v1 limitation**: `CommandRunner.Output` returns only when the
  command completes, so lines are teed per-command, not streamed live.
  Streaming subprocess output (io.Pipe-based) is a follow-up candidate, not
  in this wave.

### Track C — API

- `GET /api/v1/logs?after=<seq>&limit=<n>` →
  `200 {"lines":[{"seq","time","text"}], "next_seq":N, "evicted":M}`.
- Semantics: `after` omitted → newest `limit` lines; `after=N` → lines with
  `Seq > N` (poll-tail cursor). `limit` default 500, capped at 5000.
  Poll-based; no new SSE stream.

### Track D — Frontend (Logs page)

- Route `/logs` (App.tsx), sidebar entry #6 with a new `IconTerminal`;
  nav slot already specced in docs/UI_LAYOUT.md §2.2.
- Lite feature set:
  - 2s polled auto-tail (`useQuery` pollMs, cursor = last seen `Seq`);
  - pause/resume (IconPause/IconPlay);
  - substring filter (client-side, case-insensitive);
  - monospace dark console card matching existing theme;
  - auto-scroll with "jump to latest" affordance when scrolled up;
  - evicted-lines notice ("showing newest N — M older lines evicted");
  - copy-visible-lines (IconCopy) + client-side `.log` Blob download.
- `types.ts` / `client.ts` / `mocks.ts` additions (fixture/mock mode keeps
  working).

### Track E — Roadmap (specced, NOT built in this wave)

- **Log Export Setup** on the Logs page — already added as a
  *(v2 Roadmap)* bullet in docs/UI_LAYOUT.md §2.2: export the buffer as
  filtered downloads (NDJSON / CSV / plain text) and/or configure continuous
  shipping to an external destination (syslog / HTTP webhook).

## 3. Non-goals

- No on-disk log persistence (ring only; restart clears it).
- No log-level parsing or color-coding in v1 — raw lines + substring filter.
- No external shipping (roadmap Track E).
- No SSE stream for logs (polling is sufficient for "lite").
- No prebuilt default-image artifacts (separately declined).
- No CommandRunner streaming rewrite (follow-up candidate).

## 4. Tests & gates

- `logring`: eviction/wrap, `After` cursor semantics, `evicted` counting,
  concurrent Write/After under `-race`.
- `builder`: EnsureDefault tee test with a fake CommandRunner (emitting
  output + failing → lines reach the logger); user-build failure-path tee.
- `api`: handler tests for after/limit/defaults/cap (api_test.go style).
- web: `tsc --noEmit` + `vite build`.
- Full gates: `gofmt -l .`, `go vet ./...`, `go test -race -count=1 ./...`,
  `packaging/check-discovery-drift.sh`, shellcheck/`sh -n` on any changed
  scripts (none expected).

## 5. Sizing & rollout

- One PR, backend-first commit then frontend (~500 LOC + tests).
- Branch `feat/logs-page`; standard CI; merge on green.

## 6. Open choices (defaults in parentheses)

- Ring size: (2000 lines, constant — not env-configurable for now).
- Tee successful user-build output to the server log: (no — command lines
  only; full output on failure).
- `RecordError` on EnsureDefault failure: (yes).
- Streaming subprocess output: (follow-up wave candidate).
