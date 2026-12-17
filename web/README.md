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

## Mock fixture mode (opt-in)

The SPA talks to the real Go backend (`/api/v1/*`; the vite dev proxy
forwards to localhost:8080) unless mock fixture mode is explicitly enabled.
Fixtures live in `src/api/mocks.ts`: an in-memory store exercising every UI
state (all 5 node statuses, all 4 build statuses, live SSE-simulated event
feed, selection preview with changed/unchanged rows). Mutations
(PATCH/POST/DELETE) mutate the in-memory store for the session.

- Mock mode is OFF by default. Enable it for dev with `VITE_USE_MOCKS=true`
  (e.g. in `.env.local`; see `.env.example`).
- Production builds can never ship mock data: with the flag off, vite
  aliases `./mocks` to a throwing stub (`src/api/mocks.stub.ts`), so the
  fixture module is physically absent from the built JS — not just dead code
  behind a runtime flag. CI grep-checks the bundle as a tripwire.
- Extra mock scenario: append `?ff_mock=conflict` to the URL to render the
  UDP/69 port-conflict state (red pulsing badge on the health bar, amber
  warning box on the PXE page).

## API contract

`src/api/types.ts` mirrors `internal/core/dto.go` + `types.go` field-for-field
(frozen Wave 0 contract). `src/api/client.ts` is the typed fetch wrapper for
all `/api/v1/*` endpoints. `src/api/events.ts` provides the SSE stream
(auto-reconnect with backoff; timer-simulated feed in mock mode) as a
singleton store consumed via `useEventStream()`.
