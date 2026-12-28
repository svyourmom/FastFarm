# Plan: Unified Container Logging (Image Builds, Clustering, Node Agent Logs & Server Subsystems)

> **Status**: 📝 **Proposed** — awaiting external review before implementation.
> **Related**: [docs/PLANS/logs-page.md](./logs-page.md), [docs/PLANS/k8s-readiness-and-path-fix.md](./k8s-readiness-and-path-fix.md), [docs/WORK_PLAN.md §5](../WORK_PLAN.md#5-how-to-execute-changes-modern-agent-workflow)
> **Scope**:
> - **FastFarm repo** (`e2e/unified-container-logging`):
>   - **Track A (server-only, zero wire/route/schema changes)**: `cmd/fastfarm/{config,config_test,main}.go`, `internal/logring/{logring,logring_test}.go`, `internal/builder/{runner,log,pipeline,queue,*_test}.go`, `internal/api/{cluster_handlers,boot_handlers,sweeper,server,*_test}.go`, `internal/gitsync/{service,*_test}.go`, `internal/plugins/{service,*_test}.go`, `docs/DESIGN_SPEC.md` (§5, §8).
>   - **Track B (node-to-server log ingest + `k8s-agent` shipping)**: `test/e2e/audit_routes_test.go`, `internal/api/{node_logs,node_logs_test,server}.go`, `discovery/{k8s-agent.sh,agents_test.go}`, `docs/{DESIGN_SPEC,KUBERNETES,CUSTOM_IMAGES}.md`.
>   - **Track C (optional `/logs` UI filter chips, client-only)**: `web/src/pages/LogsPage.tsx`, `test/ui/smoke.spec.ts`, `docs/UI_LAYOUT.md`.
> - **Follow-up in `svyourmom/fastfarm-images`** (Track D, post-merge sync): re-embed updated `discovery/k8s-agent.sh` into `x86_64/{k8s,k8s-nvidia,k8s-rocm}/Containerfile`.

---

## 1. Problem Summary & Motivation

`cmd/fastfarm/main.go` already tees Go's stdlib logger into both `os.Stderr` (`docker logs fastfarm`) and the bounded in-memory log ring (`GET /api/v1/logs` and the `/logs` Web UI page):

```go
logRing := logring.New()
log.SetOutput(io.MultiWriter(os.Stderr, logRing))
```

Boot and TFTP traffic (`tftp:`, `boot:`) already flow cleanly through this path, but debugging real cluster brings-up and custom image builds still hits major blind spots:

1. **Image builds (`internal/builder/`) are buffered until exit and omit lifecycle/progress lines:**
   - `ExecRunner.Output` (`internal/builder/runner.go`) calls `cmd.CombinedOutput()`, blocking until `buildah`, `skopeo`, or `mksquashfs` exits. Nothing reaches `docker logs`, `/logs`, or SQLite while a multi-minute build is running — and if a build hangs or is OOM-killed, zero subprocess output is ever logged.
   - `runLogged` (`internal/builder/log.go`) tees `$ cmd` to `log.Printf` always, but replays subprocess output **only on non-zero exit**; operators debugging slow or unexpected builds cannot opt into live build output in container logs.
   - `Builder.Build` (`internal/builder/pipeline.go`) and `Queue` (`internal/builder/queue.go`) publish queued/started/ready/failed transitions to `EventBus` only, not `log.Printf`.
2. **Clustering & GPU add-ons (`internal/api/cluster_handlers.go`, `boot_handlers.go`, `discovery/k8s-agent.sh`) are mostly silent:**
   - Server-side `cluster_handlers.go` only logs clock-skew preflight warnings and kubeconfig upload/rejection. Cluster CRUD, token rotation, node assign/unassign, `cluster-config` fetches, add-on config updates, add-on manifest fetches, and add-on status reports (`installing` / `ready` / `degraded` + `status_message` + `gpu_capacity`) produce **no container logs**.
   - `handleReady` (`internal/api/boot_handlers.go`) only logs when `status`, `ip`, or `last_booted_image_id` changes — so `k8s_node` registration and `k8s_ready` flips (`false → true` / `true → false`) never appear in container logs.
   - On booted cluster nodes, `discovery/k8s-agent.sh` writes `k3s server` / `k3s agent` output to RAM-only `/var/log/k3s-{server,agent}.log` and emits its own lifecycle/error lines only to guest stdout/stderr. When `k3s` fails to start, times out creating kubeconfig, or cannot join the control plane, FastFarm's container logs show nothing.
3. **Other server subsystems are silent or bypass `docker logs`:**
   - **Git Sync** (`internal/gitsync/service.go`): zero `log.Printf` calls; sync activity and failures only go to `EventBus` and `git_repos.last_error`.
   - **Offline Sweeper** (`internal/api/sweeper.go`): flips stale nodes to `offline` on `EventBus` only; never logs the transition.
   - **HTTP API `5xx` errors** (`internal/api/server.go:writeError`): returns error JSON to callers without logging on the server, hiding DB/filesystem/render failures.
   - **Plugins** (`internal/plugins/service.go`): logs hook delivery failures, but not plugin register/delete or `ProxyAction` calls/timeouts/`502`s.
   - **Head-Node Mode DHCP / `dnsmasq`** (`cmd/fastfarm/main.go`): wired to `dhcp.Deps{Logs: logRing}` only, bypassing `os.Stderr`, so `dnsmasq` logs appear in `/logs` UI but **not** in `docker logs fastfarm`.
   - **Fixed ring capacity** (`internal/logring/logring.go`): `Capacity = 2000` is a non-configurable constant; verbose build or node logs quickly evict recent boot/cluster history.

### Explicit Non-Goals
- **No SQLite schema migrations:** `internal/store/migrations/001_init.sql` and `docs/DESIGN_SPEC.md §6` remain untouched (`test/e2e/audit_ddl_test.go` unchanged).
- **No Go ↔ TS DTO or frozen port changes:** `core.Store`, `core.LogRing`, `core.EventType`, `core.Node`, `LogsResponse`, and `web/src/api/types.ts` remain untouched (`test/e2e/audit_contracts_test.go` unchanged).
- **No edits to frozen `discovery/Dockerfile.discovery` or the pinned startup banner:** `packaging/check-discovery-drift.sh` and `test/e2e/banner_test.go` stay green.
- **No on-disk log persistence or external log shipping (syslog/webhooks):** Remains v2 Roadmap Track E in [docs/PLANS/logs-page.md](./logs-page.md).
- **No outbound SSH from FastFarm to compute nodes:** Node-side logs are pushed over HTTP using FastFarm's existing MAC-keyed trust model.
- **No changes to `discovery/fastfarm-ready.sh` in this slice:** Keeps default-image bundles and non-k8s images untouched unless a follow-up specifically needs non-k8s guest log shipping.

---

## 2. Key Design Decisions

| # | Decision | Choice | Rationale |
| :--- | :--- | :--- | :--- |
| D1 | Unified sink & canonical prefixes | Route every subsystem through stdlib `log.Printf` (`io.MultiWriter(os.Stderr, logRing)`) using consistent prefixes: `boot:`, `tftp:`, `build <name>:`, `cluster:`, `node[<mac>]:`, `gitsync:`, `plugins:`, `dhcp:`, `api:`. Fix `dhcp.Deps{Logs: ...}` to write through a prefixing writer to `io.MultiWriter(os.Stderr, logRing)`. | Guarantees 1:1 parity between `docker logs fastfarm` and `/logs` in the Web UI, makes both trivially greppable/filterable, and requires zero changes to `core.LogRing`. |
| D2 | Live build streaming without breaking `CommandRunner` fakes | Add an optional `StreamingCommandRunner` interface in `internal/builder/runner.go` (`OutputStream(ctx context.Context, onLine func(string), name string, args ...string) ([]byte, error)`), implemented by `ExecRunner` using `StdoutPipe`/`StderrPipe` + line scanning, and type-asserted in `runLogged` (falling back to `CommandRunner.Output` for existing test fakes). Add optional env var `FF_LOG_BUILD_OUTPUT` (`failure` default \| `always`) to control whether successful subprocess lines stream live to `log.Printf` (command lines and lifecycle transitions always log; failures always replay/stream). | Unblocks real-time visibility for hanging or long-running `buildah`/`skopeo`/`mksquashfs` builds while preserving 100% of existing `fakes_test.go` tests and keeping default production logs bounded unless opted in. |
| D3 | State-transition-only cluster & add-on logging | Log cluster CRUD/assign/unassign/token-rotate, `cluster-config` outcomes (first/changed state), `k8s_ready` and `k8s_node` transitions in `handleReady`, and add-on config/status transitions (`status`, `status_message`, `gpu_capacity`) in `cluster_handlers.go`. Do **not** log unchanged 30 s heartbeats or `304 Not Modified` manifest polls. | Surfaces every meaningful clustering step in `docker logs` and `/logs` without drowning the ring in repetitive poll noise. |
| D4 | Plain-text node log ingest endpoint | Add `POST /api/v1/nodes/{mac}/logs?source=<source>` accepting `text/plain` (max body `16 KiB`, max 200 lines per request, each line sanitized of control chars and capped at 512 bytes, per-MAC rate-limited e.g. 60 requests / minute). Verify MAC belongs to a known node (`404` if unknown, `400` on invalid MAC or unknown/oversized `source`). Allowed `source` values: `k8s-agent`, `k3s-server`, `k3s-agent`, `ready` (default `agent`). Each accepted line is emitted via `log.Printf("node[%s] %s: %s", mac, source, line)`. | Plain text avoids JSON escaping in POSIX BusyBox `sh` (zero single quotes, no `jq`), requires zero new Go/TS DTOs, matches the `/boot/ssh_pubkey` & `/cluster-config` MAC trust model, and caps memory/ring abuse from chatty or broken nodes. |
| D5 | High-signal guest log shipping in `k8s-agent.sh` | Add a best-effort `ship_log <source>` helper in `discovery/k8s-agent.sh` (using `curl` or `wget`, short timeout, ignoring `404`/transport errors so older FastFarm servers never break). Ship: (a) key agent milestones/errors (assigned role, k3s launch, missing binary, kubeconfig upload failure/success, add-on apply/error), (b) automatic tail (last 80 lines) of `/var/log/k3s-server.log` or `/var/log/k3s-agent.log` if `k3s` exits early or kubeconfig times out, and (c) optional continuous background tail when `FF_NODE_LOG_STREAM=1` (env or kernel arg) is set. Maintain **zero single quotes (`'`)** and clean `shellcheck -s sh`. | Gives operators immediate root-cause visibility into `k3s` startup/join failures inside `docker logs fastfarm` without SSHing into RAM-booted VMs, while staying silent and zero-overhead on healthy clusters unless streaming is enabled. |
| D6 | Configurable log ring capacity | Add `logring.NewWithCapacity(n int) *Ring` while keeping `const Capacity = 2000` and `logring.New()` unchanged. Wire optional `FF_LOG_RING_LINES` in `cmd/fastfarm/config.go` (default `2000`, clamped to `[500, 20000]`, warn-and-fallback on invalid input). Keep `LogsResponse` unchanged. | Lets debugging/testing deployments (or Compose overrides) raise ring retention without breaking `internal/api/logs_test.go` or `core.LogRing`. |
| D7 | Contract audit impact (exact) | `test/e2e/audit_ddl_test.go`: **unchanged** (`7` tables). `test/e2e/audit_contracts_test.go`: **unchanged** (all DTO counts preserved). `test/e2e/audit_routes_test.go`: **Track B only** bumps `serverRoutes` `52 → 53` and adds `"POST /api/v1/nodes/{}/logs": true` to `nodeFacing` (`clientRoutes` stays `38`, `eventRoutes` stays `1`). | Keeps all three contract tripwires exact and minimal. |

---

## 3. Implementation Tracks & Disjoint File Ownership

Execute on branch **`e2e/unified-container-logging`** (so pushing triggers `.github/workflows/e2e-heavy.yml`). Track A can also be reviewed and merged standalone before Track B if desired, since Track A has **zero wire, route, schema, or `fastfarm-images` changes**.

### Track A — Server-Side Logging & Live Build Streaming *(Zero Route/DTO/Agent Changes)*

- **Owned files**:
  - `cmd/fastfarm/config.go`, `cmd/fastfarm/config_test.go` (or `fastfarm_test.go`), `cmd/fastfarm/main.go`
  - `internal/logring/logring.go`, `internal/logring/logring_test.go`
  - `internal/builder/runner.go`, `internal/builder/runner_test.go`, `internal/builder/log.go`, `internal/builder/log_test.go`, `internal/builder/pipeline.go`, `internal/builder/queue.go`, `internal/builder/builder_test.go`, `internal/builder/queue_test.go`
  - `internal/api/cluster_handlers.go`, `internal/api/cluster_test.go`, `internal/api/boot_handlers.go`, `internal/api/boot_test.go`, `internal/api/sweeper.go`, `internal/api/sweeper_test.go`, `internal/api/server.go`
  - `internal/gitsync/service.go`, `internal/gitsync/service_test.go`
  - `internal/plugins/service.go`, `internal/plugins/service_test.go`
  - `docs/DESIGN_SPEC.md` (§5 Logs description, §8 optional env vars — strictly outside frozen §6 DDL)

- **Deliverables**:
  1. **`cmd/fastfarm/config.go` & `main.go`:**
     - Parse optional `FF_LOG_RING_LINES` (default `logring.Capacity` = `2000`, clamped to `500..20000`, warn-and-fallback on invalid values) and `FF_LOG_BUILD_OUTPUT` (`"failure"` default \| `"always"`, warn-and-fallback on invalid values).
     - Construct `logring.NewWithCapacity(cfg.LogRingLines)` and pass `builder.WithLogOutputAlways(cfg.LogBuildOutput == "always")` to `builder.New(...)`.
     - Wire `dhcp.Deps{Logs: newPrefixWriter(io.MultiWriter(os.Stderr, logRing), "dhcp: ")}` (or equivalent line-prefixing writer) so Head-Node Mode `dnsmasq` output lands in both `docker logs` and `/logs`.
  2. **`internal/logring/logring.go`:**
     - Add `capacity int` field to `Ring` (defaulting to `Capacity` in `New()`), add `NewWithCapacity(n int) *Ring`, and unit-test custom capacities + eviction counting under `-race`.
  3. **`internal/builder/`:**
     - Add `StreamingCommandRunner` optional interface in `runner.go` and implement `OutputStream` on `ExecRunner` using `StdoutPipe`/`StderrPipe` (or merged pipe via `io.Pipe` / `cmd.Stdout = pw; cmd.Stderr = pw`) scanned line-by-line while still returning the accumulated `[]byte` output.
     - Update `runLogged` (`log.go`) to type-assert `StreamingCommandRunner`: emit each line immediately to `lg.line(...)` (live UI/SSE stream), and when `lg.teeAlways` is true also tee each line immediately to `lg.tee(...)`; when `lg.teeAlways` is false, keep existing failure-only replay to `lg.tee(...)`.
     - Add lifecycle logs in `pipeline.go` (`build <name>: started (<source>)`, `build <name>: ready (<elapsed>)`, `build <name>: failed (<elapsed>): <err>`) and `queue.go` (`build <name>: queued (<reason>)`, `build <name>: claim failed: <err>`).
     - Unit tests verifying live streaming order, cancellation mid-command, `teeAlways=true` vs `teeAlways=false`, and zero breakage of existing `CommandRunner` fakes.
  4. **`internal/api/`:**
     - `cluster_handlers.go`: log `cluster: created/updated/deleted/token-rotated`, `cluster: assigned/unassigned <mac> role=<role> image=<name>`, `cluster: config served to <mac> (cluster=<name> role=<role> cp_endpoint=<set|pending>)` (log cleanly without ever printing `token`!), `cluster: addon <addon_id> updated (enabled=<bool> mode=<mode>)`, `cluster: addon manifests served/cleared (<id> mac=<mac> status=<200|204>)`, and `cluster: addon <addon_id> status=<status> gpu=<N> msg=<msg>` on status/message/capacity change.
     - `boot_handlers.go`: in `handleReady`, also log when `prev.K8sNode != node.K8sNode || prev.K8sReady != node.K8sReady` (`cluster: node <mac> k8s_node=<name> k8s_ready=<prev>-><now>`).
     - `sweeper.go`: log `boot: node <mac> marked offline (no heartbeat for <threshold>)` for each stale node flipped.
     - `server.go`: in `writeError` (or a thin wrapper for `status >= 500`), log `api: HTTP <status> <msg>` so internal server errors are never silent.
  5. **`internal/gitsync/service.go`:**
     - Log `gitsync: syncing <url> (branch=<branch>)` when a sync fetches a new commit (or starts manual sync), `gitsync: synced <N> images from <url> at <shortSHA>`, and `gitsync: sync failed for <url>: <err>` inside `recordFailure`.
  6. **`internal/plugins/service.go`:**
     - Log `plugins: registered <name> v<version> (<N> capabilities, <M> hooks)` (on first registration or status change from offline, avoiding 30 s heartbeat spam), `plugins: deleted <name>`, and `plugins: action <plugin>/<capability> -> HTTP <status>` / errors (redacting `bmc_password` via existing `redactSecrets`).

---

### Track B — Node-to-Server Clustering Log Ingest *(1 New `nodeFacing` Route + `k8s-agent.sh`)*

- **Track B0 — Route & Doc Freeze (Serial):**
  - `test/e2e/audit_routes_test.go`: bump `serverRoutes` `52 → 53` and add `"POST /api/v1/nodes/{}/logs": true` to `nodeFacing`.
  - `docs/DESIGN_SPEC.md §7`, `docs/KUBERNETES.md`, `docs/CUSTOM_IMAGES.md`: document `POST /api/v1/nodes/{mac}/logs?source=<source>` and optional `FF_NODE_LOG_STREAM=1` kernel arg/env override.
- **Track B1 — Backend Ingest Handler (`internal/api/`):**
  - Owned files: `internal/api/node_logs.go` (new), `internal/api/node_logs_test.go` (new), `internal/api/server.go` (route registration only).
  - Deliverables:
    - Register `POST /api/v1/nodes/{mac}/logs` → `s.handleNodeLogs`.
    - Validate/normalize `mac` (`400` invalid, `404` unknown node via `s.st.GetNodeByMAC`).
    - Validate optional `?source=` query (`k8s-agent`, `k3s-server`, `k3s-agent`, `ready`, or empty → `agent`; reject unknown/malformed values with `400`).
    - Enforce per-MAC rate limit (e.g. token bucket: burst `20`, refill `1/sec` → `429 Too Many Requests` when exceeded) and body cap `16 KiB` (`http.MaxBytesReader` → `413` / `400`).
    - Split on `\n`, drop empty lines, strip ASCII control characters (preventing log/ANSI injection), truncate each line to `512` bytes, cap at `200` lines per request, and emit `log.Printf("node[%s] %s: %s", mac, source, line)`. Answer `204 No Content`.
    - Unit tests covering valid multi-line ingest, unknown MAC (`404`), invalid MAC/source (`400`), oversized payload, control-character sanitization, and rate limiting (`429`).
- **Track B2 — `k8s-agent.sh` Shipping (`discovery/`):**
  - Owned files: `discovery/k8s-agent.sh`, `discovery/agents_test.go`.
  - Deliverables:
    - Add `ship_log_line <source> <msg>` and `ship_log_file_tail <source> <path> <lines>` helpers using `curl` (preferred) or `wget` fallback, `5s` timeout, completely best-effort (never fail agent execution if the server returns `404` or is unreachable).
    - Ship key agent lifecycle events and errors (`k8s-agent` source): cluster assignment, `k3s` binary missing, `k3s server`/`k3s agent` launch, kubeconfig upload failure/success, add-on manifest apply/error.
    - On `k3s server` early exit or 300 s kubeconfig timeout (and on worker `cp_wait` timeout or immediate `k3s agent` exit): automatically call `ship_log_file_tail k3s-server "$log_dir/k3s-server.log" 80` (or `k3s-agent`).
    - Support optional `FF_NODE_LOG_STREAM=1` (env or `/proc/cmdline`) to run a lightweight background tailer that batches new lines from `$log_dir/k3s-{server,agent}.log` every ~5 s to `/api/v1/nodes/$mac/logs?source=k3s-$role` during active debugging sessions.
    - Keep **zero single quotes (`'`)** and clean `shellcheck -s sh`.
    - Unit tests in `discovery/agents_test.go`: verify `k8s-agent.sh` posts milestones and `k3s` log tail on early exit to a mock `/api/v1/nodes/{mac}/logs` server, degrades cleanly on `404`, and preserves `TestK8sAgentNoSingleQuotes`.

---

### Track C — `/logs` UI Prefix Filter Chips *(Optional, Client-Only)*

- **Owned files**:
  - `web/src/pages/LogsPage.tsx`
  - `test/ui/smoke.spec.ts`
  - `docs/UI_LAYOUT.md` (§2.2 / `/logs` description)
- **Deliverables**:
  - Add compact client-side source/prefix filter chips (`All`, `boot`, `tftp`, `build`, `cluster`, `node`, `gitsync`, `dhcp`, `plugins`, `api`) above the console in `LogsPage.tsx`, combinable with the existing substring filter input.
  - Keep `MAX_BUFFERED` aligned or increased smoothly (e.g. `5000` client-side cap so raising `FF_LOG_RING_LINES` shows more history in the browser too).
  - Add a Playwright smoke assertion in `test/ui/smoke.spec.ts` checking chip filtering on `/logs`.

---

### Track D — Follow-Up in `svyourmom/fastfarm-images` *(Post-Merge Sync)*

- Re-embed updated `discovery/k8s-agent.sh` into `x86_64/{k8s,k8s-nvidia,k8s-rocm}/Containerfile`.
- Push to `svyourmom/fastfarm-images` `main`, then in FastFarm UI run **Sync All → Rebuild** on `#k8s` images.

---

## 4. End-to-End Verification Gates

1. **Fast automated gate (`ci.yml` + local):**
   - `gofmt -l .` (empty)
   - `go vet ./...`
   - `sh packaging/check-discovery-drift.sh`
   - `sh -n discovery/k8s-agent.sh` and `shellcheck -s sh discovery/k8s-agent.sh`
   - `go test -race -count=1 ./...` (including `audit_ddl_test.go`, `audit_contracts_test.go`, `audit_routes_test.go`, `TestDefaultImageReadyScriptSync`, `TestK8sAgentNoSingleQuotes`, `logs_test.go`, and new Track A/B unit tests)
   - If Track C is included: `cd web && npm run typecheck && VITE_USE_MOCKS=false npm run build` + verify zero mock strings in `web/dist/assets/`
2. **Heavy E2E gate (`e2e-heavy.yml` on branch `e2e/unified-container-logging`):**
   - All 7 jobs green (`bundles` `x86_64` + `arm64`, `qemu-pxe` `x86_64-uefi` + `x86_64-bios` + `arm64-uefi`, `dhcp-netns`, and `ui-playwright`).
3. **Live 5-VM Proxmox smoke gate:**
   - Run `./retest.sh` with `FF_LOG_BUILD_OUTPUT=always` (and once with default `failure`):
     - Connect `fastfarm-images`, click **Sync All**, and verify `gitsync:` lines appear in `docker logs fastfarm` and `/logs`.
     - Trigger a custom image build (`k8s-x86_64`) and verify live `build k8s-x86_64:` lines stream while building (and full output appears on intentional failure under default mode).
     - Create a cluster, assign CP + workers, reboot nodes, and verify `cluster:` lifecycle/readiness lines and `node[<mac>] k8s-agent:` lines appear in both `docker logs fastfarm` and `/logs` (plus `k3s-server` log tail on an induced failure).

---

## 5. Risks & Mitigations

| Risk | Mitigation |
| :--- | :--- |
| Verbose `buildah`/`skopeo` output evicts boot/cluster history from the 2,000-line ring | Default `FF_LOG_BUILD_OUTPUT=failure` keeps successful build output out of the ring unless opted in (`always`), and `FF_LOG_RING_LINES` allows raising ring capacity up to 20,000 lines (D2, D6). |
| Chatty or broken node floods FastFarm's log ring via `POST /api/v1/nodes/{mac}/logs` | Require a registered MAC, cap payload at `16 KiB` / `200` lines / `512 B` per line, strip control characters, and enforce a per-MAC rate limit (`429`) (D4). |
| Accidental secret leakage in container logs (cluster join tokens, BMC passwords) | Never log `ClusterAssignmentDTO.Token` or raw request bodies in `cluster_handlers.go`; pass plugin action errors through existing `redactSecrets(...)`; never log `bmc_password` in `writeError`. |
| Single quotes or non-POSIX shell constructs break `Containerfile` `printf` embedding in `fastfarm-images` | Keep zero `'` characters in `discovery/k8s-agent.sh`, enforced by `TestK8sAgentNoSingleQuotes` + `shellcheck -s sh` (D5). |
| Older custom images don't call `/logs`, or newer agents run against older FastFarm servers | 100% backwards-compatible in both directions: older agents continue working unchanged; new agents ignore `404`/connection errors on log POSTs (D5). |
| Breaking existing `builder` unit-test fakes (`fakes_test.go`) | Keep `CommandRunner` interface unchanged and add optional `StreamingCommandRunner` checked via type assertion in `runLogged` (D2). |
