/** Portable node-inventory YAML export and validated import dialogs. */

import { useEffect, useState } from 'react';
import { ApiError, exportInventory, importInventory } from '../api/client';
import type { InventoryImportResultDTO } from '../api/types';
import { toast } from './Toast';

const dialogOverlay = 'fixed inset-0 z-50 flex items-center justify-center bg-black/60 p-4';
const dialogPanel =
  'max-h-[90vh] w-full overflow-y-auto rounded-xl border border-slate-700 bg-slate-900 p-5 shadow-2xl';
const input =
  'w-full rounded-lg border border-slate-700 bg-slate-950 px-2.5 py-1.5 text-sm text-slate-200 placeholder:text-slate-600 focus:border-cyan-500 focus:outline-none';
const secondaryButton =
  'rounded-lg border border-slate-700 px-3 py-1.5 text-sm text-slate-300 hover:bg-slate-800 disabled:opacity-50';
const primaryButton =
  'rounded-lg bg-cyan-600 px-3 py-1.5 text-sm font-medium text-white hover:bg-cyan-500 disabled:opacity-50';

function useEscape(open: boolean, onClose: () => void) {
  useEffect(() => {
    if (!open) return;
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape') onClose();
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [open, onClose]);
}

export function ExportInventoryModal({ onClose }: { onClose: () => void }) {
  const [includePasswords, setIncludePasswords] = useState(false);
  const [busy, setBusy] = useState(false);
  useEscape(true, onClose);

  const download = async () => {
    if (busy) return;
    setBusy(true);
    try {
      const blob = await exportInventory(includePasswords);
      const url = URL.createObjectURL(blob);
      const anchor = document.createElement('a');
      anchor.href = url;
      anchor.download = 'fastfarm-nodes.yaml';
      document.body.appendChild(anchor);
      anchor.click();
      anchor.remove();
      window.setTimeout(() => URL.revokeObjectURL(url), 0);
      toast('fastfarm-nodes.yaml downloaded', 'success');
      onClose();
    } catch (error) {
      toast(error instanceof Error ? error.message : 'Failed to export inventory', 'error');
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className={dialogOverlay} onClick={onClose}>
      <div
        className={`${dialogPanel} max-w-md`}
        role="dialog"
        aria-modal="true"
        aria-label="Export Inventory YAML"
        onClick={(event) => event.stopPropagation()}
      >
        <h2 className="text-base font-semibold text-slate-100">Export Inventory YAML</h2>
        <p className="mt-2 text-sm leading-relaxed text-slate-400">
          Downloads deterministic, MAC-sorted node configuration only: hostnames, manual tags, image-name pins,
          disabled state, and BMC details. Cluster membership and hardware reports are not included.
        </p>
        <label className="mt-4 flex cursor-pointer items-start gap-2 text-sm text-slate-300">
          <input
            type="checkbox"
            checked={includePasswords}
            onChange={(event) => setIncludePasswords(event.target.checked)}
            className="mt-1 accent-amber-500"
          />
          <span>
            Include BMC passwords (plaintext)
            <span className="mt-1 block text-xs text-amber-400/90">
              Unchecked by default. Enable only for a private full backup; the file will contain plaintext secrets.
            </span>
          </span>
        </label>
        <div className="mt-5 flex justify-end gap-2">
          <button type="button" className={secondaryButton} onClick={onClose} disabled={busy}>
            Cancel
          </button>
          <button type="button" className={primaryButton} onClick={() => void download()} disabled={busy}>
            {busy ? 'Preparing…' : 'Download fastfarm-nodes.yaml'}
          </button>
        </div>
      </div>
    </div>
  );
}

function resultFromError(error: unknown): InventoryImportResultDTO | null {
  if (!(error instanceof ApiError) || !error.payload || typeof error.payload !== 'object') return null;
  const payload = error.payload as Partial<InventoryImportResultDTO>;
  if (!Array.isArray(payload.errors) || !Array.isArray(payload.nodes)) return null;
  return {
    dry_run: payload.dry_run ?? true,
    created: payload.created ?? 0,
    updated: payload.updated ?? 0,
    unchanged: payload.unchanged ?? 0,
    builds_queued: payload.builds_queued ?? [],
    warnings: payload.warnings ?? [],
    errors: payload.errors,
    nodes: payload.nodes,
  };
}

export function ImportInventoryModal({
  onClose,
  onApplied,
}: {
  onClose: () => void;
  onApplied: (result: InventoryImportResultDTO) => void;
}) {
  const [yamlText, setYamlText] = useState('');
  const [preview, setPreview] = useState<InventoryImportResultDTO | null>(null);
  const [busy, setBusy] = useState<'preview' | 'apply' | null>(null);
  const [error, setError] = useState('');
  useEscape(true, onClose);

  const changeYaml = (value: string) => {
    setYamlText(value);
    setPreview(null);
    setError('');
  };

  const previewImport = async () => {
    if (!yamlText.trim() || busy) return;
    setBusy('preview');
    setError('');
    try {
      setPreview(await importInventory(yamlText, true));
    } catch (caught) {
      const result = resultFromError(caught);
      if (result) setPreview(result);
      else setError(caught instanceof Error ? caught.message : 'Failed to preview inventory import');
    } finally {
      setBusy(null);
    }
  };

  const applyImport = async () => {
    if (!preview || preview.errors.length > 0 || busy) return;
    setBusy('apply');
    setError('');
    try {
      const result = await importInventory(yamlText, false);
      onApplied(result);
      onClose();
    } catch (caught) {
      const result = resultFromError(caught);
      if (result) setPreview(result);
      else setError(caught instanceof Error ? caught.message : 'Failed to apply inventory import');
    } finally {
      setBusy(null);
    }
  };

  const hasErrors = (preview?.errors.length ?? 0) > 0;
  return (
    <div className={dialogOverlay} onClick={onClose}>
      <div
        className={`${dialogPanel} max-w-3xl`}
        role="dialog"
        aria-modal="true"
        aria-label="Import Inventory YAML"
        onClick={(event) => event.stopPropagation()}
      >
        <div className="flex items-start justify-between gap-3">
          <div>
            <h2 className="text-base font-semibold text-slate-100">Import Inventory YAML</h2>
            <p className="mt-1 text-xs text-slate-500">
              Preview validates the complete document before anything is written. Existing nodes omitted from the file
              are left untouched.
            </p>
          </div>
          <button type="button" className={secondaryButton} onClick={onClose} aria-label="Close import">
            Close
          </button>
        </div>

        <div className="mt-4 grid gap-3 sm:grid-cols-[minmax(0,1fr)_minmax(0,2fr)]">
          <div>
            <label htmlFor="inventory-yaml-file" className="mb-1 block text-[11px] font-medium uppercase text-slate-400">
              YAML file
            </label>
            <input
              id="inventory-yaml-file"
              type="file"
              accept=".yaml,.yml,text/yaml"
              className="w-full text-xs text-slate-400 file:mr-2 file:rounded-lg file:border-0 file:bg-slate-800 file:px-2.5 file:py-1.5 file:text-slate-200"
              onChange={(event) => {
                const file = event.target.files?.[0];
                event.target.value = '';
                if (!file) return;
                void file.text().then((text) => changeYaml(text));
              }}
            />
          </div>
          <div>
            <label htmlFor="inventory-yaml-text" className="mb-1 block text-[11px] font-medium uppercase text-slate-400">
              Inventory YAML
            </label>
            <textarea
              id="inventory-yaml-text"
              rows={10}
              value={yamlText}
              onChange={(event) => changeYaml(event.target.value)}
              placeholder={'version: 1\nnodes:\n  - mac: "aa:bb:cc:dd:ee:ff"\n    hostname: "gpu-01"'}
              className={`${input} font-mono text-xs`}
            />
          </div>
        </div>

        <div className="mt-3 flex flex-wrap items-center gap-2">
          <button
            type="button"
            className={secondaryButton}
            onClick={() => void previewImport()}
            disabled={!yamlText.trim() || busy !== null}
          >
            {busy === 'preview' ? 'Validating…' : 'Preview Import'}
          </button>
          <button
            type="button"
            className={primaryButton}
            onClick={() => void applyImport()}
            disabled={!preview || hasErrors || busy !== null}
          >
            {busy === 'apply' ? 'Applying…' : 'Apply Import'}
          </button>
          {preview && !hasErrors && <span className="text-xs text-slate-500">Preview ready — review before applying.</span>}
        </div>

        {error && <p className="mt-3 rounded-lg bg-red-950/40 p-3 text-sm text-red-300">{error}</p>}

        {preview && (
          <div className="mt-4 space-y-3">
            <div className="grid grid-cols-3 gap-2 text-center">
              {[
                ['Created', preview.created, 'text-cyan-300'],
                ['Updated', preview.updated, 'text-amber-300'],
                ['Unchanged', preview.unchanged, 'text-slate-300'],
              ].map(([label, count, color]) => (
                <div key={label} className="rounded-lg border border-slate-800 bg-slate-950 p-2">
                  <div className={`text-lg font-semibold ${color}`}>{count}</div>
                  <div className="text-[11px] uppercase text-slate-500">{label}</div>
                </div>
              ))}
            </div>

            {preview.errors.length > 0 && (
              <div className="rounded-lg border border-red-900/60 bg-red-950/20 p-3">
                <h3 className="text-xs font-semibold uppercase text-red-300">Validation errors</h3>
                <ul className="mt-1 list-disc pl-4 text-xs text-red-200">
                  {preview.errors.map((issue, index) => (
                    <li key={`${issue.mac}-${issue.field}-${index}`}>
                      {issue.mac && <span className="font-mono">{issue.mac}: </span>}
                      {issue.field && <span className="font-mono">{issue.field}: </span>}
                      {issue.message}
                    </li>
                  ))}
                </ul>
              </div>
            )}

            {preview.warnings.length > 0 && (
              <div className="rounded-lg border border-amber-900/60 bg-amber-950/20 p-3">
                <h3 className="text-xs font-semibold uppercase text-amber-300">Warnings</h3>
                <ul className="mt-1 list-disc pl-4 text-xs text-amber-200">
                  {preview.warnings.map((issue, index) => (
                    <li key={`warning-${index}`}>
                      {issue.mac && <span className="font-mono">{issue.mac}: </span>}
                      {issue.message}
                    </li>
                  ))}
                </ul>
              </div>
            )}

            {preview.builds_queued.length > 0 && (
              <p className="text-xs text-slate-300">
                On-demand builds: <span className="font-mono text-cyan-300">{preview.builds_queued.join(', ')}</span>
              </p>
            )}

            {preview.nodes.length > 0 && (
              <div className="overflow-x-auto rounded-lg border border-slate-800">
                <table className="w-full text-left text-xs">
                  <thead className="bg-slate-950 text-[10px] uppercase text-slate-500">
                    <tr>
                      <th className="px-2 py-1.5">Action</th>
                      <th className="px-2 py-1.5">MAC</th>
                      <th className="px-2 py-1.5">Hostname</th>
                      <th className="px-2 py-1.5">Image pin</th>
                    </tr>
                  </thead>
                  <tbody>
                    {preview.nodes.map((node) => (
                      <tr key={node.mac} className="border-t border-slate-800">
                        <td className="px-2 py-1.5 capitalize text-slate-300">{node.action}</td>
                        <td className="px-2 py-1.5 font-mono text-slate-400">{node.mac}</td>
                        <td className="px-2 py-1.5 text-slate-300">{node.hostname || '—'}</td>
                        <td className="px-2 py-1.5 text-slate-300">
                          {node.pinned_image || '—'}
                          {node.pending_pin && <span className="ml-1 text-amber-400">(pending)</span>}
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </div>
        )}
      </div>
    </div>
  );
}
