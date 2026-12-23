/**
 * PreviewSelection — "Preview Selection" drawer on /images (UI_LAYOUT §4.2).
 *
 * GET /api/v1/selection/preview: every discovered node's Current vs Next
 * reboot image; rows where they differ (Changed=true) are highlighted amber
 * so operators can verify impact before rebooting nodes.
 */

import { selectionPreview } from '../api/client';
import { useQuery } from '../hooks/useQuery';
import { TagPill } from './TagPill';
import { IconX } from './Icons';
import { BuildQueuedBadge, BuildStatusBadge } from './StatusBadge';

export function PreviewSelectionDrawer({ onClose }: { onClose: () => void }) {
  const { data, loading, error } = useQuery(selectionPreview, [], { pollMs: 15_000 });
  const rows = data?.rows ?? [];
  const changed = rows.filter((r) => r.changed).length;

  return (
    <div className="fixed inset-0 z-50 flex justify-end bg-black/60" onClick={onClose}>
      <aside
        className="flex h-full w-full max-w-3xl flex-col border-l border-slate-700 bg-slate-900 shadow-2xl"
        onClick={(e) => e.stopPropagation()}
        role="dialog"
        aria-modal="true"
        aria-label="Tag selection preview"
      >
        <header className="flex items-center gap-3 border-b border-slate-800 px-4 py-3">
          <div>
            <h2 className="text-sm font-semibold text-slate-100">Tag Selection Preview</h2>
            <p className="text-[11px] text-slate-500">
              {loading
                ? 'Evaluating…'
                : `${rows.length} nodes · ${changed} will change image on next reboot${
                    data ? ` · generated ${new Date(data.generated_at).toLocaleTimeString()}` : ''
                  }`}
            </p>
          </div>
          <button
            type="button"
            onClick={onClose}
            aria-label="Close preview"
            className="ml-auto rounded p-1.5 text-slate-400 hover:bg-slate-800 hover:text-slate-200"
          >
            <IconX />
          </button>
        </header>

        <div className="min-h-0 flex-1 overflow-auto">
          {error ? (
            <p className="p-4 text-sm text-red-400">{error}</p>
          ) : loading && rows.length === 0 ? (
            <p className="p-4 text-sm text-slate-500">Loading preview…</p>
          ) : (
            <table className="w-full text-left text-sm">
              <thead className="sticky top-0 bg-slate-900">
                <tr className="border-b border-slate-800 text-[11px] tracking-wide text-slate-500 uppercase">
                  <th className="px-4 py-2 font-medium">Node</th>
                  <th className="px-4 py-2 font-medium">Node #tags</th>
                  <th className="px-4 py-2 font-medium">Current Booted</th>
                  <th className="px-4 py-2 font-medium">Next Reboot</th>
                  <th className="px-4 py-2 font-medium">Score &amp; Reason</th>
                </tr>
              </thead>
              <tbody>
                {rows.map((r) => (
                  <tr
                    key={r.node_id}
                    className={`border-b border-slate-800/60 last:border-0 ${
                      r.changed ? 'bg-amber-500/10 hover:bg-amber-500/15' : 'hover:bg-slate-800/30'
                    }`}
                    title={r.changed ? 'Image changes on next reboot' : undefined}
                  >
                    <td className="px-4 py-2.5">
                      <div className="font-medium text-slate-200">{r.hostname ?? r.node_id}</div>
                      <div className="font-mono text-[10px] text-slate-500">{r.mac}</div>
                    </td>
                    <td className="px-4 py-2.5">
                      <span className="inline-flex flex-wrap gap-1">
                        {r.node_tags.length === 0 ? (
                          <span className="text-xs text-slate-500">—</span>
                        ) : (
                          r.node_tags.map((t) => <TagPill key={t} tag={t} />)
                        )}
                      </span>
                    </td>
                    <td className="px-4 py-2.5 text-xs text-slate-400">{r.current_image ?? '—'}</td>
                    <td className="px-4 py-2.5 text-xs">
                      <div className="flex flex-wrap items-center gap-1.5">
                        <span className={r.changed ? 'font-medium text-amber-300' : 'text-slate-300'}>
                          {r.next_image ?? '—'}
                          {r.changed && ' ↦'}
                        </span>
                        {r.next_image_status && r.next_image_status !== 'ready' && (
                          <BuildStatusBadge
                            status={r.next_image_status}
                            label={r.next_image_status === 'pending' ? 'pending — builds on demand' : undefined}
                          />
                        )}
                        {r.next_image_queued && <BuildQueuedBadge />}
                      </div>
                    </td>
                    <td className="px-4 py-2.5">
                      <div className="font-mono text-xs text-slate-300">{r.reason}</div>
                      {r.changed && (
                        <div className="mt-0.5 text-[10px] font-semibold tracking-wide text-amber-400 uppercase">
                          changes on reboot
                        </div>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </div>

        <footer className="border-t border-slate-800 px-4 py-2.5 text-[11px] text-slate-500">
          Amber rows indicate the next PXE boot will use a different image than the node last
          booted. Scoring: required-tag match → tag overlap → priority → default fallback.
        </footer>
      </aside>
    </div>
  );
}