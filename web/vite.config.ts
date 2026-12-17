import { fileURLToPath } from 'node:url';
import { defineConfig, loadEnv } from 'vite';
import react from '@vitejs/plugin-react';
import tailwindcss from '@tailwindcss/vite';

// Mock fixtures must never reach the shipped bundle: when VITE_USE_MOCKS is
// not "true", every `./mocks` import is aliased to a throwing stub
// (src/api/mocks.stub.ts), so the fixture data is physically absent from the
// production JS instead of shipping as dead code behind a runtime flag. The
// flag is read through loadEnv (env files + shell), so this decision always
// matches what import.meta.env.VITE_USE_MOCKS will be at runtime.
const MOCKS_STUB = fileURLToPath(new URL('./src/api/mocks.stub.ts', import.meta.url));

export default defineConfig(({ mode }) => {
  const env = loadEnv(mode, process.cwd(), 'VITE_');
  const mocksOn = env.VITE_USE_MOCKS === 'true';

  return {
    // Dev proxy per docs/UI_LAYOUT.md §5: /api, /boot and /assets are proxied to
    // the FastFarm Go server on FF_HTTP_PORT (8080). In mock fixture mode
    // (opt-in via VITE_USE_MOCKS=true) the SPA never hits the network, so the
    // proxy only matters when running against the real backend.
    resolve: {
      alias: mocksOn ? [] : [{ find: /^\.\.?\/mocks$/, replacement: MOCKS_STUB }],
    },
    plugins: [react(), tailwindcss()],
    server: {
      port: 5173,
      proxy: {
        '/api': { target: 'http://localhost:8080', changeOrigin: true },
        '/boot': { target: 'http://localhost:8080', changeOrigin: true },
        '/assets': { target: 'http://localhost:8080', changeOrigin: true },
      },
    },
    build: {
      outDir: 'dist',
      // Overwrites the committed dist/index.html placeholder on purpose; the
      // placeholder only exists so `go build ./...` works before `make ui-build`.
      emptyOutDir: true,
    },
  };
});