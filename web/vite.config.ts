import react from '@vitejs/plugin-react'
import { defineConfig } from 'vite'

// https://vite.dev/config/
export default defineConfig({
  plugins: [react()],
  server: {
    // During `npm run dev`, forward API calls to the Go server.
    proxy: {
      '/readyz': 'http://localhost:8080',
      '/healthz': 'http://localhost:8080',
      '/v1': 'http://localhost:8080',
    },
  },
})
