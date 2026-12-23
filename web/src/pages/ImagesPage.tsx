/**
 * Images (/images) — OCI/Containerfile image catalog (docs/UI_LAYOUT.md §4).
 *
 * Table shows all 4 build statuses; actions: build (POST /images/{id}/build —
 * builtin images ship prebuilt and cannot be rebuilt), live logs
 * (GET /images/{id}/logs), delete (default image is protected). The
 * "New Image" modal posts POST /api/v1/images with an arch selector, an
 * OCI-reference vs inline-Containerfile source toggle, and tag chips with a
 * per-tag Required toggle.
 */

import { useState } from 'react';
import {
  buildImage,
  createImage,
  deleteImage,
  imageLogs,
  listImages,
} from '../api/client';
import type { ImageDTO, ImageTagDTO } from '../api/types';
import { useQuery } from '../hooks/useQuery';
import { relTime, shortSha } from '../lib/format';
import { ConfirmDialog } from '../components/ConfirmDialog';
import { EditImageModal } from '../components/EditImageModal';
import { GitReposSection } from '../components/GitRepos';
import { PreviewSelectionDrawer } from '../components/PreviewSelection';
import { IconPlayCircle, IconPlus, IconStar, IconTerminal, IconTrash, IconX } from '../components/Icons';
import { BuildQueuedBadge, BuildStatusBadge } from '../components/StatusBadge';
import { TagPill } from '../components/TagPill';
import { toast } from '../components/Toast';

// --- New Image modal ---------------------------------------------------------

/**
 * Source-mode selector for the create/edit forms: exactly one of an OCI
 * reference or an inline Containerfile. The inactive field is cleared on
 * submit so toggling the mode can never leave a stale value behind (the
 * API rejects images with both sources set).
 */
type SourceMode = 'oci' | 'containerfile';

function NewImageModal({ open, onClose, onCreated }: { open: boolean; onClose: () => void; onCreated: (img: ImageDTO) => void }) {
  const [name, setName] = useState('');
  const [arch, setArch] = useState('x86_64');
  const [sourceMode, setSourceMode] = useState<SourceMode>('oci');
  const [ociRef, setOciRef] = useState('');
  const [containerfile, setContainerfile] = useState('');
  const [tags, setTags] = useState<ImageTagDTO[]>([]);
  const [tagInput, setTagInput] = useState('');
  const [priority, setPriority] = useState('0');
  const [kernelArgs, setKernelArgs] = useState('');
  const [isDefault, setIsDefault] = useState(false);
  const [busy, setBusy] = useState(false);

  if (!open) return null;

  const addTag = () => {
    const raw = tagInput.trim().toLowerCase();
    if (!raw) return;
    const tag = raw.startsWith('#') ? raw : `#${raw}`;
    if (tags.some((t) => t.tag === tag)) {
      setTagInput('');
      return;
    }
    setTags((ts) => [...ts, { tag, required: false }]);
    setTagInput('');
  };

  const submit = async () => {
    if (!name.trim()) return toast('Name is required', 'error');
    if (sourceMode === 'oci' && !ociRef.trim()) return toast('OCI reference is required', 'error');
    if (sourceMode === 'containerfile' && !containerfile.trim()) return toast('Containerfile is required', 'error');
    setBusy(true);
    try {
      const img = await createImage({
        name: name.trim(),
        arch,
        // Exactly one source is submitted; the inactive field is cleared.
        oci_ref: sourceMode === 'oci' ? ociRef.trim() : '',
        containerfile: sourceMode === 'containerfile' ? containerfile.trim() : '',
        tags,
        priority: Number(priority) || 0,
        kernel_args: kernelArgs.trim() || undefined,
        is_default: isDefault,
      });
      toast(`Image "${img.name}" created (build pending)`, 'success');
      onCreated(img);
      onClose();
      setName(''); setArch('x86_64'); setSourceMode('oci'); setOciRef(''); setContainerfile('');
      setTags([]); setTagInput(''); setPriority('0'); setKernelArgs(''); setIsDefault(false);
    } catch (e) {
      toast(e instanceof Error ? e.message : 'Failed to create image', 'error');
    } finally {
      setBusy(false);
    }
  };

  const input =
    'w-full rounded-lg border border-slate-700 bg-slate-950 px-2.5 py-1.5 text-sm text-slate-200 placeholder:text-slate-600 focus:border-cyan-500 focus:outline-none';
  const label = 'mb-1 block text-[11px] font-medium tracking-wide text-slate-400 uppercase';
  const modeBtn = (active: boolean) =>
    `flex-1 rounded-lg border px-2.5 py-1.5 text-sm transition-colors ${
      active
        ? 'border-cyan-500 bg-cyan-500/10 text-cyan-300'
        : 'border-slate-700 text-slate-400 hover:border-slate-500 hover:bg-slate-800'
    }`;

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 p-4" onClick={onClose}>
      <div
        className="max-h-[90vh] w-full max-w-lg overflow-y-auto rounded-xl border border-slate-700 bg-slate-900 p-5 shadow-2xl"
        onClick={(e) => e.stopPropagation()}
        role="dialog"
        aria-modal="true"
        aria-label="New image"
      >
        <h2 className="text-base font-semibold text-slate-100">New Image</h2>
        <p className="mt-1 text-xs text-slate-500">
          Exactly one source: an OCI reference (pulled + converted) or an inline Containerfile.
        </p>
        <div className="mt-4 flex flex-col gap-3">
          <div>
            <label className={label}>Name</label>
            <input className={input} value={name} onChange={(e) => setName(e.target.value)} placeholder="my-image" />
          </div>
          <div className="grid grid-cols-2 gap-3">
            <div>
              <label className={label}>Architecture</label>
              <select className={input} value={arch} onChange={(e) => setArch(e.target.value)}>
                <option value="x86_64">x86_64</option>
                <option value="arm64">arm64</option>
              </select>
            </div>
            <div>
              <label className={label}>Priority (tie-breaker)</label>
              <input className={input} type="number" value={priority} onChange={(e) => setPriority(e.target.value)} />
            </div>
          </div>

          <div>
            <label className={label}>Source</label>
            <div className="flex gap-2">
              <button type="button" className={modeBtn(sourceMode === 'oci')} onClick={() => setSourceMode('oci')}>
                OCI Reference
              </button>
              <button type="button" className={modeBtn(sourceMode === 'containerfile')} onClick={() => setSourceMode('containerfile')}>
                Containerfile
              </button>
            </div>
          </div>

          {sourceMode === 'oci' ? (
            <div>
              <label className={label}>OCI reference</label>
              <input className={`${input} font-mono text-xs`} value={ociRef} onChange={(e) => setOciRef(e.target.value)} placeholder="ghcr.io/org/image:tag" />
              <p className="mt-1 text-[10px] text-slate-500">Pulled with skopeo and repacked into a bootable squashfs.</p>
            </div>
          ) : (
            <div>
              <label className={label}>Containerfile (inline)</label>
              <textarea className={`${input} font-mono text-xs`} rows={5} value={containerfile} onChange={(e) => setContainerfile(e.target.value)} placeholder={'FROM alpine:3.20\nRUN apk add ...'} />
              <p className="mt-1 text-[10px] text-slate-500">Built with buildah from the inline content.</p>
            </div>
          )}

          {/* Tag chip editor with per-tag Required toggle */}
          <div>
            <label className={label}>Tags</label>
            <div className="flex flex-wrap gap-1.5">
              {tags.map((t) => (
                <span
                  key={t.tag}
                  className={`inline-flex items-center gap-1 rounded-md px-1.5 py-0.5 font-mono text-[11px] ring-1 ${
                    t.required
                      ? 'bg-amber-500/10 text-amber-300 ring-amber-500/40'
                      : 'bg-slate-800 text-slate-300 ring-slate-700'
                  }`}
                >
                  <label className="flex cursor-pointer items-center gap-1" title="Required tag — node must carry it to match this image">
                    <input
                      type="checkbox"
                      checked={t.required}
                      onChange={(e) =>
                        setTags((ts) => ts.map((x) => (x.tag === t.tag ? { ...x, required: e.target.checked } : x)))
                      }
                      className="accent-amber-500"
                    />
                    {t.tag}
                    {t.required && <span className="text-[9px] uppercase opacity-80">req</span>}
                  </label>
                  <button
                    type="button"
                    aria-label={`Remove ${t.tag}`}
                    onClick={() => setTags((ts) => ts.filter((x) => x.tag !== t.tag))}
                    className="opacity-60 hover:opacity-100"
                  >
                    <IconX className="!size-3" />
                  </button>
                </span>
              ))}
              {tags.length === 0 && <span className="text-xs text-slate-500">No tags</span>}
            </div>
            <div className="mt-2 flex gap-2">
              <input
                className={`${input} font-mono text-xs`}
                value={tagInput}
                onChange={(e) => setTagInput(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter') {
                    e.preventDefault();
                    addTag();
                  }
                }}
                placeholder="#tag (Enter to add)"
              />
              <button
                type="button"
                onClick={addTag}
                className="rounded-lg border border-slate-700 px-2.5 text-sm text-slate-300 hover:bg-slate-800"
              >
                Add
              </button>
            </div>
          </div>

          <div>
            <label className={label}>Kernel args (optional)</label>
            <input className={`${input} font-mono text-xs`} value={kernelArgs} onChange={(e) => setKernelArgs(e.target.value)} placeholder="console=ttyS0 quiet" />
          </div>
          <label className="flex items-center gap-2 text-sm text-slate-300">
            <input type="checkbox" checked={isDefault} onChange={(e) => setIsDefault(e.target.checked)} className="accent-cyan-500" />
            Make this the default image
          </label>
        </div>
        <div className="mt-5 flex justify-end gap-2">
          <button type="button" onClick={onClose} className="rounded-lg border border-slate-700 px-3 py-1.5 text-sm text-slate-300 hover:bg-slate-800">
            Cancel
          </button>
          <button type="button" onClick={submit} disabled={busy} className="rounded-lg bg-cyan-600 px-3 py-1.5 text-sm font-medium text-white hover:bg-cyan-500 disabled:opacity-50">
            {busy ? 'Creating…' : 'Create Image'}
          </button>
        </div>
      </div>
    </div>
  );
}

// --- Logs modal ----------------------------------------------------------------

function LogsModal({ image, onClose }: { image: ImageDTO; onClose: () => void }) {
  const { data, loading } = useQuery(
    () => imageLogs(image.id),
    [image.id],
    { pollMs: image.build_status === 'building' || image.build_queued ? 2000 : 0 },
  );
  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 p-4" onClick={onClose}>
      <div
        className="flex max-h-[85vh] w-full max-w-3xl flex-col rounded-xl border border-slate-700 bg-slate-900 shadow-2xl"
        onClick={(e) => e.stopPropagation()}
        role="dialog"
        aria-modal="true"
        aria-label={`Build logs for ${image.name}`}
      >
        <header className="flex items-center gap-2 border-b border-slate-800 px-4 py-2.5">
          <IconTerminal className="text-slate-400" />
          <h2 className="text-sm font-semibold text-slate-200">Build logs — {image.name}</h2>
          <BuildStatusBadge status={data?.build_status ?? image.build_status} />
          {image.build_queued && <BuildQueuedBadge />}
          <button type="button" onClick={onClose} className="ml-auto rounded px-2 py-1 text-xs text-slate-400 hover:bg-slate-800 hover:text-slate-200">
            Close
          </button>
        </header>
        <pre className="min-h-0 flex-1 overflow-auto bg-slate-950 p-4 font-mono text-xs leading-relaxed text-slate-300">
          {loading ? 'Loading logs…' : data?.log || '(no logs yet — trigger a build)'}
        </pre>
      </div>
    </div>
  );
}

// --- Page ----------------------------------------------------------------------

export function ImagesPage() {
  const { data, loading, refresh } = useQuery(listImages, [], { pollMs: 10_000 });
  const [showNew, setShowNew] = useState(false);
  const [showPreview, setShowPreview] = useState(false);
  const [editTarget, setEditTarget] = useState<ImageDTO | null>(null);
  const [logsFor, setLogsFor] = useState<ImageDTO | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<ImageDTO | null>(null);
  const [deleting, setDeleting] = useState(false);

  const images = data?.images ?? [];

  const doBuild = async (img: ImageDTO) => {
    try {
      const queued = await buildImage(img.id);
      toast(queued.build_queued ? `Build queued for ${img.name}` : `Build started for ${img.name}`, 'success');
      refresh();
    } catch (e) {
      toast(e instanceof Error ? e.message : 'Build failed to start', 'error');
    }
  };

  const doDelete = async () => {
    if (!deleteTarget) return;
    setDeleting(true);
    try {
      await deleteImage(deleteTarget.id);
      toast(`Image "${deleteTarget.name}" deleted`, 'success');
      setDeleteTarget(null);
      refresh();
    } catch (e) {
      toast(e instanceof Error ? e.message : 'Failed to delete image', 'error');
    } finally {
      setDeleting(false);
    }
  };

  const actionBtn =
    'inline-flex items-center gap-1 rounded-md border border-slate-700 px-2 py-1 text-[11px] text-slate-300 hover:border-slate-500 hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-40';

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-lg font-bold text-slate-100">Images</h1>
          <p className="text-xs text-slate-500">
            OCI or Containerfile definitions converted to bootable rootfs.squashfs artifacts.
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            onClick={() => setShowPreview(true)}
            className="inline-flex items-center gap-1.5 rounded-lg border border-slate-700 px-3 py-1.5 text-sm text-slate-300 hover:border-slate-500 hover:bg-slate-800"
            title="GET /api/v1/selection/preview"
          >
            Preview Selection
          </button>
          <button
            type="button"
            onClick={() => setShowNew(true)}
            className="inline-flex items-center gap-1.5 rounded-lg bg-cyan-600 px-3 py-1.5 text-sm font-medium text-white hover:bg-cyan-500"
          >
            <IconPlus /> Add Image
          </button>
        </div>
      </div>

      <div className="overflow-hidden rounded-xl border border-slate-800 bg-slate-900/50">
        {loading && images.length === 0 ? (
          <div className="p-8 text-center text-sm text-slate-500">Loading images…</div>
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full min-w-[880px] text-left text-sm">
              <thead>
                <tr className="border-b border-slate-800 text-[11px] tracking-wide text-slate-500 uppercase">
                  <th className="px-4 py-2 font-medium">Name</th>
                  <th className="px-4 py-2 font-medium">Arch</th>
                  <th className="px-4 py-2 font-medium">Source</th>
                  <th className="px-4 py-2 font-medium">Build</th>
                  <th className="px-4 py-2 font-medium">Tags</th>
                  <th className="px-4 py-2 font-medium">Pri</th>
                  <th className="px-4 py-2 font-medium">Updated</th>
                  <th className="px-4 py-2 font-medium">Actions</th>
                </tr>
              </thead>
              <tbody>
                {images.map((img) => (
                  <tr key={img.id} className={`border-b border-slate-800/60 last:border-0 hover:bg-slate-800/30 ${img.enabled ? '' : 'opacity-50'}`}>
                    <td className="px-4 py-2.5">
                      <div className="flex items-center gap-1.5 font-medium text-slate-200">
                        {img.name}
                        {img.is_default && (
                          <span className="inline-flex items-center gap-0.5 rounded bg-amber-500/15 px-1.5 py-0.5 text-[10px] font-semibold text-amber-400" title="Default image (fallback for unmatched nodes)">
                            <IconStar className="!size-3" /> default
                          </span>
                        )}
                        {img.source === 'git' && img.build_status === 'ready' && img.update_available && (
                          <span
                            className="rounded bg-amber-500/10 px-1.5 py-0.5 text-[10px] font-medium text-amber-300"
                            title="A newer Git commit is available; current artifacts remain active until you rebuild"
                          >
                            Update available
                          </span>
                        )}
                      </div>
                      <div className="mt-0.5 max-w-56 truncate font-mono text-[10px] text-slate-500">
                        {img.oci_ref ?? img.containerfile_path ?? ''}
                      </div>
                    </td>
                    <td className="px-4 py-2.5 font-mono text-xs text-slate-400">{img.arch}</td>
                    <td className="px-4 py-2.5 text-xs">
                      {img.source === 'git' ? (
                        <span className="font-mono text-violet-300" title={`git commit ${img.git_commit}`}>
                          Git@{shortSha(img.git_commit)}
                        </span>
                      ) : img.source === 'builtin' ? (
                        <span className="text-cyan-400">Built-in</span>
                      ) : (
                        <span className="text-slate-400">UI</span>
                      )}
                    </td>
                    <td className="px-4 py-2.5">
                      <div className="flex flex-wrap items-center gap-1.5">
                        <BuildStatusBadge status={img.build_status} />
                        {img.build_queued && <BuildQueuedBadge />}
                      </div>
                    </td>
                    <td className="px-4 py-2.5">
                      <span className="inline-flex flex-wrap gap-1">
                        {img.tags.length === 0 ? (
                          <span className="text-xs text-slate-500">—</span>
                        ) : (
                          img.tags.map((t) => <TagPill key={t.tag} tag={t.tag} hint={t.required ? 'req' : undefined} />)
                        )}
                      </span>
                    </td>
                    <td className="px-4 py-2.5 font-mono text-xs text-slate-400">{img.priority}</td>
                    <td className="px-4 py-2.5 text-xs text-slate-500">{relTime(img.updated_at)}</td>
                    <td className="px-4 py-2.5">
                      <div className="flex items-center gap-1.5">
                        <button
                          type="button"
                          className={actionBtn}
                          onClick={() => doBuild(img)}
                          disabled={
                            img.build_status === 'building' || img.build_queued === true || img.source === 'builtin'
                          }
                          title={
                            img.source === 'builtin'
                              ? 'Built-in images ship prebuilt and cannot be rebuilt'
                              : img.build_status === 'building'
                                ? 'Build already in progress'
                                : img.build_queued
                                  ? 'Build queued — waiting for the active FIFO build'
                                  : img.source === 'git' && img.build_status === 'ready' && img.update_available
                                    ? 'Rebuild from the latest Git commit; current artifacts remain active until it completes'
                                    : 'POST /api/v1/images/{id}/build'
                          }
                        >
                          <IconPlayCircle className="!size-3.5" />
                          {img.source === 'git' && img.build_status === 'ready' && img.update_available ? 'Rebuild' : 'Build'}
                        </button>
                        <button type="button" className={actionBtn} onClick={() => setLogsFor(img)} title="GET /api/v1/images/{id}/logs">
                          <IconTerminal className="!size-3.5" /> Logs
                        </button>
                        <button type="button" className={actionBtn} onClick={() => setEditTarget(img)} title="PATCH /api/v1/images/{id}">
                          Edit
                        </button>
                        <button
                          type="button"
                          className={`${actionBtn} hover:!border-red-500 hover:!text-red-400`}
                          onClick={() => setDeleteTarget(img)}
                          disabled={img.is_default || img.source === 'builtin'}
                          title={
                            img.source === 'builtin'
                              ? 'Built-in images cannot be deleted'
                              : img.is_default
                                ? 'The default image cannot be deleted'
                                : 'Delete image'
                          }
                        >
                          <IconTrash className="!size-3.5" />
                        </button>
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>

      <GitReposSection />

      <NewImageModal open={showNew} onClose={() => setShowNew(false)} onCreated={() => refresh()} />
      {showPreview && <PreviewSelectionDrawer onClose={() => setShowPreview(false)} />}
      {editTarget && (
        <EditImageModal
          image={editTarget}
          onClose={() => setEditTarget(null)}
          onSaved={() => {
            setEditTarget(null);
            refresh();
          }}
        />
      )}
      {logsFor && <LogsModal image={images.find((i) => i.id === logsFor.id) ?? logsFor} onClose={() => setLogsFor(null)} />}
      <ConfirmDialog
        open={deleteTarget !== null}
        title={`Delete image "${deleteTarget?.name ?? ''}"?`}
        body="The built artifact and its build logs are removed. Nodes that pinned this image fall back to tag scoring; nodes that last booted it keep their record but lose the image reference."
        busy={deleting}
        onConfirm={doDelete}
        onCancel={() => setDeleteTarget(null)}
      />
    </div>
  );
}