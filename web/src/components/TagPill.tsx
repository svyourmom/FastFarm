/** TagPill — one #tag chip. Auto tags get the muted look; manual tags get an accent ring. */

interface TagPillProps {
  tag: string;
  /** Manual (operator-added) tags render with an accent ring. */
  manual?: boolean;
  /** Optional tiny label suffix, e.g. "req" for required image tags. */
  hint?: string;
}

export function TagPill({ tag, manual = false, hint }: TagPillProps) {
  return (
    <span
      className={`inline-flex items-center gap-1 rounded-md px-1.5 py-0.5 font-mono text-[11px] whitespace-nowrap ${
        manual
          ? 'bg-cyan-500/10 text-cyan-300 ring-1 ring-cyan-500/40'
          : 'bg-slate-800 text-slate-300 ring-1 ring-slate-700'
      }`}
      title={manual ? 'manual tag' : 'auto-derived tag'}
    >
      {tag}
      {hint && <span className="text-[9px] uppercase opacity-70">{hint}</span>}
    </span>
  );
}

export function TagList({
  tags,
  manualTags = [],
  max,
}: {
  tags: string[];
  manualTags?: string[];
  max?: number;
}) {
  const shown = max ? tags.slice(0, max) : tags;
  const rest = max ? tags.length - shown.length : 0;
  if (tags.length === 0) return <span className="text-xs text-slate-500">—</span>;
  return (
    <span className="inline-flex flex-wrap items-center gap-1">
      {shown.map((t) => (
        <TagPill key={t} tag={t} manual={manualTags.includes(t)} />
      ))}
      {rest > 0 && <span className="text-[11px] text-slate-500">+{rest}</span>}
    </span>
  );
}