/**
 * Clustering (/clustering) — Kubernetes cluster bootstrapping, Slice A +
 * GPU operators (docs/PLANS/kubernetes-clustering.md,
 * docs/PLANS/kubernetes-gpu-operators.md; docs/UI_LAYOUT.md §4.5).
 *
 * The §4.5 flow, for real:
 *   ① create a cluster — name + image picker (the #k8s image);
 *   ② assign nodes — MAC entry + role select (+ optional per-node image
 *      override, Slice B D5), or bulk-add every unassigned #k8s-tagged node
 *      (the first becomes control-plane when the cluster has none yet; the
 *      server enforces the single-CP rule, D4);
 *   ③ watch it form — computed status (D6: control-plane online, workers
 *      joined), Download kubeconfig once the control-plane uploads it (D7),
 *      and join-token rotation (D3);
 *   ④ GPU operators (Slice B) — hardware-detection banner, NVIDIA CUDA /
 *      AMD ROCm operator cards (enable toggle, status pill, driver mode,
 *      Helm values override) driven by the CP agent's add-on telemetry.
 *
 * Cluster status is computed server-side (D6) — this page only renders it.
 * There are no cluster events in the Live Feed (core.EventType is frozen).
 */

import { useEffect, useState } from 'react';
import {
  assignClusterNode,
  createCluster,
  deleteCluster,
  downloadKubeconfig,
  listClusterAddons,
  listClusterNodes,
  listClusters,
  listImages,
  listNodes,
  unassignClusterNode,
  updateCluster,
  updateClusterAddon,
} from '../api/client';
import type {
  AddonDriverMode,
  AddonStatus,
  ClusterAddonDTO,
  ClusterAddonID,
  ClusterDTO,
  ClusterNodeDTO,
  ClusterRole,
  ClusterStatus,
  ImageDTO,
  UpdateClusterAddonRequest,
} from '../api/types';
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
// GPU operator add-ons (Slice B, docs/PLANS/kubernetes-gpu-operators.md)
// ---------------------------------------------------------------------------

/** Add-on status tokens (core.AddonStatus; the CP agent reports, UI renders). */
const ADDON_STATUS_COLORS: Record<AddonStatus, string> = {
  disabled: '#64748B', // slate-500 — off
  pending: '#D97706', // amber-600 — config changed, agent has not synced yet
  installing: '#2563EB', // blue-600 — HelmChart released but not Available
  ready: '#16A34A', // green-600 — operator Available + GPUs allocatable
  degraded: '#DC2626', // red-600 — install/reconcile failure (message explains)
};

function AddonStatusPill({ status }: { status: AddonStatus }) {
  return (
    <span
      className="inline-flex items-center gap-1.5 rounded-full border px-2 py-0.5 text-[11px] font-semibold"
      style={{
        color: ADDON_STATUS_COLORS[status],
        borderColor: `${ADDON_STATUS_COLORS[status]}55`,
        background: `${ADDON_STATUS_COLORS[status]}14`,
      }}
    >
      <span
        className={`inline-block size-1.5 rounded-full ${status === 'installing' || status === 'pending' ? 'ff-pulse' : ''}`}
        style={{ background: ADDON_STATUS_COLORS[status] }}
      />
      {status}
    </span>
  );
}

/** Driver-mode choices per vendor (Slice B D3; recommended first). */
const DRIVER_MODES: Record<'nvidia' | 'amd', { value: AddonDriverMode; label: string }[]> = {
  nvidia: [
    { value: 'preinstalled', label: 'Pre-installed host driver (Recommended)' },
    { value: 'operator', label: 'Operator-managed' },
  ],
  amd: [
    { value: 'in-tree', label: 'In-tree amdgpu (Recommended)' },
    { value: 'kmm', label: 'KMM out-of-tree' },
  ],
};

function AddonCard({
  clusterId,
  addon,
  vendor,
  imageWarning,
  onSaved,
}: {
  clusterId: string;
  addon: ClusterAddonDTO;
  vendor: 'nvidia' | 'amd';
  /** non-empty when enabled while GPU-tagged members boot an image lacking the vendor tag */
  imageWarning?: string;
  onSaved: () => void;
}) {
  const isNv = vendor === 'nvidia';
  const title = isNv ? 'NVIDIA GPU Operator (CUDA)' : 'AMD GPU Operator (ROCm)';
  const resource = isNv ? 'nvidia.com/gpu' : 'amd.com/gpu';
  const [busy, setBusy] = useState(false);
  const [showAdvanced, setShowAdvanced] = useState(false);
  const [valuesDraft, setValuesDraft] = useState(addon.values_yaml ?? '');

  // Re-seed the values editor only when the saved values or target addon
  // change — NOT on every 30s CP status poll (which bumps updated_at and
  // would wipe unsaved edits mid-typing).
  useEffect(() => {
    setValuesDraft(addon.values_yaml ?? '');
  }, [addon.values_yaml, clusterId, addon.addon_id]);

  const patch = async (body: UpdateClusterAddonRequest, msg: string) => {
    setBusy(true);
    try {
      await updateClusterAddon(clusterId, addon.addon_id, body);
      toast(msg, 'success');
      onSaved();
    } catch (err) {
      toast(err instanceof Error ? err.message : String(err), 'error');
    } finally {
      setBusy(false);
    }
  };

  const valuesDirty = valuesDraft !== (addon.values_yaml ?? '');

  return (
    <div className="flex flex-col gap-3 rounded-lg border border-slate-800 bg-slate-950 p-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="text-xs font-bold text-slate-100">{title}</div>
        <AddonStatusPill status={addon.status} />
      </div>

      <div className="flex flex-wrap items-center gap-2">
        <button
          type="button"
          onClick={() =>
            patch(
              { enabled: !addon.enabled },
              addon.enabled
                ? `${title} disabled — manifests removed on the next CP sync`
                : `${title} enabled — the control-plane installs it on its next sync`,
            )
          }
          disabled={busy}
          className={`rounded-lg px-3 py-1.5 text-xs font-semibold disabled:cursor-not-allowed ${
            addon.enabled
              ? 'bg-slate-800 text-slate-200 hover:bg-slate-700'
              : 'bg-cyan-600 text-white hover:bg-cyan-500'
          }`}
        >
          {addon.enabled ? 'Disable' : 'Enable'}
        </button>
        {addon.enabled && addon.gpu_capacity > 0 && (
          <span className="rounded-full border border-green-500/40 bg-green-500/10 px-2 py-0.5 font-mono text-[11px] text-green-300">
            {addon.gpu_capacity} × {resource}
          </span>
        )}
      </div>

      {addon.status_message && (
        <p
          className={`text-[11px] ${addon.status === 'degraded' ? 'text-red-300' : 'text-slate-400'}`}
          title={addon.status_message}
        >
          {addon.status_message}
        </p>
      )}

      <label className="flex flex-col gap-1 text-[11px] font-medium text-slate-400">
        GPU driver mode
        <select
          value={addon.driver_mode}
          disabled={busy}
          onChange={(e) =>
            patch({ driver_mode: e.target.value as AddonDriverMode }, `${title}: driver mode → ${e.target.value}`)
          }
          className="rounded-lg border border-slate-700 bg-slate-950 px-2 py-1.5 text-xs text-slate-100 focus:border-cyan-500 focus:outline-none disabled:cursor-not-allowed"
        >
          {DRIVER_MODES[vendor].map((m) => (
            <option key={m.value} value={m.value}>
              {m.label}
            </option>
          ))}
        </select>
      </label>

      {imageWarning && (
        <p className="inline-flex items-start gap-1.5 rounded-lg border border-amber-500/30 bg-amber-500/10 px-2.5 py-1.5 text-[11px] text-amber-300">
          <IconAlert />
          <span>{imageWarning}</span>
        </p>
      )}

      <div>
        <button
          type="button"
          onClick={() => setShowAdvanced((v) => !v)}
          className="text-[11px] font-semibold text-slate-400 hover:text-slate-200"
          aria-expanded={showAdvanced}
        >
          {showAdvanced ? '▾' : '▸'} Advanced Helm values (values.yaml)
        </button>
        {showAdvanced && (
          <div className="mt-2 flex flex-col gap-2">
            <textarea
              value={valuesDraft}
              onChange={(e) => setValuesDraft(e.target.value)}
              spellCheck={false}
              rows={6}
              placeholder={isNv ? '# e.g. time-slicing or MIG config\n# tool: repository' : '# e.g. operator.defaultRT\n# cert-manager overrides'}
              className="w-full rounded-lg border border-slate-700 bg-slate-950 px-2 py-1.5 font-mono text-[11px] text-slate-100 placeholder:text-slate-600 focus:border-cyan-500 focus:outline-none"
            />
            <div className="flex items-center gap-2">
              <button
                type="button"
                disabled={busy || !valuesDirty}
                onClick={() => patch({ values_yaml: valuesDraft }, `${title}: Helm values saved`)}
                className="rounded-lg bg-slate-800 px-3 py-1 text-[11px] font-semibold text-slate-200 hover:bg-slate-700 disabled:cursor-not-allowed disabled:text-slate-600"
              >
                Save values
              </button>
              {valuesDirty && (
                <button
                  type="button"
                  onClick={() => setValuesDraft(addon.values_yaml ?? '')}
                  className="text-[11px] text-slate-500 hover:text-slate-300"
                >
                  Revert
                </button>
              )}
              <span className="text-[10px] text-slate-600">Merged over the curated defaults; ≤ 32 KB, validated YAML.</span>
            </div>
          </div>
        )}
      </div>
    </div>
  );
}

// ---------------------------------------------------------------------------
// ① Create cluster
// ---------------------------------------------------------------------------

function imageBuildSuffix(image: ImageDTO): string {
  if (image.build_status === 'pending') return ' (not built — builds on demand)';
  if (image.build_status === 'building') return ' (building…)';
  if (image.build_queued && image.build_status === 'ready') return ' (rebuild queued)';
  return '';
}

function CreateClusterForm({ onCreated }: { onCreated: (id: string) => void }) {
  const [name, setName] = useState('');
  const [imageId, setImageId] = useState('');
  const [busy, setBusy] = useState(false);
  const images = useQuery(() => listImages(), []);

  // The cluster image may still be building. Sort #k8s-tagged images first,
  // then ready recipes, so existing ready choices keep their prior precedence.
  const candidates = (images.data?.images ?? [])
    .filter(
      (i) =>
        i.enabled &&
        (i.build_status === 'ready' || i.build_status === 'pending' || i.build_status === 'building'),
    )
    .sort((a, b) => {
      const ak = a.tags.some((t) => t.tag === '#k8s') ? 0 : 1;
      const bk = b.tags.some((t) => t.tag === '#k8s') ? 0 : 1;
      const ar = a.build_status === 'ready' ? 0 : 1;
      const br = b.build_status === 'ready' ? 0 : 1;
      return ak - bk || ar - br || a.name.localeCompare(b.name);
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
                {imageBuildSuffix(i)}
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
  // Per-node boot image override (Slice B D5): "" = the cluster default.
  const [overrideImage, setOverrideImage] = useState('');
  const [busy, setBusy] = useState(false);
  const members = useQuery(() => listClusterNodes(cluster.id), [cluster.id], {
    pollMs: 10_000,
  });
  const nodes = useQuery(() => listNodes(), [], { pollMs: 15_000 });
  const addons = useQuery(() => listClusterAddons(cluster.id), [cluster.id], {
    pollMs: 15_000,
  });
  const images = useQuery(() => listImages(), [], { pollMs: 60_000 });

  const memberList = members.data?.nodes ?? [];
  const hasCp = memberList.some((m) => m.role === 'control-plane');
  const cpOSOnline = memberList.some((m) => m.role === 'control-plane' && m.node?.status === 'online');
  const workerTotal = members.data
    ? memberList.filter((m) => m.role === 'worker').length
    : null;

  // Enabled #k8s images for the per-node override. Pending/building recipes
  // build on demand; ready recipes retain precedence for GPU auto-highlight.
  const k8sImages = (images.data?.images ?? [])
    .filter(
      (i) =>
        i.enabled &&
        (i.build_status === 'ready' || i.build_status === 'pending' || i.build_status === 'building') &&
        i.tags.some((t) => t.tag === '#k8s'),
    )
    .sort((a, b) => {
      const ar = a.build_status === 'ready' ? 0 : 1;
      const br = b.build_status === 'ready' ? 0 : 1;
      return ar - br || a.name.localeCompare(b.name);
    });

  // The discovered node behind the typed MAC, when known — drives the
  // GPU-image auto-highlight (D5) below.
  const macNode = (nodes.data?.nodes ?? []).find(
    (n) => n.mac.toLowerCase() === mac.trim().toLowerCase(),
  );
  const macGpuTag = macNode?.tags.includes('#nvidia')
    ? '#nvidia'
    : macNode?.tags.includes('#amd')
      ? '#amd'
      : undefined;

  // Auto-highlight the matching #k8s + #nvidia / #amd recipe when a
  // discovered GPU node's MAC is entered (the operator can still change it).
  // Keyed on the MAC only: re-running on every poll must not fight a manual
  // dropdown change.
  useEffect(() => {
    if (!macGpuTag) return;
    const match = k8sImages.find(
      (i) => i.tags.some((t) => t.tag === '#k8s') && i.tags.some((t) => t.tag === macGpuTag),
    );
    if (match) setOverrideImage(match.id);
  }, [macNode?.mac]);

  const assign = async (m: string, r: ClusterRole, imageId?: string) => {
    try {
      const res = await assignClusterNode(cluster.id, {
        mac: m.trim(),
        role: r,
        ...(imageId ? { image_id: imageId } : {}),
      });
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
    const ok = await assign(mac, hasCp && role === 'control-plane' ? 'worker' : role, overrideImage || undefined);
    if (ok) {
      setMac('');
      setOverrideImage('');
    }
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

  // --- GPU operator wiring (Slice B) ----------------------------------------
  const addonList = addons.data ?? [];
  const nvAddon = addonList.find((a) => a.addon_id === 'nvidia-gpu-operator');
  const amdAddon = addonList.find((a) => a.addon_id === 'amd-gpu-operator');

  const enableAddon = async (addonId: ClusterAddonID, title: string) => {
    try {
      await updateClusterAddon(cluster.id, addonId, { enabled: true });
      toast(`${title} enabled — the control-plane installs it on its next sync`, 'success');
      addons.refresh();
      onChanged();
    } catch (err) {
      toast(err instanceof Error ? err.message : String(err), 'error');
    }
  };

  // Inline warning (D5): an enabled operator whose GPU-tagged members boot an
  // image without the matching tag (e.g. the plain Alpine k8s image).
  const imagesById = new Map((images.data?.images ?? []).map((i) => [i.id, i]));
  const memberImageWarning = (tag: '#nvidia' | '#amd', recipe: string): string | undefined => {
    const offenders = memberList.filter((m) => {
      if (!m.node?.tags.includes(tag)) return false;
      const img = imagesById.get(m.node.pinned_image_id ?? cluster.image_id ?? '');
      return img !== undefined && !img.tags.some((t) => t.tag === tag);
    });
    if (offenders.length === 0) return undefined;
    return `${offenders.length} ${tag}-tagged member${offenders.length === 1 ? '' : 's'} boot an image without the ${tag} tag — switch them to ${recipe} (per-node image override above) or the operator will find no GPUs.`;
  };

  const onAddonSaved = () => {
    addons.refresh();
    onChanged();
  };

  return (
    <div className="rounded-xl border border-slate-800 bg-slate-900/50 p-4">
      {/* Hardware detection banner (Slice B D4): GPU-tagged members present
          while the matching operator is still off — one click to enable. */}
      {(cluster.nvidia_nodes ?? 0) > 0 && nvAddon && !nvAddon.enabled && (
        <div className="mb-3 flex flex-wrap items-center gap-2 rounded-lg border border-cyan-500/40 bg-cyan-500/10 px-3 py-2 text-xs text-cyan-200">
          <IconAlert />
          <span>
            {cluster.nvidia_nodes} member{cluster.nvidia_nodes === 1 ? '' : 's'} tagged{' '}
            <code className="font-mono">#nvidia</code> — the NVIDIA GPU Operator is disabled.
          </span>
          <button
            type="button"
            onClick={() => enableAddon('nvidia-gpu-operator', 'NVIDIA GPU Operator')}
            className="ml-auto rounded-lg bg-cyan-600 px-3 py-1 text-[11px] font-semibold text-white hover:bg-cyan-500"
          >
            Enable
          </button>
        </div>
      )}
      {(cluster.amd_nodes ?? 0) > 0 && amdAddon && !amdAddon.enabled && (
        <div className="mb-3 flex flex-wrap items-center gap-2 rounded-lg border border-cyan-500/40 bg-cyan-500/10 px-3 py-2 text-xs text-cyan-200">
          <IconAlert />
          <span>
            {cluster.amd_nodes} member{cluster.amd_nodes === 1 ? '' : 's'} tagged{' '}
            <code className="font-mono">#amd</code> — the AMD GPU Operator is disabled.
          </span>
          <button
            type="button"
            onClick={() => enableAddon('amd-gpu-operator', 'AMD GPU Operator')}
            className="ml-auto rounded-lg bg-cyan-600 px-3 py-1 text-[11px] font-semibold text-white hover:bg-cyan-500"
          >
            Enable
          </button>
        </div>
      )}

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
            {cluster.cp_online ? 'k3s ready' : cpOSOnline ? 'waiting for k3s' : 'not online yet'}
          </div>
        </div>
        <div className="rounded-lg border border-slate-800 bg-slate-950 p-3">
          <div className="text-[10px] font-medium tracking-wide text-slate-500 uppercase">Workers joined</div>
          <div className="mt-1 text-sm font-semibold text-slate-200">
            {cluster.worker_ready}
            <span className="text-slate-500"> / {workerTotal ?? '—'}</span>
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
        <label className="flex min-w-44 flex-1 flex-col gap-1 text-[11px] font-medium text-slate-400">
          Image override
          <select
            value={overrideImage}
            onChange={(e) => setOverrideImage(e.target.value)}
            className="rounded-lg border border-slate-700 bg-slate-950 px-3 py-1.5 text-xs text-slate-100 focus:border-cyan-500 focus:outline-none"
            title="Boot this member with a different #k8s image than the cluster default (Slice B D5)"
          >
            <option value="">Cluster default ({cluster.image_name ?? '—'})</option>
            {k8sImages.map((i) => (
              <option key={i.id} value={i.id}>
                {i.name}
                {i.tags.some((t) => t.tag === '#nvidia') ? ' · nvidia' : ''}
                {i.tags.some((t) => t.tag === '#amd') ? ' · amd' : ''}
                {imageBuildSuffix(i)}
              </option>
            ))}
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
              <th className="py-2 pr-3 font-medium">Image</th>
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
                <td className="py-2 pr-3 font-mono text-slate-400">
                  {m.image_name ?? m.node?.pinned_image_name ?? cluster.image_name ?? '—'}
                </td>
                <td className="py-2 pr-3 font-mono text-slate-400">
                  {m.node?.k8s_node ? (
                    <span className="inline-flex items-center gap-1.5">
                      <span>{m.node.k8s_node}</span>
                      <span
                        className={`rounded-full border px-1.5 py-0.5 font-sans text-[10px] ${
                          m.node.k8s_ready
                            ? 'border-green-500/40 bg-green-500/10 text-green-300'
                            : 'border-amber-500/40 bg-amber-500/10 text-amber-300'
                        }`}
                      >
                        {m.node.k8s_ready ? 'ready' : 'joining'}
                      </span>
                    </span>
                  ) : m.node?.status === 'online' ? (
                    <span className="inline-flex items-center gap-1.5">
                      <span>—</span>
                      <span className="font-sans text-[10px] text-slate-500">waiting for k3s</span>
                    </span>
                  ) : (
                    <span>—</span>
                  )}
                </td>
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
                <td colSpan={6} className="py-4 text-center text-slate-500">
                  No members yet — assign nodes above, then PXE-boot them into the cluster image.
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>

      {/* GPU operators (Slice B): curated NVIDIA CUDA / AMD ROCm add-ons.
          The CP agent reconciles the rendered manifests and reports states;
          this section renders them and patches the config back. */}
      <div className="mt-4">
        <h2 className="text-xs font-bold tracking-wide text-slate-300 uppercase">GPU operators</h2>
        {addons.error && (
          <p className="mt-2 text-[11px] text-red-300">Failed to load add-ons: {addons.error}</p>
        )}
        <div className="mt-2 grid gap-3 sm:grid-cols-2">
          {nvAddon && (
            <AddonCard
              clusterId={cluster.id}
              addon={nvAddon}
              vendor="nvidia"
              imageWarning={nvAddon.enabled ? memberImageWarning('#nvidia', 'k8s-nvidia-x86_64') : undefined}
              onSaved={onAddonSaved}
            />
          )}
          {amdAddon && (
            <AddonCard
              clusterId={cluster.id}
              addon={amdAddon}
              vendor="amd"
              imageWarning={amdAddon.enabled ? memberImageWarning('#amd', 'k8s-rocm-x86_64') : undefined}
              onSaved={onAddonSaved}
            />
          )}
          {!addons.data && !addons.error && (
            <div className="rounded-lg border border-dashed border-slate-800 p-4 text-center text-[11px] text-slate-500 sm:col-span-2">
              Loading add-on state…
            </div>
          )}
        </div>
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
                  CP {c.cp_online ? 'k3s ready' : 'waiting'}
                </span>
                <span>{c.worker_ready} workers ready</span>
                {c.has_kubeconfig && <span className="text-cyan-400">kubeconfig ✓</span>}
                {(() => {
                  // Compact GPU badge (Slice B D4): allocatable GPUs summed
                  // over the cluster's add-ons, shown once anything is live.
                  const gpuTotal = (c.addons ?? []).reduce((s, a) => s + (a.gpu_capacity ?? 0), 0);
                  const anyEnabled = (c.addons ?? []).some((a) => a.enabled);
                  if (gpuTotal === 0 && !anyEnabled) return null;
                  return (
                    <span className="rounded-full border border-green-500/40 bg-green-500/10 px-1.5 py-0.5 font-mono text-[10px] text-green-300">
                      {gpuTotal > 0 ? `${gpuTotal} × GPU` : 'GPU ops on'}
                    </span>
                  );
                })()}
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