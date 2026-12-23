import react from '@vitejs/plugin-react'
import { defineConfig } from 'vitest/config'

// Everything is a file: the server's CSP allows no inline script or style and
// no data: fonts.
export default defineConfig({
  plugins: [react()],
  build: {
    outDir: '../internal/web/dist',
    emptyOutDir: true,
    assetsInlineLimit: 0,
    modulePreload: { polyfill: false },
  },
  server: { proxy: { '/api': 'http://localhost:7070' } }, // keeps Host, which the CSRF check compares with Origin
  test: { environment: 'jsdom', globals: true, setupFiles: 'src/test-setup.ts' },
})
