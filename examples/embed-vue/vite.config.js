import vue from "@vitejs/plugin-vue";
import { defineConfig } from "vite";

export default defineConfig({
  plugins: [vue()],
  // The backend of the plain JavaScript example gives out the sessions.
  server: { proxy: { "/api": "http://127.0.0.1:3002" } },
});
