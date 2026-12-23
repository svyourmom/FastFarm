/**
 * GitRepos — "Connected Git Repositories" section of /images (UI_LAYOUT §4.2):
 * list + Connect Git Repo modal + Sync All (POST /api/v1/git/sync) +
 * Delete repo (DELETE /api/v1/git/repos/{id}) behind a confirm dialog.
 */

import { useState } from 'react';
import { createGitRepo, deleteGitRepo, listGitRepos, syncGitRepos } from '../api/client';
import type { GitRepo } from '../api/types';
import { useQuery } from '../hooks/useQuery';
import { relTime, shortSha } from '../lib/format';
import { ConfirmDialog } from './ConfirmDialog';
import { IconGit, IconPlus, IconRefresh, IconTrash } from './Icons';
import { toast } from './Toast';

function ConnectRepoModal({ open, onClose, onDone }: { open: boolean; onClose: () => void; onDone: () => void }) {
  const [url, setUrl] = useState('');
  const [branch, setBranch] = useState('main');
  const [poll, setPoll] = useState('300');
  const [busy, setBusy] = useState(false);

  if (!open) return null;
  const submit = async () => {
    if (!url.trim()) return toast('Repository URL is required', 'error');
    setBusy(true);
    try {
      const repo = await createGitRepo({
        url: url.trim(),
        branch: branch.trim() || 'main',
        poll_interval_sec: Number(poll) || 300,
      });
      toast(`Connected ${repo.url}`, 'success');
      onDone();
      onClose();
      setUrl(''); setBranch('main'); setPoll('300');
    } catch (e) {
      toast(e instanceof Error ? e.message : 'Failed to connect repository', 'error');
    } finally {
      setBusy(false);
    }
  };

  const input =
    'w-full rounded-lg border border-slate-700 bg-slate-950 px-2.5 py-1.5 text-sm text-slate-200 placeholder:text-slate-600 focus:border-cyan-500 focus:outline-none';

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 p-4" onClick={onClose}>
      <div
        className="w-full max-w-md rounded-xl border border-slate-700 bg-slate-900 p-5 shadow-2xl"
        onClick={(e) => e.stopPropagation()}
        role="dialog"
        aria-modal="true"
        aria-label="Connect Git repository"
      >
        <h2 className="text-base font-semibold text-slate-100">Connect Git Repository</h2>
        <p className="mt-1 text-xs text-slate-500">
          FastFarm polls the repo and registers image recipes as pending without building every
          example. Pin or select an image to build it on demand; ready images rebuild only when you
          click <strong>Build / Rebuild</strong>.
        </p>
        <div className="mt-4 flex flex-col gap-3">
          <div>
            <label className="mb-1 block text-[11px] font-medium tracking-wide text-slate-400 uppercase">Repository URL</label>
            <input className={`${input} font-mono text-xs`} value={url} onChange={(e) => setUrl(e.target.value)} placeholder="https://github.com/org/fastfarm-images" />
          </div>
          <div className="grid grid-cols-2 gap-3">
            <div>
              <label className="mb-1 block text-[11px] font-medium tracking-wide text-slate-400 uppercase">Branch</label>
              <input className={input} value={branch} onChange={(e) => setBranch(e.target.value)} />
            </div>
            <div>
              <label className="mb-1 block text-[11px] font-medium tracking-wide text-slate-400 uppercase">Poll interval (sec)</label>
              <input className={input} type="number" value={poll} onChange={(e) => setPoll(e.target.value)} />
            </div>
          </div>
        </div>
        <div className="mt-5 flex justify-end gap-2">
          <button type="button" onClick={onClose} className="rounded-lg border border-slate-700 px-3 py-1.5 text-sm text-slate-300 hover:bg-slate-800">
            Cancel
          </button>
          <button type="button" onClick={submit} disabled={busy} className="rounded-lg bg-cyan-600 px-3 py-1.5 text-sm font-medium text-white hover:bg-cyan-500 disabled:opacity-50">
            {busy ? 'Connecting…' : 'Connect'}
          </button>
        </div>
      </div>
    </div>
  );
}

export function GitReposSection() {
  const { data, loading, refresh } = useQuery(listGitRepos, [], { pollMs: 30_000 });
  const [showConnect, setShowConnect] = useState(false);
  const [syncing, setSyncing] = useState(false);
  const [deleteTarget, setDeleteTarget] = useState<GitRepo | null>(null);
  const [deleting, setDeleting] = useState(false);

  const repos = data?.repos ?? [];

  const syncAll = async () => {
    setSyncing(true);
    try {
      await syncGitRepos();
      // The endpoint answers 202 and syncs in the background; rows update
      // via the 30s poll and the event stream as each repo finishes.
      toast('Git sync started', 'success');
      refresh();
    } catch (e) {
      toast(e instanceof Error ? e.message : 'Sync failed', 'error');
    } finally {
      setSyncing(false);
    }
  };

  const doDelete = async () => {
    if (!deleteTarget) return;
    setDeleting(true);
    try {
      await deleteGitRepo(deleteTarget.id);
      toast(`Disconnected ${deleteTarget.url}`, 'success');
      setDeleteTarget(null);
      refresh();
    } catch (e) {
      toast(e instanceof Error ? e.message : 'Failed to disconnect repository', 'error');
    } finally {
      setDeleting(false);
    }
  };

  return (
    <section className="rounded-xl border border-slate-800 bg-slate-900/50">
      <header className="flex items-center gap-2 border-b border-slate-800 px-4 py-2.5">
        <IconGit className="text-violet-400" />
        <h2 className="text-xs font-semibold tracking-wide text-slate-300 uppercase">
          Connected Git Repositories
        </h2>
        <div className="ml-auto flex items-center gap-2">
          <button
            type="button"
            onClick={syncAll}
            disabled={syncing || repos.length === 0}
            className="inline-flex items-center gap-1 rounded-md border border-slate-700 px-2 py-1 text-[11px] text-slate-300 hover:border-slate-500 hover:bg-slate-800 disabled:opacity-40"
            title="POST /api/v1/git/sync"
          >
            <IconRefresh className={syncing ? 'animate-spin' : undefined} /> Sync All
          </button>
          <button
            type="button"
            onClick={() => setShowConnect(true)}
            className="inline-flex items-center gap-1 rounded-md border border-slate-700 px-2 py-1 text-[11px] text-slate-300 hover:border-slate-500 hover:bg-slate-800"
          >
            <IconPlus /> Connect Git Repo
          </button>
        </div>
      </header>
      <div className="p-3">
        {loading && repos.length === 0 ? (
          <p className="p-2 text-xs text-slate-500">Loading repositories…</p>
        ) : repos.length === 0 ? (
          <p className="p-2 text-xs text-slate-500">
            No repositories connected yet — each repo can carry one or more{' '}
            <code className="rounded bg-slate-800 px-1 py-0.5 font-mono text-[10px] text-slate-300">{'<dir>/image.yaml'}</code>{' '}
            manifests at any depth. Sync registers their recipes as pending; it does not build every example automatically.
          </p>
        ) : (
          <ul className="flex flex-col gap-2">
            {repos.map((r) => (
              <li
                key={r.id}
                className="flex flex-wrap items-center gap-x-3 gap-y-1 rounded-lg border border-slate-800 bg-slate-900 px-3 py-2 text-xs"
              >
                <span className="font-mono text-slate-200">{r.url}</span>
                <span className="rounded bg-slate-800 px-1.5 py-0.5 font-mono text-[10px] text-slate-400">
                  {r.branch}
                </span>
                {r.last_commit && (
                  <span className="font-mono text-[10px] text-violet-300">{shortSha(r.last_commit)}</span>
                )}
                <span className="text-slate-500">synced {relTime(r.last_synced_at)}</span>
                <span className="text-slate-600">· every {r.poll_interval_sec}s</span>
                {r.last_error && <span className="text-red-400">⚠ {r.last_error}</span>}
                <button
                  type="button"
                  aria-label={`Disconnect ${r.url}`}
                  onClick={() => setDeleteTarget(r)}
                  className="ml-auto inline-flex items-center gap-1 rounded-md border border-slate-700 px-2 py-1 text-[11px] text-slate-300 hover:border-red-500 hover:text-red-400"
                  title="DELETE /api/v1/git/repos/{id}"
                >
                  <IconTrash className="!size-3" /> Delete
                </button>
              </li>
            ))}
          </ul>
        )}
      </div>
      <ConnectRepoModal open={showConnect} onClose={() => setShowConnect(false)} onDone={refresh} />
      <ConfirmDialog
        open={deleteTarget !== null}
        title={`Disconnect ${deleteTarget?.url ?? ''}?`}
        body="The repository is removed from FastFarm and stops being polled. Images already imported from it keep their built artifacts and rows."
        confirmLabel="Disconnect"
        busy={deleting}
        onConfirm={doDelete}
        onCancel={() => setDeleteTarget(null)}
      />
    </section>
  );
}