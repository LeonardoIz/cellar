/// <reference types="vitest/config" />
import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

export default defineConfig({
  plugins: [react()],
  // mermaid.html is the sandboxed page that draws Mermaid diagrams.
  build: { outDir: "../internal/webui/build/dist", emptyOutDir: true, rollupOptions: { input: ["index.html", "mermaid.html"] } },
  // ws: live updates. /auth: the OIDC login and callback. The Host header is kept, so the server sees same-origin requests.
  server: { proxy: { "/api": { target: "http://127.0.0.1:8080", ws: true }, "/auth": "http://127.0.0.1:8080" } },
  test: { environment: "jsdom", setupFiles: ["src/test-setup.ts"], testTimeout: 30_000, css: { include: [/styles\.css/] } }, // App.test.tsx reads the theme rules
});
