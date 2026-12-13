/**
 * Toast — lightweight global notifier. `toast(msg, kind?)` from anywhere;
 * <ToastHost /> mounted once in App renders the stack (bottom-right).
 */

import { useSyncExternalStore } from 'react';
import { IconAlert, IconCheck, IconX } from './Icons';

export type ToastKind = 'success' | 'error' | 'info';
export interface ToastItem {
  id: number;
  kind: ToastKind;
  message: string;
}

let seq = 0;
let items: ToastItem[] = [];
const subs = new Set<() => void>();
const emit = () => {
  for (const s of subs) s();
};

export function toast(message: string, kind: ToastKind = 'info') {
  const item: ToastItem = { id: ++seq, kind, message };
  items = [...items, item];
  emit();
  setTimeout(() => dismissToast(item.id), kind === 'error' ? 6000 : 3500);
}

export function dismissToast(id: number) {
  items = items.filter((t) => t.id !== id);
  emit();
}

export function ToastHost() {
  const list = useSyncExternalStore(
    (cb) => {
      subs.add(cb);
      return () => subs.delete(cb);
    },
    () => items,
    () => items,
  );
  if (list.length === 0) return null;
  return (
    <div className="pointer-events-none fixed right-4 bottom-4 z-[60] flex w-80 max-w-[calc(100vw-2rem)] flex-col gap-2">
      {list.map((t) => (
        <div
          key={t.id}
          role="status"
          className={`pointer-events-auto flex items-start gap-2 rounded-lg border px-3 py-2 text-sm shadow-lg backdrop-blur ${
            t.kind === 'success'
              ? 'border-green-600/50 bg-green-950/90 text-green-200'
              : t.kind === 'error'
                ? 'border-red-600/50 bg-red-950/90 text-red-200'
                : 'border-slate-600/60 bg-slate-900/95 text-slate-200'
          }`}
        >
          <span className="mt-0.5 shrink-0">
            {t.kind === 'success' ? <IconCheck /> : t.kind === 'error' ? <IconAlert /> : null}
          </span>
          <span className="min-w-0 flex-1 break-words">{t.message}</span>
          <button
            type="button"
            onClick={() => dismissToast(t.id)}
            aria-label="Dismiss"
            className="shrink-0 opacity-60 hover:opacity-100"
          >
            <IconX />
          </button>
        </div>
      ))}
    </div>
  );
}