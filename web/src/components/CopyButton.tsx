/** CopyButton — copies text; execCommand fallback for http:// LAN origins where the async clipboard API is unavailable. */

import { useCallback, useRef, useState } from 'react';
import { IconCheck, IconCopy } from './Icons';

export function CopyButton({ text, title }: { text: string; title?: string }) {
  const [copied, setCopied] = useState(false);
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null);

  const copy = useCallback(async () => {
    let ok = false;
    try {
      if (navigator.clipboard?.writeText) {
        await navigator.clipboard.writeText(text);
        ok = true;
      }
    } catch {
      /* fall through to legacy path */
    }
    if (!ok) {
      try {
        const ta = document.createElement('textarea');
        ta.value = text;
        ta.style.position = 'fixed';
        ta.style.opacity = '0';
        document.body.appendChild(ta);
        ta.select();
        ok = document.execCommand('copy');
        document.body.removeChild(ta);
      } catch {
        ok = false;
      }
    }
    if (ok) {
      setCopied(true);
      if (timer.current) clearTimeout(timer.current);
      timer.current = setTimeout(() => setCopied(false), 1500);
    }
  }, [text]);

  return (
    <button
      type="button"
      onClick={copy}
      title={title ?? 'Copy'}
      aria-label={title ?? 'Copy'}
      className={`inline-flex items-center rounded p-1 transition-colors ${
        copied ? 'text-green-400' : 'text-slate-400 hover:bg-slate-800 hover:text-slate-200'
      }`}
    >
      {copied ? <IconCheck /> : <IconCopy />}
    </button>
  );
}