/**
 * StatusBadge — the single source of truth for status colors
 * (docs/UI_LAYOUT.md §3 token table; backed by University Workbench CSS tokens).
 */

import type { BuildStatus, NodeStatus, ServiceState } from '../api/types';

/** §3 node status colors (theme-aware CSS custom properties). */
export const NODE_COLORS: Record<NodeStatus, string> = {
  discovering: 'var(--status-info)',
  booting: 'var(--status-provisioning)',
  online: 'var(--status-online)',
  offline: 'var(--status-offline)',
  disabled: 'var(--status-offline)',
  warning: 'var(--status-danger)',
};

const BUILD_COLORS: Record<BuildStatus, string> = {
  pending: 'var(--status-offline)',
  building: 'var(--status-info)',
  ready: 'var(--status-online)',
  failed: 'var(--status-danger)',
};

const SERVICE_COLORS: Record<ServiceState, string> = {
  listening: 'var(--status-online)',
  reachable: 'var(--status-online)',
  conflict: 'var(--status-danger)',
  stopped: 'var(--status-offline)',
};

function badgeStyle(color: string) {
  return {
    color,
    borderColor: `color-mix(in srgb, ${color} 35%, transparent)`,
    backgroundColor: `color-mix(in srgb, ${color} 12%, transparent)`,
  };
}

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
    <span className={shell} style={badgeStyle(color)}>
      <Dot color={color} pulse={status === 'booting' || status === 'discovering'} />
      {status}
    </span>
  );
}

export function BuildStatusBadge({ status, label }: { status: BuildStatus; label?: string }) {
  const color = BUILD_COLORS[status];
  return (
    <span className={shell} style={badgeStyle(color)}>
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
  const color = 'var(--status-provisioning)';
  return (
    <span
      className={shell}
      style={badgeStyle(color)}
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
    <span className={shell} style={badgeStyle(color)}>
      <Dot color={color} pulse={state === 'conflict'} />
      {label}
    </span>
  );
}
