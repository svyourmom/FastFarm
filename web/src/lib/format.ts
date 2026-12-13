/** Formatting helpers shared across pages (all UI text goes through these). */

/** "3m ago" / "2h ago" / "5d ago"; "never" for undefined. */
export function relTime(iso?: string, now = Date.now()): string {
  if (!iso) return 'never';
  const s = Math.max(0, Math.floor((now - Date.parse(iso)) / 1000));
  if (s < 10) return 'just now';
  if (s < 60) return `${s}s ago`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ago`;
  const h = Math.floor(m / 60);
  if (h < 48) return `${h}h ago`;
  return `${Math.floor(h / 24)}d ago`;
}

/** HH:MM:SS for feed rows. */
export function clockTime(iso: string): string {
  return new Date(iso).toLocaleTimeString([], { hour12: false });
}

/** 1920383410176 → "1.9 TiB"; 3840755980288 → "3.5 TiB". */
export function bytes(n: number): string {
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'];
  let v = n;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v >= 100 || i === 0 ? Math.round(v) : v.toFixed(1)} ${units[i]}`;
}

/** 262144 → "256 GiB". */
export function mibToGiB(mib: number): string {
  if (mib >= 1024) {
    const g = mib / 1024;
    return `${g >= 100 ? Math.round(g) : g.toFixed(g % 1 ? 1 : 0)} GiB`;
  }
  return `${mib} MiB`;
}

/** 10000 → "10 GbE"; 0 → "down". */
export function linkSpeed(mbps: number): string {
  if (!mbps) return 'down';
  return mbps >= 1000 ? `${mbps / 1000} GbE` : `${mbps} MbE`;
}

/** First 7 chars of a commit sha; "—" when absent. */
export const shortSha = (sha?: string) => (sha ? sha.slice(0, 7) : '—');

/** Trailing word(s) of an ssh key used as its label ("user@host" comment). */
export function keyLabel(pubkey: string): string {
  const parts = pubkey.trim().split(/\s+/);
  return parts.length >= 3 ? parts[parts.length - 1] : parts[parts.length - 1] || 'key';
}