import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

// The browser only talks to your own backend (/api) and to the yaaf control
// plane with a short-lived end-user token. The API key stays on the server.
export default defineConfig({
  plugins: [react()],
  server: {
    proxy: { "/api": "http://127.0.0.1:3001" },
  },
});
