/**
 * Minimal polling data hook (no global store — docs/UI_LAYOUT.md §5).
 *
 * useQuery(fn, deps, { pollMs }) runs fn on mount + whenever deps change and
 * re-runs it every pollMs (0/undefined = no polling). Returns
 * { data, error, loading, refresh }.
 */

import { useCallback, useEffect, useRef, useState } from 'react';

export interface UseQueryResult<T> {
  data: T | null;
  error: string | null;
  loading: boolean;
  refresh: () => void;
}

export function useQuery<T>(
  fn: () => Promise<T>,
  deps: ReadonlyArray<unknown> = [],
  opts: { pollMs?: number } = {},
): UseQueryResult<T> {
  const [data, setData] = useState<T | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const fnRef = useRef(fn);
  fnRef.current = fn;
  const mounted = useRef(true);

  const run = useCallback(async () => {
    try {
      const d = await fnRef.current();
      if (mounted.current) {
        setData(d);
        setError(null);
      }
    } catch (e) {
      if (mounted.current) setError(e instanceof Error ? e.message : String(e));
    } finally {
      if (mounted.current) setLoading(false);
    }
  }, []);

  useEffect(() => {
    mounted.current = true;
    setLoading(true);
    void run();
    const id = opts.pollMs ? setInterval(run, opts.pollMs) : undefined;
    return () => {
      mounted.current = false;
      if (id) clearInterval(id);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [...deps, opts.pollMs]);

  return { data, error, loading, refresh: run };
}