/**
 * Clustering (/clustering) — Kubernetes cluster bootstrapping, Slice A
 * (docs/PLANS/kubernetes-clustering.md; docs/UI_LAYOUT.md §4.5).
 *
 * The §4.5 flow, for real:
 *   ① create a cluster — name + image picker (the #k8s image);
 *   ② assign nodes — MAC entry + role select, or bulk-add every unassigned
 *      #k8s-tagged node (the first becomes control-plane when the cluster
 *      has none yet; the server enforces the single-CP rule, D4);
 *   ③ watch it form — computed status (D6: control-plane online, workers
 *      joined), Download kubeconfig once the control-plane uploads it (D7),
 *      and join-token rotation (D3).
 *
 * Cluster status is computed server-side (D6) — this page only renders it.
 * There are no cluster events in the Live Feed (core.EventType is frozen).
 */

import { useState } from 'react';
import {
  assignClusterNode,
  createCluster,
  deleteCluster,
  downloadKubeconfig,
  listClusterNodes,
  listClusters,
  listImages,
  listNodes,
  unassignClusterNode,
  updateCluster,
} from '../api/client';
import type { ClusterDTO, ClusterNodeDTO, ClusterRole, ClusterStatus } from '../api/types';
import { CopyButton } from '../components/CopyButton';
import { IconAlert, IconGit, IconPlus, IconRefresh, IconTrash } from '../components/Icons';
import { toast } from '../components/Toast';
import { NodeStatusBadge } from '../components/StatusBadge';
import { useQuery } from '../hooks/useQuery';
import { relTime } from '../lib/format';

/** §3-style cluster status tokens (D6 statuses; UI renders, never computes). */
const CLUSTER_COLORS: Record<ClusterStatus, string> = {
  provisioning: '#D97706', // amber-600 — no members or CP not online
  forming: '#2563EB', // blue-600 — CP online, workers still joining
  ready: '#16A34A', // green-600 — CP online + every worker online
};

function ClusterStatusBadge({ status }: { status: ClusterStatus }) {
  return (
    <span
      className="inline-flex items-center gap-1.5 rounded-full border px-2 py-0.5 text-[11px] font-semibold"
      style={{
        color: CLUSTER_COLORS[status],
        borderColor: `${CLUSTER_COLORS[status]}55`,
        background: `${CLUSTER_COLORS[status]}14`,
      }}
    >
      <span
        className={`inline-block size-1.5 rounded-full ${status === 'forming' ? 'ff-pulse' : ''}`}
        style={{ background: CLUSTER_COLORS[status] }}
      />
      {status}
    </span>
  );
}

function RoleBadge({ role }: { role: ClusterRole }) {
  const cp = role === 'control-plane';
  return (
    <span
      className={`inline-block rounded px-1.5 py-0.5 text-[10px] font-semibold ${
        cp ? 'bg-violet-500/15 text-violet-300' : 'bg-slate-800 text-slate-400'
      }`}
    >
      {cp ? 'control-plane' : 'worker'}
    </span>
  );
}

// ---------------------------------------------------------------------------
// ① Create cluster
// ---------------------------------------------------------------------------

function CreateClusterForm({ onCreated }: { onCreated: (id: string) => void }) {
  const [name, setName] = useState('');
  const [imageId, setImageId] = useState('');
  const [busy, setBusy] = useState(false);
  const images = useQuery(() => listImages(), []);

  // The cluster image: ready + enabled. Sort #k8s-tagged images first so
  // operators see k3s recipes before generic OS images.
  const candidates = (images.data?.images ?? [])
    .filter((i) => i.build_status === 'ready' && i.enabled)
    .sort((a, b) => {
      const ak = a.tags.some((t) => t.tag === '#k8s') ? 0 : 1;
      const bk = b.tags.some((t) => t.tag === '#k8s') ? 0 : 1;
      return ak - bk || a.name.localeCompare(b.name);
    });
  const selectedImage = candidates.find((i) => i.id === imageId);
  const selectedMissingK8s =
    selectedImage !== undefined && !selectedImage.tags.some((t) => t.tag === '#k8s');

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!name.trim() || !imageId || busy) return;
    setBusy(true);
    try {
      const c = await createCluster({ name: name.trim(), image_id: imageId });
      toast(`Cluster "${c.name}" created — assign nodes to boot it`, 'success');
      setName('');
      setImageId('');
      onCreated(c.id);
    } catch (err) {
      toast(err instanceof Error ? err.message : String(err), 'error');
    } finally {
      setBusy(false);
    }
  };

  return (
    <form
      onSubmit={submit}
      className="rounded-xl border border-slate-800 bg-slate-900/50 p-4"
      aria-label="Create cluster"
    >
      <div className="flex flex-wrap items-end gap-3">
        <label className="flex min-w-40 flex-1 flex-col gap-1 text-xs font-medium text-slate-400">
          Cluster name
          <input
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder="e.g. prod-alpha"
            className="rounded-lg border border-slate-700 bg-slate-950 px-3 py-2 text-sm text-slate-100 placeholder:text-slate-600 focus:border-cyan-500 focus:outline-none"
          />
        </label>
        <label className="flex min-w-40 flex-1 flex-col gap-1 text-xs font-medium text-slate-400">
          Image
          <select
            value={imageId}
            onChange={(e) => setImageId(e.target.value)}
            className="rounded-lg border border-slate-700 bg-slate-950 px-3 py-2 text-sm text-slate-100 focus:border-cyan-500 focus:outline-none"
          >
            <option value="">Select image…</option>
            {candidates.map((i) => (
              <option key={i.id} value={i.id}>
                {i.name} ({i.arch}){i.tags.some((t) => t.tag === '#k8s') ? ' · k8s' : ''}
              </option>
            ))}
          </select>
        </label>
        <button
          type="submit"
          disabled={!name.trim() || !imageId || busy}
          className="inline-flex items-center gap-1.5 rounded-lg bg-cyan-600 px-4 py-2 text-sm font-semibold text-white hover:bg-cyan-500 disabled:cursor-not-allowed disabled:bg-slate-800 disabled:text-slate-500"
        >
          <IconPlus /> Create cluster
        </button>
      </div>
      <p className="mt-2 text-[11px] text-slate-500">
        Requires a custom k3s image (with <code className="text-slate-400">k3s</code> and{' '}
        <code className="text-slate-400">k8s-agent</code> baked in — e.g.{' '}
        <code className="text-slate-400">k8s-x86_64</code> from{' '}
        <code className="text-slate-400">svyourmom/fastfarm-images</code>). The built-in{' '}
        <code className="text-slate-400">default</code> image will not form a cluster. A join
        token is generated server-side, and assigning a node pins it to this image automatically.
      </p>
      {selectedMissingK8s && selectedImage && (
        <p className="mt-2 inline-flex items-center gap-1.5 rounded-lg border border-amber-500/30 bg-amber-500/10 px-2.5 py-1.5 text-[11px] text-amber-300">
          <IconAlert />
          <span>
            <strong>{selectedImage.name}</strong> is not tagged{' '}
            <code className="font-mono">#k8s</code> — make sure it includes k3s and k8s-agent, or
            assigned nodes will boot without joining the cluster.
          </span>
        </p>
      )}
    </form>
  );
}

// ---------------------------------------------------------------------------
// ② + ③ Detail: assign members, watch status, kubeconfig, rotate, delete
// ---------------------------------------------------------------------------

function ClusterDetail({
  cluster,
  onChanged,
  onSelect,
}: {
  cluster: ClusterDTO;
  onChanged: () => void;
  onSelect: (id: string | null) => void;
}) {
  const [mac, setMac] = useState('');
  const [role, setRole] = useState<ClusterRole>('worker');
  const [busy, setBusy] = useState(false);
  const members = useQuery(() => listClusterNodes(cluster.id), [cluster.id], {
    pollMs: 10_000,
  });
  const nodes = useQuery(() => listNodes(), [], { pollMs: 15_000 });

  const memberList = members.data?.nodes ?? [];
  const hasCp = memberList.some((m) => m.role === 'control-plane');
  const workerTotal = members.data
    ? memberList.filter((m) => m.role === 'worker').length
    : Math.max(cluster.node_count - (cluster.cp_online ? 1 : 0), 0);

  const assign = async (m: string, r: ClusterRole) => {
    try {
      const res = await assignClusterNode(cluster.id, { mac: m.trim(), role: r });
      toast(`Assigned ${m.trim()} as ${r}`, 'success');
      // K8s clock-skew preflight (docs/DESIGN_SPEC.md §9.2): significant
      // drift on a member warns the operator before k3s bootstraps —
      // etcd quorum and TLS certificate validation degrade well before a
      // full second of skew. The assignment itself succeeded either way.
      if (res.clock_warning) toast(res.clock_warning, 'error');
      members.refresh();
      onChanged();
      return true;
    } catch (err) {
      toast(err instanceof Error ? err.message : String(err), 'error');
      return false;
    }
  };

  const submitAssign = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!mac.trim() || busy) return;
    setBusy(true);
    const ok = await assign(mac, hasCp && role === 'control-plane' ? 'worker' : role);
    if (ok) setMac('');
    setBusy(false);
  };

  // Bulk-add: every #k8s-tagged node not yet a member. The first becomes
  // control-plane when the cluster has none (D4); the server rejects a second
  // CP regardless.
  const bulkAdd = async () => {
    const memberMacs = new Set((members.data?.nodes ?? []).map((m) => m.mac.toLowerCase()));
    const targets = (nodes.data?.nodes ?? []).filter(
      (n) =>
        n.tags.includes('#k8s') &&
        !memberMacs.has(n.mac.toLowerCase()) &&
        n.cluster_id === undefined,
    );
    if (targets.length === 0) {
      toast('No unassigned #k8s-tagged nodes available', 'info');
      return;
    }
    setBusy(true);
    let ok = 0;
    for (const n of targets) {
      const done = await assign(n.mac, hasCp || ok > 0 ? 'worker' : 'control-plane');
      if (done) ok++;
    }
    setBusy(false);
    toast(`Bulk-add done: ${ok}/${targets.length} nodes assigned`, ok > 0 ? 'success' : 'error');
  };

  const fetchKubeconfig = async () => {
    try {
      const blob = await downloadKubeconfig(cluster.id);
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = `${cluster.name}-kubeconfig.yaml`;
      a.click();
      URL.revokeObjectURL(url);
    } catch (err) {
      toast(err instanceof Error ? err.message : String(err), 'error');
    }
  };

  const rotate = async () => {
    if (!window.confirm(`Rotate the join token for "${cluster.name}"? Nodes that re-fetch their config pick up the new token on their next boot.`)) {
      return;
    }
    try {
      const c = await updateCluster(cluster.id, { rotate_token: true });
      toast(`Token rotated — new prefix: ${c.token_prefix ?? '?'}`, 'success');
      onChanged();
    } catch (err) {
      toast(err instanceof Error ? err.message : String(err), 'error');
    }
  };

  const remove = async () => {
    if (!window.confirm(`Delete cluster "${cluster.name}"? Member nodes return to the unassigned pool.`)) {
      return;
    }
    try {
      await deleteCluster(cluster.id);
      toast(`Cluster "${cluster.name}" deleted`, 'success');
      onSelect(null);
      onChanged();
    } catch (err) {
      toast(err instanceof Error ? err.message : String(err), 'error');
    }
  };

  const unassign = async (m: string) => {
    try {
      await unassignClusterNode(cluster.id, m);
      toast(`Unassigned ${m}`, 'success');
      members.refresh();
      onChanged();
    } catch (err) {
      toast(err instanceof Error ? err.message : String(err), 'error');
    }
  };

  return (
    <div className="rounded-xl border border-slate-800 bg-slate-900/50 p-4">
      {/* Status cards (D6 — computed server-side, rendered here) */}
      <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
        <div className="rounded-lg border border-slate-800 bg-slate-950 p-3">
          <div className="text-[10px] font-medium tracking-wide text-slate-500 uppercase">Status</div>
          <div className="mt-1">
            <ClusterStatusBadge status={cluster.status} />
          </div>
        </div>
        <div className="rounded-lg border border-slate-800 bg-slate-950 p-3">
          <div className="text-[10px] font-medium tracking-wide text-slate-500 uppercase">Control-plane</div>
          <div className={`mt-1 text-sm font-semibold ${cluster.cp_online ? 'text-green-400' : 'text-amber-400'}`}>
            {cluster.cp_online ? 'online' : 'not online yet'}
          </div>
        </div>
        <div className="rounded-lg border border-slate-800 bg-slate-950 p-3">
          <div className="text-[10px] font-medium tracking-wide text-slate-500 uppercase">Workers joined</div>
          <div className="mt-1 text-sm font-semibold text-slate-200">
            {cluster.worker_ready}
            <span className="text-slate-500"> / {workerTotal}</span>
          </div>
        </div>
        <div className="rounded-lg border border-slate-800 bg-slate-950 p-3">
          <div className="text-[10px] font-medium tracking-wide text-slate-500 uppercase">Join token</div>
          <div className="mt-1 flex items-center gap-1.5 font-mono text-sm text-slate-200">
            ••••{cluster.token_prefix ?? '????'}
            {cluster.token_prefix && <CopyButton text={cluster.token_prefix} title="Copy token prefix" />}
          </div>
        </div>
      </div>

      {/* Actions */}
      <div className="mt-3 flex flex-wrap items-center gap-2">
        <button
          type="button"
          onClick={fetchKubeconfig}
          disabled={!cluster.has_kubeconfig || busy}
          title={cluster.has_kubeconfig ? 'Download kubeconfig.yaml' : 'Available once the control-plane uploads it'}
          className="rounded-lg bg-slate-800 px-3 py-1.5 text-xs font-semibold text-slate-200 hover:bg-slate-700 disabled:cursor-not-allowed disabled:text-slate-600"
        >
          Download kubeconfig
        </button>
        <button
          type="button"
          onClick={rotate}
          disabled={busy}
          className="inline-flex items-center gap-1.5 rounded-lg bg-slate-800 px-3 py-1.5 text-xs font-semibold text-slate-200 hover:bg-slate-700 disabled:cursor-not-allowed disabled:text-slate-600"
        >
          <IconRefresh /> Rotate token
        </button>
        <button
          type="button"
          onClick={remove}
          disabled={busy}
          className="inline-flex items-center gap-1.5 rounded-lg bg-red-950/60 px-3 py-1.5 text-xs font-semibold text-red-400 hover:bg-red-900/60 disabled:cursor-not-allowed disabled:text-slate-600"
        >
          <IconTrash /> Delete cluster
        </button>
        <span className="ml-auto text-[11px] text-slate-500">
          image: {cluster.image_name ?? '—'} · created {relTime(cluster.created_at)}
        </span>
      </div>

      {/* Assign members */}
      <form onSubmit={submitAssign} className="mt-4 flex flex-wrap items-end gap-2" aria-label="Assign node">
        <label className="flex min-w-44 flex-1 flex-col gap-1 text-[11px] font-medium text-slate-400">
          Node MAC
          <input
            value={mac}
            onChange={(e) => setMac(e.target.value)}
            placeholder="aa:bb:cc:dd:ee:ff"
            className="rounded-lg border border-slate-700 bg-slate-950 px-3 py-1.5 font-mono text-xs text-slate-100 placeholder:text-slate-600 focus:border-cyan-500 focus:outline-none"
          />
        </label>
        <label className="flex flex-col gap-1 text-[11px] font-medium text-slate-400">
          Role
          <select
            value={role}
            onChange={(e) => setRole(e.target.value as ClusterRole)}
            className="rounded-lg border border-slate-700 bg-slate-950 px-3 py-1.5 text-xs text-slate-100 focus:border-cyan-500 focus:outline-none"
          >
            <option value="worker">worker</option>
            <option value="control-plane" disabled={hasCp}>
              control-plane{hasCp ? ' (taken)' : ''}
            </option>
          </select>
        </label>
        <button
          type="submit"
          disabled={!mac.trim() || busy}
          className="rounded-lg bg-cyan-600 px-3 py-1.5 text-xs font-semibold text-white hover:bg-cyan-500 disabled:cursor-not-allowed disabled:bg-slate-800 disabled:text-slate-500"
        >
          Assign
        </button>
        <button
          type="button"
          onClick={bulkAdd}
          disabled={busy}
          className="rounded-lg bg-slate-800 px-3 py-1.5 text-xs font-semibold text-slate-200 hover:bg-slate-700 disabled:cursor-not-allowed disabled:text-slate-600"
          title="Assign every unassigned #k8s-tagged node (first becomes control-plane)"
        >
          Add all #k8s nodes
        </button>
      </form>

      {/* Members */}
      <div className="mt-4 overflow-x-auto">
        <table className="w-full text-left text-xs">
          <thead>
            <tr className="border-b border-slate-800 text-[10px] tracking-wide text-slate-500 uppercase">
              <th className="py-2 pr-3 font-medium">MAC</th>
              <th className="py-2 pr-3 font-medium">Role</th>
              <th className="py-2 pr-3 font-medium">Node</th>
              <th className="py-2 pr-3 font-medium">k3s node</th>
              <th className="py-2 font-medium" aria-label="Actions" />
            </tr>
          </thead>
          <tbody>
            {(members.data?.nodes ?? []).map((m: ClusterNodeDTO) => (
              <tr key={m.mac} className="border-b border-slate-800/60">
                <td className="py-2 pr-3 font-mono text-slate-300">{m.mac}</td>
                <td className="py-2 pr-3">
                  <RoleBadge role={m.role} />
                </td>
                <td className="py-2 pr-3">
                  {m.node ? (
                    <span className="inline-flex items-center gap-1.5">
                      <NodeStatusBadge status={m.node.status} />
                      <span className="text-slate-400">{m.node.hostname}</span>
                      {m.clock_warning && (
                        <span
                          title={m.clock_warning}
                          aria-label="clock skew warning"
                          className="inline-flex text-amber-400"
                        >
                          <IconAlert />
                        </span>
                      )}
                    </span>
                  ) : (
                    <span className="text-slate-600">—</span>
                  )}
                </td>
                <td className="py-2 pr-3 font-mono text-slate-400">{m.node?.k8s_node ?? '—'}</td>
                <td className="py-2 text-right">
                  <button
                    type="button"
                    onClick={() => unassign(m.mac)}
                    disabled={busy}
                    className="rounded px-2 py-1 text-[11px] font-semibold text-slate-400 hover:bg-slate-800 hover:text-red-400 disabled:cursor-not-allowed"
                  >
                    Remove
                  </button>
                </td>
              </tr>
            ))}
            {(members.data?.nodes ?? []).length === 0 && (
              <tr>
                <td colSpan={5} className="py-4 text-center text-slate-500">
                  No members yet — assign nodes above, then PXE-boot them into the cluster image.
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>
    </div>
  );
}

// ---------------------------------------------------------------------------
// Page
// ---------------------------------------------------------------------------

export function ClusteringPage() {
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const clusters = useQuery(() => listClusters(), [], { pollMs: 10_000 });
  const list = clusters.data?.clusters ?? [];
  const selected = list.find((c) => c.id === selectedId) ?? null;

  return (
    <div className="mx-auto flex max-w-5xl flex-col gap-4 py-6">
      <div>
        <h1 className="inline-flex items-center gap-2 text-xl font-bold text-slate-100">
          <IconGit className="text-cyan-400" /> Clustering
        </h1>
        <p className="mt-1 text-sm text-slate-400">
          Boot bare-metal nodes straight into a Kubernetes cluster (k3s). Create a cluster,
          assign nodes by MAC, and watch it form — kubeconfig downloads once the
          control-plane is up.
        </p>
      </div>

      <CreateClusterForm onCreated={(id) => setSelectedId(id)} />

      {clusters.error && (
        <div className="rounded-xl border border-red-900/60 bg-red-950/40 p-4 text-sm text-red-300">
          Failed to load clusters: {clusters.error}
        </div>
      )}

      {/* Cluster list */}
      <div className="grid gap-3 sm:grid-cols-2">
        {list.map((c) => {
          const active = c.id === selectedId;
          return (
            <button
              key={c.id}
              type="button"
              onClick={() => setSelectedId(active ? null : c.id)}
              className={`rounded-xl border p-4 text-left transition-colors ${
                active
                  ? 'border-cyan-600/60 bg-slate-900'
                  : 'border-slate-800 bg-slate-900/50 hover:border-slate-700'
              }`}
            >
              <div className="flex items-center justify-between gap-2">
                <span className="truncate text-sm font-bold text-slate-100">{c.name}</span>
                <ClusterStatusBadge status={c.status} />
              </div>
              <div className="mt-2 flex flex-wrap items-center gap-x-4 gap-y-1 text-[11px] text-slate-400">
                <span>
                  {c.node_count} node{c.node_count === 1 ? '' : 's'}
                </span>
                <span className={c.cp_online ? 'text-green-400' : 'text-amber-400'}>
                  CP {c.cp_online ? 'online' : 'down'}
                </span>
                <span>{c.worker_ready} workers ready</span>
                {c.has_kubeconfig && <span className="text-cyan-400">kubeconfig ✓</span>}
              </div>
            </button>
          );
        })}
        {list.length === 0 && !clusters.loading && (
          <div className="rounded-xl border border-dashed border-slate-800 p-6 text-center text-sm text-slate-500 sm:col-span-2">
            No clusters yet — create one above, then assign #k8s-tagged nodes.
          </div>
        )}
      </div>

      {selected && (
        <ClusterDetail
          cluster={selected}
          onChanged={clusters.refresh}
          onSelect={setSelectedId}
        />
      )}
    </div>
  );
}