/**
 * Time (/time) — cluster time management (docs/DESIGN_SPEC.md §9.8).
 *
 * FastFarm's UTC reference clock + upstream NTP sync status, the stateless
 * boot-time settings (upstream NTP sources, default timezone — applied in
 * RAM on the next node boot, RTC untouched), the opt-in hardware RTC sync
 * switch, and the per-node clock table: server-computed skew from Discovery
 * check-ins / ready heartbeats, sync state, and timezone / RTC discrepancy
 * detection.
 */

import { useState } from 'react';
import { getTime, updateTime } from '../api/client';
import type { NodeClockDTO, TimeSettingsDTO, UpstreamNTPDTO } from '../api/types';
import { IconAlert, IconClock, IconRefresh } from '../components/Icons';
import { toast } from '../components/Toast';
import { NodeStatusBadge } from '../components/StatusBadge';
import { useQuery } from '../hooks/useQuery';
import { relTime } from '../lib/format';

const POLL_MS = 15_000;

const card = 'rounded-xl border border-slate-800 bg-slate-900/50';
const cardHeader =
  'border-b border-slate-800 px-4 py-2.5 text-xs font-semibold tracking-wide text-slate-300 uppercase';
const input =
  'w-full rounded-lg border border-slate-700 bg-slate-950 px-3 py-2 text-sm text-slate-200 placeholder-slate-600 focus:border-cyan-500 focus:outline-none';
const btn =
  'inline-flex items-center gap-1.5 rounded-lg bg-cyan-600 px-3 py-2 text-sm font-semibold text-white hover:bg-cyan-500 disabled:cursor-not-allowed disabled:opacity-50';

/** "+12ms" / "-2.4s"; "—" when the node never reported a timestamp. */
function fmtOffset(ms?: number): string {
  if (ms === undefined) return '—';
  const sign = ms > 0 ? '+' : ms < 0 ? '-' : '';
  const abs = Math.abs(ms);
  if (abs < 1000) return `${sign}${abs}ms`;
  return `${sign}${(abs / 1000).toFixed(1)}s`;
}

function SyncBadge({ row }: { row: NodeClockDTO }) {
  if (!row.reported) {
    return <span className="text-[11px] text-slate-500">no data</span>;
  }
  return row.synced ? (
    <span className="inline-flex items-center gap-1 rounded-full border border-green-600/40 bg-green-600/10 px-2 py-0.5 text-[11px] font-semibold text-green-400">
      <span className="size-1.5 rounded-full bg-green-500" />
      synced
    </span>
  ) : (
    <span className="inline-flex items-center gap-1 rounded-full border border-amber-600/40 bg-amber-600/10 px-2 py-0.5 text-[11px] font-semibold text-amber-400">
      <span className="size-1.5 rounded-full bg-amber-500" />
      skewed
    </span>
  );
}

/** UTC column for the hardware-RTC flag: true → "UTC", false → "local", nil → "unknown". */
function RtcLabel({ rtcUtc }: { rtcUtc?: boolean }) {
  if (rtcUtc === undefined) return <span className="text-slate-600">unknown</span>;
  return rtcUtc ? (
    <span className="text-slate-300">UTC</span>
  ) : (
    <span className="text-amber-400" title="hardware RTC kept in local time — clock may jump on reboot">
      local
    </span>
  );
}

/** Upstream NTP sync status (or the relay-mode notice when none is configured). */
function UpstreamCard({
  relay,
  upstream,
}: {
  relay: boolean;
  upstream: UpstreamNTPDTO[];
}) {
  return (
    <section className={card}>
      <h2 className={cardHeader}>Upstream time sources</h2>
      <div className="p-4">
        {relay ? (
          <p className="text-sm text-slate-400">
            No upstream NTP sources configured — the FastFarm host's clock is the
            cluster time source{' '}
            <span className="font-semibold text-cyan-300">(relay mode)</span>. Fine for
            isolated LANs; point the sources below at real NTP servers when the
            cluster needs to track external time.
          </p>
        ) : (
          <ul className="divide-y divide-slate-800/60">
            {upstream.map((u) => (
              <li key={u.server} className="flex flex-wrap items-center gap-x-3 gap-y-1 py-2 text-sm">
                <span className="font-mono text-slate-200">{u.server}</span>
                {u.synced ? (
                  <span className="inline-flex items-center gap-1 rounded-full border border-green-600/40 bg-green-600/10 px-2 py-0.5 text-[11px] font-semibold text-green-400">
                    <span className="size-1.5 rounded-full bg-green-500" />
                    synced
                  </span>
                ) : (
                  <span className="inline-flex items-center gap-1 rounded-full border border-red-600/40 bg-red-600/10 px-2 py-0.5 text-[11px] font-semibold text-red-400">
                    <span className="size-1.5 rounded-full bg-red-500" />
                    unreachable
                  </span>
                )}
                {u.synced ? (
                  <span className="text-xs text-slate-500">
                    stratum {u.stratum} · offset {fmtOffset(u.offset_ms)} · rtt {u.rtt_ms}ms · checked{' '}
                    {relTime(u.last_check)}
                  </span>
                ) : (
                  <span className="text-xs text-red-400/80">{u.error}</span>
                )}
              </li>
            ))}
          </ul>
        )}
        <p className="mt-3 text-[11px] text-slate-600">
          FastFarm probes upstreams at most once a minute and never serves time
          itself — nodes step their clocks from these sources at boot.
        </p>
      </div>
    </section>
  );
}

/**
 * Stateless boot-time settings (docs/DESIGN_SPEC.md §9.8): NTP sources and
 * default timezone are applied in RAM on the next node boot — the RTC is
 * never touched unless the opt-in hardware-sync switch is on.
 */
function SettingsCard({
  settings,
  onSaved,
}: {
  settings: TimeSettingsDTO;
  onSaved: () => void;
}) {
  const [ntpServers, setNtpServers] = useState(settings.ntp_servers.join(', '));
  const [defaultTZ, setDefaultTZ] = useState(settings.default_tz);
  const [rtcSync, setRtcSync] = useState(settings.rtc_sync);
  const [busy, setBusy] = useState(false);
  const dirty =
    ntpServers !== settings.ntp_servers.join(', ') ||
    defaultTZ !== settings.default_tz ||
    rtcSync !== settings.rtc_sync;

  const save = async () => {
    setBusy(true);
    try {
      await updateTime({
        ntp_servers: ntpServers
          .split(',')
          .map((s) => s.trim())
          .filter(Boolean),
        default_tz: defaultTZ.trim(),
        rtc_sync: rtcSync,
      });
      toast('Time settings saved — applied on the next node boot', 'success');
      onSaved();
    } catch (err) {
      toast(err instanceof Error ? err.message : String(err), 'error');
    } finally {
      setBusy(false);
    }
  };

  return (
    <section className={card}>
      <h2 className={cardHeader}>Boot-time settings (stateless)</h2>
      <div className="space-y-4 p-4">
        <div>
          <label className="mb-1 block text-xs font-medium text-slate-400" htmlFor="ntp-servers">
            Upstream NTP sources
          </label>
          <input
            id="ntp-servers"
            className={input}
            value={ntpServers}
            onChange={(e) => setNtpServers(e.target.value)}
            placeholder="pool.ntp.org, time.cloudflare.com"
          />
          <p className="mt-1 text-[11px] text-slate-600">
            Comma-separated. Empty → FastFarm host clock is the cluster time source.
          </p>
        </div>
        <div>
          <label className="mb-1 block text-xs font-medium text-slate-400" htmlFor="default-tz">
            Default timezone
          </label>
          <input
            id="default-tz"
            className={input}
            value={defaultTZ}
            onChange={(e) => setDefaultTZ(e.target.value)}
            placeholder="UTC (IANA name, e.g. Europe/Berlin)"
          />
          <p className="mt-1 text-[11px] text-slate-600">
            Applied in RAM on boot only — empty leaves the node's timezone untouched.
          </p>
        </div>
        <div className="flex items-start gap-2 rounded-lg border border-amber-600/30 bg-amber-600/5 p-3">
          <input
            id="rtc-sync"
            type="checkbox"
            checked={rtcSync}
            onChange={(e) => setRtcSync(e.target.checked)}
            className="mt-0.5 size-4 accent-amber-500"
          />
          <div className="text-xs text-slate-300">
            <label htmlFor="rtc-sync" className="font-semibold text-amber-300">
              Write system time to the hardware RTC (opt-in)
            </label>
            <p className="mt-0.5 text-[11px] text-slate-400">
              Runs <code className="text-slate-300">hwclock --systohc --utc</code> on nodes at
              boot. Off by default — FastFarm never modifies a node's RTC without explicit
              consent. Scope it globally or per-node with the <code className="text-slate-300">#rtc-sync</code> tag.
            </p>
          </div>
        </div>
        <button className={btn} onClick={save} disabled={busy || !dirty}>
          {busy ? 'Saving…' : dirty ? 'Save settings' : 'Saved'}
        </button>
      </div>
    </section>
  );
}

/** Per-node clock table: server-computed skew, sync state, tz / RTC flags. */
function ClockTable({ rows }: { rows: NodeClockDTO[] }) {
  return (
    <section className={card}>
      <h2 className={cardHeader}>Node clocks</h2>
      <div className="overflow-x-auto p-4">
        <table className="w-full text-left text-sm">
          <thead className="text-xs text-slate-500">
            <tr className="border-b border-slate-800">
              <th className="py-2 pr-3 font-medium">Node</th>
              <th className="py-2 pr-3 font-medium">Status</th>
              <th className="py-2 pr-3 font-medium">Skew</th>
              <th className="py-2 pr-3 font-medium">Sync</th>
              <th className="py-2 pr-3 font-medium">Timezone</th>
              <th className="py-2 pr-3 font-medium">RTC</th>
              <th className="py-2 font-medium">Notes</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((r) => (
              <tr key={r.id} className="border-b border-slate-800/60 align-top">
                <td className="py-2 pr-3">
                  <div className="font-mono text-slate-200">{r.hostname || r.mac}</div>
                  <div className="font-mono text-[11px] text-slate-600">{r.mac}</div>
                </td>
                <td className="py-2 pr-3">
                  <NodeStatusBadge status={r.status} />
                </td>
                <td className="py-2 pr-3 font-mono text-slate-300">
                  {r.reported ? fmtOffset(r.offset_ms) : <span className="text-slate-600">—</span>}
                </td>
                <td className="py-2 pr-3">
                  <SyncBadge row={r} />
                </td>
                <td className="py-2 pr-3 text-slate-300">{r.tz || <span className="text-slate-600">unknown</span>}</td>
                <td className="py-2 pr-3">
                  <RtcLabel rtcUtc={r.rtc_utc} />
                </td>
                <td className="py-2 text-xs">
                  {r.issues.length === 0 ? (
                    <span className="text-slate-600">—</span>
                  ) : (
                    <ul className="space-y-0.5">
                      {r.issues.map((iss, i) => (
                        <li key={i} className="flex items-start gap-1 text-amber-400/90">
                          <span className="mt-0.5 inline-flex shrink-0">
                            <IconAlert className="size-3" />
                          </span>
                          {iss}
                        </li>
                      ))}
                    </ul>
                  )}
                </td>
              </tr>
            ))}
            {rows.length === 0 && (
              <tr>
                <td colSpan={7} className="py-6 text-center text-sm text-slate-600">
                  No nodes have reported clock telemetry yet — it arrives on the first
                  Discovery check-in / ready heartbeat.
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>
    </section>
  );
}

/** FastFarm's UTC reference clock, rendered live from server_time. */
function ReferenceClock({ serverTime }: { serverTime: string }) {
  const fmt = (iso: string) => {
    const d = new Date(iso);
    const pad = (n: number) => String(n).padStart(2, '0');
    return `${d.getUTCFullYear()}-${pad(d.getUTCMonth() + 1)}-${pad(d.getUTCDate())} ${pad(d.getUTCHours())}:${pad(d.getUTCMinutes())}:${pad(d.getUTCSeconds())}`;
  };
  return (
    <section className={card}>
      <h2 className={cardHeader}>Cluster time reference</h2>
      <div className="flex flex-wrap items-center gap-x-6 gap-y-2 p-4">
        <div className="flex items-center gap-3">
          <span className="inline-flex text-cyan-400">
            <IconClock />
          </span>
          <div>
            <div className="font-mono text-2xl font-semibold tracking-tight text-slate-100 tabular-nums">
              {fmt(serverTime)}
            </div>
            <div className="text-[11px] text-slate-500">UTC — FastFarm host clock (server-computed skew)</div>
          </div>
        </div>
      </div>
    </section>
  );
}

export function TimePage() {
  const time = useQuery(() => getTime(), [], { pollMs: POLL_MS });
  const data = time.data;

  return (
    <div className="space-y-4">
      <div className="flex items-center justify-between">
        <div>
          <h1 className="text-lg font-semibold text-slate-100">Time</h1>
          <p className="text-xs text-slate-500">
            Cluster time source of truth, per-node clock skew, and boot-time time settings.
          </p>
        </div>
        <button className={btn} onClick={time.refresh} aria-label="Refresh">
          <IconRefresh className="size-4" />
          Refresh
        </button>
      </div>

      {time.error && (
        <div className="rounded-xl border border-red-600/40 bg-red-600/10 p-4 text-sm text-red-400">
          {time.error}
        </div>
      )}

      {time.loading && !data && (
        <div className="rounded-xl border border-slate-800 bg-slate-900/50 p-6 text-center text-sm text-slate-500">
          Loading time data…
        </div>
      )}

      {data && (
        <>
          <ReferenceClock serverTime={data.server_time} />
          <div className="grid gap-4 lg:grid-cols-2">
            <UpstreamCard relay={data.relay} upstream={data.upstream} />
            <SettingsCard settings={data.settings} onSaved={time.refresh} />
          </div>
          <ClockTable rows={data.nodes} />
        </>
      )}
    </div>
  );
}
