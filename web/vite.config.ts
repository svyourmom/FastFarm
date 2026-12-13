import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';
import tailwindcss from '@tailwindcss/vite';

// Dev proxy per docs/UI_LAYOUT.md §5: /api, /boot and /assets are proxied to
// the FastFarm Go server on FF_HTTP_PORT (8080). In mock fixture mode
// (VITE_USE_MOCKS, default true during Wave 1) the SPA never hits the network,
// so the proxy only matters when running against the real backend.
export default defineConfig({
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
});
