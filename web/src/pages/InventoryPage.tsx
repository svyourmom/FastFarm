/**
 * Inventory (/inventory) — hardware inventory table + Node Inspector drawer
 * (docs/UI_LAYOUT.md §4.3). Deep-linkable via ?node=<id> (dashboard rows link
 * here); closing the drawer clears the search param.
 */

import { useEffect, useMemo, useRef, useState } from 'react';
import { useSearchParams } from 'react-router-dom';
import {
  cancelNodeReboot,
  deleteNode,
  getNode,
  listImages,
  listNodes,
  listPlugins,
  patchNode,
  rebootNode,
} from '../api/client';
import type { InventoryImportResultDTO, NodeDTO, PluginDTO } from '../api/types';
import { useQuery } from '../hooks/useQuery';
import { bytes, linkSpeed, mibToGiB, relTime } from '../lib/format';
import { ConfirmDialog } from '../components/ConfirmDialog';
import { CopyButton } from '../components/CopyButton';
import { ExportInventoryModal, ImportInventoryModal } from '../components/InventoryYamlModals';
import { IconTrash, IconX } from '../components/Icons';
import { NodePluginActions, PluginsStatusCard } from '../components/PluginActions';
import { NodeStatusBadge } from '../components/StatusBadge';
import { TagList, TagPill } from '../components/TagPill';
import { toast } from '../components/Toast';

/** Accelerator summary from PCI devices (class 0x03xx = 3D/display controllers). */
function gpus(n: NodeDTO): string {
  const gpus = n.hardware?.pci_devices.filter((p) => p.class === '0x0302' || p.class === '0x0300') ?? [];
  if (gpus.length === 0) return '—';
  const counts = new Map<string, number>();
  for (const g of gpus) counts.set(g.summary, (counts.get(g.summary) ?? 0) + 1);
  return [...counts.entries()].map(([s, c]) => `${c}× ${s.replace(/^NVIDIA |^AMD /, '')}`).join(', ');
}

function storage(n: NodeDTO): string {
  const devs = n.hardware?.block_devices ?? [];
  if (devs.length === 0) return '—';
  const total = devs.reduce((s, d) => s + d.size_bytes, 0);
  const nvme = devs.filter((d) => d.transport === 'nvme').length;
  return `${bytes(total)}${nvme ? ` (${nvme}× nvme)` : ''}`;
}

const preseededTitle = 'Pre-seeded — awaits first Discovery PXE boot';
const rebootUnavailableTitle =
  'In-band OS reboot requires an Online node; use a BMC/IPMI plugin or physical power cycle for offline/hung nodes.';

function PreseededDash() {
  return <span title={preseededTitle}>—</span>;
}

/** Lightweight per-boot NVIDIA UEFI Unlocker verdict badge (docs/UEFI_UNLOCKER.md). */
function NvUnlockVerdictBadge({ status, detail }: { status?: string; detail?: string }) {
  if (!status) return null;
  const styles: Record<string, string> = {
    unlocked: 'border-green-500/40 bg-green-500/10 text-green-300',
    partial: 'border-amber-500/40 bg-amber-500/10 text-amber-300',
    locked: 'border-red-500/40 bg-red-500/10 text-red-300',
    error: 'border-red-500/40 bg-red-500/10 text-red-300',
  };
  const labels: Record<string, string> = {
    unlocked: 'Unlocked',
    partial: 'Partial unlock',
    locked: 'Locked',
    error: 'Unlock error',
  };
  return (
    <span
      title={detail || `nv-unlock: ${status}`}
      className={`inline-flex items-center rounded-full border px-2 py-0.5 text-[10px] font-medium ${
        styles[status] ?? 'border-slate-700 bg-slate-800/60 text-slate-300'
      }`}
    >
      {labels[status] ?? `nv-unlock: ${status}`}
    </span>
  );
}

// --- Node Inspector Drawer ------------------------------------------------------

function NodeDrawer({
  nodeId,
  plugins,
  onPluginsChanged,
  onNodeChanged,
  onClose,
}: {
  nodeId: string;
  plugins: PluginDTO[];
  onPluginsChanged: () => void;
  onNodeChanged: () => void;
  onClose: () => void;
}) {
  const { data: node, loading, refresh } = useQuery(() => getNode(nodeId), [nodeId], { pollMs: 15_000 });
  const { data: imgData } = useQuery(listImages, [], { pollMs: 30_000 });
  const [hostname, setHostname] = useState<string | null>(null);
  const [tagInput, setTagInput] = useState('');
  const [deleting, setDeleting] = useState(false);
  const [confirmOpen, setConfirmOpen] = useState(false);
  const [rebootConfirmOpen, setRebootConfirmOpen] = useState(false);
  const [rebootBusy, setRebootBusy] = useState(false);
  const [bmcIp, setBmcIp] = useState('');
  const [bmcUser, setBmcUser] = useState('');
  const [bmcPassword, setBmcPassword] = useState('');
  const [bmcConfigured, setBmcConfigured] = useState(false);
  const [bmcSaving, setBmcSaving] = useState(false);
  const [unlockerIni, setUnlockerIni] = useState('');
  const [unlockerIniSaving, setUnlockerIniSaving] = useState(false);
  const [unlockerIniErr, setUnlockerIniErr] = useState<string | null>(null);

  const hasBmcPlugin = plugins.some((p) => p.needs_bmc_creds);
  const hasExistingBmcData = Boolean(
    node && (node.bmc_ip || node.bmc_user || node.has_bmc_password),
  );
  const showBmcSection = hasBmcPlugin || hasExistingBmcData;

  const showUnlockerSection = Boolean(
    node &&
      node.arch === 'x86_64' &&
      ((node.unlocker_families?.length ?? 0) > 0 ||
        node.nv_unlock_status ||
        node.unlocker_tx_ini ||
        node.tags.includes('#nv-unlock') ||
        node.tags.includes('#no-nv-unlock')),
  );

  const selectableImages = (imgData?.images ?? []).filter(
    (i) => i.enabled && (i.build_status === 'ready' || i.build_status === 'pending' || i.build_status === 'building'),
  );

  // Keep local BMC IP/user synced when switching nodes or when those fields
  // change on the server, without letting a password-only update (e.g. Clear)
  // clobber in-progress IP/user edits.
  useEffect(() => {
    if (!node) {
      setBmcIp('');
      setBmcUser('');
      return;
    }
    setBmcIp(node.bmc_ip ?? '');
    setBmcUser(node.bmc_user ?? '');
  }, [node?.id, node?.bmc_ip, node?.bmc_user]);

  // Keep the write-only password out of the form whenever the node or stored
  // password status changes.
  useEffect(() => {
    if (!node) {
      setBmcPassword('');
      setBmcConfigured(false);
      return;
    }
    setBmcPassword('');
    setBmcConfigured(node.has_bmc_password);
  }, [node?.id, node?.has_bmc_password]);

  useEffect(() => {
    setUnlockerIni(node?.unlocker_tx_ini ?? '');
    setUnlockerIniErr(null);
  }, [node?.id, node?.unlocker_tx_ini]);

  const saveUnlockerIni = async (value: string) => {
    if (!node || unlockerIniSaving) return;
    setUnlockerIniSaving(true);
    setUnlockerIniErr(null);
    try {
      await patchNode(nodeId, { unlocker_tx_ini: value });
      toast(value.trim() ? 'Per-node tx.ini override saved' : 'Per-node tx.ini override cleared', 'success');
      refresh();
      onNodeChanged();
    } catch (e) {
      const msg = e instanceof Error ? e.message : 'Failed to save tx.ini override';
      setUnlockerIniErr(msg);
      toast(msg, 'error');
    } finally {
      setUnlockerIniSaving(false);
    }
  };

  const toggleNvUnlockTag = () => {
    if (!node) return;
    const hasTag = node.manual_tags.includes('#nv-unlock');
    const next = hasTag
      ? node.manual_tags.filter((t) => t !== '#nv-unlock')
      : [...node.manual_tags.filter((t) => t !== '#no-nv-unlock'), '#nv-unlock'];
    void apply(
      { manual_tags: next },
      hasTag ? 'Removed #nv-unlock tag' : 'Added #nv-unlock tag (takes effect on next PXE boot)',
    );
  };

  const saveBmc = async () => {
    if (!node || bmcSaving) return;
    setBmcSaving(true);
    const patch: Parameters<typeof patchNode>[1] = {
      bmc_ip: bmcIp,
      bmc_user: bmcUser,
    };
    // An empty password means "leave the stored secret unchanged". Clear is a
    // separate explicit action which sends the contract's empty-string clear.
    if (bmcPassword !== '') patch.bmc_password = bmcPassword;
    try {
      const updated = await patchNode(nodeId, patch);
      setBmcConfigured(updated.has_bmc_password);
      setBmcPassword('');
      toast('BMC settings saved', 'success');
      refresh();
      onNodeChanged();
    } catch (e) {
      toast(e instanceof Error ? e.message : 'Failed to save BMC settings', 'error');
    } finally {
      setBmcSaving(false);
    }
  };

  const clearBmcPassword = async () => {
    if (!node || bmcSaving) return;
    setBmcSaving(true);
    try {
      await patchNode(nodeId, { bmc_password: '' });
      setBmcPassword('');
      setBmcConfigured(false);
      toast('BMC password cleared', 'success');
      refresh();
      onNodeChanged();
    } catch (e) {
      toast(e instanceof Error ? e.message : 'Failed to clear BMC password', 'error');
    } finally {
      setBmcSaving(false);
    }
  };

  const apply = async (patch: Parameters<typeof patchNode>[1], msg: string) => {
    try {
      await patchNode(nodeId, patch);
      toast(msg, 'success');
      refresh();
      onNodeChanged();
    } catch (e) {
      toast(e instanceof Error ? e.message : 'Update failed', 'error');
    }
  };

  const addTag = () => {
    if (!node) return;
    const raw = tagInput.trim().toLowerCase();
    if (!raw) return;
    const tag = raw.startsWith('#') ? raw : `#${raw}`;
    if (node.manual_tags.includes(tag) || node.auto_tags.includes(tag)) {
      setTagInput('');
      return;
    }
    void apply({ manual_tags: [...node.manual_tags, tag] }, `Tag ${tag} added`);
    setTagInput('');
  };

  const removeTag = (tag: string) => {
    if (!node) return;
    void apply({ manual_tags: node.manual_tags.filter((t) => t !== tag) }, `Tag ${tag} removed`);
  };

  const doDelete = async () => {
    setDeleting(true);
    try {
      await deleteNode(nodeId);
      toast(`Node ${nodeId} deleted — will re-discover on next PXE boot`, 'success');
      setConfirmOpen(false);
      onClose();
    } catch (e) {
      toast(e instanceof Error ? e.message : 'Failed to delete node', 'error');
    } finally {
      setDeleting(false);
    }
  };

  const requestReboot = async () => {
    if (rebootBusy) return;
    setRebootBusy(true);
    try {
      await rebootNode(nodeId);
      setRebootConfirmOpen(false);
      toast('OS reboot queued (≤30s)', 'success');
      refresh();
      onNodeChanged();
    } catch (e) {
      toast(e instanceof Error ? e.message : 'Failed to queue OS reboot', 'error');
    } finally {
      setRebootBusy(false);
    }
  };

  const cancelReboot = async () => {
    if (rebootBusy) return;
    setRebootBusy(true);
    try {
      await cancelNodeReboot(nodeId);
      toast('OS reboot cancelled', 'success');
      refresh();
      onNodeChanged();
    } catch (e) {
      toast(e instanceof Error ? e.message : 'Failed to cancel OS reboot', 'error');
    } finally {
      setRebootBusy(false);
    }
  };

  const section = 'border-t border-slate-800 px-4 py-3';
  const sectionTitle = 'mb-2 text-[11px] font-semibold tracking-wide text-slate-500 uppercase';
  const input =
    'rounded-lg border border-slate-700 bg-slate-950 px-2.5 py-1.5 text-sm text-slate-200 focus:border-cyan-500 focus:outline-none';
  const miniTable = 'w-full text-left text-xs';
  const th = 'py-1 pr-3 font-medium text-slate-500';
  const td = 'py-1 pr-3 text-slate-300';

  return (
    <div className="fixed inset-0 z-50 flex justify-end bg-black/60" onClick={onClose}>
      <aside
        className="flex h-full w-full flex-col border-l border-slate-700 bg-slate-900 shadow-2xl sm:w-[520px]"
        onClick={(e) => e.stopPropagation()}
        role="dialog"
        aria-modal="true"
        aria-label={`Node inspector ${nodeId}`}
      >
        <header className="flex items-center gap-2 px-4 py-3">
          <div className="min-w-0">
            <h2 className="truncate text-sm font-semibold text-slate-100">
              NODE INSPECTOR: {node?.hostname ?? nodeId}
            </h2>
            <p className="font-mono text-[10px] text-slate-500">{node?.mac ?? nodeId}</p>
          </div>
          <button
            type="button"
            onClick={onClose}
            aria-label="Close inspector"
            className="ml-auto rounded p-1.5 text-slate-400 hover:bg-slate-800 hover:text-slate-200"
          >
            <IconX />
          </button>
        </header>

        <div className="min-h-0 flex-1 overflow-y-auto">
          {loading || !node ? (
            <p className="p-4 text-sm text-slate-500">Loading node…</p>
          ) : (
            <>
              <div className="px-4 py-3">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="text-xs text-slate-500">Status:</span>
                  <NodeStatusBadge status={node.status} />
                  <NvUnlockVerdictBadge status={node.nv_unlock_status} detail={node.nv_unlock_detail} />
                </div>
                {node.arch === '' && (
                  <p className="mt-2 text-xs text-slate-500" title={preseededTitle}>
                    {preseededTitle}
                  </p>
                )}
                <div className="mt-2 flex items-center gap-1 text-xs">
                  <span className="w-8 text-slate-500">IP:</span>
                  <span className="font-mono text-slate-300">{node.ip_address ?? '—'}</span>
                  {node.ip_address && <CopyButton text={node.ip_address} title={`Copy ssh ${node.ip_address}`} />}
                </div>
                <div className="mt-1 flex items-center gap-1 text-xs">
                  <span className="w-8 text-slate-500">MAC:</span>
                  <span className="font-mono text-slate-300">{node.mac}</span>
                  <CopyButton text={node.mac} title="Copy MAC" />
                </div>
                <div className="mt-1 text-xs text-slate-500">
                  last seen {relTime(node.last_seen_at)} · created {relTime(node.created_at)}
                </div>
              </div>

              {/* Controls */}
              <div className={section}>
                <h3 className={sectionTitle}>Controls</h3>
                <div className="flex flex-col gap-2.5">
                  <div className="flex items-center gap-2">
                    <span className="w-24 shrink-0 text-xs text-slate-500">Hostname</span>
                    <input
                      className={`${input} min-w-0 flex-1`}
                      value={hostname ?? node.hostname ?? ''}
                      onChange={(e) => setHostname(e.target.value)}
                      placeholder="(unset)"
                    />
                    <button
                      type="button"
                      className="rounded-lg border border-slate-700 px-2.5 py-1.5 text-xs text-slate-300 hover:bg-slate-800"
                      onClick={() => {
                        void apply({ hostname: hostname ?? '' }, 'Hostname saved');
                        setHostname(null);
                      }}
                    >
                      Save
                    </button>
                  </div>
                  <div className="flex items-center gap-2">
                    <span className="w-24 shrink-0 text-xs text-slate-500">Pin Image</span>
                    <select
                      aria-label="Pin Image"
                      className={`${input} min-w-0 flex-1`}
                      value={node.pinned_image_id ?? ''}
                      onChange={(e) => {
                        const id = e.target.value;
                        const selected = (imgData?.images ?? []).find((i) => i.id === id);
                        const message = !id
                          ? 'Unpinned — back to tag scoring'
                          : selected?.build_status === 'pending'
                            ? `Pinned to ${selected.name} — on-demand build queued`
                            : selected?.build_status === 'building'
                              ? `Pinned to ${selected.name} — build in progress`
                              : `Pinned to ${selected?.name ?? id}`;
                        void apply({ pinned_image_id: id }, message);
                      }}
                    >
                      <option value="">Auto (Tag Scoring)</option>
                      {selectableImages.map((i) => (
                        <option key={i.id} value={i.id}>
                          {i.name}
                          {i.is_default ? ' (default)' : ''}
                          {i.build_status === 'pending' ? ' (not built — builds on demand)' : ''}
                          {i.build_status === 'building' ? ' (building…)' : ''}
                          {i.build_queued && i.build_status === 'ready' ? ' (rebuild queued)' : ''}
                        </option>
                      ))}
                    </select>
                  </div>
                  {node.pending_pinned_image && (
                    <div className="flex items-center gap-2 rounded-lg border border-amber-900/50 bg-amber-950/20 px-2.5 py-2">
                      <span className="min-w-0 flex-1 font-mono text-xs text-amber-300">
                        pending: {node.pending_pinned_image}
                      </span>
                      <button
                        type="button"
                        aria-label={`Clear pending pin ${node.pending_pinned_image}`}
                        className="rounded-lg border border-amber-700/50 px-2 py-1 text-xs text-amber-200 hover:bg-amber-900/30"
                        onClick={() => void apply({ pending_pinned_image: '' }, 'Pending image pin cleared')}
                      >
                        Clear
                      </button>
                    </div>
                  )}
                  <div className="flex items-center gap-2">
                    <span className="w-24 shrink-0 text-xs text-slate-500">Boot State</span>
                    <select
                      className={`${input} min-w-0 flex-1`}
                      value={node.status === 'disabled' ? 'disabled' : 'enabled'}
                      onChange={(e) => {
                        if (e.target.value === 'disabled') {
                          void apply({ status: 'disabled' }, 'PXE boot disabled — node exits iPXE to local disk');
                        } else {
                          // Re-enabling a disabled node returns it to 'discovering'
                          // (the only legal exit from disabled in core.CanTransition).
                          void apply(
                            { status: 'discovering' },
                            'PXE boot re-enabled — node returns to discovering until its next boot',
                          );
                        }
                      }}
                    >
                      <option value="enabled">Enabled</option>
                      <option value="disabled">Disabled</option>
                    </select>
                  </div>
                  {node.status === 'disabled' && (
                    <p className="text-[11px] text-slate-500">
                      Disabled nodes skip PXE provisioning; re-enabling returns them to discovering
                      until the next boot.
                    </p>
                  )}
                  <div className="mt-1 flex items-center gap-2 border-t border-slate-800 pt-2.5">
                    <span className="w-24 shrink-0 text-xs text-slate-500">OS Reboot</span>
                    {node.reboot_requested ? (
                      <>
                        <span className="min-w-0 flex-1 rounded-full bg-amber-500/10 px-2 py-0.5 text-xs text-amber-300 ring-1 ring-amber-500/30">
                          OS reboot queued (≤30s)
                        </span>
                        <button
                          type="button"
                          disabled={rebootBusy}
                          onClick={() => void cancelReboot()}
                          className="shrink-0 rounded-lg border border-amber-700/50 px-2.5 py-1.5 text-xs text-amber-200 hover:bg-amber-900/30 disabled:opacity-50"
                        >
                          Cancel
                        </button>
                      </>
                    ) : (
                      <button
                        type="button"
                        title={node.status !== 'online' ? rebootUnavailableTitle : undefined}
                        disabled={node.status !== 'online' || rebootBusy}
                        onClick={() => setRebootConfirmOpen(true)}
                        className="rounded-lg border border-cyan-700/50 px-2.5 py-1.5 text-xs font-medium text-cyan-300 hover:bg-cyan-900/30 disabled:cursor-not-allowed disabled:opacity-40"
                      >
                        Reboot OS
                      </button>
                    )}
                  </div>
                  <p className="text-[11px] text-slate-500">
                    Soft in-band fastfarm-ready reboot; not a BMC/IPMI power action.
                  </p>
                </div>
              </div>

              {/* Out-of-band management */}
              {showBmcSection && (
                <section className={section} aria-label="Out-of-Band / BMC">
                  <h3 className={sectionTitle}>Out-of-Band / BMC</h3>
                  {!hasBmcPlugin && hasExistingBmcData && (
                    <p className="mb-2 text-[11px] text-slate-500">
                      No BMC plugin is currently registered; existing BMC settings remain editable so you can review or clear them.
                    </p>
                  )}
                  <form
                    onSubmit={(event) => {
                      event.preventDefault();
                      void saveBmc();
                    }}
                  >
                    <div className="grid grid-cols-[90px_minmax(0,1fr)] items-center gap-2">
                      <label htmlFor="bmc-ip" className="text-xs text-slate-500">BMC IP</label>
                      <input
                        id="bmc-ip"
                        className={`${input} min-w-0`}
                        value={bmcIp}
                        onChange={(event) => setBmcIp(event.target.value)}
                        placeholder="192.168.1.50"
                        autoComplete="off"
                      />
                      <label htmlFor="bmc-user" className="text-xs text-slate-500">BMC Username</label>
                      <input
                        id="bmc-user"
                        className={`${input} min-w-0`}
                        value={bmcUser}
                        onChange={(event) => setBmcUser(event.target.value)}
                        placeholder="root"
                        autoComplete="off"
                      />
                      <label htmlFor="bmc-password" className="text-xs text-slate-500">BMC Password</label>
                      <div className="flex min-w-0 items-center gap-2">
                        <input
                          id="bmc-password"
                          type="password"
                          className={`${input} min-w-0 flex-1`}
                          value={bmcPassword}
                          onChange={(event) => setBmcPassword(event.target.value)}
                          placeholder={bmcConfigured ? 'Enter a new password' : 'BMC password'}
                          autoComplete="new-password"
                        />
                        {bmcConfigured && (
                          <>
                            <span className="shrink-0 rounded-full bg-green-500/10 px-2 py-0.5 text-[10px] font-medium text-green-400">
                              Password configured
                            </span>
                            <button
                              type="button"
                              title="Clear stored BMC password"
                              disabled={bmcSaving}
                              onClick={() => void clearBmcPassword()}
                              className="shrink-0 rounded-lg border border-slate-700 px-2 py-1 text-xs text-slate-300 hover:bg-slate-800 disabled:opacity-50"
                            >
                              Clear
                            </button>
                          </>
                        )}
                      </div>
                    </div>
                    <p className="mt-2 text-[11px] text-slate-600">
                      The password is write-only. Saving without a new password keeps the configured secret.
                    </p>
                    <div className="mt-3 flex justify-end">
                      <button
                        type="submit"
                        disabled={bmcSaving}
                        className="rounded-lg bg-cyan-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-cyan-500 disabled:opacity-50"
                      >
                        {bmcSaving ? 'Saving…' : 'Save'}
                      </button>
                    </div>
                  </form>
                </section>
              )}

              <NodePluginActions node={node} plugins={plugins} onCompleted={onPluginsChanged} />

              {/* NVIDIA UEFI Unlocker */}
              {showUnlockerSection && (
                <section className={section} aria-label="NVIDIA UEFI Unlocker">
                  <h3 className={sectionTitle}>NVIDIA UEFI Unlocker</h3>
                  <div className="flex flex-col gap-2.5 text-xs">
                    <div className="flex items-center gap-2">
                      <span className="w-24 shrink-0 text-slate-500">GPU Families</span>
                      <div className="flex flex-wrap gap-1">
                        {node.unlocker_families && node.unlocker_families.length > 0 ? (
                          node.unlocker_families.map((fam) => (
                            <span
                              key={fam}
                              className="rounded-full border border-cyan-500/40 bg-cyan-500/10 px-2 py-0.5 font-mono text-[10px] text-cyan-300"
                            >
                              {fam}
                            </span>
                          ))
                        ) : (
                          <span className="text-slate-500">none detected</span>
                        )}
                      </div>
                    </div>

                    <div className="flex items-start gap-2">
                      <span className="w-24 shrink-0 pt-0.5 text-slate-500">Last Verdict</span>
                      <div className="min-w-0 flex-1">
                        {node.nv_unlock_status ? (
                          <div className="flex flex-col items-start gap-1">
                            <NvUnlockVerdictBadge
                              status={node.nv_unlock_status}
                              detail={node.nv_unlock_detail}
                            />
                            {node.nv_unlock_detail && (
                              <span className="font-mono text-[11px] break-all text-slate-400">
                                {node.nv_unlock_detail}
                              </span>
                            )}
                          </div>
                        ) : (
                          <span className="text-slate-500">Not reported this boot</span>
                        )}
                      </div>
                    </div>

                    <div className="flex items-center gap-2">
                      <span className="w-24 shrink-0 text-slate-500">Opt-in Tag</span>
                      <div className="flex flex-wrap items-center gap-2">
                        <button
                          type="button"
                          onClick={toggleNvUnlockTag}
                          className={`rounded-lg border px-2.5 py-1 text-xs font-medium ${
                            node.manual_tags.includes('#nv-unlock')
                              ? 'border-cyan-500/50 bg-cyan-500/15 text-cyan-200 hover:bg-cyan-500/25'
                              : 'border-slate-700 text-slate-300 hover:bg-slate-800'
                          }`}
                        >
                          {node.manual_tags.includes('#nv-unlock') ? 'Remove #nv-unlock' : 'Add #nv-unlock'}
                        </button>
                        {node.tags.includes('#no-nv-unlock') && (
                          <span className="text-[11px] text-amber-300">
                            #no-nv-unlock active (opted out)
                          </span>
                        )}
                      </div>
                    </div>

                    <details
                      open={Boolean(node.unlocker_tx_ini)}
                      className="rounded-lg border border-slate-800 bg-slate-950/60"
                    >
                      <summary className="cursor-pointer select-none px-3 py-2 text-xs font-medium text-slate-400 hover:text-slate-200">
                        Per-Node <code className="text-slate-300">tx.ini</code> Override
                        {node.unlocker_tx_ini ? ' (configured)' : ''}
                      </summary>
                      <div className="flex flex-col gap-2 border-t border-slate-800 px-3 py-2.5">
                        <textarea
                          rows={4}
                          spellCheck={false}
                          aria-label="Per-node tx.ini override"
                          className={`${input} w-full font-mono text-[11px] leading-relaxed`}
                          placeholder={'# Merged after global Extra tx.ini\n# select_bdf = 01:00.0\n# rebar = auto'}
                          value={unlockerIni}
                          onChange={(e) => {
                            setUnlockerIni(e.target.value);
                            setUnlockerIniErr(null);
                          }}
                        />
                        {unlockerIniErr && (
                          <p className="text-[11px] text-red-400">{unlockerIniErr}</p>
                        )}
                        <div className="flex items-center justify-end gap-2">
                          {node.unlocker_tx_ini && (
                            <button
                              type="button"
                              disabled={unlockerIniSaving}
                              onClick={() => void saveUnlockerIni('')}
                              className="rounded-lg border border-slate-700 px-2.5 py-1 text-xs text-slate-300 hover:bg-slate-800 disabled:opacity-50"
                            >
                              Clear
                            </button>
                          )}
                          <button
                            type="button"
                            disabled={unlockerIniSaving || unlockerIni === (node.unlocker_tx_ini ?? '')}
                            onClick={() => void saveUnlockerIni(unlockerIni)}
                            className="rounded-lg bg-cyan-600 px-2.5 py-1 text-xs font-medium text-white hover:bg-cyan-500 disabled:cursor-not-allowed disabled:opacity-40"
                          >
                            {unlockerIniSaving ? 'Saving…' : 'Save Override'}
                          </button>
                        </div>
                      </div>
                    </details>
                  </div>
                </section>
              )}

              {/* Tags */}
              <div className={section}>
                <h3 className={sectionTitle}>Tags</h3>
                <div className="flex items-start gap-2">
                  <span className="w-16 shrink-0 pt-0.5 text-xs text-slate-500">Auto:</span>
                  <span className="flex flex-wrap gap-1">
                    {node.auto_tags.length === 0 ? (
                      <span className="text-xs text-slate-600">none yet (discovery pending)</span>
                    ) : (
                      node.auto_tags.map((t) => <TagPill key={t} tag={t} />)
                    )}
                  </span>
                </div>
                <div className="mt-2 flex items-start gap-2">
                  <span className="w-16 shrink-0 pt-0.5 text-xs text-slate-500">Manual:</span>
                  <div className="flex min-w-0 flex-1 flex-wrap items-center gap-1">
                    {node.manual_tags.map((t) => (
                      <span key={t} className="inline-flex items-center gap-0.5">
                        <TagPill tag={t} manual />
                        <button
                          type="button"
                          onClick={() => removeTag(t)}
                          aria-label={`Remove ${t}`}
                          className="text-slate-500 hover:text-red-400"
                        >
                          <IconX className="!size-3" />
                        </button>
                      </span>
                    ))}
                    <input
                      className="w-28 rounded-md border border-slate-700 bg-slate-950 px-2 py-0.5 font-mono text-[11px] text-slate-200 placeholder:text-slate-600 focus:border-cyan-500 focus:outline-none"
                      value={tagInput}
                      onChange={(e) => setTagInput(e.target.value)}
                      onKeyDown={(e) => {
                        if (e.key === 'Enter') {
                          e.preventDefault();
                          addTag();
                        }
                      }}
                      placeholder="+ Add tag"
                    />
                  </div>
                </div>
              </div>

              {/* Hardware report */}
              <div className={section}>
                <h3 className={sectionTitle}>Hardware Report</h3>
                {!node.hardware ? (
                  <p className="text-xs text-slate-500">
                    No hardware report yet — the first Discovery PXE boot and checkin are still pending.
                  </p>
                ) : (
                  <div className="flex flex-col gap-3 text-xs">
                    <div className="grid grid-cols-[90px_minmax(0,1fr)] gap-y-1">
                      <span className="text-slate-500">System</span>
                      <span className="text-slate-300">
                        {node.hardware.manufacturer ?? '—'} {node.hardware.product_name ?? ''}
                      </span>
                      <span className="text-slate-500">CPU</span>
                      <span className="text-slate-300">
                        {node.hardware.cpu_model} ({node.hardware.cpu_cores}c/{node.hardware.cpu_threads}t)
                      </span>
                      <span className="text-slate-500">Memory</span>
                      <span className="text-slate-300">
                        {node.hardware.memory_mib.toLocaleString()} MiB ({mibToGiB(node.hardware.memory_mib)})
                      </span>
                      <span className="text-slate-500">Arch</span>
                      <span className="font-mono text-slate-300">{node.hardware.arch}</span>
                    </div>

                    <div>
                      <div className="mb-1 font-medium text-slate-400">PCI / Accelerators</div>
                      {node.hardware.pci_devices.length === 0 ? (
                        <p className="text-slate-600">none</p>
                      ) : (
                        <table className={miniTable}>
                          <thead>
                            <tr>
                              <th className={th}>Device</th>
                              <th className={th}>Vendor:Device</th>
                              <th className={th}>Class</th>
                            </tr>
                          </thead>
                          <tbody>
                            {node.hardware.pci_devices.map((p, i) => (
                              <tr key={`${p.vendor_id}:${p.device_id}:${i}`}>
                                <td className={td}>{p.summary}</td>
                                <td className={`${td} font-mono`}>
                                  {p.vendor_id}:{p.device_id}
                                </td>
                                <td className={`${td} font-mono`}>{p.class}</td>
                              </tr>
                            ))}
                          </tbody>
                        </table>
                      )}
                    </div>

                    <div>
                      <div className="mb-1 font-medium text-slate-400">NICs &amp; Link Speeds</div>
                      <table className={miniTable}>
                        <thead>
                          <tr>
                            <th className={th}>Name</th>
                            <th className={th}>MAC</th>
                            <th className={th}>Speed</th>
                            <th className={th}>Link</th>
                          </tr>
                        </thead>
                        <tbody>
                          {node.hardware.nics.map((nic) => (
                            <tr key={nic.mac}>
                              <td className={td}>{nic.name}</td>
                              <td className={`${td} font-mono`}>{nic.mac}</td>
                              <td className={td}>{linkSpeed(nic.speed_mbps)}</td>
                              <td className={nic.link_up ? 'py-1 pr-3 text-green-400' : 'py-1 pr-3 text-slate-500'}>
                                {nic.link_up ? 'up' : 'down'}
                              </td>
                            </tr>
                          ))}
                        </tbody>
                      </table>
                    </div>

                    <div>
                      <div className="mb-1 font-medium text-slate-400">Block Devices</div>
                      <table className={miniTable}>
                        <thead>
                          <tr>
                            <th className={th}>Name</th>
                            <th className={th}>Size</th>
                            <th className={th}>Transport</th>
                            <th className={th}>Model</th>
                          </tr>
                        </thead>
                        <tbody>
                          {node.hardware.block_devices.map((d) => (
                            <tr key={d.name}>
                              <td className={`${td} font-mono`}>{d.name}</td>
                              <td className={td}>{bytes(d.size_bytes)}</td>
                              <td className={td}>{d.transport}</td>
                              <td className={td}>{d.model ?? '—'}</td>
                            </tr>
                          ))}
                        </tbody>
                      </table>
                    </div>
                  </div>
                )}
              </div>

              {/* Danger zone */}
              <div className={`${section} border-t-red-900/40`}>
                <h3 className={`${sectionTitle} text-red-400/80`}>Danger Zone</h3>
                <button
                  type="button"
                  onClick={() => setConfirmOpen(true)}
                  className="inline-flex items-center gap-1.5 rounded-lg border border-red-600/50 px-3 py-1.5 text-xs font-medium text-red-400 hover:bg-red-600/10"
                >
                  <IconTrash className="!size-3.5" /> Delete Node (Re-discover)
                </button>
              </div>
            </>
          )}
        </div>
      </aside>

      <ConfirmDialog
        open={confirmOpen}
        title="Delete node?"
        body="Deleting this node removes its record and forces Discovery OS auto-re-scan on its next PXE boot."
        busy={deleting}
        onConfirm={doDelete}
        onCancel={() => setConfirmOpen(false)}
      />
      <ConfirmDialog
        open={rebootConfirmOpen}
        title="Reboot OS (in-band)?"
        body="Queue a soft in-band OS reboot via the node's fastfarm-ready heartbeat agent (runs within ≤30 s; no SSH or IPMI/BMC used). The node will PXE-boot into its selected image."
        confirmLabel="Reboot OS"
        busy={rebootBusy}
        onConfirm={() => void requestReboot()}
        onCancel={() => setRebootConfirmOpen(false)}
      />
    </div>
  );
}

// --- Page ------------------------------------------------------------------------

export function InventoryPage() {
  const [params, setParams] = useSearchParams();
  const selected = params.get('node');
  const { data, loading, refresh } = useQuery(listNodes, [], { pollMs: 15_000 });
  const { data: imgData } = useQuery(listImages, [], { pollMs: 30_000 });
  const { data: pluginData, refresh: refreshPlugins } = useQuery(listPlugins, [], { pollMs: 15_000 });
  const plugins = pluginData?.plugins ?? [];
  const [search, setSearch] = useState('');
  const [tagFilter, setTagFilter] = useState('');
  const [exportOpen, setExportOpen] = useState(false);
  const [importOpen, setImportOpen] = useState(false);

  // Multi-select bulk state (preserved across 15s background polls, D3/D6).
  const [selectedIds, setSelectedIds] = useState<Set<string>>(() => new Set());
  const [bulkTagInput, setBulkTagInput] = useState('');
  const [bulkRemoveTag, setBulkRemoveTag] = useState('');
  const [bulkPinImageId, setBulkPinImageId] = useState('__unset__');
  const [bulkBusy, setBulkBusy] = useState(false);
  const [bulkRebootConfirmOpen, setBulkRebootConfirmOpen] = useState(false);
  const selectAllRef = useRef<HTMLInputElement | null>(null);

  const inventoryImported = (result: InventoryImportResultDTO) => {
    refresh();
    toast(
      `Inventory import: ${result.created} created, ${result.updated} updated, ${result.unchanged} unchanged`,
      'success',
    );
  };

  const nodes = useMemo(() => data?.nodes ?? [], [data]);
  const selectableImages = useMemo(
    () =>
      (imgData?.images ?? []).filter(
        (i) => i.enabled && (i.build_status === 'ready' || i.build_status === 'pending' || i.build_status === 'building'),
      ),
    [imgData],
  );
  const allTags = useMemo(
    () => [...new Set(nodes.flatMap((n) => n.tags))].sort(),
    [nodes],
  );

  // Prune deleted IDs on refresh without clearing active selections (D3).
  useEffect(() => {
    const valid = new Set(nodes.map((n) => n.id));
    setSelectedIds((prev) => {
      if (prev.size === 0) return prev;
      let changed = false;
      const next = new Set<string>();
      for (const id of prev) {
        if (valid.has(id)) next.add(id);
        else changed = true;
      }
      return changed ? next : prev;
    });
  }, [nodes]);

  const filtered = nodes.filter((n) => {
    const q = search.trim().toLowerCase();
    const matchesQ =
      !q ||
      [n.id, n.mac, n.hostname ?? '', n.ip_address ?? '', n.product_name ?? '']
        .join(' ')
        .toLowerCase()
        .includes(q) ||
      n.tags.some((t) => t.includes(q));
    const matchesTag = !tagFilter || n.tags.includes(tagFilter);
    return matchesQ && matchesTag;
  });

  const selectedNodes = useMemo(
    () => nodes.filter((n) => selectedIds.has(n.id)),
    [nodes, selectedIds],
  );
  const visibleSelectedCount = filtered.filter((n) => selectedIds.has(n.id)).length;
  const hiddenSelectedCount = selectedNodes.length - visibleSelectedCount;
  const allVisibleSelected = filtered.length > 0 && visibleSelectedCount === filtered.length;
  const someVisibleSelected = visibleSelectedCount > 0 && !allVisibleSelected;

  useEffect(() => {
    if (selectAllRef.current) {
      selectAllRef.current.indeterminate = someVisibleSelected;
    }
  }, [someVisibleSelected]);

  const removableManualTags = useMemo(
    () => [...new Set(selectedNodes.flatMap((n) => n.manual_tags))].sort(),
    [selectedNodes],
  );

  useEffect(() => {
    if (bulkRemoveTag && !removableManualTags.includes(bulkRemoveTag)) {
      setBulkRemoveTag('');
    }
  }, [bulkRemoveTag, removableManualTags]);

  const rebootableNodes = selectedNodes.filter((n) => n.status === 'online' && !n.reboot_requested);
  const skippedRebootCount = selectedNodes.length - rebootableNodes.length;
  const queuedRebootNodes = selectedNodes.filter((n) => Boolean(n.reboot_requested));
  const disableableNodes = selectedNodes.filter((n) => n.status !== 'disabled');
  const enableableNodes = selectedNodes.filter((n) => n.status === 'disabled');

  const toggleRow = (id: string) => {
    setSelectedIds((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  };

  const toggleAllVisible = () => {
    setSelectedIds((prev) => {
      const next = new Set(prev);
      if (allVisibleSelected) {
        for (const n of filtered) next.delete(n.id);
      } else {
        for (const n of filtered) next.add(n.id);
      }
      return next;
    });
  };

  const bulkAddTag = async () => {
    if (bulkBusy || selectedNodes.length === 0) return;
    const raw = bulkTagInput.trim().toLowerCase();
    if (!raw) return;
    const tag = raw.startsWith('#') ? raw : `#${raw}`;
    setBulkBusy(true);
    let ok = 0;
    let skipped = 0;
    let firstErr = '';
    for (const n of selectedNodes) {
      if (n.manual_tags.includes(tag) || n.auto_tags.includes(tag)) {
        skipped++;
        continue;
      }
      try {
        await patchNode(n.id, { manual_tags: [...n.manual_tags, tag] });
        ok++;
      } catch (e) {
        if (!firstErr) firstErr = e instanceof Error ? e.message : String(e);
      }
    }
    setBulkTagInput('');
    setBulkBusy(false);
    refresh();
    if (ok > 0) {
      toast(
        `Added ${tag} to ${ok} node${ok === 1 ? '' : 's'}${skipped > 0 ? ` (${skipped} skipped)` : ''}`,
        'success',
      );
    } else if (!firstErr) {
      toast(`All ${skipped} selected node${skipped === 1 ? '' : 's'} already have ${tag}`, 'info');
    }
    if (firstErr) toast(firstErr, 'error');
  };

  const bulkRemoveSelectedTag = async () => {
    if (bulkBusy || selectedNodes.length === 0 || !bulkRemoveTag) return;
    const tag = bulkRemoveTag;
    setBulkBusy(true);
    let ok = 0;
    let skipped = 0;
    let firstErr = '';
    for (const n of selectedNodes) {
      if (!n.manual_tags.includes(tag)) {
        skipped++;
        continue;
      }
      try {
        await patchNode(n.id, { manual_tags: n.manual_tags.filter((t) => t !== tag) });
        ok++;
      } catch (e) {
        if (!firstErr) firstErr = e instanceof Error ? e.message : String(e);
      }
    }
    setBulkRemoveTag('');
    setBulkBusy(false);
    refresh();
    if (ok > 0) {
      toast(
        `Removed ${tag} from ${ok} node${ok === 1 ? '' : 's'}${skipped > 0 ? ` (${skipped} skipped)` : ''}`,
        'success',
      );
    }
    if (firstErr) toast(firstErr, 'error');
  };

  const bulkApplyPin = async () => {
    if (bulkBusy || selectedNodes.length === 0 || bulkPinImageId === '__unset__') return;
    const targetId = bulkPinImageId;
    const img = selectableImages.find((i) => i.id === targetId);
    setBulkBusy(true);
    let ok = 0;
    let firstErr = '';
    for (const n of selectedNodes) {
      try {
        await patchNode(n.id, { pinned_image_id: targetId });
        ok++;
      } catch (e) {
        if (!firstErr) firstErr = e instanceof Error ? e.message : String(e);
      }
    }
    setBulkPinImageId('__unset__');
    setBulkBusy(false);
    refresh();
    if (ok > 0) {
      toast(
        targetId === ''
          ? `Cleared image pin on ${ok}/${selectedNodes.length} node${selectedNodes.length === 1 ? '' : 's'}`
          : `Pinned ${img?.name ?? targetId} on ${ok}/${selectedNodes.length} node${selectedNodes.length === 1 ? '' : 's'}`,
        'success',
      );
    }
    if (firstErr) toast(firstErr, 'error');
  };

  const bulkConfirmReboot = async () => {
    if (bulkBusy || rebootableNodes.length === 0) return;
    setBulkBusy(true);
    let ok = 0;
    let firstErr = '';
    for (const n of rebootableNodes) {
      try {
        await rebootNode(n.id);
        ok++;
      } catch (e) {
        if (!firstErr) firstErr = e instanceof Error ? e.message : String(e);
      }
    }
    setBulkRebootConfirmOpen(false);
    setBulkBusy(false);
    refresh();
    if (ok > 0) {
      toast(
        `Queued OS reboot for ${ok}/${rebootableNodes.length} online node${rebootableNodes.length === 1 ? '' : 's'}${skippedRebootCount > 0 ? ` (${skippedRebootCount} skipped)` : ''}`,
        'success',
      );
    }
    if (firstErr) toast(firstErr, 'error');
  };

  const bulkCancelReboots = async () => {
    if (bulkBusy || queuedRebootNodes.length === 0) return;
    setBulkBusy(true);
    let ok = 0;
    let firstErr = '';
    for (const n of queuedRebootNodes) {
      try {
        await cancelNodeReboot(n.id);
        ok++;
      } catch (e) {
        if (!firstErr) firstErr = e instanceof Error ? e.message : String(e);
      }
    }
    setBulkBusy(false);
    refresh();
    if (ok > 0) {
      toast(`Cancelled OS reboot on ${ok}/${queuedRebootNodes.length} node${queuedRebootNodes.length === 1 ? '' : 's'}`, 'success');
    }
    if (firstErr) toast(firstErr, 'error');
  };

  const bulkSetBootState = async (mode: 'disable' | 'enable') => {
    const targets = mode === 'disable' ? disableableNodes : enableableNodes;
    const skipped = selectedNodes.length - targets.length;
    if (bulkBusy || targets.length === 0) return;
    setBulkBusy(true);
    let ok = 0;
    let firstErr = '';
    for (const n of targets) {
      try {
        await patchNode(n.id, { status: mode === 'disable' ? 'disabled' : 'discovering' });
        ok++;
      } catch (e) {
        if (!firstErr) firstErr = e instanceof Error ? e.message : String(e);
      }
    }
    setBulkBusy(false);
    refresh();
    if (ok > 0) {
      toast(
        mode === 'disable'
          ? `Disabled PXE boot on ${ok} node${ok === 1 ? '' : 's'}${skipped > 0 ? ` (${skipped} skipped)` : ''}`
          : `Re-enabled PXE boot on ${ok} node${ok === 1 ? '' : 's'}${skipped > 0 ? ` (${skipped} skipped)` : ''}`,
        'success',
      );
    }
    if (firstErr) toast(firstErr, 'error');
  };

  const closeDrawer = () => {
    params.delete('node');
    setParams(params, { replace: true });
  };

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-lg font-bold text-slate-100">Node Inventory</h1>
          <p className="text-xs text-slate-500">
            Hardware reports collected by the Discovery OS on first PXE boot.
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            className="rounded-lg border border-slate-700 px-2.5 py-1.5 text-xs text-slate-300 hover:bg-slate-800"
            onClick={() => setExportOpen(true)}
          >
            Export YAML
          </button>
          <button
            type="button"
            className="rounded-lg border border-slate-700 px-2.5 py-1.5 text-xs text-slate-300 hover:bg-slate-800"
            onClick={() => setImportOpen(true)}
          >
            Import YAML
          </button>
          <input
            value={search}
            onChange={(e) => setSearch(e.target.value)}
            placeholder="Search hostname / MAC / IP…"
            className="w-56 rounded-lg border border-slate-700 bg-slate-950 px-2.5 py-1.5 text-sm text-slate-200 placeholder:text-slate-600 focus:border-cyan-500 focus:outline-none"
          />
          <select
            value={tagFilter}
            onChange={(e) => setTagFilter(e.target.value)}
            className="rounded-lg border border-slate-700 bg-slate-950 px-2.5 py-1.5 text-sm text-slate-300 focus:border-cyan-500 focus:outline-none"
            aria-label="Tag filter"
          >
            <option value="">All tags</option>
            {allTags.map((t) => (
              <option key={t} value={t}>
                {t}
              </option>
            ))}
          </select>
        </div>
      </div>

      <PluginsStatusCard plugins={plugins} onChanged={refreshPlugins} />

      {/* Sticky multi-select bulk action bar (D6) */}
      {selectedNodes.length > 0 && (
        <div
          aria-label="Bulk node actions"
          className="sticky top-2 z-20 flex flex-wrap items-center gap-2 rounded-xl border border-cyan-500/40 bg-slate-900/95 px-3 py-2.5 shadow-lg backdrop-blur"
        >
          <span className="text-xs font-semibold text-cyan-200">
            {selectedNodes.length} selected
            {hiddenSelectedCount > 0 && (
              <span className="ml-1 font-normal text-slate-400">
                ({hiddenSelectedCount} hidden by filter)
              </span>
            )}
          </span>
          <button
            type="button"
            disabled={bulkBusy}
            onClick={() => setSelectedIds(new Set())}
            className="rounded-lg border border-slate-700 px-2 py-1 text-[11px] text-slate-400 hover:bg-slate-800 hover:text-slate-200 disabled:opacity-40"
          >
            Clear
          </button>

          <span className="hidden h-4 w-px bg-slate-700 sm:inline-block" />

          {/* Add tag */}
          <div className="flex items-center gap-1">
            <input
              aria-label="Bulk add tag"
              value={bulkTagInput}
              disabled={bulkBusy}
              onChange={(e) => setBulkTagInput(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter') {
                  e.preventDefault();
                  void bulkAddTag();
                }
              }}
              placeholder="#tag"
              className="w-28 rounded-lg border border-slate-700 bg-slate-950 px-2 py-1 font-mono text-xs text-slate-200 placeholder:text-slate-600 focus:border-cyan-500 focus:outline-none"
            />
            <button
              type="button"
              disabled={bulkBusy || !bulkTagInput.trim()}
              onClick={() => void bulkAddTag()}
              className="rounded-lg border border-slate-700 px-2.5 py-1 text-xs font-medium text-slate-200 hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-40"
            >
              Add tag
            </button>
          </div>

          {/* Remove manual tag */}
          <div className="flex items-center gap-1">
            <select
              aria-label="Bulk remove tag"
              value={bulkRemoveTag}
              disabled={bulkBusy || removableManualTags.length === 0}
              onChange={(e) => setBulkRemoveTag(e.target.value)}
              className="rounded-lg border border-slate-700 bg-slate-950 px-2 py-1 font-mono text-xs text-slate-200 focus:border-cyan-500 focus:outline-none disabled:opacity-40"
            >
              <option value="">Remove tag…</option>
              {removableManualTags.map((t) => (
                <option key={t} value={t}>
                  {t}
                </option>
              ))}
            </select>
            <button
              type="button"
              disabled={bulkBusy || !bulkRemoveTag}
              onClick={() => void bulkRemoveSelectedTag()}
              className="rounded-lg border border-slate-700 px-2.5 py-1 text-xs font-medium text-slate-200 hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-40"
            >
              Remove
            </button>
          </div>

          {/* Pin / clear image */}
          <div className="flex items-center gap-1">
            <select
              aria-label="Bulk pin image"
              value={bulkPinImageId}
              disabled={bulkBusy}
              onChange={(e) => setBulkPinImageId(e.target.value)}
              className="max-w-48 rounded-lg border border-slate-700 bg-slate-950 px-2 py-1 text-xs text-slate-200 focus:border-cyan-500 focus:outline-none"
            >
              <option value="__unset__">Pin image…</option>
              <option value="">Auto (Tag Scoring)</option>
              {selectableImages.map((i) => (
                <option key={i.id} value={i.id}>
                  {i.name}
                  {i.build_status === 'pending' ? ' (builds on demand)' : ''}
                  {i.build_status === 'building' ? ' (building…)' : ''}
                </option>
              ))}
            </select>
            <button
              type="button"
              disabled={bulkBusy || bulkPinImageId === '__unset__'}
              onClick={() => void bulkApplyPin()}
              className="rounded-lg border border-slate-700 px-2.5 py-1 text-xs font-medium text-slate-200 hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-40"
            >
              Apply
            </button>
          </div>

          <span className="hidden h-4 w-px bg-slate-700 sm:inline-block" />

          {/* Reboot / Cancel reboots */}
          <button
            type="button"
            disabled={bulkBusy || rebootableNodes.length === 0}
            title={
              rebootableNodes.length === 0
                ? rebootUnavailableTitle
                : `Queue soft in-band OS reboot for ${rebootableNodes.length} online node${rebootableNodes.length === 1 ? '' : 's'}`
            }
            onClick={() => setBulkRebootConfirmOpen(true)}
            className="rounded-lg border border-amber-500/40 bg-amber-500/10 px-2.5 py-1 text-xs font-medium text-amber-200 hover:bg-amber-500/20 disabled:cursor-not-allowed disabled:opacity-40"
          >
            Reboot OS
          </button>
          {queuedRebootNodes.length > 0 && (
            <button
              type="button"
              disabled={bulkBusy}
              onClick={() => void bulkCancelReboots()}
              className="rounded-lg border border-slate-700 px-2.5 py-1 text-xs font-medium text-slate-200 hover:bg-slate-800 disabled:opacity-40"
            >
              Cancel reboots ({queuedRebootNodes.length})
            </button>
          )}

          {/* Enable / Disable PXE boot */}
          <button
            type="button"
            disabled={bulkBusy || disableableNodes.length === 0}
            onClick={() => void bulkSetBootState('disable')}
            className="rounded-lg border border-slate-700 px-2.5 py-1 text-xs font-medium text-slate-300 hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-40"
          >
            Disable
          </button>
          <button
            type="button"
            disabled={bulkBusy || enableableNodes.length === 0}
            onClick={() => void bulkSetBootState('enable')}
            className="rounded-lg border border-slate-700 px-2.5 py-1 text-xs font-medium text-slate-300 hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-40"
          >
            Enable
          </button>
        </div>
      )}

      <div className="overflow-hidden rounded-xl border border-slate-800 bg-slate-900/50">
        {loading && nodes.length === 0 ? (
          <div className="p-8 text-center text-sm text-slate-500">Loading inventory…</div>
        ) : filtered.length === 0 ? (
          <div className="p-8 text-center text-sm text-slate-500">
            {nodes.length === 0
              ? 'No nodes discovered yet — power on a PXE machine to populate the inventory.'
              : 'No nodes match the current search/filter.'}
          </div>
        ) : (
          <>
            {/* md+: table */}
            <div className="hidden overflow-x-auto md:block">
              <table className="w-full min-w-[900px] text-left text-sm">
                <thead>
                  <tr className="border-b border-slate-800 text-[11px] tracking-wide text-slate-500 uppercase">
                    <th className="w-10 px-3 py-2 font-medium">
                      <input
                        ref={selectAllRef}
                        type="checkbox"
                        checked={allVisibleSelected}
                        onChange={toggleAllVisible}
                        aria-label="Select all visible nodes"
                        className="size-3.5 rounded border-slate-600 bg-slate-900 text-cyan-500 focus:ring-cyan-500"
                      />
                    </th>
                    <th className="px-4 py-2 font-medium">Node</th>
                    <th className="px-4 py-2 font-medium">Status</th>
                    <th className="px-4 py-2 font-medium">Arch</th>
                    <th className="px-4 py-2 font-medium">CPU</th>
                    <th className="px-4 py-2 font-medium">RAM</th>
                    <th className="px-4 py-2 font-medium">GPUs</th>
                    <th className="px-4 py-2 font-medium">Storage</th>
                    <th className="px-4 py-2 font-medium">#tags</th>
                    <th className="px-4 py-2 font-medium">Pinned</th>
                  </tr>
                </thead>
                <tbody>
                  {filtered.map((n) => (
                    <tr
                      key={n.id}
                      onClick={() => setParams({ node: n.id })}
                      className={`cursor-pointer border-b border-slate-800/60 last:border-0 hover:bg-slate-800/40 ${
                        selected === n.id || selectedIds.has(n.id) ? 'bg-cyan-500/5' : ''
                      }`}
                    >
                      <td className="w-10 px-3 py-2.5" onClick={(e) => e.stopPropagation()}>
                        <input
                          type="checkbox"
                          checked={selectedIds.has(n.id)}
                          onChange={() => toggleRow(n.id)}
                          aria-label={`Select ${n.mac}`}
                          className="size-3.5 rounded border-slate-600 bg-slate-900 text-cyan-500 focus:ring-cyan-500"
                        />
                      </td>
                      <td className="px-4 py-2.5">
                        <div className="font-medium text-slate-200">{n.hostname ?? n.id}</div>
                        <div className="font-mono text-[10px] text-slate-500">{n.mac}</div>
                      </td>
                      <td className="px-4 py-2.5">
                        <div className="flex flex-col items-start gap-1">
                          <NodeStatusBadge status={n.status} />
                          <NvUnlockVerdictBadge status={n.nv_unlock_status} detail={n.nv_unlock_detail} />
                        </div>
                      </td>
                      <td className="px-4 py-2.5 font-mono text-xs text-slate-400">
                        {n.arch === '' ? <PreseededDash /> : n.arch}
                      </td>
                      <td className="px-4 py-2.5 text-xs text-slate-400">
                        {n.arch === '' ? <PreseededDash /> : n.hardware ? `${n.hardware.cpu_cores}c/${n.hardware.cpu_threads}t` : '—'}
                      </td>
                      <td className="px-4 py-2.5 text-xs text-slate-400">
                        {n.arch === '' ? <PreseededDash /> : n.hardware ? mibToGiB(n.hardware.memory_mib) : '—'}
                      </td>
                      <td className="px-4 py-2.5 text-xs text-slate-400">
                        {n.arch === '' ? <PreseededDash /> : gpus(n)}
                      </td>
                      <td className="px-4 py-2.5 text-xs text-slate-400">
                        {n.arch === '' ? <PreseededDash /> : storage(n)}
                      </td>
                      <td className="px-4 py-2.5">
                        <TagList tags={n.tags} manualTags={n.manual_tags} max={3} />
                      </td>
                      <td className="px-4 py-2.5 text-xs">
                        <div className="flex flex-col items-start gap-1">
                          {n.pinned_image_name ? (
                            <span className="font-mono text-cyan-300">{n.pinned_image_name}</span>
                          ) : !n.pending_pinned_image ? (
                            <span className="text-slate-600">auto</span>
                          ) : null}
                          {n.pending_pinned_image && (
                            <span className="rounded-full bg-amber-500/10 px-2 py-0.5 font-mono text-[10px] text-amber-300 ring-1 ring-amber-500/30">
                              pending: {n.pending_pinned_image}
                            </span>
                          )}
                        </div>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>

            {/* <md: cards */}
            <ul className="flex flex-col gap-2 p-3 md:hidden">
              {filtered.map((n) => (
                <li key={n.id}>
                  <div
                    role="button"
                    tabIndex={0}
                    onClick={() => setParams({ node: n.id })}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter' || e.key === ' ') {
                        e.preventDefault();
                        setParams({ node: n.id });
                      }
                    }}
                    className={`block w-full cursor-pointer rounded-lg border bg-slate-900 p-3 text-left hover:border-slate-600 ${
                      selectedIds.has(n.id) ? 'border-cyan-500/50 bg-cyan-500/5' : 'border-slate-800'
                    }`}
                  >
                    <div className="flex items-center justify-between gap-2">
                      <span className="flex min-w-0 items-center gap-2">
                        <input
                          type="checkbox"
                          checked={selectedIds.has(n.id)}
                          onClick={(e) => e.stopPropagation()}
                          onChange={() => toggleRow(n.id)}
                          aria-label={`Select ${n.mac}`}
                          className="size-3.5 shrink-0 rounded border-slate-600 bg-slate-900 text-cyan-500 focus:ring-cyan-500"
                        />
                        <span className="truncate text-sm font-medium text-slate-200">
                          {n.hostname ?? n.id}
                        </span>
                      </span>
                      <span className="flex shrink-0 items-center gap-1.5">
                        <NvUnlockVerdictBadge status={n.nv_unlock_status} detail={n.nv_unlock_detail} />
                        <NodeStatusBadge status={n.status} />
                      </span>
                    </div>
                    <div className="mt-1 font-mono text-[10px] text-slate-500" title={n.arch === '' ? preseededTitle : undefined}>
                      {n.mac} · {n.arch === '' ? '—' : n.arch}
                      {n.arch !== '' && n.hardware ? ` · ${n.hardware.cpu_cores}c/${n.hardware.cpu_threads}t · ${mibToGiB(n.hardware.memory_mib)}` : ''}
                    </div>
                    {n.arch === '' && (
                      <div className="mt-2 flex flex-wrap gap-x-3 gap-y-1 text-[10px] text-slate-500">
                        {['CPU', 'RAM', 'GPUs', 'Storage'].map((label) => (
                          <span key={label} title={preseededTitle}>
                            {label}: <PreseededDash />
                          </span>
                        ))}
                      </div>
                    )}
                    <div className="mt-2">
                      <TagList tags={n.tags} manualTags={n.manual_tags} max={4} />
                    </div>
                    {n.pending_pinned_image && (
                      <div className="mt-2 font-mono text-[10px] text-amber-300">pending: {n.pending_pinned_image}</div>
                    )}
                  </div>
                </li>
              ))}
            </ul>
          </>
        )}
      </div>

      {selected && (
        <NodeDrawer
          nodeId={selected}
          plugins={plugins}
          onPluginsChanged={refreshPlugins}
          onNodeChanged={refresh}
          onClose={closeDrawer}
        />
      )}
      {exportOpen && <ExportInventoryModal onClose={() => setExportOpen(false)} />}
      {importOpen && <ImportInventoryModal onClose={() => setImportOpen(false)} onApplied={inventoryImported} />}
      <ConfirmDialog
        open={bulkRebootConfirmOpen}
        title={
          rebootableNodes.length === 1
            ? 'Reboot 1 online node (in-band)?'
            : `Reboot ${rebootableNodes.length} online nodes (in-band)?`
        }
        body={`Queue a soft in-band OS reboot via each node's fastfarm-ready heartbeat agent (runs within ≤30 s; no SSH or IPMI/BMC used) for ${rebootableNodes.length} online node${rebootableNodes.length === 1 ? '' : 's'}.${skippedRebootCount > 0 ? ` ${skippedRebootCount} selected node${skippedRebootCount === 1 ? ' is' : 's are'} non-online or already queued and will be skipped.` : ''}`}
        confirmLabel="Reboot OS"
        busy={bulkBusy}
        onConfirm={() => void bulkConfirmReboot()}
        onCancel={() => setBulkRebootConfirmOpen(false)}
      />
    </div>
  );
}