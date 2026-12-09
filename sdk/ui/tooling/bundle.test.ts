// What a host's bundle carries of the built package (run after `pnpm build`):
// the stylesheet only as dist/styles.css, and no admin English in public pages.
import assert from "node:assert/strict";
import { mkdtempSync, readdirSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { JSDOM } from "jsdom";
import { act, createElement } from "react";
import { createRoot } from "react-dom/client";
import { renderToStaticMarkup } from "react-dom/server";
import { build } from "vite";
import type { ContentKitClient } from "../src/client/client.ts";
import type { Content } from "../src/client/generated/wire.ts";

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

test("PostArticle sanitizes HTML on client render and is SSR-safe", async () => {
  const { PostArticle } = await import(new URL("../dist/components/content/post-article.js", import.meta.url).href);
  const imageId = "i-bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb";
  const content = {
    id: "post-1",
    kind: "blog",
    title: "Security Update",
    body: [
      "<h2>Highlights</h2>",
      '<p>Benign <a href="https://example.test/post" target="_blank" rel="noopener noreferrer">link</a>.</p>',
      `<p><img src="contentkit:${imageId}" alt="Diagram" onerror="window.__pwned=1"></p>`,
      "<ul><li>Item</li></ul>",
      "<blockquote><p>Quoted</p></blockquote>",
      "<script>window.__pwned=2</script>",
      "<style>body{display:none}</style>",
      '<a href="javascript:alert(1)">Evil</a>',
    ].join(""),
    images: { [imageId]: "https://cdn.example.test/diagram.webp" },
  } as unknown as Content;

  const client = { subscribe: () => () => {}, setReadScope: () => {} } as unknown as ContentKitClient;

  // SSR: no window — must not throw and must not emit unsanitized HTML.
  assert.equal(typeof globalThis.window, "undefined");
  const ssrHtml = renderToStaticMarkup(createElement(PostArticle, { content, client, engagement: false, relatedSize: 0 }));
  assert.ok(ssrHtml.includes("Security Update"));
  assert.equal(ssrHtml.includes("<script"), false);
  assert.equal(ssrHtml.includes("<style"), false);
  assert.equal(ssrHtml.includes("onerror"), false);
  assert.equal(ssrHtml.includes("javascript:"), false);

  // Client: mounts in a DOM window, resolves inline images, preserves benign HTML, and strips XSS payloads.
  const dom = new JSDOM("<!doctype html><html><body><div id=\"root\"></div></body></html>", { url: "https://example.test/" });
  const globals: Record<string, unknown> = {
    window: dom.window,
    document: dom.window.document,
    DOMParser: dom.window.DOMParser,
    HTMLElement: dom.window.HTMLElement,
    Node: dom.window.Node,
    IS_REACT_ACT_ENVIRONMENT: true,
  };
  const previous = new Map<string, PropertyDescriptor | undefined>();
  for (const [key, value] of Object.entries(globals)) {
    previous.set(key, Object.getOwnPropertyDescriptor(globalThis, key));
    Object.defineProperty(globalThis, key, { value, configurable: true, writable: true });
  }
  try {
    const container = dom.window.document.getElementById("root")!;
    const root = createRoot(container);
    await act(async () => {
      root.render(createElement(PostArticle, { content, client, engagement: false, relatedSize: 0 }));
    });
    const postBody = container.querySelector('[data-ckui="post-body"]');
    assert.ok(postBody, "post body rendered");
    assert.equal(postBody.querySelector("h2")?.textContent, "Highlights");
    assert.equal(postBody.querySelector("li")?.textContent, "Item");
    assert.equal(postBody.querySelector("blockquote p")?.textContent, "Quoted");
    const safeLink = postBody.querySelector('a[href="https://example.test/post"]');
    assert.equal(safeLink?.textContent, "link");
    const img = postBody.querySelector("img");
    assert.equal(img?.getAttribute("src"), "https://cdn.example.test/diagram.webp");
    assert.equal(img?.getAttribute("alt"), "Diagram");
    assert.equal(img?.getAttribute("onerror"), null);
    assert.equal(postBody.querySelector("script,style,[onerror],a[href^='javascript:']"), null);
    await act(async () => {
      root.unmount();
    });
  } finally {
    for (const [key, descriptor] of previous) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor);
      else delete (globalThis as Record<string, unknown>)[key];
    }
    dom.window.close();
  }
});
