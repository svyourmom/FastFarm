/**
 * PXE Boot (/pxe) — service health, router DHCP settings, bootloaders and
 * live request telemetry (docs/UI_LAYOUT.md §4.4).
 *
 * Counters come from GET /api/v1/pxe/health, incremented client-side by the
 * events seen since page mount (tftp→tftp_requests, boot→ipxe_scripts_served,
 * checkin→checkins, online→ready_callbacks).
 */

import { useRef, type ReactNode } from 'react';
import { pxeHealth } from '../api/client';
import { useEventStream } from '../api/events';
import type { PXECounters } from '../api/types';
import { useQuery } from '../hooks/useQuery';
import { relTime } from '../lib/format';
import { CopyButton } from '../components/CopyButton';
import { IconAlert } from '../components/Icons';
import { ServiceStatusBadge } from '../components/StatusBadge';

const card = 'rounded-xl border border-slate-800 bg-slate-900/50';
const cardHeader = 'border-b border-slate-800 px-4 py-2.5 text-xs font-semibold tracking-wide text-slate-300 uppercase';

function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex items-center gap-2 py-1.5 text-sm">
      <span className="w-44 shrink-0 text-xs text-slate-500">{label}</span>
      <div className="min-w-0 flex-1">{children}</div>
    </div>
  );
}

function Readiness({ value }: { value: string }) {
  const ok = value === 'ready';
  return (
    <span className={`text-xs font-medium ${ok ? 'text-green-400' : value === 'preparing' ? 'text-amber-400' : 'text-red-400'}`}>
      {value === 'ready' ? '● Ready' : value === 'preparing' ? '◌ Preparing…' : '✗ Missing'}
    </span>
  );
}

export function PxePage() {
  const { data: health, loading } = useQuery(pxeHealth, [], { pollMs: 10_000 });
  const { events } = useEventStream();

  // Baseline snapshot taken once (first paint with events available); every
  // event id after that counts as a live increment toward the counters.
  const baseline = useRef<{ ids: Set<string>; counters: PXECounters } | null>(null);
  if (baseline.current === null && health && events.length > 0) {
    baseline.current = { ids: new Set(events.map((e) => e.id)), counters: health.counters };
  }

  const deltas: PXECounters = { tftp_requests: 0, ipxe_scripts_served: 0, checkins: 0, ready_callbacks: 0 };
  if (baseline.current) {
    for (const e of events) {
      if (baseline.current.ids.has(e.id)) continue;
      if (e.type === 'tftp') deltas.tftp_requests++;
      else if (e.type === 'boot') deltas.ipxe_scripts_served++;
      else if (e.type === 'checkin') deltas.checkins++;
      else if (e.type === 'online') deltas.ready_callbacks++;
    }
  }
  const counters = baseline.current
    ? {
        tftp_requests: baseline.current.counters.tftp_requests + deltas.tftp_requests,
        ipxe_scripts_served: baseline.current.counters.ipxe_scripts_served + deltas.ipxe_scripts_served,
        checkins: baseline.current.counters.checkins + deltas.checkins,
        ready_callbacks: baseline.current.counters.ready_callbacks + deltas.ready_callbacks,
      }
    : health?.counters ?? { tftp_requests: 0, ipxe_scripts_served: 0, checkins: 0, ready_callbacks: 0 };

  if (loading && !health) {
    return <div className="p-8 text-center text-sm text-slate-500">Loading PXE health…</div>;
  }
  if (!health) return <div className="p-8 text-center text-sm text-red-400">PXE health unavailable.</div>;

  const conflict = health.tftp.state === 'conflict';

  // The HTTP port comes from the live health payload (health.http.addr, e.g.
  // ":9090" when FF_HTTP_PORT=9090) — never hardcoded. An empty addr means
  // the server is not listening; the label/link then degrade gracefully.
  const httpPort = health.http.addr.includes(':')
    ? health.http.addr.slice(health.http.addr.lastIndexOf(':') + 1)
    : '';
  const httpUrl = httpPort ? `http://${health.ip_address}:${httpPort}` : '';

  return (
    <div className="flex flex-col gap-4">
      <div>
        <h1 className="text-lg font-bold text-slate-100">PXE Boot Server</h1>
        <p className="text-xs text-slate-500">
          TFTP + HTTP boot services, router DHCP settings and request telemetry.
        </p>
      </div>

      {/* Conflict warning box (naming the conflicting listener) */}
      {conflict && (
        <div className="flex items-start gap-3 rounded-xl border border-amber-500/50 bg-amber-500/10 px-4 py-3">
          <span className="mt-0.5 text-amber-400">
            <IconAlert />
          </span>
          <div className="text-sm">
            <div className="font-semibold text-amber-300">UDP/69 port conflict — TFTP cannot bind</div>
            <p className="mt-0.5 text-xs text-amber-200/80">
              {health.tftp.error ?? 'Another process holds UDP/69 on this host.'} Stop the
              conflicting listener (e.g. a stray dnsmasq) or move FastFarm's TFTP port, then
              restart the server. Nodes will not PXE boot until this is resolved.
            </p>
          </div>
        </div>
      )}

      {/* Top two-column grid */}
      <div className="grid gap-4 lg:grid-cols-2">
        {/* Service health */}
        <section className={card}>
          <header className={cardHeader}>Service Health</header>
          <div className="px-4 py-3">
            <Row label="TFTP Server (UDP/69)">
              <ServiceStatusBadge state={health.tftp.state} label={health.tftp.state} />
              <span className="ml-2 font-mono text-xs text-slate-500">{health.tftp.addr}</span>
            </Row>
            <Row label={`HTTP Boot (TCP/${httpPort || '—'})`}>
              <ServiceStatusBadge state={health.http.state} label={health.http.state} />
              {httpUrl && (
                <a
                  className="ml-2 font-mono text-xs text-cyan-400 hover:underline"
                  href={httpUrl}
                  target="_blank"
                  rel="noreferrer"
                >
                  {httpUrl}
                </a>
              )}
            </Row>
            <Row label="Interface">
              <span className="font-mono text-xs text-slate-300">
                {health.interface} ({health.ip_address})
              </span>
              <div className="mt-0.5 text-[11px] text-slate-500">
                Override via <code className="text-slate-400">FF_BIND_INTERFACE</code>
              </div>
            </Row>
            {health.recent_errors.length > 0 && (
              <div className="mt-2 border-t border-slate-800 pt-2">
                <div className="mb-1 text-[11px] font-medium text-red-400">Recent errors</div>
                <ul className="flex flex-col gap-1">
                  {health.recent_errors.map((e, i) => (
                    <li key={i} className="text-xs text-slate-400">
                      <span className="font-mono text-[10px] text-slate-600">{relTime(e.time)}</span>{' '}
                      {e.message}
                    </li>
                  ))}
                </ul>
              </div>
            )}
          </div>
        </section>

        {/* Router DHCP settings */}
        <section className={card}>
          <header className={cardHeader}>Router DHCP Settings</header>
          <div className="px-4 py-3 text-xs text-slate-400">
            Configure these in your router's DHCP server to enable PXE boot:
            <div className="mt-3 flex flex-col gap-3">
              <div>
                <div className="mb-1 text-slate-500">Option 66 (Next-Server / TFTP)</div>
                <div className="flex items-center gap-1">
                  <code className="flex-1 rounded-lg border border-slate-700 bg-slate-950 px-2.5 py-1.5 font-mono text-sm text-slate-200">
                    {health.option_66}
                  </code>
                  <CopyButton text={health.option_66} title="Copy option 66" />
                </div>
              </div>
              <div>
                <div className="mb-1 text-slate-500">Option 67 (Bootfile — UEFI)</div>
                <div className="flex items-center gap-1">
                  <code className="flex-1 rounded-lg border border-slate-700 bg-slate-950 px-2.5 py-1.5 font-mono text-sm text-slate-200">
                    {health.option_67_uefi}
                  </code>
                  <CopyButton text={health.option_67_uefi} title="Copy UEFI bootfile" />
                </div>
              </div>
              <div>
                <div className="mb-1 text-slate-500">Option 67 (Bootfile — Legacy BIOS)</div>
                <div className="flex items-center gap-1">
                  <code className="flex-1 rounded-lg border border-slate-700 bg-slate-950 px-2.5 py-1.5 font-mono text-sm text-slate-200">
                    {health.option_67_bios}
                  </code>
                  <CopyButton text={health.option_67_bios} title="Copy BIOS bootfile" />
                </div>
              </div>
            </div>
          </div>
        </section>

        {/* Bootloaders & built-in images */}
        <section className={card}>
          <header className={cardHeader}>Bootloaders &amp; Built-in Images</header>
          <div className="px-4 py-3">
            <Row label="undionly.kpxe (BIOS)">
              <Readiness value={health.bootloaders_bios} />
            </Row>
            <Row label="ipxe.efi (UEFI)">
              <Readiness value={health.bootloaders_uefi} />
            </Row>
            <Row label="Discovery OS">
              <Readiness value={health.discovery_os} />
            </Row>
            <Row label="Default Starter Image">
              <Readiness value={health.default_image} />
            </Row>
          </div>
        </section>

        {/* Live request counters */}
        <section className={card}>
          <header className={cardHeader}>Live Request Counters</header>
          <div className="px-4 py-3">
            <Row label="TFTP Requests">
              <span className="font-mono text-sm text-slate-200">{counters.tftp_requests}</span>
              {deltas.tftp_requests > 0 && (
                <span className="ml-1.5 text-[10px] text-green-400">+{deltas.tftp_requests} live</span>
              )}
            </Row>
            <Row label="iPXE Scripts Served">
              <span className="font-mono text-sm text-slate-200">{counters.ipxe_scripts_served}</span>
              {deltas.ipxe_scripts_served > 0 && (
                <span className="ml-1.5 text-[10px] text-green-400">+{deltas.ipxe_scripts_served} live</span>
              )}
            </Row>
            <Row label="Checkins">
              <span className="font-mono text-sm text-slate-200">{counters.checkins}</span>
              {deltas.checkins > 0 && (
                <span className="ml-1.5 text-[10px] text-green-400">+{deltas.checkins} live</span>
              )}
            </Row>
            <Row label="Ready Callbacks">
              <span className="font-mono text-sm text-slate-200">{counters.ready_callbacks}</span>
              {deltas.ready_callbacks > 0 && (
                <span className="ml-1.5 text-[10px] text-green-400">+{deltas.ready_callbacks} live</span>
              )}
            </Row>
            <Row label="Recent Errors">
              <span className="text-sm text-slate-400">
                {health.recent_errors.length === 0 ? 'None' : `${health.recent_errors.length} (see Service Health)`}
              </span>
            </Row>
          </div>
        </section>
      </div>

      {/* v2 placeholder footer */}
      <p className="text-center text-[11px] text-slate-600">
        v2 planned: guided router setup for UniFi, pfSense/OPNsense, MikroTik and dnsmasq, plus
        dual-network and ProxyDHCP configurations.
      </p>
    </div>
  );
}