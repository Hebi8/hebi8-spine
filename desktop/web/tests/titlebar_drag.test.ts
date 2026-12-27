import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import test from "node:test";

const root = resolve(import.meta.dirname, "..");

test("marks .swc-topbar draggable with mygo --app-region and aligns height with native traffic lights", () => {
  const css = readFileSync(resolve(root, "src/styles.css"), "utf8");
  assert.match(css, /\.swc-topbar\s*\{[^}]*--app-region:\s*drag;/s);
  assert.match(css, /\.swc-topbar\s+:is\([^)]*\.nav-seg[^)]*\)\s*\{[^}]*--app-region:\s*no-drag;/s);
  assert.match(css, /height:\s*max\(40px,\s*var\(--swc-titlebar-height\)\);/);
  assert.equal(css.includes("+ 10px"), false);
});

test("removes obsolete data-mygo-* attributes from App and AuthGate", () => {
  const app = readFileSync(resolve(root, "src/App.tsx"), "utf8");
  const auth = readFileSync(resolve(root, "src/components/AuthGate.tsx"), "utf8");
  assert.equal(app.includes("data-mygo-"), false);
  assert.equal(auth.includes("data-mygo-"), false);
});

test("wires lateral S-spine brand mark into topbar, favicon, and macOS AppIcon bundle", () => {
  const app = readFileSync(resolve(root, "src/App.tsx"), "utf8");
  const indexHtml = readFileSync(resolve(root, "index.html"), "utf8");
  const pkgScript = readFileSync(resolve(root, "../scripts/package-macos-app.sh"), "utf8");
  const darwinMain = readFileSync(resolve(root, "../cmd/spine-desktop/main_darwin.go"), "utf8");
  assert.match(app, /<SpineMark\s+size=\{17\}\s*\/>/);
  assert.match(indexHtml, /href="\/favicon\.svg"/);
  assert.match(pkgScript, /CFBundleIconFile/);
  assert.match(pkgScript, /AppIcon\.icns/);
  assert.match(darwinMain, /w\.SetIcon\(appIconPNG\)/);
});
