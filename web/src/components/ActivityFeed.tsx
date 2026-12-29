/**
 * ActivityFeed — Live PXE Activity panel (docs/UI_LAYOUT.md §4 dashboard right
 * column / §2 shell). Newest-first, 200-event ring cap, Pause/Resume + Clear.
 *
 * Pause freezes the rendered view; Resume flushes the backlog automatically.
 * Clear hides everything currently in the ring (their ids are remembered so
 * the feed doesn't refill with stale events) without stopping the stream.
 */

import { useEffect, useMemo, useState } from 'react';
import { useEventStream } from '../api/events';
import type { EventDTO, EventType } from '../api/types';
import { clockTime, relTime } from '../lib/format';
import { IconPause, IconPlay } from './Icons';

const TYPE_COLORS: Record<EventType, string> = {
  tftp: 'var(--accent)',
  discovery: 'var(--status-info)',
  checkin: 'var(--color-violet-300)',
  boot: 'var(--status-provisioning)',
  online: 'var(--status-online)',
  offline: 'var(--status-offline)',
  build: 'var(--accent)',
  error: 'var(--status-danger)',
};

/** Cap rendered rows for DOM performance (ring still holds 200). */
const RENDER_CAP = 120;

/** §4.1 level filter buckets. */
type LevelFilter = 'all' | 'pxe' | 'errors';
const FILTERS: Array<{ id: LevelFilter; label: string }> = [
  { id: 'all', label: 'All' },
  { id: 'pxe', label: 'PXE/Boot' },
  { id: 'errors', label: 'Errors' },
];
const PXE_TYPES: ReadonlySet<EventType> = new Set(['tftp', 'discovery', 'checkin', 'boot', 'online', 'offline']);

const STATUS_DOT: Record<string, string> = {
  open: 'var(--status-online)',
  connecting: 'var(--status-provisioning)',
  reconnecting: 'var(--status-danger)',
};

export function ActivityFeed({ compact = false }: { compact?: boolean }) {
  const { events, status } = useEventStream();
  const [paused, setPaused] = useState(false);
  const [snapshot, setSnapshot] = useState<EventDTO[] | null>(null);
  const [cleared, setCleared] = useState<Set<string>>(new Set());
  const [filter, setFilter] = useState<LevelFilter>('all');

  // Resume flushes the backlog automatically.
  useEffect(() => {
    if (!paused) {
      setSnapshot(null);
      setCleared(new Set());
    }
  }, [paused]);

  const visible = useMemo(() => {
    const src = paused && snapshot ? snapshot : events;
    return src
      .filter((e) => !cleared.has(e.id))
      .filter((e) =>
        filter === 'all' ? true : filter === 'errors' ? e.type === 'error' : PXE_TYPES.has(e.type),
      )
      .slice(-RENDER_CAP)
      .reverse(); // newest first
  }, [events, paused, snapshot, cleared, filter]);

  return (
    <section
      className={`flex flex-col rounded-xl border border-slate-800 bg-slate-900/50 ${
        compact ? 'h-72' : 'h-full min-h-0'
      }`}
      aria-label="Live PXE activity feed"
    >
      <header className="flex items-center gap-2 border-b border-slate-800 px-3 py-2">
        <span
          className="inline-block size-2 rounded-full ff-pulse"
          style={{ backgroundColor: STATUS_DOT[status] ?? 'var(--status-offline)' }}
          aria-hidden
        />
        <h2 className="text-xs font-semibold tracking-wide text-slate-300 uppercase">
          Live PXE Activity
        </h2>
        <span className="text-[10px] text-slate-500">{status}</span>
        <span className="ml-auto inline-flex overflow-hidden rounded-md border border-slate-700" role="group" aria-label="Event level filter">
          {FILTERS.map((f) => (
            <button
              key={f.id}
              type="button"
              onClick={() => setFilter(f.id)}
              className={`px-1.5 py-0.5 text-[10px] font-medium transition-colors ${
                filter === f.id ? 'bg-cyan-600/25 text-cyan-300' : 'text-slate-400 hover:bg-slate-800'
              }`}
            >
              {f.label}
            </button>
          ))}
        </span>
        <span className="font-mono text-[10px] text-slate-500">
          {visible.length}/{events.length}
        </span>
        <button
          type="button"
          onClick={() => {
            if (paused) setPaused(false);
            else {
              setSnapshot(visible);
              setPaused(true);
            }
          }}
          className="rounded p-1 text-slate-400 hover:bg-slate-800 hover:text-slate-200"
          title={paused ? 'Resume (flush backlog)' : 'Pause feed'}
        >
          {paused ? <IconPlay /> : <IconPause />}
        </button>
        <button
          type="button"
          onClick={() => setCleared(new Set(events.map((e) => e.id)))}
          className="rounded px-1.5 py-0.5 text-[10px] font-medium text-slate-400 hover:bg-slate-800 hover:text-slate-200"
          title="Clear visible events (stream keeps running)"
        >
          Clear
        </button>
      </header>

      <div className="min-h-0 flex-1 overflow-y-auto p-2">
        {visible.length === 0 ? (
          <p className="p-4 text-center text-xs text-slate-500">
            {paused ? 'Feed paused — no events in view.' : 'Waiting for PXE activity…'}
          </p>
        ) : (
          <ul className="flex flex-col gap-1">
            {visible.map((e) => (
              <li
                key={e.id}
                className="flex items-start gap-2 rounded-md px-2 py-1.5 text-xs hover:bg-slate-800/50"
              >
                <span
                  className="mt-1 inline-block size-1.5 shrink-0 rounded-full"
                  style={{ backgroundColor: TYPE_COLORS[e.type] }}
                  aria-hidden
                />
                <span className="w-14 shrink-0 font-mono text-[10px] text-slate-500" title={e.time}>
                  {clockTime(e.time)}
                </span>
                <span className="w-16 shrink-0 font-mono text-[10px] tracking-wide" style={{ color: TYPE_COLORS[e.type] }}>
                  {e.type}
                </span>
                <span className="min-w-0 flex-1 break-words text-slate-300">{e.message}</span>
                <span className="hidden shrink-0 font-mono text-[10px] text-slate-600 sm:inline">
                  {relTime(e.time)}
                </span>
              </li>
            ))}
          </ul>
        )}
      </div>
    </section>
  );
}