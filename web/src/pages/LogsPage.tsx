/**
 * Logs (/logs) — live tail of the server log ring (docs/PLANS/logs-page.md
 * Track D; docs/UI_LAYOUT.md §2.2 nav slot 6).
 *
 * Polls GET /api/v1/logs?after=<seq>&limit=500 every 2s with a seq cursor
 * (gapless continuation), accumulates into a client buffer capped at the
 * ring capacity, and renders a monospace console with pause/resume,
 * case-insensitive substring filter, source chips, auto-scroll
 * (+ jump-to-latest when scrolled up), the ring-eviction notice, and
 * copy/download of the visible lines.
 */

import { useEffect, useRef, useState } from 'react';
import { listLogs } from '../api/client';
import type { LogLine, LogsResponse } from '../api/types';
import { useQuery } from '../hooks/useQuery';
import { clockTime } from '../lib/format';
import { CopyButton } from '../components/CopyButton';
import { IconPause, IconPlay } from '../components/Icons';

const POLL_MS = 2000;
/** GET /api/v1/logs page size per poll; the server caps limit at 5000. */
const PAGE_LIMIT = 500;
/** Matches the maximum configurable server ring and API page limit. */
const MAX_BUFFERED = 5000;

const SOURCE_FILTERS = ['all', 'boot', 'tftp', 'build', 'cluster', 'node', 'gitsync', 'dhcp', 'plugins', 'api'] as const;
type SourceFilter = (typeof SOURCE_FILTERS)[number];

const GO_TIMESTAMP = /^\d{4}\/\d{2}\/\d{2} \d{2}:\d{2}:\d{2} /;

function matchesSource(message: string, source: SourceFilter): boolean {
  if (source === 'all') return true;
  if (source === 'build') {
    return message.startsWith('build ') || message.startsWith('builder:') || message.startsWith('default-image:');
  }
  if (source === 'node') return message.startsWith('node[');
  return message.startsWith(`${source}:`);
}

const card = 'rounded-xl border border-slate-800 bg-slate-900/50';
const cardHeader =
  'border-b border-slate-800 px-4 py-2.5 text-xs font-semibold tracking-wide text-slate-300 uppercase';
const toolBtn =
  'inline-flex items-center gap-1.5 rounded-lg border border-slate-700 px-2.5 py-1.5 text-xs text-slate-300 hover:bg-slate-800';

export function LogsPage() {
  const [lines, setLines] = useState<LogLine[]>([]);
  const [evicted, setEvicted] = useState(0);
  const [paused, setPaused] = useState(false);
  const [filter, setFilter] = useState('');
  const [sourceFilter, setSourceFilter] = useState<SourceFilter>('all');
  const [atBottom, setAtBottom] = useState(true);
  const [unread, setUnread] = useState(0);

  // Poll-tail cursor (last seen Seq), pause flag and scroll state live in
  // refs so the poll callback and the scroll effect always read fresh values.
  const cursorRef = useRef(0);
  const pausedRef = useRef(false);
  const atBottomRef = useRef(true);
  const prevCountRef = useRef(0);
  const scrollRef = useRef<HTMLDivElement | null>(null);

  const { error, loading } = useQuery(
    async (): Promise<LogsResponse | null> => {
      // Paused: skip the fetch entirely (the pollMs change below also stops
      // the interval; resuming re-runs the effect for an immediate catch-up).
      if (pausedRef.current) return null;
      const res = await listLogs(cursorRef.current, PAGE_LIMIT);
      cursorRef.current = res.next_seq;
      setEvicted(res.evicted);
      if (res.lines.length > 0) {
        setLines((prev) => {
          // Dedupe by seq: StrictMode double-invokes mount effects in dev,
          // so the same first window could otherwise be appended twice.
          const seen = new Set(prev.map((l) => l.seq));
          const fresh = res.lines.filter((l) => !seen.has(l.seq));
          if (fresh.length === 0) return prev;
          const next = [...prev, ...fresh];
          return next.length > MAX_BUFFERED ? next.slice(next.length - MAX_BUFFERED) : next;
        });
      }
      return res;
    },
    [],
    { pollMs: paused ? 0 : POLL_MS },
  );

  const onScroll = () => {
    const el = scrollRef.current;
    if (!el) return;
    const bottom = el.scrollHeight - el.scrollTop - el.clientHeight < 48;
    atBottomRef.current = bottom;
    setAtBottom(bottom);
    if (bottom) setUnread(0);
  };

  // Auto-scroll: stick to the bottom when new lines arrive and the user is
  // already there; otherwise count them as unread for the jump button.
  useEffect(() => {
    const el = scrollRef.current;
    if (!el) return;
    const delta = lines.length - prevCountRef.current;
    prevCountRef.current = lines.length;
    if (delta > 0 && !atBottomRef.current) {
      setUnread((u) => u + delta);
    } else if (atBottomRef.current) {
      el.scrollTop = el.scrollHeight;
    }
  }, [lines]);

  const jumpToLatest = () => {
    const el = scrollRef.current;
    if (el) el.scrollTop = el.scrollHeight;
    atBottomRef.current = true;
    setAtBottom(true);
    setUnread(0);
  };

  const togglePause = () => {
    const next = !pausedRef.current;
    pausedRef.current = next;
    setPaused(next);
  };

  const q = filter.trim().toLowerCase();
  const visible = lines.filter((l) => {
    // Go's stdlib logger includes a timestamp in the ring text. Match both
    // source and substring filters against the message without that prefix,
    // while retaining the original text for display and export.
    const message = l.text.replace(GO_TIMESTAMP, '');
    return matchesSource(message, sourceFilter) && (q === '' || message.toLowerCase().includes(q));
  });
  const exportText = visible.map((l) => `${clockTime(l.time)}  ${l.text}`).join('\n');

  const download = () => {
    const blob = new Blob([`${exportText}\n`], { type: 'text/plain;charset=utf-8' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = `fastfarm-logs-${new Date().toISOString().slice(0, 19).replace(/:/g, '-')}.log`;
    document.body.appendChild(a);
    a.click();
    a.remove();
    URL.revokeObjectURL(url);
  };

  return (
    <div className="flex h-full min-h-0 flex-col gap-3">
      {/* Title + toolbar */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-lg font-bold text-slate-100">Server Logs</h1>
          <p className="text-xs text-slate-500">
            Live tail of the in-memory log ring — up to {MAX_BUFFERED.toLocaleString()} buffered lines, cleared on restart.
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <input
            className="w-56 rounded-lg border border-slate-700 bg-slate-950 px-2.5 py-1.5 text-sm text-slate-200 placeholder:text-slate-600 focus:border-cyan-500 focus:outline-none"
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
            placeholder="Filter lines…"
            aria-label="Filter log lines"
          />
          <button type="button" onClick={togglePause} className={toolBtn} title={paused ? 'Resume auto-tail' : 'Pause auto-tail'}>
            {paused ? <IconPlay /> : <IconPause />}
            {paused ? 'Resume' : 'Pause'}
          </button>
          <CopyButton text={exportText} title="Copy visible lines" />
          <button
            type="button"
            onClick={download}
            disabled={visible.length === 0}
            className={`${toolBtn} disabled:cursor-not-allowed disabled:opacity-40`}
            title="Download the visible lines as a .log file"
          >
            Download .log
          </button>
        </div>
      </div>

      <div className="flex flex-wrap gap-1.5" aria-label="Log source filters">
        {SOURCE_FILTERS.map((source) => {
          const active = sourceFilter === source;
          return (
            <button
              key={source}
              type="button"
              aria-pressed={active}
              onClick={() => setSourceFilter(source)}
              className={`${toolBtn} ${active ? 'border-cyan-500 bg-cyan-500/10 text-cyan-200' : ''}`}
            >
              {source === 'all' ? 'All' : source}
            </button>
          );
        })}
      </div>

      {/* Poll failure banner */}
      {error && (
        <div className="rounded-lg border border-red-500/50 bg-red-500/10 px-3 py-2 text-xs text-red-300">
          Log tail failed: {error} {paused ? '(paused — resume to retry)' : '(retrying every 2s)'}
        </div>
      )}

      {/* Ring eviction notice */}
      {evicted > 0 && (
        <div className="rounded-lg border border-amber-500/40 bg-amber-500/10 px-3 py-1.5 text-xs text-amber-300">
          Showing newest {lines.length.toLocaleString()} — {evicted.toLocaleString()} older lines evicted from the
          ring since startup.
        </div>
      )}

      {/* Console */}
      <section className={`${card} relative flex min-h-[260px] flex-1 flex-col`}>
        <header className={`${cardHeader} flex items-center justify-between`}>
          <span>
            Log Ring — {visible.length.toLocaleString()} of {lines.length.toLocaleString()} lines
          </span>
          <span className={paused ? 'text-amber-400' : 'text-green-400'}>
            {paused ? 'Paused' : `Tailing · ${POLL_MS / 1000}s`}
          </span>
        </header>
        <div
          ref={scrollRef}
          onScroll={onScroll}
          className="min-h-0 flex-1 overflow-y-auto bg-slate-950/70 px-3 py-2 font-mono text-xs leading-5"
        >
          {loading && lines.length === 0 ? (
            <div className="p-6 text-center text-slate-500">Connecting to the log ring…</div>
          ) : visible.length === 0 ? (
            <div className="p-6 text-center text-slate-500">
              {lines.length === 0 ? 'No log lines captured yet.' : 'No lines match the current filter.'}
            </div>
          ) : (
            visible.map((l) => (
              <div key={l.seq} className="flex gap-2.5 whitespace-pre-wrap break-all hover:bg-slate-800/40">
                <span className="shrink-0 text-slate-600 select-none">{clockTime(l.time)}</span>
                <span className="text-slate-300">{l.text}</span>
              </div>
            ))
          )}
        </div>
        {!atBottom && lines.length > 0 && (
          <button
            type="button"
            onClick={jumpToLatest}
            className="absolute right-3 bottom-3 rounded-full border border-slate-600 bg-slate-800 px-3 py-1.5 text-xs text-slate-200 shadow-lg hover:bg-slate-700"
          >
            {unread > 0 ? `↓ ${unread} new line${unread === 1 ? '' : 's'}` : '↓ Jump to latest'}
          </button>
        )}
      </section>
    </div>
  );
}