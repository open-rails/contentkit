// What a host's bundle carries of the built package (run after `pnpm build`):
// the stylesheet only as dist/styles.css, and no admin English in public pages.
import assert from "node:assert/strict";
import { mkdtempSync, readdirSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { build } from "vite";

const dist = fileURLToPath(new URL("../dist/", import.meta.url));
const files = (dir: string): string[] => readdirSync(dir).flatMap((n) => {
  const p = path.join(dir, n);
  return statSync(p).isDirectory() ? files(p) : [p];
});

// Text only the stylesheet holds, and text only an admin flow shows.
const STYLE_RULE = "--ckui-tw-";
const ADMIN_TEXT = "Only this version will be deleted.";

/** The JavaScript a host's production build emits for entry, minus React and the package's dependencies. */
export async function bundle(entry: string): Promise<string> {
  const dir = mkdtempSync(path.join(tmpdir(), "ckui-bundle-"));
  try {
    const main = path.join(dir, "main.js");
    writeFileSync(main, entry.replaceAll("@openrails/contentkit-ui", dist.replace(/\/$/, "")));
    const out = await build({
      configFile: false,
      logLevel: "silent",
      root: dir,
      build: {
        write: false,
        minify: true,
        lib: { entry: main, formats: ["es"], fileName: "main" },
        rollupOptions: { external: (id) => !id.startsWith(".") && !id.startsWith("/") && !id.startsWith(dist) },
      },
    });
    const outputs = (Array.isArray(out) ? out : [out]).flatMap((o) => ("output" in o ? o.output : []));
    return outputs.flatMap((o) => (o.type === "chunk" ? [o.code] : [])).join("\n");
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

test("the stylesheet ships as styles.css, never inside a module", () => {
  const css = readFileSync(path.join(dist, "styles.css"), "utf8");
  assert.ok(css.includes(".ckui") && css.includes(STYLE_RULE), "dist/styles.css is the isolated stylesheet");
  const carrying = files(dist).filter((f) => f.endsWith(".js") && readFileSync(f, "utf8").includes(STYLE_RULE));
  assert.deepEqual(carrying.map((f) => path.relative(dist, f)), []);
});

test("a public page's bundle holds no stylesheet and no admin English", async () => {
  const code = await bundle(`
    export { ContentGrid, Comments, MediaGallery, VideoPlayer, EntityDirectory } from "@openrails/contentkit-ui";
    export { useContentDetail, useReaderPlan, usePlanRead } from "@openrails/contentkit-ui/react";
  `);
  assert.ok(code.length > 10_000, "the bundle holds the components");
  assert.ok(!code.includes(STYLE_RULE), "no stylesheet string");
  assert.ok(!code.includes(ADMIN_TEXT), "no admin English");
});

test("an admin flow's bundle brings its own English", async () => {
  const code = await bundle(`export { ContentManager } from "@openrails/contentkit-ui";`);
  assert.ok(code.includes(ADMIN_TEXT));
});
