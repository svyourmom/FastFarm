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

import { useEffect, useMemo, useState } from 'react';
import {
  assignClusterNode,
  cancelNodeReboot,
  createCluster,
  deleteCluster,
  downloadKubeconfig,
  listClusterAddons,
  listClusterNodes,
  listClusters,
  listImages,
  listNodes,
  rebootNode,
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
  NodeDTO,
  UpdateClusterAddonRequest,
} from '../api/types';
import { ConfirmDialog } from '../components/ConfirmDialog';
import { CopyButton } from '../components/CopyButton';
import { IconAlert, IconGit, IconPlus, IconRefresh, IconTrash } from '../components/Icons';
import { toast } from '../components/Toast';
import { NodeStatusBadge } from '../components/StatusBadge';
import { useQuery } from '../hooks/useQuery';
import { relTime } from '../lib/format';

/** §3-style cluster status tokens (D6 statuses; UI renders, never computes). */
const CLUSTER_COLORS: Record<ClusterStatus, string> = {
  provisioning: 'var(--status-provisioning)', // no members or CP not online
  forming: 'var(--status-info)', // CP online, workers still joining
  ready: 'var(--status-online)', // CP online + every worker online
};

function ClusterStatusBadge({ status }: { status: ClusterStatus }) {
  const color = CLUSTER_COLORS[status];
  return (
    <span
      className="inline-flex items-center gap-1.5 rounded-full border px-2 py-0.5 text-[11px] font-semibold"
      style={{
        color,
        borderColor: `color-mix(in srgb, ${color} 35%, transparent)`,
        background: `color-mix(in srgb, ${color} 12%, transparent)`,
      }}
    >
      <span
        className={`inline-block size-1.5 rounded-full ${status === 'forming' ? 'ff-pulse' : ''}`}
        style={{ background: color }}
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
  disabled: 'var(--status-offline)', // off
  pending: 'var(--status-provisioning)', // config changed, agent has not synced yet
  installing: 'var(--status-info)', // HelmChart released but not Available
  ready: 'var(--status-online)', // operator Available + GPUs allocatable
  degraded: 'var(--status-danger)', // install/reconcile failure (message explains)
};

function AddonStatusPill({ status }: { status: AddonStatus }) {
  const color = ADDON_STATUS_COLORS[status];
  return (
    <span
      className="inline-flex items-center gap-1.5 rounded-full border px-2 py-0.5 text-[11px] font-semibold"
      style={{
        color,
        borderColor: `color-mix(in srgb, ${color} 35%, transparent)`,
        background: `color-mix(in srgb, ${color} 12%, transparent)`,
      }}
    >
      <span
        className={`inline-block size-1.5 rounded-full ${status === 'installing' || status === 'pending' ? 'ff-pulse' : ''}`}
        style={{ background: color }}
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

type DraftEntry = {
  selected: boolean;
  role: ClusterRole;
  imageId: string;
};

type ClusterRebootTarget =
  | { mode: 'single'; nodeId: string; label: string }
  | { mode: 'pending'; targets: Array<{ nodeId: string; mac: string }> };

function gpuImageForNode(n: NodeDTO, k8sImgs: ImageDTO[]): string {
  const desiredTags: string[] = [];
  if (n.tags.includes('#nvdriver')) desiredTags.push('#nvdriver');
  if (n.tags.includes('#nvidia')) desiredTags.push('#nvidia');
  if (n.tags.includes('#amd')) desiredTags.push('#amd');
  for (const gpuTag of desiredTags) {
    const match = k8sImgs.find(
      (i) =>
        i.tags.some((t) => t.tag === '#k8s') &&
        i.tags.some((t) => t.tag === gpuTag) &&
        (!n.arch || !i.arch || i.arch === n.arch),
    );
    if (match) return match.id;
  }
  return '';
}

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
  const [showManualMac, setShowManualMac] = useState(false);
  const [draft, setDraft] = useState<Record<string, DraftEntry>>({});
  const [busy, setBusy] = useState(false);
  const [rebootBusy, setRebootBusy] = useState(false);
  const [rebootTarget, setRebootTarget] = useState<ClusterRebootTarget | null>(null);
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

  const memberMacs = useMemo(
    () => new Set(memberList.map((m) => m.mac.toLowerCase())),
    [memberList],
  );

  // Unassigned discovered nodes (excludes all cluster members so assigned
  // rows stay unique in the Members table).
  const unassignedNodes = useMemo(
    () =>
      (nodes.data?.nodes ?? [])
        .filter((n) => !n.cluster_id && !memberMacs.has(n.mac.toLowerCase()))
        .sort((a, b) => (a.hostname ?? a.mac).localeCompare(b.hostname ?? b.mac)),
    [nodes.data, memberMacs],
  );

  // Enabled #k8s images for per-node overrides. Pending/building recipes
  // build on demand; ready recipes retain precedence for GPU auto-selection.
  const k8sImages = useMemo(
    () =>
      (images.data?.images ?? [])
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
        }),
    [images.data],
  );

  const imagesById = useMemo(
    () => new Map((images.data?.images ?? []).map((i) => [i.id, i])),
    [images.data],
  );

  // Reset picker & manual form when switching clusters.
  useEffect(() => {
    setDraft({});
    setMac('');
    setOverrideImage('');
    setShowManualMac(false);
    setRebootTarget(null);
  }, [cluster.id]);

  // Polling-safe draft maintenance (D3): prune MACs that became members or
  // disappeared without clobbering active operator edits. Also demote any
  // draft control-plane once the cluster gains a CP.
  useEffect(() => {
    const valid = new Set(unassignedNodes.map((n) => n.mac.toLowerCase()));
    setDraft((prev) => {
      let changed = false;
      const next: Record<string, DraftEntry> = {};
      for (const [k, entry] of Object.entries(prev)) {
        if (!valid.has(k)) {
          changed = true;
          continue;
        }
        if (hasCp && entry.role === 'control-plane') {
          changed = true;
          next[k] = { ...entry, role: 'worker' };
        } else {
          next[k] = entry;
        }
      }
      return changed ? next : prev;
    });
  }, [unassignedNodes, hasCp]);

  // The discovered node behind the typed manual MAC, when known — drives the
  // GPU-image auto-highlight (D5) below.
  const macNode = (nodes.data?.nodes ?? []).find(
    (n) => n.mac.toLowerCase() === mac.trim().toLowerCase(),
  );

  useEffect(() => {
    if (!macNode) return;
    const matchId = gpuImageForNode(macNode, k8sImages);
    if (matchId) setOverrideImage(matchId);
  }, [macNode?.mac]);

  const toggleDraftNode = (n: NodeDTO) => {
    const key = n.mac.toLowerCase();
    setDraft((prev) => {
      const existing = prev[key];
      const nextSelected = !(existing?.selected ?? false);
      if (!nextSelected) {
        return {
          ...prev,
          [key]: {
            selected: false,
            role: existing?.role ?? 'worker',
            imageId: existing?.imageId ?? '',
          },
        };
      }
      const otherHasCp = Object.entries(prev).some(
        ([k, v]) => k !== key && v.selected && v.role === 'control-plane',
      );
      const nextRole: ClusterRole =
        existing?.role === 'control-plane' && !hasCp && !otherHasCp
          ? 'control-plane'
          : !hasCp && !otherHasCp
            ? 'control-plane'
            : 'worker';
      const nextImage =
        existing !== undefined
          ? existing.imageId
          : nextRole === 'worker'
            ? gpuImageForNode(n, k8sImages)
            : '';
      return {
        ...prev,
        [key]: { selected: true, role: nextRole, imageId: nextImage },
      };
    });
  };

  const selectDraftBatch = (targets: NodeDTO[]) => {
    if (targets.length === 0) return;
    const defaultCp = !hasCp
      ? (targets.find((n) => !n.tags.includes('#nvidia') && !n.tags.includes('#amd')) ?? targets[0])
      : undefined;
    const cpKey = defaultCp?.mac.toLowerCase();
    setDraft(() => {
      const next: Record<string, DraftEntry> = {};
      for (const n of targets) {
        const key = n.mac.toLowerCase();
        const nextRole: ClusterRole = cpKey === key ? 'control-plane' : 'worker';
        const nextImage = nextRole === 'worker' ? gpuImageForNode(n, k8sImages) : '';
        next[key] = { selected: true, role: nextRole, imageId: nextImage };
      }
      return next;
    });
  };

  const setDraftRole = (n: NodeDTO, nextRole: ClusterRole) => {
    if (hasCp && nextRole === 'control-plane') return;
    const key = n.mac.toLowerCase();
    setDraft((prev) => {
      const next: Record<string, DraftEntry> = { ...prev };
      if (nextRole === 'control-plane') {
        for (const [k, entry] of Object.entries(next)) {
          if (k !== key && entry.role === 'control-plane') {
            next[k] = { ...entry, role: 'worker' };
          }
        }
      }
      const existing = next[key];
      let imageId = existing?.imageId ?? '';
      if (nextRole === 'worker' && imageId === '') {
        imageId = gpuImageForNode(n, k8sImages);
      } else if (nextRole === 'control-plane' && imageId !== '' && imageId === gpuImageForNode(n, k8sImages)) {
        imageId = '';
      }
      next[key] = { selected: true, role: nextRole, imageId };
      return next;
    });
  };

  const setDraftImage = (n: NodeDTO, imageId: string) => {
    const key = n.mac.toLowerCase();
    setDraft((prev) => {
      const existing = prev[key];
      const otherHasCp = Object.entries(prev).some(
        ([k, v]) => k !== key && v.selected && v.role === 'control-plane',
      );
      const nextRole: ClusterRole =
        existing?.role ?? (!hasCp && !otherHasCp ? 'control-plane' : 'worker');
      return {
        ...prev,
        [key]: { selected: true, role: nextRole, imageId },
      };
    });
  };

  const selectedUnassigned = unassignedNodes.filter((n) => draft[n.mac.toLowerCase()]?.selected);
  const k8sTaggedUnassigned = unassignedNodes.filter((n) => n.tags.includes('#k8s'));

  const assign = async (m: string, r: ClusterRole, imageId?: string, silent = false) => {
    try {
      const res = await assignClusterNode(cluster.id, {
        mac: m.trim(),
        role: r,
        ...(imageId ? { image_id: imageId } : {}),
      });
      if (!silent) toast(`Assigned ${m.trim()} as ${r}`, 'success');
      if (res.clock_warning) toast(res.clock_warning, 'error');
      return { ok: true as const };
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      if (!silent) toast(message, 'error');
      return { ok: false as const, error: message };
    }
  };

  const assignSelected = async () => {
    if (selectedUnassigned.length === 0 || busy) return;
    setBusy(true);
    // Assign any chosen control-plane first, then workers (D4).
    const ordered = [...selectedUnassigned].sort((a, b) => {
      const ar = draft[a.mac.toLowerCase()]?.role === 'control-plane' ? 0 : 1;
      const br = draft[b.mac.toLowerCase()]?.role === 'control-plane' ? 0 : 1;
      return ar - br;
    });
    let okCount = 0;
    let firstErr = '';
    const assignedKeys = new Set<string>();
    for (const n of ordered) {
      const key = n.mac.toLowerCase();
      const entry = draft[key];
      const chosenRole: ClusterRole =
        hasCp && entry?.role === 'control-plane' ? 'worker' : (entry?.role ?? 'worker');
      const res = await assign(n.mac, chosenRole, entry?.imageId || undefined, true);
      if (res.ok) {
        okCount++;
        assignedKeys.add(key);
      } else if (!firstErr) {
        firstErr = res.error;
      }
    }
    if (assignedKeys.size > 0) {
      setDraft((prev) => {
        const next: Record<string, DraftEntry> = {};
        for (const [k, v] of Object.entries(prev)) {
          if (!assignedKeys.has(k)) next[k] = v;
        }
        return next;
      });
    }
    members.refresh();
    nodes.refresh();
    onChanged();
    setBusy(false);
    if (okCount > 0) {
      toast(`Assigned ${okCount}/${ordered.length} node${ordered.length === 1 ? '' : 's'}`, 'success');
    }
    if (firstErr) {
      toast(
        okCount > 0
          ? `${ordered.length - okCount} failed: ${firstErr}`
          : firstErr,
        'error',
      );
    }
  };

  const submitAssign = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!mac.trim() || busy) return;
    setBusy(true);
    const res = await assign(mac, hasCp && role === 'control-plane' ? 'worker' : role, overrideImage || undefined);
    if (res.ok) {
      setMac('');
      setOverrideImage('');
      members.refresh();
      nodes.refresh();
      onChanged();
    }
    setBusy(false);
  };

  // Online members not yet running their assigned cluster image and not
  // already queued for reboot (D5).
  const pendingRebootMembers = memberList.filter((m) => {
    if (!m.node || m.node.status !== 'online' || m.node.reboot_requested) return false;
    const effImgId = m.image_id || cluster.image_id || '';
    return effImgId !== '' && m.node.last_booted_image_id !== effImgId;
  });

  const confirmReboot = async () => {
    if (!rebootTarget || rebootBusy) return;
    setRebootBusy(true);
    try {
      if (rebootTarget.mode === 'single') {
        await rebootNode(rebootTarget.nodeId);
        toast(`OS reboot queued for ${rebootTarget.label} (≤30s)`, 'success');
      } else {
        let ok = 0;
        let firstErr = '';
        for (const t of rebootTarget.targets) {
          try {
            await rebootNode(t.nodeId);
            ok++;
          } catch (err) {
            if (!firstErr) firstErr = err instanceof Error ? err.message : String(err);
          }
        }
        if (ok > 0) {
          toast(`Queued OS reboot for ${ok}/${rebootTarget.targets.length} nodes`, 'success');
        }
        if (firstErr) {
          toast(ok > 0 ? `${rebootTarget.targets.length - ok} failed: ${firstErr}` : firstErr, 'error');
        }
      }
      setRebootTarget(null);
      members.refresh();
      nodes.refresh();
      onChanged();
    } catch (err) {
      toast(err instanceof Error ? err.message : 'Failed to queue OS reboot', 'error');
    } finally {
      setRebootBusy(false);
    }
  };

  const cancelMemberReboot = async (nodeId: string) => {
    if (rebootBusy) return;
    setRebootBusy(true);
    try {
      await cancelNodeReboot(nodeId);
      toast('OS reboot cancelled', 'success');
      members.refresh();
      nodes.refresh();
      onChanged();
    } catch (err) {
      toast(err instanceof Error ? err.message : 'Failed to cancel OS reboot', 'error');
    } finally {
      setRebootBusy(false);
    }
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
      nodes.refresh();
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
  // image without a matching GPU driver tag (e.g. the plain Alpine k8s image).
  // For NVIDIA, both #nvidia (k8s-nvidia) and #nvdriver (k8s-nvdriver) satisfy
  // the check so opt-in nvdriver images don't need #nvidia in image.yaml.
  const memberImageWarning = (
    tag: '#nvidia' | '#amd',
    acceptedImageTags: readonly string[],
    recipe: string,
  ): string | undefined => {
    const offenders = memberList.filter((m) => {
      if (!m.node?.tags.includes(tag)) return false;
      const img = imagesById.get(m.image_id || m.node.pinned_image_id || cluster.image_id || '');
      return img !== undefined && !img.tags.some((t) => acceptedImageTags.includes(t.tag));
    });
    if (offenders.length === 0) return undefined;
    const verb = offenders.length === 1 ? 'boots' : 'boot';
    return `${offenders.length} ${tag}-tagged member${offenders.length === 1 ? '' : 's'} ${verb} an image without a ${acceptedImageTags.join(' / ')} tag — switch them to ${recipe} (per-node image override above) or the operator will find no GPUs.`;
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
        {pendingRebootMembers.length > 0 && (
          <button
            type="button"
            onClick={() =>
              setRebootTarget({
                mode: 'pending',
                targets: pendingRebootMembers.map((m) => ({
                  nodeId: m.node!.id,
                  mac: m.mac,
                })),
              })
            }
            disabled={busy || rebootBusy}
            title="Queue an in-band OS reboot for Online members not yet running their assigned cluster image"
            className="rounded-lg bg-amber-600/20 px-3 py-1.5 text-xs font-semibold text-amber-200 ring-1 ring-amber-500/40 hover:bg-amber-600/30 disabled:cursor-not-allowed disabled:opacity-50"
          >
            Reboot pending ({pendingRebootMembers.length})
          </button>
        )}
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

      {/* Add nodes — direct multi-select picker of unassigned discovered nodes */}
      <div className="mt-4 rounded-lg border border-slate-800 bg-slate-950/70 p-3">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h2 className="text-xs font-bold tracking-wide text-slate-300 uppercase">Add nodes</h2>
            <p className="text-[11px] text-slate-500">
              Select unassigned nodes directly — assignment pins their image automatically (no manual{' '}
              <code className="font-mono text-slate-400">#k8s</code> tag required).
            </p>
          </div>
          <div className="flex flex-wrap items-center gap-1.5">
            <button
              type="button"
              onClick={() => selectDraftBatch(unassignedNodes)}
              disabled={busy || unassignedNodes.length === 0}
              className="rounded-lg border border-slate-700 px-2.5 py-1 text-[11px] font-medium text-slate-300 hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-40"
            >
              Select all
            </button>
            <button
              type="button"
              onClick={() => selectDraftBatch(k8sTaggedUnassigned)}
              disabled={busy || k8sTaggedUnassigned.length === 0}
              title="Select every unassigned #k8s-tagged node"
              className="rounded-lg border border-slate-700 px-2.5 py-1 text-[11px] font-medium text-slate-300 hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-40"
            >
              Select #k8s
            </button>
            <button
              type="button"
              onClick={() => setDraft({})}
              disabled={busy || selectedUnassigned.length === 0}
              className="rounded-lg border border-slate-700 px-2.5 py-1 text-[11px] font-medium text-slate-400 hover:bg-slate-800 hover:text-slate-200 disabled:cursor-not-allowed disabled:opacity-40"
            >
              Clear
            </button>
            <button
              type="button"
              onClick={() => void assignSelected()}
              disabled={busy || selectedUnassigned.length === 0}
              className="rounded-lg bg-cyan-600 px-3 py-1 text-xs font-semibold text-white hover:bg-cyan-500 disabled:cursor-not-allowed disabled:bg-slate-800 disabled:text-slate-500"
            >
              Assign selected ({selectedUnassigned.length})
            </button>
          </div>
        </div>

        {unassignedNodes.length === 0 ? (
          <p className="mt-3 text-center text-xs text-slate-500">
            All discovered nodes are assigned to clusters.
          </p>
        ) : (
          <div className="mt-3 flex flex-col divide-y divide-slate-800/70 rounded-lg border border-slate-800 bg-slate-950">
            {unassignedNodes.map((n) => {
              const key = n.mac.toLowerCase();
              const entry = draft[key];
              const isSelected = Boolean(entry?.selected);
              const rowRole: ClusterRole = entry?.role ?? 'worker';
              const rowImageId = entry?.imageId ?? '';
              const effImgId = rowImageId || cluster.image_id || '';
              const effImg = effImgId ? imagesById.get(effImgId) : undefined;
              const archMismatch = Boolean(n.arch && effImg?.arch && n.arch !== effImg.arch);
              const badges = n.tags.filter(
                (t) => t === '#nvidia' || t === '#nvdriver' || t === '#amd' || t === '#k8s',
              );

              return (
                <div
                  key={n.id}
                  className={`flex flex-wrap items-center gap-2.5 px-3 py-2 text-xs ${
                    isSelected ? 'bg-cyan-500/5' : ''
                  }`}
                >
                  <input
                    type="checkbox"
                    checked={isSelected}
                    disabled={busy}
                    aria-label={`Select ${n.mac}`}
                    onChange={() => toggleDraftNode(n)}
                    className="size-3.5 rounded border-slate-600 bg-slate-900 text-cyan-500 focus:ring-cyan-500"
                  />
                  <div className="min-w-36 flex-1">
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="font-medium text-slate-200">{n.hostname ?? n.id}</span>
                      <NodeStatusBadge status={n.status} />
                      {n.arch && (
                        <span className="rounded bg-slate-800 px-1.5 py-0.5 font-mono text-[10px] text-slate-400">
                          {n.arch}
                        </span>
                      )}
                      {badges.map((tag) => (
                        <span
                          key={tag}
                          className="rounded-full border border-cyan-500/30 bg-cyan-500/10 px-1.5 py-0.5 font-mono text-[10px] text-cyan-300"
                        >
                          {tag}
                        </span>
                      ))}
                    </div>
                    <div className="font-mono text-[10px] text-slate-500">{n.mac}</div>
                    {archMismatch && effImg && (
                      <div className="mt-1 inline-flex items-center gap-1 text-[10px] text-amber-300">
                        <IconAlert className="!size-3" />
                        <span>
                          arch mismatch: node {n.arch} vs image {effImg.arch}
                        </span>
                      </div>
                    )}
                  </div>
                  <select
                    aria-label={`Role for ${n.mac}`}
                    value={rowRole}
                    disabled={busy}
                    onChange={(e) => setDraftRole(n, e.target.value as ClusterRole)}
                    className="rounded-lg border border-slate-700 bg-slate-900 px-2 py-1 text-xs text-slate-100 focus:border-cyan-500 focus:outline-none"
                  >
                    <option value="worker">worker</option>
                    <option value="control-plane" disabled={hasCp}>
                      control-plane{hasCp ? ' (taken)' : ''}
                    </option>
                  </select>
                  <select
                    aria-label={`Image for ${n.mac}`}
                    value={rowImageId}
                    disabled={busy}
                    onChange={(e) => setDraftImage(n, e.target.value)}
                    className="min-w-44 rounded-lg border border-slate-700 bg-slate-900 px-2 py-1 text-xs text-slate-100 focus:border-cyan-500 focus:outline-none"
                    title="Boot image for this member (defaults to the cluster image)"
                  >
                    <option value="">Cluster default ({cluster.image_name ?? '—'})</option>
                    {k8sImages.map((i) => (
                      <option key={i.id} value={i.id}>
                        {i.name}
                        {i.tags.some((t) => t.tag === '#nvidia') ? ' · nvidia' : ''}
                        {i.tags.some((t) => t.tag === '#nvdriver') ? ' · nvdriver' : ''}
                        {i.tags.some((t) => t.tag === '#amd') ? ' · amd' : ''}
                        {imageBuildSuffix(i)}
                      </option>
                    ))}
                  </select>
                </div>
              );
            })}
          </div>
        )}

        {/* Collapsible manual MAC fallback for pre-seeded / not-yet-discovered MACs */}
        <div className="mt-2.5">
          <button
            type="button"
            onClick={() => setShowManualMac((v) => !v)}
            className="text-[11px] font-semibold text-slate-400 hover:text-slate-200"
            aria-expanded={showManualMac}
          >
            {showManualMac ? '▾' : '▸'} Enter MAC manually
          </button>
          {showManualMac && (
            <form onSubmit={submitAssign} className="mt-2 flex flex-wrap items-end gap-2" aria-label="Assign node">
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
                      {i.tags.some((t) => t.tag === '#nvdriver') ? ' · nvdriver' : ''}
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
            </form>
          )}
        </div>
      </div>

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
                  <div className="inline-flex items-center justify-end gap-1.5">
                    {m.node?.reboot_requested ? (
                      <>
                        <span className="rounded-full border border-amber-500/40 bg-amber-500/10 px-2 py-0.5 text-[10px] font-medium text-amber-300">
                          Queued (≤30s)
                        </span>
                        <button
                          type="button"
                          onClick={() => void cancelMemberReboot(m.node!.id)}
                          disabled={busy || rebootBusy}
                          className="rounded px-2 py-1 text-[11px] font-semibold text-slate-300 hover:bg-slate-800 disabled:cursor-not-allowed"
                        >
                          Cancel
                        </button>
                      </>
                    ) : m.node?.status === 'online' ? (
                      <button
                        type="button"
                        onClick={() =>
                          setRebootTarget({
                            mode: 'single',
                            nodeId: m.node!.id,
                            label: m.node!.hostname ?? m.mac,
                          })
                        }
                        disabled={busy || rebootBusy}
                        className="rounded border border-slate-700 px-2 py-1 text-[11px] font-medium text-slate-300 hover:bg-slate-800 disabled:cursor-not-allowed"
                      >
                        Reboot OS
                      </button>
                    ) : null}
                    <button
                      type="button"
                      onClick={() => unassign(m.mac)}
                      disabled={busy}
                      className="rounded px-2 py-1 text-[11px] font-semibold text-slate-400 hover:bg-slate-800 hover:text-red-400 disabled:cursor-not-allowed"
                    >
                      Remove
                    </button>
                  </div>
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
              imageWarning={
                nvAddon.enabled
                  ? memberImageWarning(
                      '#nvidia',
                      ['#nvidia', '#nvdriver'],
                      'k8s-nvidia-x86_64 or k8s-nvdriver-x86_64',
                    )
                  : undefined
              }
              onSaved={onAddonSaved}
            />
          )}
          {amdAddon && (
            <AddonCard
              clusterId={cluster.id}
              addon={amdAddon}
              vendor="amd"
              imageWarning={
                amdAddon.enabled ? memberImageWarning('#amd', ['#amd'], 'k8s-rocm-x86_64') : undefined
              }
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

      <ConfirmDialog
        open={rebootTarget !== null}
        title={
          rebootTarget?.mode === 'pending'
            ? rebootTarget.targets.length === 1
              ? 'Reboot 1 cluster node (in-band)?'
              : `Reboot ${rebootTarget.targets.length} cluster nodes (in-band)?`
            : 'Reboot OS (in-band)?'
        }
        body={
          rebootTarget?.mode === 'pending'
            ? `Queue a soft in-band OS reboot via each node's fastfarm-ready heartbeat agent (runs within ≤30 s; no SSH or IPMI/BMC used) for ${rebootTarget.targets.length} Online member${rebootTarget.targets.length === 1 ? '' : 's'} not yet running their assigned cluster image.`
            : "Queue a soft in-band OS reboot via the node's fastfarm-ready heartbeat agent (runs within ≤30 s; no SSH or IPMI/BMC used). The node will PXE-boot into its assigned cluster image."
        }
        confirmLabel="Reboot OS"
        busy={rebootBusy}
        onConfirm={() => void confirmReboot()}
        onCancel={() => setRebootTarget(null)}
      />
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
          select nodes to assign and reboot, and watch it form — kubeconfig downloads once the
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
            No clusters yet — create one above, then select nodes to assign.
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