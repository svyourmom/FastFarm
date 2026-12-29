/**
 * HealthBar — always-visible strip above the app shell (docs/UI_LAYOUT.md §2).
 *
 * Polls GET /api/v1/pxe/health + GET /api/v1/settings every 15s. Every pill
 * links to /pxe; the SSH-key control opens an inline popover to set the
 * default key (PATCH /api/v1/settings).
 */

import { useState } from 'react';
import { Link, useNavigate } from 'react-router-dom';
import { getSettings, pxeHealth, updateSettings } from '../api/client';
import { useQuery } from '../hooks/useQuery';
import { keyLabel } from '../lib/format';
import { useTheme } from '../lib/theme';
import { ServiceStatusBadge } from './StatusBadge';
import { toast } from './Toast';

const pill =
  'inline-flex items-center gap-1.5 rounded-md border border-slate-800 bg-slate-900/70 px-2 py-1 text-[11px] text-slate-400 transition-colors hover:border-slate-600 hover:text-slate-200';

function Ok({ ok, label }: { ok: boolean; label: string }) {
  return (
    <span className="inline-flex items-center gap-1">
      <span
        className="inline-block size-1.5 rounded-full"
        style={{ backgroundColor: ok ? 'var(--status-online)' : 'var(--status-danger)' }}
        aria-hidden
      />
      {label}
      <span className={ok ? 'text-green-400' : 'text-red-400'}>{ok ? '✓' : '✗'}</span>
    </span>
  );
}

function SshKeyControl({ pubkey, onSaved }: { pubkey: string; onSaved: (k: string) => void }) {
  const [open, setOpen] = useState(false);
  const [value, setValue] = useState('');
  const [busy, setBusy] = useState(false);
  const set = pubkey !== '';

  const save = async () => {
    if (!value.trim()) {
      toast('Paste a public key first', 'error');
      return;
    }
    setBusy(true);
    try {
      const s = await updateSettings({ ssh_pubkey: value.trim() });
      onSaved(s.ssh_pubkey);
      setOpen(false);
      setValue('');
      toast('Default SSH key saved', 'success');
    } catch (e) {
      toast(e instanceof Error ? e.message : 'Failed to save SSH key', 'error');
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="relative">
      {set ? (
        <button
          type="button"
          onClick={() => setOpen((o) => !o)}
          className="inline-flex items-center gap-1.5 rounded-md border border-green-600/40 bg-green-600/10 px-2 py-1 text-[11px] font-medium text-green-400 hover:bg-green-600/20"
          title={pubkey}
        >
          SSH Key: Configured <span className="font-mono opacity-70">({keyLabel(pubkey)})</span>
          <span className="underline opacity-80">Edit</span>
        </button>
      ) : (
        <button
          type="button"
          onClick={() => setOpen((o) => !o)}
          className="inline-flex items-center gap-1 rounded-md border border-dashed border-slate-600 px-2 py-1 text-[11px] text-slate-400 hover:border-slate-400 hover:text-slate-200"
        >
          + Set Default SSH Key
        </button>
      )}
      {open && (
        <div className="absolute right-0 z-40 mt-2 w-[420px] max-w-[calc(100vw-2rem)] rounded-xl border border-slate-700 bg-slate-900 p-3 shadow-2xl">
          <p className="text-xs text-slate-400">
            Default public key injected into every booted image (authorized_keys).
          </p>
          <textarea
            value={value}
            onChange={(e) => setValue(e.target.value)}
            rows={3}
            placeholder="ssh-ed25519 AAAAC3NzaC1lZDI1NTE5... user@host"
            className="mt-2 w-full rounded-lg border border-slate-700 bg-slate-950 p-2 font-mono text-xs text-slate-200 placeholder:text-slate-600 focus:border-cyan-500 focus:outline-none"
          />
          <div className="mt-2 flex justify-end gap-2">
            <button
              type="button"
              onClick={() => setOpen(false)}
              className="rounded-md px-2.5 py-1 text-xs text-slate-400 hover:text-slate-200"
            >
              Cancel
            </button>
            <button
              type="button"
              onClick={save}
              disabled={busy}
              className="rounded-md bg-cyan-600 px-2.5 py-1 text-xs font-medium text-white hover:bg-cyan-500 disabled:opacity-50"
            >
              {busy ? 'Saving…' : 'Save'}
            </button>
          </div>
        </div>
      )}
    </div>
  );
}

export function HealthBar() {
  const navigate = useNavigate();
  const { mode, toggle: toggleTheme } = useTheme();
  const { data: health } = useQuery(pxeHealth, [], { pollMs: 15_000 });
  const { data: settings, refresh: refreshSettings } = useQuery(getSettings, [], { pollMs: 15_000 });

  const themeToggle = (
    <button
      type="button"
      onClick={toggleTheme}
      aria-pressed={mode === 'dark'}
      aria-label={mode === 'dark' ? 'Switch to light mode' : 'Switch to dark mode'}
      className="rounded-md border border-slate-700 bg-slate-800 px-2 py-1 text-[11px] font-medium text-slate-300 transition-colors hover:border-cyan-500 hover:text-cyan-300"
    >
      {mode === 'dark' ? 'Light' : 'Dark'}
    </button>
  );

  if (!health) {
    return (
      <div className="flex h-10 shrink-0 items-center justify-between border-b border-slate-800 bg-slate-900 px-4">
        <span className="text-xs text-slate-500">Checking PXE services…</span>
        {themeToggle}
      </div>
    );
  }

  const goPxe = () => navigate('/pxe');

  return (
    <header className="flex h-10 shrink-0 items-center gap-2 border-b border-slate-800 bg-slate-900 px-3 whitespace-nowrap">
      {/* Only the pills scroll on narrow screens. The overflow container must not
          wrap the SSH control: an overflow-x-auto ancestor computes overflow-y to
          auto and clips the popover's absolutely-positioned box away (it rendered
          entirely below the header's 40px clip box, so clicks looked dead). */}
      <div className="flex min-w-0 flex-1 items-center gap-2 overflow-x-auto">
        <button type="button" onClick={goPxe} className={pill} title={`Serving on ${health.interface}`}>
          <span className="font-mono text-slate-300">{health.interface}</span>
          <span className="font-mono">{health.ip_address}</span>
        </button>

        <button type="button" onClick={goPxe} className={pill} title={health.tftp.error ?? health.tftp.addr}>
          TFTP <ServiceStatusBadge state={health.tftp.state} label={health.tftp.state} />
        </button>

        <button type="button" onClick={goPxe} className={pill} title={health.http.error ?? health.http.addr}>
          HTTP <ServiceStatusBadge state={health.http.state} label={health.http.state} />
        </button>

        <button type="button" onClick={goPxe} className={pill} title="iPXE bootloaders (undionly.kpxe / ipxe.efi)">
          Boot:{' '}
          <Ok ok={health.bootloaders_bios === 'ready'} label="BIOS" />
          <span className="text-slate-700">|</span>
          <Ok ok={health.bootloaders_uefi === 'ready'} label="UEFI" />
        </button>

        <button type="button" onClick={goPxe} className={pill} title="Discovery OS + default image staging">
          Assets: <Ok ok={health.discovery_os === 'ready'} label="Disc" />
          <span className="text-slate-700">|</span>
          <Ok ok={health.default_image === 'ready'} label="Default" />
        </button>
      </div>

      <div className="flex shrink-0 items-center gap-2">
        <SshKeyControl pubkey={settings?.ssh_pubkey ?? ''} onSaved={() => refreshSettings()} />
        <Link
          to="/pxe"
          className="text-[11px] font-medium text-cyan-400 hover:text-cyan-300 hover:underline"
        >
          PXE Details →
        </Link>
        {themeToggle}
      </div>
    </header>
  );
}