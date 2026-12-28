import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";

export default defineConfig({
  plugins: [react(), tailwindcss()],
  server: {
    port: 5173,
    strictPort: false,
    // Proxy the API in dev so Studio and the control plane share an origin: the SSO
    // session cookie then works exactly as in production.
    proxy: {
      "/v1": { target: process.env.YAAF_API_PROXY ?? "http://127.0.0.1:8080", changeOrigin: false },
      "/studio-config.json": { target: process.env.YAAF_API_PROXY ?? "http://127.0.0.1:8080", changeOrigin: false },
      "/healthz": { target: process.env.YAAF_API_PROXY ?? "http://127.0.0.1:8080", changeOrigin: false },
    },
  },
  build: {
    // CodeMirror is lazy-loaded on first use and is the largest chunk.
    chunkSizeWarningLimit: 700,
    rollupOptions: {
      output: {
        // Long-lived vendor chunks for heavy libraries without introducing vendor <-> radix cycles.
        manualChunks(id) {
          if (!id.includes("node_modules")) return undefined;
          if (/[\\/]node_modules[\\/](react|react-dom|scheduler)[\\/]/.test(id)) return "react";
          if (id.includes("@tanstack")) return "tanstack";
          if (/@codemirror|@lezer|@uiw|codemirror/.test(id)) return "codemirror";
          if (/recharts|d3-|victory-vendor|decimal\.js/.test(id)) return "charts";
          return undefined;
        },
      },
    },
  },
});
