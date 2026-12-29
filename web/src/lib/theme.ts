/**
 * Theme preference management — matches docs/website/js/theme.js so the
 * embedded FastFarm Web UI and the static documentation site share the exact
 * University Workbench tokens, localStorage key (`ff-theme`), and `[data-mode]`
 * attribute contract.
 */

import { useEffect, useState } from 'react';

export type ThemeMode = 'light' | 'dark';

const STORAGE_KEY = 'ff-theme';

function systemPrefersDark(): boolean {
  return typeof window !== 'undefined' && Boolean(window.matchMedia?.('(prefers-color-scheme: dark)').matches);
}

export function getEffectiveTheme(): ThemeMode {
  if (typeof document !== 'undefined') {
    const explicit = document.documentElement.dataset.mode || document.documentElement.dataset.theme;
    if (explicit === 'dark' || explicit === 'light') return explicit;
  }
  return systemPrefersDark() ? 'dark' : 'light';
}

export function applyTheme(mode: ThemeMode): void {
  if (typeof document === 'undefined') return;
  document.documentElement.dataset.mode = mode;
  document.documentElement.dataset.theme = mode;
  try {
    localStorage.setItem(STORAGE_KEY, mode);
  } catch {
    /* private/blocked storage */
  }
}

export function useTheme(): { mode: ThemeMode; toggle: () => void } {
  const [mode, setMode] = useState<ThemeMode>(getEffectiveTheme);

  useEffect(() => {
    const mq = window.matchMedia?.('(prefers-color-scheme: dark)');
    if (!mq?.addEventListener) return;
    const onChange = () => {
      const explicit = document.documentElement.dataset.mode || document.documentElement.dataset.theme;
      if (!explicit) setMode(mq.matches ? 'dark' : 'light');
    };
    mq.addEventListener('change', onChange);
    return () => mq.removeEventListener('change', onChange);
  }, []);

  const toggle = () => {
    const next: ThemeMode = mode === 'dark' ? 'light' : 'dark';
    applyTheme(next);
    setMode(next);
  };

  return { mode, toggle };
}
