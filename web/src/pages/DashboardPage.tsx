/**
 * Dashboard (/) — cluster overview (docs/UI_LAYOUT.md §4).
 *
 * Stat tiles + node table (row click → /inventory?node=<id>) + Live PXE
 * Activity feed in the right column at xl. Empty state when no nodes exist.
 */

import { Link, useNavigate } from 'react-router-dom';
import { listImages, listNodes, pxeHealth } from '../api/client';
import { useQuery } from '../hooks/useQuery';
import { relTime } from '../lib/format';
import { ActivityFeed } from '../components/ActivityFeed';
import { IconChevronRight, IconNetwork, IconServer } from '../components/Icons';
import { NodeStatusBadge } from '../components/StatusBadge';
import { TagList } from '../components/TagPill';

/** Violet cluster pill (Slice A): shown on nodes that belong to a cluster. */
function ClusterBadge({ clusterId, role }: { clusterId: string; role?: string }) {
  return (
    <span className="inline-block rounded bg-violet-500/15 px-1.5 py-0.5 text-[10px] font-semibold text-violet-300">
      {clusterId}
      {role === 'control-plane' ? ' · CP' : role === 'worker' ? ' · worker' : ''}
    </span>
  );
}

function Stat({ label, value, sub, tone }: { label: string; value: string; sub?: string; tone?: string }) {
  return (
    <div className="rounded-xl border border-slate-800 bg-slate-900/50 p-4">
      <div className="text-[11px] font-medium tracking-wide text-slate-500 uppercase">{label}</div>
      <div className="mt-1 text-2xl font-bold" style={tone ? { color: tone } : undefined}>
        {value}
      </div>
      {sub && <div className="mt-0.5 text-xs text-slate-500">{sub}</div>}
    </div>
  );
}

function EmptyState({
  tftpOk,
  httpOk,
  option66,
}: {
  tftpOk: boolean;
  httpOk: boolean;
  option66?: string;
}) {
  return (
    <div className="flex flex-col items-center justify-center rounded-xl border border-dashed border-slate-700 bg-slate-900/30 px-6 py-16 text-center">
      <span className="text-slate-600">
        <IconServer className="!size-10" />
      </span>
      <h2 className="mt-4 text-lg font-semibold text-slate-200">Waiting for your first PXE boot</h2>
      <p className="mt-2 max-w-md text-sm text-slate-400">
        Point a machine's PXE boot at this server (or set DHCP option 66 to{' '}
        {option66 ? (
          <span className="font-mono text-slate-300">{option66}</span>
        ) : (
          "this server's IP"
        )}
        ) and it will appear here automatically after its Discovery OS scan.
      </p>
      <div className="mt-4 flex items-center gap-4 text-xs">
        <span className={tftpOk ? 'text-green-400' : 'text-red-400'}>
          TFTP {tftpOk ? 'listening ✓' : 'not listening ✗'}
        </span>
        <span className={httpOk ? 'text-green-400' : 'text-red-400'}>
          HTTP {httpOk ? 'reachable ✓' : 'not reachable ✗'}
        </span>
      </div>
      <Link
        to="/pxe"
        className="mt-6 inline-flex items-center gap-1.5 rounded-lg bg-cyan-600 px-4 py-2 text-sm font-medium text-white hover:bg-cyan-500"
      >
        <IconNetwork /> PXE setup details
      </Link>
    </div>
  );
}

export function DashboardPage() {
  const navigate = useNavigate();
  const { data: nodeData, loading } = useQuery(listNodes, [], { pollMs: 15_000 });
  const { data: imgData } = useQuery(listImages, [], { pollMs: 30_000 });
  const { data: health } = useQuery(pxeHealth, [], { pollMs: 15_000 });

  const nodes = nodeData?.nodes ?? [];
  const images = imgData?.images ?? [];
  const online = nodes.filter((n) => n.status === 'online').length;
  const booting = nodes.filter((n) => n.status === 'booting' || n.status === 'discovering').length;
  const readyImages = images.filter((i) => i.build_status === 'ready').length;

  return (
    <div className="grid gap-4 xl:grid-cols-[minmax(0,1fr)_360px]">
      <div className="flex min-w-0 flex-col gap-4">
        {/* Stat tiles */}
        <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
          <Stat label="Nodes Online" value={String(online)} sub={`of ${nodes.length} known`} tone={online > 0 ? 'var(--status-online)' : undefined} />
          <Stat label="Provisioning" value={String(booting)} sub="booting / discovering" tone={booting > 0 ? 'var(--status-provisioning)' : undefined} />
          <Stat label="Images Ready" value={`${readyImages}/${images.length}`} sub="build statuses on /images" />
          <Stat
            label="PXE Server"
            value={health?.ip_address ?? '…'}
            sub={health ? `${health.interface} · TFTP ${health.tftp.state}` : 'checking'}
            tone={health?.tftp.state === 'listening' ? 'var(--status-online)' : health ? 'var(--status-danger)' : undefined}
          />
        </div>

        {/* Node table (cards on <md) */}
        {loading && nodes.length === 0 ? (
          <div className="rounded-xl border border-slate-800 bg-slate-900/50 p-8 text-center text-sm text-slate-500">
            Loading nodes…
          </div>
        ) : nodes.length === 0 ? (
          <EmptyState
            tftpOk={health?.tftp.state === 'listening'}
            httpOk={health?.http.state === 'reachable'}
            option66={health?.option_66 || health?.ip_address}
          />
        ) : (
          <div className="overflow-hidden rounded-xl border border-slate-800 bg-slate-900/50">
            <div className="flex items-center justify-between border-b border-slate-800 px-4 py-2.5">
              <h2 className="text-xs font-semibold tracking-wide text-slate-300 uppercase">Nodes</h2>
              <Link to="/inventory" className="text-[11px] text-cyan-400 hover:underline">
                Full inventory →
              </Link>
            </div>

            {/* md+: table */}
            <table className="hidden w-full text-left text-sm md:table">
              <thead>
                <tr className="border-b border-slate-800 text-[11px] tracking-wide text-slate-500 uppercase">
                  <th className="px-4 py-2 font-medium">Node</th>
                  <th className="px-4 py-2 font-medium">Status</th>
                  <th className="px-4 py-2 font-medium">IP</th>
                  <th className="px-4 py-2 font-medium">Tags</th>
                  <th className="px-4 py-2 font-medium">Last Image</th>
                  <th className="px-4 py-2 font-medium">Last Seen</th>
                  <th className="w-8" />
                </tr>
              </thead>
              <tbody>
                {nodes.map((n) => (
                  <tr
                    key={n.id}
                    onClick={() => navigate(`/inventory?node=${encodeURIComponent(n.id)}`)}
                    className="cursor-pointer border-b border-slate-800/60 last:border-0 hover:bg-slate-800/40"
                  >
                    <td className="px-4 py-2.5">
                      <div className="font-medium text-slate-200">{n.hostname ?? n.id}</div>
                      <div className="font-mono text-[10px] text-slate-500">{n.mac}</div>
                      {n.cluster_id && (
                        <div className="mt-0.5">
                          <ClusterBadge clusterId={n.cluster_id} role={n.cluster_role} />
                        </div>
                      )}
                    </td>
                    <td className="px-4 py-2.5">
                      <NodeStatusBadge status={n.status} />
                    </td>
                    <td className="px-4 py-2.5 font-mono text-xs text-slate-400">{n.ip_address ?? '—'}</td>
                    <td className="px-4 py-2.5">
                      <TagList tags={n.tags} manualTags={n.manual_tags} max={3} />
                    </td>
                    <td className="px-4 py-2.5 text-xs text-slate-400">
                      {n.last_booted_image_name ?? '—'}
                    </td>
                    <td className="px-4 py-2.5 text-xs text-slate-500">{relTime(n.last_seen_at)}</td>
                    <td className="px-2 text-slate-600">
                      <IconChevronRight />
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>

            {/* <md: cards */}
            <ul className="flex flex-col gap-2 p-3 md:hidden">
              {nodes.map((n) => (
                <li key={n.id}>
                  <Link
                    to={`/inventory?node=${encodeURIComponent(n.id)}`}
                    className="block rounded-lg border border-slate-800 bg-slate-900 p-3 hover:border-slate-600"
                  >
                    <div className="flex items-center justify-between gap-2">
                      <span className="truncate text-sm font-medium text-slate-200">
                        {n.hostname ?? n.id}
                      </span>
                      <NodeStatusBadge status={n.status} />
                    </div>
                    <div className="mt-1 font-mono text-[10px] text-slate-500">
                      {n.mac} {n.ip_address ? `· ${n.ip_address}` : ''}
                    </div>
                    {n.cluster_id && (
                      <div className="mt-1">
                        <ClusterBadge clusterId={n.cluster_id} role={n.cluster_role} />
                      </div>
                    )}
                    <div className="mt-2">
                      <TagList tags={n.tags} manualTags={n.manual_tags} max={4} />
                    </div>
                    <div className="mt-1.5 text-[11px] text-slate-500">
                      {n.last_booted_image_name ?? 'no image yet'} · seen {relTime(n.last_seen_at)}
                    </div>
                  </Link>
                </li>
              ))}
            </ul>
          </div>
        )}
      </div>

      {/* Feed column — xl only per §4 */}
      <div className="hidden xl:block">
        <div className="sticky top-4 h-[calc(100vh-8rem)]">
          <ActivityFeed />
        </div>
      </div>

      {/* Compact feed under content on smaller screens */}
      <div className="xl:hidden">
        <ActivityFeed compact />
      </div>
    </div>
  );
}