/**
 * PXE Boot (/pxe) — service health, router DHCP settings (mixed-arch
 * Option 67/93 bootfiles + DHCP snippets), bootloaders and live request
 * telemetry (docs/UI_LAYOUT.md §4.4, docs/MIXED_ARCH_PXE.md).
 *
 * Counters come from GET /api/v1/pxe/health, incremented client-side by the
 * events seen since page mount (tftp→tftp_requests, boot→ipxe_scripts_served,
 * checkin→checkins, online→ready_callbacks).
 */

import { useRef, type ReactNode } from 'react';
import { pxeHealth } from '../api/client';
import { useEventStream } from '../api/events';
import type { AssetReadiness, PXECounters } from '../api/types';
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

// Per-arch readiness pills (x86_64 / arm64) for Discovery OS and the Default
// Starter Image. Falls back to the aggregate top-level readiness when the
// per-arch maps are absent (older servers).
function ArchPills({ byArch, fallback }: { byArch?: Record<string, AssetReadiness>; fallback: AssetReadiness }) {
  if (!byArch || Object.keys(byArch).length === 0) {
    return <Readiness value={fallback} />;
  }
  const pill = (v: AssetReadiness) =>
    v === 'ready'
      ? 'border-green-500/40 bg-green-500/10 text-green-400'
      : v === 'preparing'
        ? 'border-amber-500/40 bg-amber-500/10 text-amber-400'
        : 'border-red-500/40 bg-red-500/10 text-red-400';
  const text = (v: AssetReadiness) => (v === 'ready' ? '● Ready' : v === 'preparing' ? '◌ Preparing…' : '✗ Missing');
  return (
    <span className="flex flex-wrap items-center gap-1.5">
      {(['x86_64', 'arm64'] as const).map((arch) => {
        const v = byArch[arch] ?? fallback;
        return (
          <span
            key={arch}
            className={`inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-[11px] font-medium ${pill(v)}`}
          >
            {arch}&nbsp;{text(v)}
          </span>
        );
      })}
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

  // Mixed-arch DHCP snippets (docs/MIXED_ARCH_PXE.md): route by Option 93
  // client-arch — 7/9 → UEFI x86_64, 11 → UEFI arm64, default → Legacy BIOS.
  // In dnsmasq, pass the server IP via dhcp-boot=<file>,,<ip> (sets BOOTP
  // siaddr + Option 66). ISC dhcpd compares option 93 as the 2 raw bytes on
  // the wire (00:07), never a bare integer.
  const dnsmasqSnippet = [
    '# /etc/dnsmasq.d/fastfarm-pxe.conf — FastFarm mixed-arch PXE',
    '# Option 93 (client-arch): 7/9 = UEFI x86_64, 11 = UEFI arm64, else BIOS.',
    'dhcp-match=set:efi-x86-64,option:client-arch,7',
    'dhcp-match=set:efi-x86-64,option:client-arch,9',
    'dhcp-match=set:efi-arm64,option:client-arch,11',
    '',
    `dhcp-boot=tag:efi-x86-64,ipxe-x86_64.efi,,${health.ip_address}`,
    `dhcp-boot=tag:efi-arm64,ipxe-arm64.efi,,${health.ip_address}`,
    `dhcp-boot=undionly.kpxe,,${health.ip_address}`,
  ].join('\n');

  const iscSnippet = [
    '# /etc/dhcp/dhcpd.conf — FastFarm mixed-arch PXE',
    '# Option 93 is 2 bytes on the wire: compare 00:07 / 00:09 / 00:0b, never a bare number.',
    'option arch code 93 = unsigned integer 16;',
    '',
    'subnet 192.168.1.0 netmask 255.255.255.0 {',
    '  range 192.168.1.100 192.168.1.200;',
    `  next-server ${health.ip_address};`,
    '',
    '  if option arch = 00:07 or option arch = 00:09 {',
    '    filename "ipxe-x86_64.efi";',
    '  } elsif option arch = 00:0b {',
    '    filename "ipxe-arm64.efi";',
    '  } else {',
    '    filename "undionly.kpxe";',
    '  }',
    '}',
  ].join('\n');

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
                <div className="mb-1 text-slate-500">Option 67 (Bootfile — per client arch, Option 93)</div>
                <div className="flex flex-col gap-1.5">
                  {(
                    [
                      { label: 'UEFI x86_64 (93 = 7/9)', file: health.option_67_uefi_x86_64 ?? 'ipxe-x86_64.efi' },
                      { label: 'UEFI arm64 (93 = 11)', file: health.option_67_uefi_arm64 ?? 'ipxe-arm64.efi' },
                      { label: 'Legacy BIOS x86_64 (93 = 0)', file: health.option_67_bios },
                    ] as const
                  ).map(({ label, file }) => (
                    <div key={label} className="flex items-center gap-1">
                      <span className="w-44 shrink-0 font-mono text-[11px] leading-tight text-slate-500">{label}</span>
                      <code className="flex-1 rounded-lg border border-slate-700 bg-slate-950 px-2.5 py-1 font-mono text-sm text-slate-200">
                        {file}
                      </code>
                      <CopyButton text={file} title={`Copy ${file}`} />
                    </div>
                  ))}
                </div>
                <p className="mt-1.5 text-[11px] text-slate-600">
                  <code className="text-slate-500">{health.option_67_uefi}</code> also stays staged
                  as a host-arch alias for single-arch routers.
                </p>
              </div>
            </div>

            {/* Mixed-arch DHCP snippets — collapsible (docs/MIXED_ARCH_PXE.md) */}
            <details className="mt-3 rounded-lg border border-slate-800 bg-slate-950/60">
              <summary className="cursor-pointer select-none px-3 py-2 text-xs font-medium text-slate-400 hover:text-slate-200">
                Mixed-Arch DHCP Snippets (Option 93)
              </summary>
              <div className="flex flex-col gap-3 border-t border-slate-800 px-3 py-3">
                {(
                  [
                    { name: 'dnsmasq', snippet: dnsmasqSnippet },
                    { name: 'ISC DHCP (dhcpd.conf)', snippet: iscSnippet },
                  ] as const
                ).map(({ name, snippet }) => (
                  <div key={name}>
                    <div className="mb-1 flex items-center justify-between">
                      <span className="text-slate-500">{name}</span>
                      <CopyButton text={snippet} title={`Copy ${name} snippet`} />
                    </div>
                    <pre className="overflow-x-auto rounded-lg border border-slate-800 bg-slate-950 px-2.5 py-2 font-mono text-[11px] leading-relaxed text-slate-300">
                      {snippet}
                    </pre>
                  </div>
                ))}
                <p className="text-[11px] text-slate-600">
                  Full guide (Kea, pfSense/OPNsense, UniFi):{' '}
                  <code className="text-slate-500">docs/MIXED_ARCH_PXE.md</code>
                </p>
              </div>
            </details>
          </div>
        </section>

        {/* Bootloaders & built-in images */}
        <section className={card}>
          <header className={cardHeader}>Bootloaders &amp; Built-in Images</header>
          <div className="px-4 py-3">
            <Row label="undionly.kpxe (BIOS)">
              <Readiness value={health.bootloaders_bios} />
            </Row>
            <Row label="ipxe-x86_64.efi (UEFI x86_64)">
              <Readiness value={health.bootloaders_uefi_x86_64 ?? health.bootloaders_uefi} />
            </Row>
            <Row label="ipxe-arm64.efi (UEFI arm64)">
              <Readiness value={health.bootloaders_uefi_arm64 ?? health.bootloaders_uefi} />
            </Row>
            <Row label="Discovery OS">
              <ArchPills byArch={health.discovery_os_by_arch} fallback={health.discovery_os} />
            </Row>
            <Row label="Default Starter Image">
              <ArchPills byArch={health.default_image_by_arch} fallback={health.default_image} />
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