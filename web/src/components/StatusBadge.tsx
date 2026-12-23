/**
 * StatusBadge — the single source of truth for status colors
 * (docs/UI_LAYOUT.md §3 token table; exact hexes rendered inline).
 */

import type { BuildStatus, NodeStatus, ServiceState } from '../api/types';

/** §3 node status hexes. */
export const NODE_COLORS: Record<NodeStatus, string> = {
  discovering: '#2563EB', // blue-600
  booting: '#D97706', // amber-600
  online: '#16A34A', // green-600
  offline: '#6B7280', // gray-500
  disabled: '#475569', // slate-600
  warning: '#DC2626', // red-600 (v2 diagnostics boot)
};

const BUILD_COLORS: Record<BuildStatus, string> = {
  pending: '#6B7280',
  building: '#2563EB',
  ready: '#16A34A',
  failed: '#DC2626',
};

const SERVICE_COLORS: Record<ServiceState, string> = {
  listening: '#16A34A',
  reachable: '#16A34A',
  conflict: '#DC2626',
  stopped: '#6B7280',
};

function Dot({ color, pulse }: { color: string; pulse?: boolean }) {
  return (
    <span
      className={`inline-block size-2 shrink-0 rounded-full ${pulse ? 'ff-pulse' : ''}`}
      style={{ backgroundColor: color }}
      aria-hidden
    />
  );
}

const shell =
  'inline-flex items-center gap-1.5 rounded-full border px-2 py-0.5 text-xs font-medium whitespace-nowrap';

export function NodeStatusBadge({ status }: { status: NodeStatus }) {
  const color = NODE_COLORS[status];
  return (
    <span
      className={shell}
      style={{ color, borderColor: `${color}55`, backgroundColor: `${color}1a` }}
    >
      <Dot color={color} pulse={status === 'booting' || status === 'discovering'} />
      {status}
    </span>
  );
}

export function BuildStatusBadge({ status, label }: { status: BuildStatus; label?: string }) {
  const color = BUILD_COLORS[status];
  return (
    <span
      className={shell}
      style={{ color, borderColor: `${color}55`, backgroundColor: `${color}1a` }}
    >
      {status === 'building' ? (
        <span
          className="inline-block size-2.5 shrink-0 animate-spin rounded-full border-[1.5px] border-transparent"
          style={{ borderTopColor: color, borderRightColor: color }}
          aria-hidden
        />
      ) : (
        <Dot color={color} />
      )}
      {label ?? status}
    </span>
  );
}

/** Queued is an in-memory FIFO state, not a fifth persisted build status. */
export function BuildQueuedBadge() {
  const color = '#D97706'; // amber-600
  return (
    <span
      className={shell}
      style={{ color, borderColor: `${color}55`, backgroundColor: `${color}1a` }}
      title="Waiting behind the active build in the single-worker FIFO queue"
    >
      <Dot color={color} />
      queued
    </span>
  );
}

export function ServiceStatusBadge({ state, label }: { state: ServiceState; label: string }) {
  const color = SERVICE_COLORS[state];
  return (
    <span
      className={shell}
      style={{ color, borderColor: `${color}55`, backgroundColor: `${color}1a` }}
    >
      <Dot color={color} pulse={state === 'conflict'} />
      {label}
    </span>
  );
}