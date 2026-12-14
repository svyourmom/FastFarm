/**
 * EditImageModal — PATCH /api/v1/images/{id} (UI_LAYOUT §4.2):
 * name, OCI-reference vs Containerfile source-mode toggle (exactly one
 * source is submitted; the inactive field is cleared), #tag chip input with
 * per-tag Required toggle, priority, enabled switch, is_default switch.
 *
 * Builtin images (source === 'builtin', e.g. the FastFarm default) have no
 * operator-editable source row — EnsureDefault builds them from the bundled
 * recipe — so the source toggle is hidden for them and neither source field
 * is sent in the PATCH (everything else stays editable).
 */

import { useState } from 'react';
import { updateImage } from '../api/client';
import type { ImageDTO, ImageTagDTO } from '../api/types';
import { IconX } from './Icons';
import { toast } from './Toast';

/** Which single source the form submits (mirrors ImagesPage's SourceMode). */
type SourceMode = 'oci' | 'containerfile';

interface Props {
  image: ImageDTO;
  onClose: () => void;
  onSaved: () => void;
}

export function EditImageModal({ image, onClose, onSaved }: Props) {
  // Builtin rows carry no operator-editable source (EnsureDefault builds
  // them from the bundled recipe), so the source controls are hidden and
  // the source fields are never sent in the PATCH.
  const isBuiltin = image.source === 'builtin';
  const [name, setName] = useState(image.name);
  const [sourceMode, setSourceMode] = useState<SourceMode>(image.oci_ref ? 'oci' : 'containerfile');
  const [ociRef, setOciRef] = useState(image.oci_ref ?? '');
  const [containerfile, setContainerfile] = useState(image.containerfile_path ?? '');
  const [tags, setTags] = useState<ImageTagDTO[]>(image.tags);
  const [tagInput, setTagInput] = useState('');
  const [priority, setPriority] = useState(String(image.priority));
  const [kernelArgs, setKernelArgs] = useState(image.kernel_args ?? '');
  const [enabled, setEnabled] = useState(image.enabled);
  const [isDefault, setIsDefault] = useState(image.is_default);
  const [busy, setBusy] = useState(false);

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
    if (!isBuiltin) {
      if (sourceMode === 'oci' && !ociRef.trim()) return toast('OCI reference is required', 'error');
      if (sourceMode === 'containerfile' && !containerfile.trim()) return toast('Containerfile is required', 'error');
    }
    setBusy(true);
    try {
      await updateImage(image.id, {
        name: name.trim(),
        // Exactly one source is submitted; the inactive field is cleared so
        // the row never ends up with both oci_ref and containerfile set.
        // Builtin images keep their FastFarm-managed source: omit both.
        ...(isBuiltin
          ? {}
          : {
              oci_ref: sourceMode === 'oci' ? ociRef.trim() : '',
              containerfile: sourceMode === 'containerfile' ? containerfile.trim() : '',
            }),
        tags,
        priority: Number(priority) || 0,
        kernel_args: kernelArgs.trim(),
        enabled,
        is_default: isDefault,
      });
      toast(`Image "${name}" updated`, 'success');
      onSaved();
    } catch (e) {
      toast(e instanceof Error ? e.message : 'Failed to update image', 'error');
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
        aria-label={`Edit image ${image.name}`}
      >
        <h2 className="text-base font-semibold text-slate-100">
          Edit Image <span className="font-mono text-sm text-slate-400">{image.id}</span>
        </h2>
        <div className="mt-4 flex flex-col gap-3">
          <div>
            <label className={label}>Name</label>
            <input className={input} value={name} onChange={(e) => setName(e.target.value)} />
          </div>
          {isBuiltin ? (
            <div>
              <label className={label}>Source</label>
              <p className="rounded-lg border border-slate-800 bg-slate-950 px-2.5 py-1.5 text-xs text-slate-400">
                Built-in image — its source is managed by FastFarm (bundled recipe) and cannot be changed here.
              </p>
            </div>
          ) : (
            <>
              <div>
                <label className={label}>Source</label>
                <div className="flex gap-2">
                  <button type="button" className={modeBtn(sourceMode === 'oci')} onClick={() => setSourceMode('oci')}>
                    OCI Reference
                  </button>
                  <button
                    type="button"
                    className={modeBtn(sourceMode === 'containerfile')}
                    onClick={() => setSourceMode('containerfile')}
                  >
                    Containerfile
                  </button>
                </div>
              </div>

              {sourceMode === 'oci' ? (
                <div>
                  <label className={label}>OCI reference</label>
                  <input className={`${input} font-mono text-xs`} value={ociRef} onChange={(e) => setOciRef(e.target.value)} placeholder="ghcr.io/org/image:tag" />
                </div>
              ) : (
                <div>
                  <label className={label}>Containerfile path / inline</label>
                  <textarea className={`${input} font-mono text-xs`} rows={3} value={containerfile} onChange={(e) => setContainerfile(e.target.value)} />
                </div>
              )}
            </>
          )}

          {/* Tag chip editor with Required toggle */}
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

          <div className="grid grid-cols-2 gap-3">
            <div>
              <label className={label}>Priority</label>
              <input className={input} type="number" value={priority} onChange={(e) => setPriority(e.target.value)} />
            </div>
            <div>
              <label className={label}>Kernel args</label>
              <input className={`${input} font-mono text-xs`} value={kernelArgs} onChange={(e) => setKernelArgs(e.target.value)} />
            </div>
          </div>

          <div className="flex flex-col gap-2">
            <label className="flex items-center gap-2 text-sm text-slate-300">
              <input type="checkbox" checked={enabled} onChange={(e) => setEnabled(e.target.checked)} className="accent-cyan-500" />
              Enabled (eligible for selection)
            </label>
            <label className="flex items-center gap-2 text-sm text-slate-300">
              <input
                type="checkbox"
                checked={isDefault}
                onChange={(e) => setIsDefault(e.target.checked)}
                className="accent-amber-500"
                disabled={image.is_diagnostics}
              />
              Default image (fallback for unmatched nodes)
            </label>
          </div>
        </div>

        <div className="mt-5 flex justify-end gap-2">
          <button type="button" onClick={onClose} className="rounded-lg border border-slate-700 px-3 py-1.5 text-sm text-slate-300 hover:bg-slate-800">
            Cancel
          </button>
          <button type="button" onClick={submit} disabled={busy} className="rounded-lg bg-cyan-600 px-3 py-1.5 text-sm font-medium text-white hover:bg-cyan-500 disabled:opacity-50">
            {busy ? 'Saving…' : 'Save Changes'}
          </button>
        </div>
      </div>
    </div>
  );
}