/**
 * Clustering (/clustering) — WIP roadmap placeholder (docs/UI_LAYOUT.md §4.5).
 *
 * The nav slot is live without dead links: a clearly-badged "Planned for v2"
 * card showing the 3-step Kubernetes bootstrapping preview with disabled
 * controls and links back to Dashboard / Images.
 */

import { Link } from 'react-router-dom';
import { IconChevronRight, IconGit, IconLayers, IconServer } from '../components/Icons';

const STEPS = [
  {
    n: 1,
    title: 'Select Control-Plane & Worker Nodes',
    body: 'Pick nodes by #tag (e.g. #nvidia for GPU workers, #nvme for etcd storage) from the live inventory.',
    icon: IconServer,
  },
  {
    n: 2,
    title: 'Choose Day-1 Add-ons',
    body: 'NVIDIA GPU Operator, AMD ROCm Operator, Helm — baked into the boot image selection per node role.',
    icon: IconLayers,
  },
  {
    n: 3,
    title: 'Boot Bare-Metal Nodes & Download kubeconfig',
    body: 'All selected nodes PXE boot into the cluster image simultaneously; kubeconfig downloads when the control plane is ready.',
    icon: IconGit,
  },
];

export function ClusteringPage() {
  return (
    <div className="mx-auto flex max-w-3xl flex-col items-center gap-6 py-6">
      <div className="w-full rounded-2xl border border-slate-800 bg-slate-900/50 p-6 text-center sm:p-8">
        <span className="inline-flex items-center gap-1.5 rounded-full border border-amber-500/40 bg-amber-500/10 px-3 py-1 text-xs font-semibold text-amber-400">
          Work in Progress — Planned for v2
        </span>
        <h1 className="mt-4 text-xl font-bold text-slate-100">
          Kubernetes (K8s) Cluster Bootstrapping
        </h1>
        <p className="mx-auto mt-2 max-w-xl text-sm text-slate-400">
          Boot a fleet of bare-metal nodes straight into a working Kubernetes cluster. The
          workflow below is a preview of the planned v2 experience — controls are disabled
          until then.
        </p>

        {/* 3-step preview */}
        <ol className="mt-8 flex flex-col gap-3 text-left">
          {STEPS.map(({ n, title, body, icon: Icon }, i) => (
            <li key={n} className="flex items-start gap-3">
              <div className="flex flex-col items-center">
                <span className="flex size-9 shrink-0 items-center justify-center rounded-full border border-slate-700 bg-slate-900 text-slate-400">
                  <Icon />
                </span>
                {i < STEPS.length - 1 && <span className="mt-1 h-6 w-px bg-slate-800" aria-hidden />}
              </div>
              <div
                className="min-w-0 flex- rounded-lg border border-slate-800 bg-slate-900 px-4 py-3 opacity-60 select-none"
                aria-disabled
              >
                <div className="flex items-center gap-2">
                  <span className="flex size-5 items-center justify-center rounded-full bg-slate-800 font-mono text-[10px] text-slate-400">
                    {n}
                  </span>
                  <span className="text-sm font-semibold text-slate-200">{title}</span>
                </div>
                <p className="mt-1 text-xs text-slate-500">{body}</p>
              </div>
            </li>
          ))}
        </ol>

        {/* Disabled preview controls */}
        <div className="mt-8 flex flex-wrap items-center justify-center gap-3">
          <button
            type="button"
            disabled
            className="cursor-not-allowed rounded-lg bg-slate-800 px-4 py-2 text-sm font-medium text-slate-500"
            title="Planned for v2"
          >
            Select Nodes by #tag
          </button>
          <button
            type="button"
            disabled
            className="cursor-not-allowed rounded-lg bg-slate-800 px-4 py-2 text-sm font-medium text-slate-500"
            title="Planned for v2"
          >
            Pick Add-ons
          </button>
          <button
            type="button"
            disabled
            className="cursor-not-allowed inline-flex items-center gap-1.5 rounded-lg bg-slate-800 px-4 py-2 text-sm font-medium text-slate-500"
            title="Planned for v2"
          >
            Bootstrap Cluster <IconChevronRight />
          </button>
        </div>
      </div>

      <div className="flex items-center gap-4 text-xs">
        <Link to="/" className="inline-flex items-center gap-1 text-cyan-400 hover:underline">
          <IconServer className="!size-3.5" /> Node Status Dashboard
        </Link>
        <Link to="/images" className="inline-flex items-center gap-1 text-cyan-400 hover:underline">
          <IconLayers className="!size-3.5" /> Image Management
        </Link>
      </div>
    </div>
  );
}