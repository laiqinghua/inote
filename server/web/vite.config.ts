import { defineConfig } from 'vitest/config';
import { inoteMockPlugin } from './mock/api.ts';

// Production build is embedded into the Go server and served from the site root,
// so `base` must stay '/'. The mock API plugin only runs in `vite` dev / preview.
export default defineConfig({
  base: '/',
  plugins: [inoteMockPlugin()],
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    target: 'es2022',
    assetsDir: 'assets',
    sourcemap: false,
    cssCodeSplit: false,
    chunkSizeWarningLimit: 1024,
  },
  server: { port: 5173, host: '127.0.0.1' },
  preview: { port: 4173, host: '127.0.0.1' },
  test: {
    environment: 'jsdom',
    include: ['src/**/*.test.ts'],
    restoreMocks: true,
  },
});
