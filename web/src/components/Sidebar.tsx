/**
 * Sidebar — primary navigation (docs/UI_LAYOUT.md §2).
 *
 * Fixed 220px column on ≥md; hamburger overlay drawer on smaller screens.
 * Polls GET /api/v1/nodes every 30s for the Online/total node badge.
 * Footer shows the live SSE stream status (docs/UI_LAYOUT.md §2.2).
 */

import { useState } from 'react';
import { NavLink } from 'react-router-dom';
import { listNodes } from '../api/client';
import { useEventStream } from '../api/events';
import { useQuery } from '../hooks/useQuery';
import { IconCpu, IconGit, IconLayers, IconMenu, IconNetwork, IconServer, IconTerminal, IconX } from './Icons';
import pkg from '../../package.json';

interface NavItem {
  to: string;
  label: string;
  icon: typeof IconServer;
  end?: boolean;
  wip?: boolean;
}

const NAV: NavItem[] = [
  { to: '/', label: 'Dashboard', icon: IconServer, end: true },
  { to: '/images', label: 'Images', icon: IconLayers },
  { to: '/inventory', label: 'Inventory', icon: IconCpu },
  { to: '/pxe', label: 'PXE Boot', icon: IconNetwork },
  { to: '/clustering', label: 'Clustering', icon: IconGit, wip: true },
  { to: '/logs', label: 'Logs', icon: IconTerminal },
];

function NavItems({ onNavigate }: { onNavigate?: () => void }) {
  const { data } = useQuery(listNodes, [], { pollMs: 30_000 });
  const nodes = data?.nodes ?? [];
  const online = nodes.filter((n) => n.status === 'online').length;

  return (
    <nav className="flex flex-1 flex-col gap-1 p-3">
      {NAV.map(({ to, label, icon: Icon, end, wip }) => (
        <NavLink
          key={to}
          to={to}
          end={end}
          onClick={onNavigate}
          className={({ isActive }) =>
            `flex items-center gap-2.5 rounded-lg px-3 py-2 text-sm font-medium transition-colors ${
              isActive
                ? 'bg-cyan-500/10 text-cyan-300 ring-1 ring-cyan-500/30'
                : 'text-slate-400 hover:bg-slate-800/70 hover:text-slate-200'
            }`
          }
        >
          <Icon className="shrink-0" />
          <span className="flex-1">{label}</span>
          {wip && (
            <span className="rounded bg-slate-800 px-1.5 py-0.5 text-[9px] font-semibold tracking-wide text-slate-500 uppercase">
              WIP
            </span>
          )}
          {to === '/' && nodes.length > 0 && (
            <span className="rounded-full bg-slate-800 px-1.5 py-0.5 font-mono text-[10px] text-slate-400">
              {online}/{nodes.length}
            </span>
          )}
        </NavLink>
      ))}
    </nav>
  );
}

function Brand() {
  return (
    <div className="flex h-14 items-center gap-2.5 border-b border-slate-800 px-4">
      <span className="flex size-7 items-center justify-center rounded-lg bg-green-600/15 text-green-400 ring-1 ring-green-600/40">
        <IconServer />
      </span>
      <div className="leading-tight">
        <div className="text-sm font-bold tracking-tight text-slate-100">FastFarm</div>
        <div className="text-[10px] text-slate-500">PXE · Images · Inventory</div>
      </div>
    </div>
  );
}

/** Footer indicator (§2.2): live SSE stream status + app version. */
function StreamFooter() {
  const { status } = useEventStream();
  const live = status === 'open';
  return (
    <div className="flex items-center gap-1.5 border-t border-slate-800 p-3 text-[10px] text-slate-600">
      <span
        aria-hidden
        className={`size-1.5 shrink-0 rounded-full ${live ? 'bg-green-500' : 'animate-pulse bg-amber-400'}`}
      />
      <span className={live ? undefined : 'text-amber-400/90'}>
        {status === 'open'
          ? 'SSE: Live'
          : status === 'reconnecting'
            ? 'SSE: Reconnecting…'
            : 'SSE: Connecting…'}
      </span>
      <span className="ml-auto font-mono">v{pkg.version}</span>
    </div>
  );
}

export function Sidebar() {
  const [open, setOpen] = useState(false);

  return (
    <>
      {/* Desktop column */}
      <aside className="hidden w-[220px] shrink-0 flex-col border-r border-slate-800 bg-slate-950 md:flex">
        <Brand />
        <NavItems />
        <StreamFooter />
      </aside>

      {/* Mobile hamburger */}
      <button
        type="button"
        onClick={() => setOpen(true)}
        aria-label="Open navigation"
        className="fixed bottom-4 left-4 z-40 flex size-11 items-center justify-center rounded-full border border-slate-700 bg-slate-900 text-slate-200 shadow-xl md:hidden"
      >
        <IconMenu />
      </button>

      {/* Mobile overlay drawer */}
      {open && (
        <div className="fixed inset-0 z-50 md:hidden" role="dialog" aria-modal="true">
          <div className="absolute inset-0 bg-black/60" onClick={() => setOpen(false)} />
          <aside className="absolute inset-y-0 left-0 flex w-64 flex-col border-r border-slate-800 bg-slate-950 shadow-2xl">
            <div className="flex items-center justify-between pr-2">
              <Brand />
              <button
                type="button"
                onClick={() => setOpen(false)}
                aria-label="Close navigation"
                className="rounded p-2 text-slate-400 hover:text-slate-200"
              >
                <IconX />
              </button>
            </div>
            <NavItems onNavigate={() => setOpen(false)} />
            <StreamFooter />
          </aside>
        </div>
      )}
    </>
  );
}