/**
 * Companion-plugin actions for Node Inventory (docs/PLUGINS.md §2, §5).
 *
 * The registry is deliberately data-driven: node actions are filtered by
 * scope/tags, global actions live in PluginsStatusCard, and capability params
 * are rendered from the manifest rather than from plugin-specific UI code.
 */

import { useEffect, useId, useState } from 'react';
import { deletePlugin, runPluginAction } from '../api/client';
import type {
  NodeDTO,
  PluginActionRequest,
  PluginCapabilityDTO,
  PluginDTO,
  PluginParamDTO,
} from '../api/types';
import { relTime } from '../lib/format';
import { ConfirmDialog } from './ConfirmDialog';
import { IconX } from './Icons';
import { toast } from './Toast';

interface ActionItem {
  plugin: PluginDTO;
  capability: PluginCapabilityDTO;
  /** Present for node-scoped actions; omitted for global actions. */
  nodeId?: string;
}

type ParamValue = string | boolean;

function paramsFor(capability: PluginCapabilityDTO): PluginParamDTO[] {
  return capability.params ?? [];
}

function initialValues(params: PluginParamDTO[]): Record<string, ParamValue> {
  const values: Record<string, ParamValue> = {};
  for (const param of params) {
    if (param.type === 'boolean') {
      values[param.name] = param.default === true;
    } else if (param.default === undefined || param.default === null) {
      values[param.name] = '';
    } else {
      values[param.name] = String(param.default);
    }
  }
  return values;
}

function valueIsMissing(param: PluginParamDTO, value: ParamValue | undefined): boolean {
  // false is a valid, present boolean value (including for required booleans).
  if (param.type === 'boolean') return false;
  return String(value ?? '').trim() === '';
}

function valuesAreValid(params: PluginParamDTO[], values: Record<string, ParamValue>): boolean {
  return params.every((param) => {
    const value = values[param.name];
    if (param.required && valueIsMissing(param, value)) return false;
    if (param.type === 'number' && !valueIsMissing(param, value)) {
      return Number.isFinite(Number(value));
    }
    return true;
  });
}

function extraFromValues(
  params: PluginParamDTO[],
  values: Record<string, ParamValue>,
): Record<string, unknown> | null {
  const extra: Record<string, unknown> = {};
  for (const param of params) {
    const value = values[param.name];
    if (param.type === 'boolean') {
      // Booleans always have a type-correct value; false is not an empty value.
      extra[param.name] = value === true;
      continue;
    }
    const text = String(value ?? '');
    if (text.trim() === '') {
      // Blank optional fields are omitted, as required by the action contract.
      if (!param.required) continue;
      return null;
    }
    if (param.type === 'number') {
      const number = Number(text);
      if (!Number.isFinite(number)) return null;
      extra[param.name] = number;
    } else {
      extra[param.name] = text;
    }
  }
  return extra;
}

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

/** Buttons + confirmation/parameter dialogs shared by node and global cards. */
function ActionButtons({
  items,
  onCompleted,
}: {
  items: ActionItem[];
  onCompleted?: () => void;
}) {
  const idPrefix = useId();
  const [confirmItem, setConfirmItem] = useState<ActionItem | null>(null);
  const [paramItem, setParamItem] = useState<ActionItem | null>(null);
  const [values, setValues] = useState<Record<string, ParamValue>>({});
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    if (!confirmItem && !paramItem) return;
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape' && !busy) {
        setConfirmItem(null);
        setParamItem(null);
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [busy, confirmItem, paramItem]);

  if (items.length === 0) return null;

  const execute = async (item: ActionItem, extra: Record<string, unknown>): Promise<boolean> => {
    setBusy(true);
    const body: PluginActionRequest = {
      ...(item.nodeId ? { node_id: item.nodeId } : {}),
      extra,
    };
    try {
      const response = await runPluginAction(item.plugin.name, item.capability.id, body);
      // The proxy relays the plugin's raw JSON. In particular, do not replace
      // a plugin-provided detail with a generic FastFarm error message.
      toast(
        typeof response.detail === 'string' && response.detail
          ? response.detail
          : `${item.capability.label} completed`,
        'success',
      );
      onCompleted?.();
      return true;
    } catch (error) {
      toast(errorMessage(error), 'error');
      return false;
    } finally {
      setBusy(false);
    }
  };

  const openAction = (item: ActionItem) => {
    if (item.plugin.status === 'offline' || busy) return;
    const params = paramsFor(item.capability);
    if (params.length > 0) {
      setValues(initialValues(params));
      setParamItem(item);
    } else if (item.capability.confirm) {
      setConfirmItem(item);
    } else {
      void execute(item, {});
    }
  };

  const params = paramItem ? paramsFor(paramItem.capability) : [];
  const valid = valuesAreValid(params, values);

  return (
    <>
      <div className="flex flex-wrap gap-2">
        {items.map((item) => {
          const offline = item.plugin.status === 'offline';
          const key = `${item.plugin.name}:${item.capability.id}`;
          return (
            <button
              key={key}
              type="button"
              data-plugin-name={item.plugin.name}
              data-capability-id={item.capability.id}
              disabled={offline || busy}
              title={offline ? `Plugin ${item.plugin.name} is offline` : `${item.plugin.name} · ${item.capability.id}`}
              onClick={() => openAction(item)}
              className={`rounded-lg border px-3 py-1.5 text-xs font-medium disabled:cursor-not-allowed disabled:opacity-45 ${
                item.capability.danger
                  ? 'border-red-600/50 text-red-300 hover:bg-red-600/10'
                  : 'border-slate-700 text-slate-300 hover:bg-slate-800'
              }`}
            >
              {item.capability.label}
            </button>
          );
        })}
      </div>

      <ConfirmDialog
        open={confirmItem !== null}
        title={confirmItem ? `Confirm ${confirmItem.capability.label}` : ''}
        body={
          confirmItem
            ? `Run ${confirmItem.capability.label} using plugin ${confirmItem.plugin.name}${
                confirmItem.nodeId ? ` for node ${confirmItem.nodeId}` : ''
              }?`
            : ''
        }
        confirmLabel="Run"
        busy={busy}
        onConfirm={() => {
          const item = confirmItem;
          if (!item) return;
          void execute(item, {}).then((ok) => {
            if (ok) setConfirmItem(null);
          });
        }}
        onCancel={() => setConfirmItem(null)}
      />

      {paramItem && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 p-4"
          role="dialog"
          aria-modal="true"
          aria-label={paramItem.capability.label}
          onClick={() => {
            if (!busy) setParamItem(null);
          }}
        >
          <div
            className="w-full max-w-md rounded-xl border border-slate-700 bg-slate-900 p-5 shadow-2xl"
            onClick={(event) => event.stopPropagation()}
          >
            <div className="flex items-start gap-3">
              <div className="min-w-0 flex-1">
                <h2 className="text-base font-semibold text-slate-100">{paramItem.capability.label}</h2>
                <p className="mt-1 text-xs text-slate-500">
                  {paramItem.plugin.name} · {paramItem.plugin.version}
                </p>
              </div>
              <button
                type="button"
                aria-label="Close plugin action"
                disabled={busy}
                onClick={() => setParamItem(null)}
                className="rounded p-1 text-slate-400 hover:bg-slate-800 hover:text-slate-200 disabled:opacity-50"
              >
                <IconX />
              </button>
            </div>

            <form
              className="mt-4"
              noValidate
              onSubmit={(event) => {
                event.preventDefault();
                if (!paramItem || !valid || busy) return;
                const extra = extraFromValues(params, values);
                if (!extra) {
                  toast('Check the required plugin parameters', 'error');
                  return;
                }
                const item = paramItem;
                void execute(item, extra).then((ok) => {
                  if (ok) setParamItem(null);
                });
              }}
            >
              <div className="flex flex-col gap-3">
                {params.map((param) => {
                  const fieldId = `${idPrefix}-${param.name}`;
                  const value = values[param.name];
                  const label = (
                    <label htmlFor={fieldId} className="text-xs font-medium text-slate-400">
                      {param.label}
                      {param.required && <span aria-hidden="true"> *</span>}
                    </label>
                  );
                  if (param.type === 'boolean') {
                    return (
                      <label key={param.name} htmlFor={fieldId} className="flex items-center gap-2 text-sm text-slate-300">
                        <input
                          id={fieldId}
                          aria-label={param.label}
                          type="checkbox"
                          checked={value === true}
                          disabled={busy}
                          onChange={(event) =>
                            setValues((current) => ({ ...current, [param.name]: event.target.checked }))
                          }
                          className="size-4 accent-cyan-500"
                        />
                        {param.label}
                        {param.required && <span aria-hidden="true"> *</span>}
                      </label>
                    );
                  }
                  if (param.type === 'select') {
                    return (
                      <div key={param.name}>
                        {label}
                        <select
                          id={fieldId}
                          aria-label={param.label}
                          required={param.required}
                          disabled={busy}
                          value={String(value ?? '')}
                          onChange={(event) =>
                            setValues((current) => ({ ...current, [param.name]: event.target.value }))
                          }
                          className="mt-1 w-full rounded-lg border border-slate-700 bg-slate-950 px-2.5 py-1.5 text-sm text-slate-200 focus:border-cyan-500 focus:outline-none"
                        >
                          <option value="">{param.required ? 'Select…' : 'Not set'}</option>
                          {(param.options ?? []).map((option) => (
                            <option key={option} value={option}>
                              {option}
                            </option>
                          ))}
                        </select>
                      </div>
                    );
                  }
                  return (
                    <div key={param.name}>
                      {label}
                      <input
                        id={fieldId}
                        aria-label={param.label}
                        type={param.type === 'number' ? 'number' : param.type === 'url' ? 'url' : 'text'}
                        required={param.required}
                        disabled={busy}
                        value={String(value ?? '')}
                        placeholder={param.placeholder}
                        onChange={(event) =>
                          setValues((current) => ({ ...current, [param.name]: event.target.value }))
                        }
                        className="mt-1 w-full rounded-lg border border-slate-700 bg-slate-950 px-2.5 py-1.5 text-sm text-slate-200 placeholder:text-slate-600 focus:border-cyan-500 focus:outline-none"
                      />
                    </div>
                  );
                })}
              </div>
              {!valid && (
                <p className="mt-3 text-xs text-amber-300">
                  Complete all required fields with valid values to run this action.
                </p>
              )}
              <div className="mt-5 flex justify-end gap-2">
                <button
                  type="button"
                  disabled={busy}
                  onClick={() => setParamItem(null)}
                  className="rounded-lg border border-slate-700 px-3 py-1.5 text-sm text-slate-300 hover:bg-slate-800 disabled:opacity-50"
                >
                  Cancel
                </button>
                <button
                  type="submit"
                  disabled={!valid || busy}
                  className={`rounded-lg px-3 py-1.5 text-sm font-medium text-white disabled:cursor-not-allowed disabled:opacity-50 ${
                    paramItem.capability.danger ? 'bg-red-600 hover:bg-red-500' : 'bg-cyan-600 hover:bg-cyan-500'
                  }`}
                >
                  {busy ? 'Working…' : 'Run'}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}
    </>
  );
}

/** Per-node capabilities, filtered by scope and every required tag. */
export function NodePluginActions({
  node,
  plugins,
  onCompleted,
}: {
  node: NodeDTO;
  plugins: PluginDTO[];
  onCompleted?: () => void;
}) {
  const items: ActionItem[] = plugins.flatMap((plugin) =>
    plugin.capabilities
      .filter(
        (capability) =>
          capability.scope === 'node' &&
          (capability.requires_tags ?? []).every((tag) => (node.tags ?? []).includes(tag)),
      )
      .map((capability) => ({ plugin, capability, nodeId: node.id })),
  );

  if (items.length === 0) return null;
  return (
    <div className="border-t border-slate-800 px-4 py-3">
      <h3 className="mb-2 text-[11px] font-semibold tracking-wide text-slate-500 uppercase">Plugin Actions</h3>
      <ActionButtons items={items} onCompleted={onCompleted} />
    </div>
  );
}

function PluginsStatusCardContent({
  plugins,
  onChanged,
}: {
  plugins: PluginDTO[];
  onChanged: () => void;
}) {
  const [removing, setRemoving] = useState<PluginDTO | null>(null);
  const [busy, setBusy] = useState(false);
  const globalItems: ActionItem[] = plugins.flatMap((plugin) =>
    plugin.capabilities
      .filter((capability) => capability.scope === 'global')
      .map((capability) => ({ plugin, capability })),
  );

  const remove = async () => {
    if (!removing) return;
    setBusy(true);
    try {
      await deletePlugin(removing.name);
      toast(`Plugin ${removing.name} removed`, 'success');
      setRemoving(null);
      onChanged();
    } catch (error) {
      toast(errorMessage(error), 'error');
    } finally {
      setBusy(false);
    }
  };

  return (
    <section aria-label="Plugins" className="rounded-xl border border-slate-800 bg-slate-900/50 p-4">
      <div className="flex items-center justify-between gap-3">
        <div>
          <h2 className="text-sm font-semibold text-slate-100">Plugins</h2>
          <p className="mt-0.5 text-xs text-slate-500">Companion plugin registry and global actions</p>
        </div>
        <span className="text-xs text-slate-500">{plugins.length} registered</span>
      </div>

      <div className="mt-3 flex flex-col gap-2">
        {plugins.map((plugin) => (
          <div
            key={plugin.name}
            data-plugin-name={plugin.name}
            className="flex flex-wrap items-center gap-x-3 gap-y-2 rounded-lg border border-slate-800 bg-slate-950/40 px-3 py-2"
          >
            <div className="min-w-0">
              <div className="flex flex-wrap items-center gap-2">
                <span className="font-mono text-sm text-slate-200">{plugin.name}</span>
                <span className="text-xs text-slate-500">v{plugin.version}</span>
                <span
                  className={`rounded-full px-2 py-0.5 text-[10px] font-semibold uppercase ${
                    plugin.status === 'online'
                      ? 'bg-green-500/10 text-green-400'
                      : 'bg-amber-500/10 text-amber-300'
                  }`}
                >
                  {plugin.status}
                </span>
              </div>
              <p className="mt-1 text-[11px] text-slate-500">last seen {relTime(plugin.last_seen_at)}</p>
            </div>
            <button
              type="button"
              title={`Remove ${plugin.name}`}
              data-plugin-name={plugin.name}
              onClick={() => setRemoving(plugin)}
              className="ml-auto rounded-lg border border-red-600/40 px-2.5 py-1 text-xs text-red-300 hover:bg-red-600/10"
            >
              Remove
            </button>
          </div>
        ))}
      </div>

      {globalItems.length > 0 && (
        <div className="mt-3 border-t border-slate-800 pt-3">
          <h3 className="mb-2 text-[11px] font-semibold tracking-wide text-slate-500 uppercase">Global actions</h3>
          <ActionButtons items={globalItems} onCompleted={onChanged} />
        </div>
      )}

      <ConfirmDialog
        open={removing !== null}
        title={removing ? `Remove plugin ${removing.name}?` : ''}
        body={
          removing
            ? `Remove ${removing.name} from the registry? Its node and global actions will disappear until it registers again.`
            : ''
        }
        confirmLabel="Remove"
        busy={busy}
        onConfirm={() => void remove()}
        onCancel={() => setRemoving(null)}
      />
    </section>
  );
}

/** Strict zero-plugin standalone behavior: no card or action DOM at all. */
export function PluginsStatusCard({
  plugins,
  onChanged,
}: {
  plugins: PluginDTO[];
  onChanged: () => void;
}) {
  if (plugins.length === 0) return null;
  return <PluginsStatusCardContent plugins={plugins} onChanged={onChanged} />;
}
