# FastFarm Web UI (`web/`)

Track 1F of [docs/WORK_PLAN.md](../docs/WORK_PLAN.md): the embedded SPA served by
the Go binary (`web/embed.go` → `//go:embed all:dist`) and specified in
[docs/UI_LAYOUT.md](../docs/UI_LAYOUT.md).

**Stack**: Vite + React 19 + TypeScript + Tailwind CSS v4 (`@tailwindcss/vite`)
+ react-router-dom. No login, no external runtime services.

## Scripts

| Command             | What it does                                                        |
| ------------------- | ------------------------------------------------------------------- |
| `npm run dev`       | Vite dev server on :5173 (proxies `/api`, `/boot`, `/assets` → :8080) |
| `npm run build`     | Production build into `dist/` (overwrites the committed placeholder) |
| `npm run typecheck` | `tsc --noEmit` (strict)                                              |
| `npm run preview`   | Serve the built `dist/` locally                                      |

`make ui-build` (repo root) runs `npm ci && npm run build` for the Docker/Go build.

## Mock fixture mode (Wave 1)

`internal/api` does not exist yet (Wave 2C), so the SPA runs against
`src/api/mocks.ts` by default: an in-memory store with fixtures exercising
every UI state (all 5 node statuses, all 4 build statuses, live SSE-simulated
event feed, selection preview with changed/unchanged rows). Mutations
(PATCH/POST/DELETE) mutate the in-memory store for the session.

- Mock mode is ON when `VITE_USE_MOCKS` is unset or `"true"`.
- Real-backend mode: set `VITE_USE_MOCKS=false` (see `.env.example`) and run
  against the Go server on :8080 (dev proxy handles it).
- Extra mock scenario: append `?ff_mock=conflict` to the URL to render the
  UDP/69 port-conflict state (red pulsing badge on the health bar, amber
  warning box on the PXE page).

## API contract

`src/api/types.ts` mirrors `internal/core/dto.go` + `types.go` field-for-field
(frozen Wave 0 contract). `src/api/client.ts` is the typed fetch wrapper for
all `/api/v1/*` endpoints plus `/boot/{mac}.ipxe` and `/assets/{id}/{file}`
URL builders. `src/api/events.ts` provides the SSE stream (auto-reconnect with
backoff; timer-simulated feed in mock mode) as a singleton store consumed via
`useEventStream()`.
