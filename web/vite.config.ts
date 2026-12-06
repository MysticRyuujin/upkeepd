import { defineConfig } from "vitest/config";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";

export default defineConfig({
  test: {
    environment: "jsdom",
    setupFiles: ["./src/test-setup.ts"],
  },
  base: "./",
  plugins: [react(), tailwindcss()],
  build: {
    // Built straight into the Go module so embed.FS picks it up. One binary,
    // one container, no separate static file server.
    outDir: "../internal/web/static/dist",
    emptyOutDir: true,
    // Assets carry a content hash, which is what makes the immutable
    // cache header on /assets/ safe.
    assetsDir: "assets",
    rolldownOptions: {
      input: { app: "index.html", docs: "api-docs.html" },
    },
  },
  server: {
    // Dev only. The production build is served by the Go binary itself, so
    // there is no proxy in the deployed path.
    proxy: {
      "/api": "http://localhost:8080",
      "/healthz": "http://localhost:8080",
      "/openapi.json": "http://localhost:8080",
      "/openapi.yaml": "http://localhost:8080",
      "/llms.txt": "http://localhost:8080",
      "/llms-full.txt": "http://localhost:8080",
      "/api-guide.md": "http://localhost:8080",
      "/known-issues.md": "http://localhost:8080",
    },
  },
});
