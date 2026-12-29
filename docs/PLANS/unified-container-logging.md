# Plan: Unified Container Logging (Image Builds, Clustering, Node Agent Logs & Server Subsystems)

> **Status**: ✅ **Implemented & Live-Verified** (`29cee38` + hardening `47a13bf` on `main`; Track D synced in `svyourmom/fastfarm-images` `6916bbe`) — Heavy CI green and verified live during a 5-node k3s + NVIDIA GPU Operator bring-up (`cluster:`, `node[<mac>] k8s-agent:`, and deduplicated `gpu_capacity=0->1` logs visible in container logs and `/logs`).
> **Related**: [docs/PLANS/logs-page.md](./logs-page.md), [docs/PLANS/k8s-readiness-and-path-fix.md](./k8s-readiness-and-path-fix.md), [docs/WORK_PLAN.md §5](../WORK_PLAN.md#5-how-to-execute-changes-modern-agent-workflow)
> **Scope**:
> - **FastFarm repo** (`e2e/unified-container-logging`):
>   - **Track A (server-only, zero wire/route/schema changes)**: `cmd/fastfarm/{config,main,fastfarm_test}.go`, `internal/logring/{logring,logring_test}.go`, `internal/builder/{runner,runner_test,log,log_test,pipeline,queue,builder_test,queue_test}.go`, `internal/api/{cluster_handlers,cluster_test,boot_handlers,boot_test,sweeper,sweeper_test,server,api_test}.go`, `internal/gitsync/{service,service_test}.go`, `internal/plugins/{service,service_test}.go`, `docs/DESIGN_SPEC.md` (§5, §8).
>   - **Track B (node-to-server log ingest + `k8s-agent.sh` join/failure shipping)**: `test/e2e/audit_routes_test.go`, `internal/api/{node_logs,node_logs_test,node_handlers,server}.go`, `discovery/{k8s-agent.sh,agents_test.go}`, `docs/{DESIGN_SPEC,KUBERNETES,CUSTOM_IMAGES}.md`.
>   - **Track C (optional `/logs` UI prefix filter chips, client-only)**: `web/src/pages/LogsPage.tsx`, `test/ui/smoke.spec.ts`, `docs/UI_LAYOUT.md`.
> - **Follow-up in `svyourmom/fastfarm-images`** (Track D, post-merge sync): re-embed updated `discovery/k8s-agent.sh` into `x86_64/{k8s,k8s-nvidia,k8s-rocm}/Containerfile`.

---

## 1. Problem Summary & Motivation

`cmd/fastfarm/main.go:47` tees Go's stdlib logger (`log.LstdFlags`, emitting `YYYY/MM/DD HH:MM:SS <msg>`) into both `os.Stderr` (`docker logs fastfarm`) and the bounded in-memory log ring (`GET /api/v1/logs` and `/logs`):

```go
logRing := logring.New()
log.SetOutput(io.MultiWriter(os.Stderr, logRing))
```

Boot and TFTP traffic (`tftp:`, `boot:`) already flow cleanly through this path, but debugging real cluster brings-up and custom image builds hits concrete blind spots verified in the live source:

1. **Image builds (`internal/builder/`) are buffered until exit and omit lifecycle lines:**
   - `ExecRunner.Output` (`internal/builder/runner.go:48`) calls `cmd.CombinedOutput()`, blocking until `buildah`, `skopeo`, or `mksquashfs` exits. Nothing reaches `docker logs`, `/logs`, or SQLite while a multi-minute build runs — and if a build hangs or is OOM-killed, zero subprocess output is ever logged.
   - `runLogged` (`internal/builder/log.go:79`) tees `$ cmd` always (`build <id>:`), but replays subprocess output **only on non-zero exit**; operators debugging slow or unexpected builds cannot opt into live build output in container logs.
   - `Builder.Build` (`internal/builder/pipeline.go`) and `Queue` (`internal/builder/queue.go`) publish queued/started/ready/failed transitions to `EventBus` only, not `log.Printf`.
2. **Clustering & GPU add-ons (`internal/api/cluster_handlers.go`, `boot_handlers.go`, `discovery/k8s-agent.sh`) are mostly silent:**
   - Server-side `cluster_handlers.go` only logs clock-skew preflight warnings and kubeconfig upload/rejection. Cluster CRUD, token rotation, node assign/unassign, `cluster-config` outcomes, add-on config updates, add-on manifest fetches, and add-on status reports (`installing` / `ready` / `degraded` + `status_message` + `gpu_capacity`) produce **no container logs**.
   - `handleReady` (`internal/api/boot_handlers.go:311`) only logs when `status`, `ip`, or `last_booted_image_id` changes — so `k8s_node` registration and `k8s_ready` transitions (`false → true` / `true → false`) never log.
   - On booted cluster nodes, `discovery/k8s-agent.sh` redirects `k3s server` / `k3s agent` to RAM-only `/var/log/k3s-{server,agent}.log` and writes its own diagnostics only to guest stdout/stderr. Worse, the **worker branch** (`discovery/k8s-agent.sh:639-640`) backgrounds `k3s agent` and immediately executes `exit 0`, so worker join failures (bad token, TLS/clock error, `:6443` refused, containerd/NVIDIA runtime crash) leave **zero trace** in FastFarm's container logs.
3. **Other server subsystems are silent or bypass `docker logs`:**
   - **Git Sync** (`internal/gitsync/service.go`): zero `log.Printf` calls; syncs and errors only go to `EventBus` and `git_repos.last_error`.
   - **Offline Sweeper** (`internal/api/sweeper.go`): flips stale nodes to `offline` on `EventBus` only; never logs the transition.
   - **HTTP API `5xx` errors** (`internal/api/server.go:307`): `writeError` writes JSON with no server log, hiding DB/filesystem/render `500`s.
   - **Plugins** (`internal/plugins/service.go`): logs hook delivery failures, but not plugin register/delete or `ProxyAction` calls/timeouts/`502`s.
   - **Head-Node Mode DHCP / `dnsmasq`** (`cmd/fastfarm/main.go:111`): wired to `dhcp.Deps{Logs: logRing}` only (skipping `os.Stderr` and omitting Go's timestamp/prefix), so `dnsmasq` output appears in `/logs` UI but **not** in `docker logs fastfarm`.
   - **Fixed ring capacity** (`internal/logring/logring.go:29`): `Capacity = 2000` is non-configurable, while `handleLogs` already supports up to `logsMaxLimit = 5000` (`internal/api/server.go:422`).

### Explicit Non-Goals
- **No SQLite schema migrations:** `internal/store/migrations/001_init.sql` and `docs/DESIGN_SPEC.md §6` remain untouched (`test/e2e/audit_ddl_test.go` unchanged).
- **No Go ↔ TS DTO or frozen port changes:** `core.Store`, `core.LogRing`, `core.EventType`, `core.Node`, `LogsResponse`, and `web/src/api/types.ts` remain untouched (`test/e2e/audit_contracts_test.go` unchanged).
- **No edits to frozen `discovery/Dockerfile.discovery` or pinned startup banners:** `packaging/check-discovery-drift.sh`, `TestBannerMatchesGettingStartedDoc`, and `TestBannerHeadNodeMatchesDHCPGatewayDoc` stay green.
- **No on-disk log persistence or external log shipping (syslog/webhooks):** Remains v2 Roadmap Track E in [docs/PLANS/logs-page.md](./logs-page.md).
- **No outbound SSH from FastFarm to compute nodes:** Node-side logs are pushed over HTTP using FastFarm's existing MAC-keyed trust model.
- **No changes to `discovery/fastfarm-ready.sh` in this slice:** Keeps default-image bundles (`packaging/default-image/`) and non-k8s recipes untouched.

---

## 2. Key Design Decisions

| # | Decision | Pinned Choice | Rationale |
| :--- | :--- | :--- | :--- |
| D1 | Unified sink & exact prefixes | Route every subsystem through stdlib `log.Printf` (`io.MultiWriter(os.Stderr, logRing)`), producing `YYYY/MM/DD HH:MM:SS <prefix> ...` in both `docker logs fastfarm` and `/logs`. Exact prefixes: `boot:`, `tftp:`, `build <img.ID>:` (`pipeline.go`, preserving `TestBuildTeesFailureToServerLog`), `default-image:` (`default_image.go`, preserving `TestEnsureDefaultTeesOutputToServerLog`), `builder:` (`queue.go`), `cluster:`, `node[<mac>] <source>:`, `gitsync:`, `plugins:`, `dhcp:`, `api:`. Wire `dhcp.Deps{Logs: ...}` in `cmd/fastfarm/main.go` via a line-buffered `logPrefixWriter` calling `log.Printf("dhcp: %s", line)` (zero changes to `internal/dhcp`). | Guarantees identical wire format in `docker logs` and `/logs`, preserves all existing log-prefix unit tests, and makes UI/grep filtering unambiguous. |
| D2 | Startup ordering & `FF_LOG_RING_LINES` | Keep `logRing := logring.New()` and `log.SetOutput(io.MultiWriter(os.Stderr, logRing))` **before** `LoadConfig(nil)` in `cmd/fastfarm/main.go` so startup config warnings are captured. Add mutex-guarded `(*Ring).SetCapacity(n int)` (and `NewWithCapacity(n int)` for tests) while keeping `const Capacity = 2000` and `New()` unchanged. Parse `FF_LOG_RING_LINES`: default `2000`, valid range `500..5000` (matching `logsMaxLimit = 5000` in `internal/api/server.go`). Non-integer logs `fastfarm: warning: invalid FF_LOG_RING_LINES=%q; using 2000` and uses `2000`; out-of-range integer logs warning and clamps to `500` or `5000`. Call `logRing.SetCapacity(cfg.LogRingLines)` immediately after `LoadConfig(nil)`. | Preserves startup warning capture, aligns ring ceiling with `logsMaxLimit = 5000` and `LogsPage.tsx` `MAX_BUFFERED = 5000`, and keeps `internal/api/logs_test.go` green untouched. |
| D3 | Live build streaming & `FF_LOG_BUILD_OUTPUT` | Add optional `StreamingCommandRunner` interface in `internal/builder/runner.go` (`OutputStream(ctx context.Context, onLine func(string), name string, args ...string) ([]byte, error)`), type-asserted in `runLogged` (falling back to `CommandRunner.Output` for existing test fakes). `ExecRunner.OutputStream` uses a single `io.Pipe()` (`cmd.Stdout = pw; cmd.Stderr = pw`), sets `cmd.WaitDelay = 5 * time.Second`, reads via `bufio.Reader` (`ReadSlice('\n')` splitting on `\n` and `\r`, capping each emitted line at `4096` bytes while **always** draining to EOF so `bufio.ErrTooLong` and pipe deadlocks cannot occur), closes `pw` after `cmd.Wait()`, and waits for the reader goroutine before returning. Parse `FF_LOG_BUILD_OUTPUT`: `"failure"` (default) \| `"always"` (trimmed, lowercased); any other non-empty value logs `fastfarm: warning: invalid FF_LOG_BUILD_OUTPUT=%q; using "failure"` and defaults to `"failure"`. | Streams `buildah`/`skopeo`/`mksquashfs` output live even for hanging builds or `\r` progress bars, avoids `bufio.Scanner`'s 64 KiB trap and grandchild-FD hangs, and breaks zero `fakes_test.go` tests. |
| D4 | Explicit state tracking for deduplicated logs | Every "log on change" call site must explicitly hold prior state: (1) `handleReady`: already has `prev` from `GetNodeByMAC`; compare `prev.K8sNode`/`prev.K8sReady`. (2) `handleUpdateClusterAddonStatus`: pre-read `s.st.ListClusterAddons(ctx, id)` before the update loop and log only when `status`, `status_message`, or `gpu_capacity` changed. (3) `plugins.Service.Register`: pre-read `s.st.GetPluginByName(ctx, req.Name)` before `UpsertPlugin` and log only on `sql.ErrNoRows`, `offline → online`, or version/callback/capability-count change. (4) `handleClusterConfig`: add mutex-guarded `Server.clusterConfigLog map[string]string` (`mac → "<clusterID>|<role>|<hasCP>"`), cleared on unassign/cluster-delete/node-delete. (5) `handleGetClusterAddonManifests`: add mutex-guarded `Server.addonManifestLog map[string]string` (`"<clusterID>|<mac>" → "200:<digest>"\|"204"`), cleared on cluster-delete/node-delete, so `200` logs on new digest and `204` logs **only** on `200 → 204` transition (never on repetitive 30 s empty polls). (6) `gitsync.Service.Sync`: already has `repo` from `GetGitRepoByID`; log inside `if sha != repo.LastCommit`, and log every failure in `recordFailure`. | Prevents 30-second poll spam (`cluster-config`, `204` empty manifests, `304` addon status, plugin heartbeats) without touching frozen `core.Store` interfaces. |
| D5 | `writeError` `5xx` logging | Inside `writeError(w, status, format, args...)` (`internal/api/server.go:307`), when `status >= 500`, emit `log.Printf("api: HTTP %d: %s", status, msg)`. Leave the function signature unchanged and never log `4xx` request bodies. | Surfaces every internal server error (`500`/`502`/`503`/`504`) with zero churn across 60+ handler call sites. |
| D6 | Pinned contract for `POST /api/v1/nodes/{mac}/logs` | Plain-text body (`text/plain`), query `?source=<source>`: empty → `"agent"`, exact allowlist `{"agent", "k8s-agent", "k3s-server", "k3s-agent", "k8s-addon", "ready"}`, anything else → `400 Bad Request` (`ErrorResponse`). Execution order: (1) validate/normalize `mac` (`400` if invalid), (2) validate `source` (`400` if invalid), (3) `s.st.GetNodeByMAC(ctx, mac)` (`404` if unknown — runs **before** rate-limiter map insertion so spoofed MACs cannot grow the map), (4) per-MAC token bucket (burst `20`, refill `1/sec` → `429 Too Many Requests` with `ErrorResponse{"error":"rate limit exceeded"}`, pruned on `handleDeleteNode`), (5) read body under `http.MaxBytesReader(w, r.Body, 16*1024)` (`errors.As(err, &maxBytesErr)` → `413 Request Entity Too Large`; other read errors → `400 Bad Request`), (6) split on `\n`, strip ASCII control chars (`< 0x20` and `0x7f`), drop empty lines, cap at `512` bytes/line and `200` lines/request, emit `log.Printf("node[%s] %s: %s", mac, source, line)`, answer `204 No Content`. | Zero ambiguous status codes, zero JSON escaping in BusyBox `sh`, zero new Go/TS DTOs, bounded memory/ring usage, and consistent with FastFarm's MAC-keyed trust model. |
| D7 | `k8s-agent.sh` join monitoring, failure tails & systemd safety | In `discovery/k8s-agent.sh`: (1) guard `fastfarm-ready` launch with a PID file (`/run/fastfarm/ready.pid`, checking `kill -0`) so `systemd` `Restart=on-failure` never spawns duplicate heartbeat daemons; (2) add `ship_log_line <source> <msg>` and `ship_log_file_tail <source> <path> <lines>` using `curl -fsS -m 5 -X POST -H "Content-Type: text/plain" --data-binary "@$tmp"` primary, with BusyBox `wget --post-data` fallback capped at `4096` bytes when `curl` is absent (ignoring `404`/transport errors for old-server compatibility); (3) **Control-plane**: ship agent milestones, keep `kill -0 "$k3s_pid"` early-exit check (shipping last 80 lines of `k3s-server.log`), ship a one-shot progress tail at `60s` if kubeconfig hasn't appeared yet, ship final tail on 300 s timeout, and in `reconcile_addons` when a HelmChart transitions to `degraded` (deduped per release+job) ship `k3s kubectl -n kube-system logs job/$job --tail=40` as `source=k8s-addon`; (4) **Worker**: capture `k3s_pid=$!` and poll `http://127.0.0.1:10248/healthz` up to `FF_K8S_JOIN_WAIT_SEC` (default `300`, `0` = skip wait) — on early `k3s_pid` exit ship last 80 lines of `k3s-agent.log` and `exit 1`, at `60s` if not joined ship one progress tail, on timeout ship final tail and `exit 0` (letting `k3s agent` keep retrying natively without systemd restart loops), on join ship `"k3s agent joined"` and either stay foregrounded streaming `k3s-agent.log` when `FF_NODE_LOG_STREAM=1` or `exit 0`; (5) read `FF_NODE_LOG_STREAM` and `FF_K8S_JOIN_WAIT_SEC` from both env and `cmdline_arg`; keep **zero single quotes (`'`)** and clean `shellcheck -s sh`. | Captures `k3s` startup, worker join, and GPU add-on install failures automatically in `docker logs fastfarm` and `/logs` by default — without `FF_NODE_LOG_STREAM=1`, without duplicate `fastfarm-ready` processes under `systemd`, and without breaking BusyBox `wget` or older servers. |
| D8 | Contract audit counts (exact) | `test/e2e/audit_ddl_test.go`: **unchanged** (`7` tables). `test/e2e/audit_contracts_test.go`: **unchanged** (all DTO counts preserved). `test/e2e/audit_routes_test.go`: **Track B only** bumps `serverRoutes` `52 → 53` and adds `"POST /api/v1/nodes/{}/logs": true` to `nodeFacing` (`clientRoutes` stays `38`, `eventRoutes` stays `1`). | Keeps all three contract tripwires exact. |

---

## 3. Implementation Tracks & Disjoint File Ownership

Execute on branch **`e2e/unified-container-logging`** (pushing triggers `.github/workflows/e2e-heavy.yml`). Track A can also land standalone as a zero-contract PR before Track B/C if preferred.

### Track A — Server-Side Logging & Live Build Streaming *(Zero Route/DTO/Agent Changes)*

- **Owned files**:
  - `cmd/fastfarm/config.go`, `cmd/fastfarm/main.go`, `cmd/fastfarm/fastfarm_test.go`
  - `internal/logring/logring.go`, `internal/logring/logring_test.go`
  - `internal/builder/runner.go`, `internal/builder/runner_test.go`, `internal/builder/log.go`, `internal/builder/log_test.go`, `internal/builder/pipeline.go`, `internal/builder/queue.go`, `internal/builder/builder_test.go`, `internal/builder/queue_test.go`
  - `internal/api/cluster_handlers.go`, `internal/api/cluster_test.go`, `internal/api/boot_handlers.go`, `internal/api/boot_test.go`, `internal/api/sweeper.go`, `internal/api/sweeper_test.go`, `internal/api/server.go`, `internal/api/api_test.go`
  - `internal/gitsync/service.go`, `internal/gitsync/service_test.go`
  - `internal/plugins/service.go`, `internal/plugins/service_test.go`
  - `docs/DESIGN_SPEC.md` (§5 Logs description, §8 optional `FF_LOG_RING_LINES` / `FF_LOG_BUILD_OUTPUT` — strictly outside frozen §6 DDL)

- **Deliverables**:
  1. **`internal/logring/logring.go`:**
     - Add `capacity int` field (defaulting to `Capacity` = `2000` in `New()`), add `NewWithCapacity(n int) *Ring`, and add `SetCapacity(n int)` (clamping `n < 1` to `Capacity`, evicting oldest lines if shrinking and incrementing `evicted`). Unit-test under `-race`.
  2. **`cmd/fastfarm/config.go`, `main.go`, `fastfarm_test.go`:**
     - Parse `FF_LOG_RING_LINES` (default `2000`, clamped to `[500, 5000]`) and `FF_LOG_BUILD_OUTPUT` (`"failure"` default \| `"always"`).
     - Keep `logRing := logring.New()` + `log.SetOutput(io.MultiWriter(os.Stderr, logRing))` **before** `LoadConfig(nil)`, then call `logRing.SetCapacity(cfg.LogRingLines)`.
     - Pass `builder.WithLogOutputAlways(cfg.LogBuildOutput == "always")` to `builder.New(...)`.
     - Add a small line-buffered `logPrefixWriter` calling `log.Printf("dhcp: %s", line)` and pass it as `dhcp.Deps{Logs: ...}` so `dnsmasq` output lands in both `os.Stderr` and `logRing` with consistent timestamps.
     - Add config parsing & `logPrefixWriter` tests in `cmd/fastfarm/fastfarm_test.go`.
  3. **`internal/builder/`:**
     - Add `StreamingCommandRunner` optional interface in `runner.go` and implement `OutputStream` on `ExecRunner` per D3 (`io.Pipe`, `cmd.WaitDelay = 5*time.Second`, `bufio.Reader` draining unconditionally to EOF with 4 KiB line cap).
     - Add `WithLogOutputAlways(bool)` option on `Builder` (`pipeline.go`), wire `lg.teeAlways`, and update `runLogged` (`log.go`) to type-assert `StreamingCommandRunner` and stream lines live to `lg.line(...)` (and to `lg.tee(...)` immediately when `lg.teeAlways` is true, else replay on error).
     - Add lifecycle logs in `pipeline.go` using existing `build <img.ID>:` prefix (`build %s: started (%s)`, `build %s: ready (%s)`, `build %s: failed (%s): %v`) and in `queue.go` using existing `builder:` prefix (`builder: queued %s (%s)`, `builder: claim %s failed: %v`).
     - Add unit tests in `runner_test.go`, `log_test.go`, `builder_test.go`, and `queue_test.go` covering live streaming order, lines `> 64 KiB`, `\r` progress output, mid-command `ctx` cancellation with lingering child FD, and `WithLogOutputAlways(true|false)`.
  4. **`internal/api/`:**
     - `cluster_handlers.go`: log cluster CRUD/token-rotate (`cluster: created/updated/deleted ...`), assign/unassign (`cluster: assigned/unassigned <mac> cluster=<id> role=<role> image=<name>`), deduplicated `cluster-config` outcomes via mutex-guarded `s.clusterConfigLog` (never logging `token`!), add-on config updates, deduplicated add-on manifest serves via mutex-guarded `s.addonManifestLog` (`200` on new digest, `204` only on `200 → 204`), and deduplicated add-on status changes (pre-reading `s.st.ListClusterAddons(ctx, id)` per D4). Clear cache entries on cluster delete / node unassign / node delete.
     - `boot_handlers.go`: in `handleReady`, log `cluster: node %s k8s_node=%s k8s_ready=%t->%t` whenever `prev.K8sNode != node.K8sNode || prev.K8sReady != node.K8sReady`.
     - `sweeper.go`: log `boot: node %s marked offline (no heartbeat for %s)` for each flipped node.
     - `server.go`: in `writeError`, log `api: HTTP %d: %s` whenever `status >= 500` (D5).
  5. **`internal/gitsync/service.go`:**
     - Log `gitsync: synced %d images from %s at %s` inside `if sha != repo.LastCommit`, and `gitsync: sync failed for %s: %s` in `recordFailure`.
  6. **`internal/plugins/service.go`:**
     - In `Register`: pre-read `s.st.GetPluginByName(ctx, req.Name)` and log `plugins: registered %s v%s (%d capabilities, %d hooks)` only on first registration, `offline → online` transition, or manifest change (D4).
     - In `Delete`: log `plugins: deleted %s`.
     - In `ProxyAction`: log `plugins: action %s/%s -> HTTP %d` on completion and `plugins: action %s/%s failed: %s` on error (redacting `bmc_password` via `redactSecrets`).

---

### Track B — Node-to-Server Clustering Log Ingest *(1 New `nodeFacing` Route + `k8s-agent.sh`)*

- **Track B0 — Route & Doc Freeze (Serial):**
  - `test/e2e/audit_routes_test.go`: bump `serverRoutes` `52 → 53` and add `"POST /api/v1/nodes/{}/logs": true` to `nodeFacing`.
  - `docs/DESIGN_SPEC.md §7`, `docs/KUBERNETES.md`, `docs/CUSTOM_IMAGES.md`: document `POST /api/v1/nodes/{mac}/logs?source=<source>`, `FF_K8S_JOIN_WAIT_SEC`, and `FF_NODE_LOG_STREAM=1`.
- **Track B1 — Backend Ingest Handler (`internal/api/`):**
  - Owned files: `internal/api/node_logs.go` (new), `internal/api/node_logs_test.go` (new), `internal/api/node_handlers.go` (prune rate-limiter/cache on delete), `internal/api/server.go` (route registration + rate-limiter field).
  - Deliverables:
    - Implement `handleNodeLogs` following D6 exactly (`400` invalid MAC/source, `404` unknown MAC before rate-limiter insert, `429` burst=20 refill=1/s, `413` on `*http.MaxBytesError` > 16 KiB, `400` on other read errors, control-char strip, `512` B/line cap, `200` lines/req cap, `log.Printf("node[%s] %s: %s", mac, source, line)`, `204 No Content`).
    - Unit tests in `node_logs_test.go` covering every status code (`204`, `400`, `404`, `413`, `429`), sanitization, line/count truncation, and delete cleanup.
- **Track B2 — `k8s-agent.sh` Join Watch & Log Shipping (`discovery/`):**
  - Owned files: `discovery/k8s-agent.sh`, `discovery/agents_test.go`.
  - Deliverables:
    - Implement D7: PID-guarded `fastfarm-ready` launch, `ship_log_line` / `ship_log_file_tail` (`curl` primary, BusyBox `wget` fallback `<= 4096` B), CP milestones + `60s` progress tail + crash/300 s failure tail + `degraded` Helm job log tail (`k8s-addon`), worker join-watch loop (`k3s_pid` + `127.0.0.1:10248/healthz` + `FF_K8S_JOIN_WAIT_SEC` default `300`, shipping `k3s-agent.log` on crash, at `60s`, and on timeout), and optional `FF_NODE_LOG_STREAM=1` live tailer.
    - Keep **zero single quotes (`'`)** and clean `shellcheck -s sh`.
    - Add unit tests in `discovery/agents_test.go`: CP early-exit ships `k3s-server` tail; worker early-exit ships `k3s-agent` tail and exits `1`; worker timeout ships `k3s-agent` tail and exits `0`; worker join ships joined milestone; `degraded` addon ships `k8s-addon` job logs; `404` from older server is ignored cleanly; `TestK8sAgentNoSingleQuotes` stays green.

---

### Track C — `/logs` UI Prefix Filter Chips *(Optional, Client-Only)*

- **Owned files**:
  - `web/src/pages/LogsPage.tsx`
  - `test/ui/smoke.spec.ts`
  - `docs/UI_LAYOUT.md` (§2.2 / `/logs` description)
- **Deliverables**:
  - Raise `MAX_BUFFERED` from `2000` to `5000` (matching `logsMaxLimit` and `FF_LOG_RING_LINES` max).
  - Add client-side source filter chips (`All`, `boot`, `tftp`, `build`, `cluster`, `node`, `gitsync`, `dhcp`, `plugins`, `api`) layered with the existing substring filter.
  - Strip optional leading Go timestamp `/^\d{4}\/\d{2}\/\d{2} \d{2}:\d{2}:\d{2} /` before matching:
    - `build` → starts with `build `, `builder:`, or `default-image:`
    - `node` → starts with `node[`
    - all other chips (`boot`, `tftp`, `cluster`, `gitsync`, `dhcp`, `plugins`, `api`) → starts with `<chip>:`
  - Add a Playwright smoke test in `test/ui/smoke.spec.ts` verifying chip filtering on `/logs` against timestamped lines.

---

### Track D — Follow-Up in `svyourmom/fastfarm-images` *(Post-Merge Sync)*

- Re-embed updated `discovery/k8s-agent.sh` into `x86_64/{k8s,k8s-nvidia,k8s-rocm}/Containerfile`.
- Push to `svyourmom/fastfarm-images` `main`, then in FastFarm UI run **Sync All → Rebuild** on `#k8s` images.

---

## 4. Test & Audit Blast Radius

| Existing Test / Audit File | Impact | Required Invariant |
| :--- | :--- | :--- |
| `internal/builder/builder_test.go` (`TestBuildTeesFailureToServerLog`) | Direct | Must preserve `"build img1: $ skopeo copy"` and `"build img1:   Error: unauthorized"` (`build <img.ID>:` prefix). |
| `internal/builder/default_image_test.go` (`TestEnsureDefaultTeesOutputToServerLog`) | Direct | Must preserve `"default-image: $ buildah bud"` and `"default-image:   STEP ..."` prefix. |
| `internal/builder/fakes_test.go` (`fakeRunner`) | Direct | Must keep `CommandRunner` (`Run`, `Output`) unchanged; `StreamingCommandRunner` is an optional type-asserted interface. |
| `internal/api/logs_test.go` (`TestLogsLimitCapped`, `TestLogsEvictedCount`) | Direct | Must keep `logring.Capacity == 2000` and `logring.New()` unchanged. |
| `cmd/fastfarm/fastfarm_test.go` (`TestBanner*`) | Guarded | Startup banners stay untouched; add new `FF_LOG_*` config tests here. |
| `internal/dhcp/dnsmasq_test.go` (`TestProcessSpawnerForwardsLogs`) | Unaffected | Prefixing happens in `cmd/fastfarm/main.go`, leaving `internal/dhcp` unchanged. |
| `discovery/agents_test.go` (`TestK8sAgentNoSingleQuotes`, worker dry-run tests) | Direct | Zero `'` chars enforced; worker dry-run tests set `FF_K8S_DRY_RUN=1` and bypass the live join watch; `newClusterTestServer` `404` on `/logs` verifies old-server fallback. |
| `test/e2e/audit_routes_test.go` | **Track B only** | Bump `serverRoutes` `52 → 53` and add `"POST /api/v1/nodes/{}/logs": true` to `nodeFacing`. |
| `test/e2e/audit_contracts_test.go` | Zero changes | No DTO fields added or modified. |
| `test/e2e/audit_ddl_test.go` | Zero changes | No migrations or `001_init.sql` edits. |

---

## 5. End-to-End Verification Gates

1. **Fast automated gate (`ci.yml` + local):**
   - `gofmt -l .` (empty)
   - `go vet ./...`
   - `sh packaging/check-discovery-drift.sh`
   - `sh -n discovery/k8s-agent.sh` and `shellcheck -s sh discovery/k8s-agent.sh`
   - `go test -race -count=1 ./...` (all packages including `audit_ddl_test.go`, `audit_contracts_test.go`, `audit_routes_test.go`, `TestDefaultImageReadyScriptSync`, `TestK8sAgentNoSingleQuotes`, `logs_test.go`, and new Track A/B tests)
   - If Track C is included: `cd web && npm run typecheck && VITE_USE_MOCKS=false npm run build` + verify zero mock strings in `web/dist/assets/`
2. **Heavy E2E gate (`e2e-heavy.yml` on branch `e2e/unified-container-logging`):**
   - All 7 jobs green (`bundles` `x86_64` + `arm64`, `qemu-pxe` `x86_64-uefi` + `x86_64-bios` + `arm64-uefi`, `dhcp-netns`, and `ui-playwright`).
3. **Live 5-VM Proxmox smoke gate:**
   - Run `./retest.sh` with `FF_LOG_BUILD_OUTPUT=always` (and once with default `failure`):
     - Connect `fastfarm-images`, click **Sync All**, and verify `gitsync:` lines appear in `docker logs fastfarm` and `/logs`.
     - Trigger a custom image build (`k8s-x86_64`) and verify live `build <id>:` lines stream while building (and full output appears on intentional failure under default mode).
     - Create a cluster, assign CP + workers, reboot nodes, and verify `cluster:` lifecycle/readiness lines and `node[<mac>] k8s-agent:` / `k3s-agent:` / `k3s-server:` lines appear in both `docker logs fastfarm` and `/logs` (including inducing a worker join failure to confirm `k3s-agent.log` tail ships automatically).

---

## 6. Risks & Mitigations

| Risk | Mitigation |
| :--- | :--- |
| Verbose `buildah`/`skopeo` output evicts boot/cluster history from the log ring | Default `FF_LOG_BUILD_OUTPUT=failure` keeps successful build output out of the ring unless opted in (`always`); `FF_LOG_RING_LINES` raises capacity up to `5000` matching `logsMaxLimit` and `LogsPage.tsx` `MAX_BUFFERED` (D2, D3). |
| `buildah` grandchild holds pipe FD open after `ctx` cancel, or emits `> 64 KiB` / `\r` lines | `ExecRunner.OutputStream` uses `cmd.WaitDelay = 5 * time.Second` and `bufio.Reader` draining unconditionally to EOF with a 4 KiB per-line cap (D3). |
| 30-second node/plugin polling spams container logs | Explicit prior-state reads and mutex-guarded caches deduplicate `cluster-config`, `204` empty manifests, `addon/status`, `k8s_ready`, and plugin registration heartbeats (D4). |
| `systemd` `Restart=on-failure` on Ubuntu GPU images spawns duplicate `fastfarm-ready` daemons | PID-file guard (`/run/fastfarm/ready.pid`) in `k8s-agent.sh` before starting `fastfarm-ready`, and worker join timeout exits `0` cleanly (D7). |
| Chatty or spoofed node floods FastFarm's log ring | Require registered MAC (`GetNodeByMAC` before rate-limiter insert), cap at `16 KiB` (`413`), `200` lines / `512 B` per line, strip control chars, and enforce per-MAC token bucket (`429`) (D6). |
| Accidental secret leakage in container logs | Never log `ClusterAssignmentDTO.Token` or `4xx` bodies; redact `bmc_password` via `redactSecrets` in `plugins/service.go`. |
| Single quotes or BusyBox `wget` limits break `Containerfile` embedding | Zero `'` characters enforced by `TestK8sAgentNoSingleQuotes` + `shellcheck -s sh`; `curl --data-binary` primary with bounded `<= 4096 B` BusyBox `wget` fallback (D7). |
