import fs from "node:fs";
import path from "node:path";
import { defineConfig, type Plugin } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";

function preserveEmbedKeep(): Plugin {
  return {
    name: "swc-preserve-embed-keep",
    closeBundle() {
      const keepPath = path.resolve(__dirname, "../webui/dist/.keep");
      fs.mkdirSync(path.dirname(keepPath), { recursive: true });
      if (!fs.existsSync(keepPath)) {
        fs.writeFileSync(keepPath, "");
      }
    },
  };
}

export default defineConfig({
  plugins: [react(), tailwindcss(), preserveEmbedKeep()],
  server: {
    port: 5174,
    proxy: {
      "/api": {
        target: "http://127.0.0.1:17880",
        ws: true,
      },
    },
  },
  build: {
    outDir: "../webui/dist",
    emptyOutDir: true,
    sourcemap: false,
  },
});
