import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'
import path from 'path'

export default defineConfig({
  plugins: [react(), tailwindcss()],
  clearScreen: false,
  resolve: {
    alias: {
      '@': path.resolve(__dirname, './src'),
    },
  },
  server: {
    port: 5173,
    // Vite takes the first key that matches, so the remote MCP routes come
    // before the /.well-known/oauth- prefix that goes to the API. Keys starting
    // with ^ are regular expressions.
    proxy: {
      // Remote MCP server (`taskwondo-mcp serve`, started by `make dev` when
      // DEV_REMOTE_MCP=1).
      '^/mcp$': {
        target: 'http://localhost:8090',
      },
      '^/\\.well-known/oauth-protected-resource(/mcp)?$': {
        target: 'http://localhost:8090',
      },
      // OAuth authorization-server metadata and the API resource's metadata.
      '/.well-known/oauth-': {
        target: 'http://localhost:8080',
      },
      '/api': {
        target: 'http://localhost:8080',
        changeOrigin: true,
      },
    },
  },
})
