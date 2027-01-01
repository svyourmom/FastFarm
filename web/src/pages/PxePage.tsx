/**
 * PXE Boot (/pxe) — service health, router DHCP settings (mixed-arch
 * Option 67/93 bootfiles + DHCP snippets), bootloaders and live request
 * telemetry (docs/UI_LAYOUT.md §4.4, docs/MIXED_ARCH_PXE.md).
 *
 * When the built-in gateway is active (health.dhcp.enabled, Head-Node Mode,
 * FF_DHCP_ENABLED=true) a Built-In DHCP & Gateway panel replaces the need for
 * router DHCP: network summary, live lease table and a laptop access helper
 * (docs/DHCP_GATEWAY.md §6). With the gateway off the page is unchanged.
 *
 * Counters come from GET /api/v1/pxe/health, incremented client-side by the
 * events seen since page mount (tftp→tftp_requests, boot→ipxe_scripts_served,
 * checkin→checkins, online→ready_callbacks).
 */

import { useEffect, useRef, useState, type ReactNode } from 'react';
import { Link } from 'react-router-dom';
import { getUnlockerStatus, prepareUnlockerAssets, pxeHealth, updateUnlockerConfig } from '../api/client';
import { useEventStream } from '../api/events';
import type { AssetReadiness, PXECounters, ServiceState, UnlockerConfigDTO } from '../api/types';
import { useQuery } from '../hooks/useQuery';
import { bytes, relTime } from '../lib/format';
import { CopyButton } from '../components/CopyButton';
import { IconAlert } from '../components/Icons';
import { ServiceStatusBadge } from '../components/StatusBadge';
import { toast } from '../components/Toast';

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

// Head-Node Mode gateway status (active|error|disabled) mapped onto the
// shared ServiceState badge palette (docs/UI_LAYOUT.md §3 tokens).
const DHCP_STATE: Record<string, ServiceState> = {
  active: 'listening',
  error: 'conflict',
  disabled: 'stopped',
};

/** "in 11h 42m" / "expired" for the lease table's Expires column. */
function leaseExpiry(iso: string, now = Date.now()): string {
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return iso;
  const s = Math.floor((t - now) / 1000);
  if (s <= 0) return 'expired';
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  if (h >= 48) return `in ${Math.floor(h / 24)}d ${h % 24}h`;
  if (h > 0) return `in ${h}h ${m}m`;
  return `in ${m}m`;
}

/** "10.77.0.1/24" → "10.77.0.0/24" — the network address for the
 *  static-route helper (docs/DHCP_GATEWAY.md §5 Option B). */
function networkAddress(cidr?: string): string {
  if (!cidr) return '';
  const [ipStr, bitsStr] = cidr.split('/');
  const bits = Number.parseInt(bitsStr ?? '', 10);
  const octets = ipStr.split('.').map((o) => Number.parseInt(o, 10));
  if (
    octets.length !== 4 ||
    octets.some((o) => Number.isNaN(o) || o < 0 || o > 255) ||
    Number.isNaN(bits) ||
    bits < 0 ||
    bits > 32
  ) {
    return cidr;
  }
  const ip = ((octets[0] << 24) | (octets[1] << 16) | (octets[2] << 8) | octets[3]) >>> 0;
  const mask = bits === 0 ? 0 : (~0 << (32 - bits)) >>> 0;
  const net = (ip & mask) >>> 0;
  return `${net >>> 24}.${(net >>> 16) & 255}.${(net >>> 8) & 255}.${net & 255}/${bits}`;
}

const FAMILY_LABELS: Record<string, string> = {
  tu10x: 'tu10x (RTX 20 / Turing)',
  tu11x: 'tu11x (GTX 16)',
  ga102: 'ga102 (RTX 30 / Ampere)',
  ad102: 'ad102 (RTX 40 / Ada)',
};

const inputCls =
  'rounded-lg border border-slate-700 bg-slate-950 px-2.5 py-1.5 text-xs text-slate-200 focus:border-cyan-500 focus:outline-none';

function UnlockerCard() {
  const { data: status, loading, refresh } = useQuery(getUnlockerStatus, [], { pollMs: 5_000 });
  const [draft, setDraft] = useState<UnlockerConfigDTO | null>(null);
  const [dirty, setDirty] = useState(false);
  const [saving, setSaving] = useState(false);
  const [saveErr, setSaveErr] = useState<string | null>(null);
  const [stageFamily, setStageFamily] = useState('all');
  const [stagingReq, setStagingReq] = useState(false);

  // Sync draft from server whenever the user has no unsaved edits.
  useEffect(() => {
    if (status && !dirty) {
      setDraft(status.config);
    }
  }, [status, dirty]);

  const updateDraft = (patch: Partial<UnlockerConfigDTO>) => {
    setDraft((prev) => (prev ? { ...prev, ...patch } : prev));
    setDirty(true);
    setSaveErr(null);
  };

  const saveConfig = async () => {
    if (!draft || saving) return;
    setSaving(true);
    setSaveErr(null);
    try {
      const updated = await updateUnlockerConfig(draft);
      setDraft(updated.config);
      setDirty(false);
      toast('NVIDIA UEFI Unlocker configuration saved', 'success');
      refresh();
    } catch (e) {
      const msg = e instanceof Error ? e.message : 'Failed to save unlocker configuration';
      setSaveErr(msg);
      toast(msg, 'error');
    } finally {
      setSaving(false);
    }
  };

  const triggerStage = async () => {
    if (stagingReq) return;
    setStagingReq(true);
    try {
      await prepareUnlockerAssets({ families: [stageFamily] });
      toast(`Started staging unlocker assets (${stageFamily})`, 'success');
      refresh();
    } catch (e) {
      toast(e instanceof Error ? e.message : 'Failed to start asset staging', 'error');
    } finally {
      setStagingReq(false);
    }
  };

  if (loading && !status) {
    return (
      <section className={card}>
        <header className={cardHeader}>NVIDIA UEFI Unlocker</header>
        <div className="px-4 py-3 text-xs text-slate-500">Loading unlocker status…</div>
      </section>
    );
  }
  if (!status || !draft) return null;

  const isPreparing = status.preparing || stagingReq;

  return (
    <section className={card} aria-label="NVIDIA UEFI Unlocker">
      <header className={`${cardHeader} flex flex-wrap items-center justify-between gap-2`}>
        <div className="flex flex-wrap items-center gap-2">
          <span>NVIDIA UEFI Unlocker</span>
          {status.version && (
            <span className="rounded-full border border-slate-700 bg-slate-800/80 px-2 py-0.5 font-mono text-[10px] font-normal text-slate-300 normal-case">
              {status.version}
            </span>
          )}
          <span
            className={`rounded-full border px-2 py-0.5 text-[10px] font-medium normal-case ${
              status.boot_efi_ready
                ? 'border-green-500/40 bg-green-500/10 text-green-400'
                : 'border-red-500/40 bg-red-500/10 text-red-400'
            }`}
          >
            BOOTX64.EFI {status.boot_efi_ready ? '● Ready' : '✗ Missing'}
          </span>
        </div>
        <div className="flex items-center gap-3 text-[11px] font-normal normal-case">
          <span className="text-slate-400">
            Eligible nodes: <strong className="font-mono text-slate-200">{status.eligible_nodes}</strong>
          </span>
          <Link to="/logs" className="text-cyan-400 hover:underline">
            View logs
          </Link>
        </div>
      </header>

      <div className="px-4 py-3">
        {!status.available && (
          <div className="mb-3 rounded-lg border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-xs text-amber-200/90">
            Unlocker toolchain (<code className="text-amber-300">nvuu-assets</code> /{' '}
            <code className="text-amber-300">BOOTX64.EFI</code>) is not installed on this server.
            Run the FastFarm container image or set{' '}
            <code className="text-amber-300">FF_UNLOCKER_BIN_DIR</code>.
          </div>
        )}

        {status.last_error && (
          <div className="mb-3 rounded-lg border border-red-500/50 bg-red-500/10 px-3 py-2 text-xs text-red-300">
            Last staging error: {status.last_error}
          </div>
        )}

        <div className="grid gap-6 lg:grid-cols-2">
          {/* Left: Firmware family staging */}
          <div className="flex flex-col gap-3">
            <div>
              <div className="mb-2 text-[11px] font-semibold tracking-wide text-slate-500 uppercase">
                Firmware Asset Families
              </div>
              <div className="flex flex-col gap-1.5">
                {status.families.map((fam) => (
                  <div
                    key={fam.family}
                    className="flex items-center justify-between gap-2 rounded-lg border border-slate-800 bg-slate-950/60 px-3 py-2 text-xs"
                  >
                    <span className="font-mono text-slate-300">
                      {FAMILY_LABELS[fam.family] ?? fam.family}
                    </span>
                    <div className="flex items-center gap-2">
                      {fam.total_bytes > 0 && (
                        <span className="font-mono text-[11px] text-slate-500">
                          {bytes(fam.total_bytes)}
                        </span>
                      )}
                      <span
                        title={
                          fam.missing_files?.length
                            ? `Missing: ${fam.missing_files.join(', ')}`
                            : 'All family assets staged'
                        }
                        className={`rounded-full border px-2 py-0.5 text-[10px] font-medium ${
                          fam.ready
                            ? 'border-green-500/40 bg-green-500/10 text-green-400'
                            : isPreparing
                              ? 'border-amber-500/40 bg-amber-500/10 text-amber-400'
                              : 'border-slate-700 bg-slate-900 text-slate-400'
                        }`}
                      >
                        {fam.ready ? '● Staged' : isPreparing ? '◌ Staging…' : 'Not staged'}
                      </span>
                    </div>
                  </div>
                ))}
              </div>
            </div>

            <div className="flex flex-wrap items-center gap-2">
              <select
                aria-label="Unlocker family to stage"
                className={inputCls}
                value={stageFamily}
                onChange={(e) => setStageFamily(e.target.value)}
                disabled={isPreparing || !status.available}
              >
                <option value="all">All families</option>
                {status.families.map((fam) => (
                  <option key={fam.family} value={fam.family}>
                    {fam.family} only
                  </option>
                ))}
              </select>
              <button
                type="button"
                disabled={isPreparing || !status.available}
                onClick={() => void triggerStage()}
                className="rounded-lg border border-cyan-600/60 bg-cyan-600/20 px-3 py-1.5 text-xs font-medium text-cyan-200 hover:bg-cyan-600/30 disabled:cursor-not-allowed disabled:opacity-40"
              >
                {isPreparing ? 'Staging assets…' : 'Stage Assets'}
              </button>
            </div>

            <p className="text-[11px] leading-relaxed text-slate-500">
              Proprietary NVIDIA firmware blobs are never bundled in FastFarm; staging downloads
              and SHA-256 verifies them on demand into{' '}
              <code className="text-slate-400">/data/unlocker/assets/</code>. Air-gapped sites can
              drop pre-staged files directly into that directory.
            </p>
          </div>

          {/* Right: Global boot policy */}
          <div className="flex flex-col gap-2.5">
            <div className="text-[11px] font-semibold tracking-wide text-slate-500 uppercase">
              Global Boot Policy
            </div>

            <div className="grid grid-cols-[130px_minmax(0,1fr)] items-center gap-x-3 gap-y-2 text-xs">
              <label htmlFor="unlocker-mode" className="text-slate-500">
                Mode
              </label>
              <select
                id="unlocker-mode"
                className={inputCls}
                value={draft.mode}
                onChange={(e) => updateDraft({ mode: e.target.value })}
              >
                <option value="off">Off (disabled)</option>
                <option value="tagged">Tagged (#nv-unlock nodes only)</option>
                <option value="all">All supported GPUs (except #no-nv-unlock)</option>
              </select>

              <label htmlFor="unlocker-countdown" className="text-slate-500">
                Countdown (sec)
              </label>
              <input
                id="unlocker-countdown"
                type="number"
                min={0}
                max={30}
                className={`${inputCls} w-28 font-mono`}
                value={draft.countdown_sec}
                onChange={(e) =>
                  updateDraft({ countdown_sec: Math.max(0, Math.min(30, Number(e.target.value) || 0)) })
                }
              />

              <label htmlFor="unlocker-reconnect" className="text-slate-500">
                GOP Reconnect
              </label>
              <select
                id="unlocker-reconnect"
                className={inputCls}
                value={draft.reconnect}
                onChange={(e) => updateDraft({ reconnect: e.target.value })}
              >
                <option value="on">On (default)</option>
                <option value="off">Off (use if BIOS hangs on video reconnect)</option>
              </select>

              <label htmlFor="unlocker-fail" className="text-slate-500">
                Failure Policy
              </label>
              <select
                id="unlocker-fail"
                className={inputCls}
                value={draft.fail_policy}
                onChange={(e) => updateDraft({ fail_policy: e.target.value })}
              >
                <option value="continue">Continue boot (verify logs LOCKED)</option>
                <option value="halt">Halt in iPXE shell</option>
              </select>

              <span className="text-slate-500">Quadro Override</span>
              <label className="inline-flex cursor-pointer items-center gap-2 text-slate-300">
                <input
                  type="checkbox"
                  checked={draft.quadro}
                  onChange={(e) => updateDraft({ quadro: e.target.checked })}
                  className="size-3.5 rounded border-slate-600 bg-slate-900 text-cyan-500 focus:ring-cyan-500"
                />
                <span>
                  Enable <code className="text-slate-400">quadro = on</code>
                </span>
              </label>
            </div>

            <details className="mt-1 rounded-lg border border-slate-800 bg-slate-950/60">
              <summary className="cursor-pointer select-none px-3 py-2 text-xs font-medium text-slate-400 hover:text-slate-200">
                Advanced (TU10x Payload &amp; Extra tx.ini)
              </summary>
              <div className="flex flex-col gap-3 border-t border-slate-800 px-3 py-3 text-xs">
                <div className="grid grid-cols-[120px_minmax(0,1fr)] items-center gap-2">
                  <label htmlFor="unlocker-tu10x-payload" className="text-slate-500">
                    TU10x Payload
                  </label>
                  <select
                    id="unlocker-tu10x-payload"
                    className={inputCls}
                    value={draft.tu10x_payload}
                    onChange={(e) => updateDraft({ tu10x_payload: e.target.value })}
                  >
                    <option value="all-gates">all-gates (default — required for TPC/GPC unlock)</option>
                    <option value="ss">ss (conservative 2-write, skips all-gates)</option>
                  </select>
                </div>
                <p className="text-[11px] text-slate-500">
                  Changing <code className="text-slate-400">tu10x_payload</code> updates how{' '}
                  <code className="text-slate-400">tu10x</code> assets are generated — re-stage{' '}
                  <code className="text-slate-400">tu10x</code> after changing it.
                </p>

                <div>
                  <label htmlFor="unlocker-extra-ini" className="mb-1 block text-slate-500">
                    Global Extra <code className="text-slate-400">tx.ini</code> Lines
                  </label>
                  <textarea
                    id="unlocker-extra-ini"
                    rows={4}
                    spellCheck={false}
                    className={`${inputCls} w-full font-mono text-[11px] leading-relaxed`}
                    placeholder={'# e.g.\n# rebar = auto\n# tpc_unlock = all-off'}
                    value={draft.extra_tx_ini}
                    onChange={(e) => updateDraft({ extra_tx_ini: e.target.value })}
                  />
                  <p className="mt-1 text-[11px] text-slate-500">
                    Validated on save against known <code className="text-slate-400">tx.ini</code>{' '}
                    keys. Per-node overrides can also be set in the Inventory Node Inspector.
                  </p>
                </div>
              </div>
            </details>

            {saveErr && (
              <div className="rounded-lg border border-red-500/50 bg-red-500/10 px-3 py-2 text-xs text-red-300">
                {saveErr}
              </div>
            )}

            <div className="mt-1 flex items-center justify-end gap-2">
              {dirty && (
                <button
                  type="button"
                  disabled={saving}
                  onClick={() => {
                    setDraft(status.config);
                    setDirty(false);
                    setSaveErr(null);
                  }}
                  className="rounded-lg border border-slate-700 px-3 py-1.5 text-xs text-slate-300 hover:bg-slate-800 disabled:opacity-50"
                >
                  Reset
                </button>
              )}
              <button
                type="button"
                disabled={saving || !dirty}
                onClick={() => void saveConfig()}
                className="rounded-lg bg-cyan-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-cyan-500 disabled:cursor-not-allowed disabled:opacity-40"
              >
                {saving ? 'Saving…' : 'Save Policy'}
              </button>
            </div>
          </div>
        </div>

        <p className="mt-3 border-t border-slate-800/80 pt-2.5 text-[11px] text-slate-500">
          Volatile pre-boot UEFI replay only (no GPU VBIOS/EEPROM writes). Requires UEFI x86_64
          with Secure Boot disabled; cold power-cycling a node clears all unlocked state. See{' '}
          <code className="text-slate-400">docs/UEFI_UNLOCKER.md</code>.
        </p>
      </div>
    </section>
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

  // Head-Node Mode gateway (docs/DHCP_GATEWAY.md §6): present only when
  // FF_DHCP_ENABLED=true and the server embedded its health DTO.
  const dhcp = health.dhcp?.enabled ? health.dhcp : undefined;
  const leases = dhcp?.leases ?? [];
  // Example node address for the ssh -J helper: first live lease, else the
  // pool start (a guaranteed-servable address in the cluster subnet).
  const exampleNode = leases[0]?.ip ?? dhcp?.range_start ?? '';
  const sshJumpCmd =
    dhcp?.upstream_ip && exampleNode ? `ssh -J <host-user>@${dhcp.upstream_ip} root@${exampleNode}` : '';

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
    '# Option 175 breaks the Legacy BIOS undionly.kpxe chainload loop.',
    '# Option 93 (client-arch): 7/9 = UEFI x86_64, 11 = UEFI arm64, else BIOS.',
    'dhcp-match=set:ipxe,175',
    'dhcp-match=set:efi-x86-64,option:client-arch,7',
    'dhcp-match=set:efi-x86-64,option:client-arch,9',
    'dhcp-match=set:efi-arm64,option:client-arch,11',
    '',
    `dhcp-boot=tag:ipxe,autoexec.ipxe,,${health.ip_address}`,
    `dhcp-boot=tag:!ipxe,tag:efi-x86-64,ipxe-x86_64.efi,,${health.ip_address}`,
    `dhcp-boot=tag:!ipxe,tag:efi-arm64,ipxe-arm64.efi,,${health.ip_address}`,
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
    '  if exists user-class and option user-class = "iPXE" {',
    '    filename "autoexec.ipxe";',
    '  } elsif option arch = 00:07 or option arch = 00:09 {',
    '    filename "ipxe-x86_64.efi";',
    '  } elsif option arch = 00:0b {',
    '    filename "ipxe-arm64.efi";',
    '  } else {',
    '    filename "undionly.kpxe";',
    '  }',
    '}',
  ].join('\n');

  // Router DHCP option values + mixed-arch snippets. In Head-Node Mode the
  // built-in gateway replaces the router's DHCP server, so the same block is
  // collapsed behind a notice instead of being removed (docs/DHCP_GATEWAY.md §6).
  const routerBody = (
    <>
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
    </>
  );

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

      {/* Built-In DHCP & Gateway — Head-Node Mode (docs/DHCP_GATEWAY.md §6).
          Rendered only when FF_DHCP_ENABLED=true and the gateway health DTO
          is embedded in the payload; absent otherwise (page unchanged). */}
      {dhcp && (
        <section className={card}>
          <header className={`${cardHeader} flex items-center justify-between`}>
            <span>Built-In DHCP &amp; Gateway — Head-Node Mode</span>
            <ServiceStatusBadge state={DHCP_STATE[dhcp.status] ?? 'stopped'} label={dhcp.status} />
          </header>
          <div className="grid gap-x-6 gap-y-2 px-4 py-3 lg:grid-cols-2">
            {/* Left: network summary */}
            <div>
              <Row label="DHCP / DNS Server">
                <span className="text-xs text-slate-400">
                  Managed dnsmasq (PXE via embedded TFTP, no ProxyDHCP)
                </span>
              </Row>
              <Row label="Cluster NIC">
                <span className="font-mono text-xs text-slate-200">
                  {dhcp.interface ?? '—'}{dhcp.cidr ? ` (${dhcp.cidr})` : ''}
                </span>
              </Row>
              <Row label="Address Pool">
                <span className="font-mono text-xs text-slate-200">
                  {dhcp.range_start ?? '—'} – {dhcp.range_end ?? '—'}
                </span>
                {dhcp.lease_time && (
                  <span className="ml-2 text-[11px] text-slate-500">lease {dhcp.lease_time}</span>
                )}
              </Row>
              <Row label="DNS Forwarder">
                <span className="font-mono text-xs text-slate-200">{dhcp.dns_address ?? '—'}</span>
                <span className="ml-2 text-[11px] text-slate-500">handed to clients as their DNS server</span>
              </Row>
              <Row label="NAT Gateway">
                {dhcp.nat_enabled ? (
                  <>
                    <ServiceStatusBadge
                      state={dhcp.nat_status === 'active' ? 'listening' : 'conflict'}
                      label={dhcp.nat_status ?? '—'}
                    />
                    {dhcp.interface && dhcp.upstream_interface && (
                      <span className="ml-2 font-mono text-xs text-slate-300">
                        {dhcp.interface} → {dhcp.upstream_interface} (MASQUERADE)
                      </span>
                    )}
                  </>
                ) : (
                  <span className="text-xs text-slate-400">Disabled (Airgapped)</span>
                )}
              </Row>
              <Row label="Upstream Management">
                <span className="font-mono text-xs text-slate-200">
                  {dhcp.upstream_interface ?? '—'}{dhcp.upstream_ip ? ` (${dhcp.upstream_ip})` : ''}
                </span>
              </Row>
              {dhcp.status === 'error' && dhcp.error && (
                <div className="mt-2 rounded-lg border border-red-500/50 bg-red-500/10 px-3 py-2 text-xs text-red-300">
                  {dhcp.error}
                </div>
              )}
            </div>

            {/* Right: live leases + laptop access helper */}
            <div className="flex flex-col gap-3">
              <div>
                <div className="mb-1.5 flex items-center gap-2">
                  <span className="text-[11px] font-semibold tracking-wide text-slate-500 uppercase">
                    Active DHCP Leases
                  </span>
                  <span className="rounded-full border border-slate-700 bg-slate-800/60 px-2 py-0.5 text-[10px] font-medium text-slate-300">
                    {dhcp.lease_count}
                  </span>
                </div>
                {leases.length === 0 ? (
                  <p className="text-[11px] text-slate-600">
                    No leases yet — nodes appear here after their first DHCP request.
                  </p>
                ) : (
                  <table className="w-full text-left text-xs">
                    <thead>
                      <tr className="text-[10px] tracking-wide text-slate-600 uppercase">
                        <th className="pb-1 pr-3 font-medium">MAC</th>
                        <th className="pb-1 pr-3 font-medium">IP</th>
                        <th className="pb-1 pr-3 font-medium">Hostname</th>
                        <th className="pb-1 font-medium">Expires</th>
                      </tr>
                    </thead>
                    <tbody>
                      {leases.map((l) => (
                        <tr key={l.mac} className="border-t border-slate-800/60">
                          <td className="py-1 pr-3 font-mono text-slate-400">{l.mac}</td>
                          <td className="py-1 pr-3 font-mono text-cyan-300">{l.ip}</td>
                          <td className="py-1 pr-3 font-mono text-slate-300">{l.hostname || '—'}</td>
                          <td className="py-1 text-slate-500">{leaseExpiry(l.expires_at)}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                )}
              </div>

              {/* Laptop access helper (docs/DHCP_GATEWAY.md §5) */}
              <div className="rounded-lg border border-slate-800 bg-slate-950/60">
                <div className="border-b border-slate-800 px-3 py-2 text-[11px] font-semibold tracking-wide text-slate-400 uppercase">
                  Laptop Access Helper
                </div>
                <div className="flex flex-col gap-2.5 px-3 py-2.5 text-[11px] text-slate-400">
                  {sshJumpCmd && (
                    <div>
                      <div className="mb-1 text-slate-500">
                        Option A — SSH ProxyJump (no router changes)
                      </div>
                      <div className="flex items-center gap-1">
                        <code className="flex-1 overflow-x-auto rounded-lg border border-slate-700 bg-slate-950 px-2.5 py-1.5 font-mono text-xs whitespace-nowrap text-slate-200">
                          {sshJumpCmd}
                        </code>
                        <CopyButton text={sshJumpCmd} title="Copy ssh -J command" />
                      </div>
                    </div>
                  )}
                  {dhcp.cidr && dhcp.upstream_ip && (
                    <div>
                      <div className="mb-1 text-slate-500">
                        Option B — one static route on your router (seamless LAN access)
                      </div>
                      <div className="flex flex-col gap-1">
                        {(
                          [
                            { label: 'Destination', value: networkAddress(dhcp.cidr) },
                            { label: 'Next-hop', value: dhcp.upstream_ip },
                          ] as const
                        ).map(({ label, value }) => (
                          <div key={label} className="flex items-center gap-1">
                            <span className="w-24 shrink-0 font-mono text-[11px] text-slate-500">{label}</span>
                            <code className="flex-1 rounded-lg border border-slate-700 bg-slate-950 px-2.5 py-1 font-mono text-xs text-slate-200">
                              {value}
                            </code>
                            <CopyButton text={value} title={`Copy ${label.toLowerCase()}`} />
                          </div>
                        ))}
                      </div>
                    </div>
                  )}
                </div>
              </div>
            </div>
          </div>
        </section>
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
            {dhcp ? (
              <>
                <div className="mb-3 rounded-lg border border-cyan-500/40 bg-cyan-500/10 px-3 py-2 text-[11px] text-cyan-200/90">
                  Not needed — FastFarm's built-in DHCP server is active on{' '}
                  <code className="text-cyan-300">{dhcp.interface}</code>. These router values only
                  apply if you turn Head-Node Mode off (
                  <code className="text-cyan-300">FF_DHCP_ENABLED=false</code>).
                </div>
                <details className="rounded-lg border border-slate-800 bg-slate-950/60">
                  <summary className="cursor-pointer select-none px-3 py-2 text-xs font-medium text-slate-400 hover:text-slate-200">
                    Router DHCP values (kept for reference)
                  </summary>
                  <div className="border-t border-slate-800 px-3 py-3">{routerBody}</div>
                </details>
              </>
            ) : (
              <>
                Configure these in your router's DHCP server to enable PXE boot:
                {routerBody}
              </>
            )}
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

      {/* NVIDIA UEFI Unlocker (docs/UEFI_UNLOCKER.md) */}
      <UnlockerCard />

      {/* Head-Node Mode discoverability footnote (rendered only with the
          gateway off; the enabled page already carries the full panel). */}
      {!dhcp && (
        <p className="text-center text-[11px] text-slate-600">
          Isolated 2-NIC lab? Head-Node Mode (
          <code className="text-slate-500">FF_DHCP_ENABLED=true</code>) runs a built-in
          DHCP/DNS/NAT gateway on the cluster NIC — see{' '}
          <code className="text-slate-500">docs/DHCP_GATEWAY.md</code>.
        </p>
      )}

      {/* v2 placeholder footer */}
      <p className="text-center text-[11px] text-slate-600">
        v2 planned: guided router setup for UniFi, pfSense/OPNsense, MikroTik and dnsmasq, plus
        dual-network and ProxyDHCP configurations.
      </p>
    </div>
  );
}