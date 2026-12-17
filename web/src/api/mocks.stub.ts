/**
 * Build-time stub for ./mocks (aliased in by vite.config.ts whenever
 * VITE_USE_MOCKS is not "true").
 *
 * The real fixtures (src/api/mocks.ts) are ~1.5k lines of in-memory data;
 * behind the runtime USE_MOCKS flag they used to ship in the production JS
 * as un-tree-shakable dead code. With this stub the fixtures are physically
 * absent from any build that does not explicitly enable mocks: the mock
 * branches of client.ts/events.ts reference this module instead, and they
 * are unreachable whenever USE_MOCKS is false (flag and alias are decided
 * from the same env value). Everything here throws loudly if ever invoked —
 * that can only happen in a misconfigured build, and a clear error beats
 * silently shipping fixture data.
 */

function unavailable(what: string): never {
  throw new Error(
    `fastfarm: mock fixtures are not available in this build (VITE_USE_MOCKS is not "true"; tried ${what})`,
  );
}

export const mockApi = new Proxy({} as Record<string, never>, {
  get(_target, prop: string | symbol) {
    return unavailable(`mockApi.${String(prop)}`);
  },
});

export function subscribeMockEvents(): never {
  return unavailable('subscribeMockEvents');
}