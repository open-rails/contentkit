import assert from "node:assert/strict";
import { existsSync } from "node:fs";
import { registerHooks } from "node:module";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { JSDOM } from "jsdom";

registerHooks({
  resolve(specifier, context, next) {
    if (specifier.startsWith(".") && specifier.endsWith(".js") && context.parentURL) {
      const ts = new URL(specifier.replace(/\.js$/, ".ts"), context.parentURL);
      if (existsSync(fileURLToPath(ts))) return next(ts.href, context);
    }
    return next(specifier, context);
  },
});

const { resolveEditorInlineImages, resolveInlineImageReferences } = await import("../src/client/inline-images.ts");
const { isSameOriginUrl, safeUrl } = await import("../src/client/safe-url.ts");
const { sanitizePostHtml } = await import("../src/components/content/sanitize-post-html.ts");

function withDom<T>(run: (dom: JSDOM) => T): T {
  const prevWindow = globalThis.window;
  const prevDOMParser = globalThis.DOMParser;
  const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "https://example.test/" });
  Object.defineProperty(globalThis, "window", { value: dom.window, configurable: true, writable: true });
  Object.defineProperty(globalThis, "DOMParser", { value: dom.window.DOMParser, configurable: true, writable: true });
  try {
    return run(dom);
  } finally {
    if (prevWindow === undefined) delete (globalThis as { window?: unknown }).window;
    else Object.defineProperty(globalThis, "window", { value: prevWindow, configurable: true, writable: true });
    if (prevDOMParser === undefined) delete (globalThis as { DOMParser?: unknown }).DOMParser;
    else Object.defineProperty(globalThis, "DOMParser", { value: prevDOMParser, configurable: true, writable: true });
    dom.window.close();
  }
}

test("sanitizePostHtml preserves benign post markup", () => {
  withDom((dom) => {
    const input = [
      "<h2>Release Notes</h2>",
      "<p>Read the <strong>full</strong> <em>update</em> and <code>changelog</code>.</p>",
      "<ul><li>First item</li><li>Second item</li></ul>",
      "<ol><li>Step one</li></ol>",
      "<blockquote><p>A highlighted quote.</p></blockquote>",
      '<p><a href="https://example.test/docs" target="_blank" rel="noopener noreferrer">Documentation</a></p>',
      '<p><img src="https://cdn.example.test/cover.webp" alt="Cover illustration"></p>',
    ].join("");

    const clean = sanitizePostHtml(input);
    const doc = new dom.window.DOMParser().parseFromString(clean, "text/html");

    assert.equal(doc.querySelector("h2")?.textContent, "Release Notes");
    assert.equal(doc.querySelector("strong")?.textContent, "full");
    assert.equal(doc.querySelector("em")?.textContent, "update");
    assert.equal(doc.querySelector("code")?.textContent, "changelog");
    assert.equal(doc.querySelectorAll("ul > li").length, 2);
    assert.equal(doc.querySelectorAll("ol > li").length, 1);
    assert.equal(doc.querySelector("blockquote p")?.textContent, "A highlighted quote.");
    const link = doc.querySelector("a");
    assert.equal(link?.getAttribute("href"), "https://example.test/docs");
    assert.equal(link?.getAttribute("target"), "_blank");
    assert.equal(link?.getAttribute("rel"), "noopener noreferrer");
    const img = doc.querySelector("img");
    assert.equal(img?.getAttribute("src"), "https://cdn.example.test/cover.webp");
    assert.equal(img?.getAttribute("alt"), "Cover illustration");
  });
});

test("sanitizePostHtml strips scripts, event handlers, javascript URLs, styles, and untrusted embeds", () => {
  withDom((dom) => {
    const payload = [
      "<p>Safe body</p>",
      "<script>window.__xss = 1;</script>",
      "<style>body { display: none !important; }</style>",
      '<img src="https://cdn.example.test/pic.png" alt="pic" onerror="window.__xss=2" onload="window.__xss=3">',
      '<div onclick="alert(1)" onmouseover="alert(2)">Click text</div>',
      '<a href="javascript:alert(1)">Bad link</a>',
      '<a href="JaVaScRiPt:alert(2)">Mixed case link</a>',
      '<a href="data:text/html,<script>alert(3)</script>">Data link</a>',
      '<svg onload="alert(4)"><script>alert(5)</script></svg>',
      '<iframe src="https://evil.test/embed"></iframe>',
      '<iframe srcdoc="<script>alert(6)</script>"></iframe>',
    ].join("");

    const clean = sanitizePostHtml(payload);
    const doc = new dom.window.DOMParser().parseFromString(clean, "text/html");

    assert.equal(doc.querySelector("p")?.textContent, "Safe body");
    assert.equal(doc.querySelector("script"), null);
    assert.equal(doc.querySelector("style"), null);
    assert.equal(doc.querySelector("svg"), null);
    assert.equal(doc.querySelector("iframe"), null);
    assert.equal(doc.querySelector("[onerror],[onload],[onclick],[onmouseover]"), null);
    const img = doc.querySelector("img");
    assert.equal(img?.getAttribute("src"), "https://cdn.example.test/pic.png");
    assert.equal(img?.getAttribute("onerror"), null);
    assert.equal(img?.getAttribute("onload"), null);
    for (const anchor of doc.querySelectorAll("a")) {
      const href = anchor.getAttribute("href") ?? "";
      assert.equal(/^\s*(javascript|data|vbscript):/i.test(href), false, `unsafe href survived: ${href}`);
    }
    assert.equal(clean.includes("window.__xss"), false);
    assert.equal(clean.includes("display: none"), false);
  });
});

test("sanitizePostHtml works with resolved ContentKit inline image references", () => {
  withDom((dom) => {
    const id = "i-aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
    const raw = `<p><img src="contentkit:${id}" alt="Inline" onerror="alert(1)"></p><script>alert(2)</script>`;
    const resolved = resolveInlineImageReferences(raw, { [id]: "/media/inline.webp?sig=ok" });
    const clean = sanitizePostHtml(resolved);
    const doc = new dom.window.DOMParser().parseFromString(clean, "text/html");

    assert.equal(doc.querySelector("script"), null);
    const img = doc.querySelector("img");
    assert.equal(img?.getAttribute("src"), "/media/inline.webp?sig=ok");
    assert.equal(img?.getAttribute("alt"), "Inline");
    assert.equal(img?.getAttribute("onerror"), null);
  });
});

test("sanitizePostHtml is SSR-safe and fails closed without window", () => {
  assert.equal(typeof globalThis.window, "undefined");
  assert.equal(sanitizePostHtml(""), "");
  assert.equal(sanitizePostHtml('<p>Hello</p><script>alert(1)</script>'), "");
});

test("safeUrl accepts http, https, and single-slash paths and rejects unsafe schemes", () => {
  assert.equal(safeUrl("https://example.test/a?x=1&y=2"), "https://example.test/a?x=1&y=2");
  assert.equal(safeUrl("http://localhost:8080/media/1"), "http://localhost:8080/media/1");
  assert.equal(safeUrl("/posts/123?tab=comments"), "/posts/123?tab=comments");
  assert.equal(safeUrl("blob:https://example.test/abc"), undefined);
  assert.equal(safeUrl("blob:https://example.test/abc", { allowBlob: true }), "blob:https://example.test/abc");

  for (const bad of [
    "",
    " //evil.test",
    "//evil.test/path",
    "/\\evil.test/path",
    "javascript:alert(1)",
    "JaVaScRiPt:alert(1)",
    "data:text/html,<script>alert(1)</script>",
    "vbscript:msgbox(1)",
    "https://example.test/\nheader",
    " https://example.test/trim",
    "relative/no-leading-slash",
  ]) {
    assert.equal(safeUrl(bad), undefined, `expected unsafe URL to be rejected: ${JSON.stringify(bad)}`);
    assert.equal(safeUrl(bad, { allowBlob: true }), undefined, `expected unsafe URL to be rejected even with allowBlob: ${JSON.stringify(bad)}`);
  }

  assert.equal(isSameOriginUrl("/posts/1"), true);
  assert.equal(isSameOriginUrl("//evil.test/posts/1"), false);
  const prevLocation = globalThis.location;
  Object.defineProperty(globalThis, "location", { value: new URL("https://app.example.test/home"), configurable: true, writable: true });
  try {
    assert.equal(isSameOriginUrl("https://app.example.test/posts/1"), true);
    assert.equal(isSameOriginUrl("https://other.example.test/posts/1"), false);
  } finally {
    if (prevLocation === undefined) delete (globalThis as { location?: unknown }).location;
    else Object.defineProperty(globalThis, "location", { value: prevLocation, configurable: true, writable: true });
  }
});

test("resolveEditorInlineImages preserves signed query strings in Quill Delta JSON and validates HTML attributes", () => {
  const idA = "i-aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
  const idB = "i-bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb";
  const idC = "i-cccccccc-cccc-4ccc-8ccc-cccccccccccc";
  const signed = "https://cdn.example.test/img.webp?sig=abc&exp=1700000000";
  const localBlob = "blob:https://app.example.test/1234";
  const lookup = (name: string) => ({ [idA]: signed, [idB]: localBlob, [idC]: "javascript:alert(1)" })[name];

  const delta = JSON.stringify({
    ops: [
      { insert: "Intro\n" },
      { insert: { image: `contentkit:${idA}` } },
      { insert: { image: `contentkit:${idB}` } },
      { insert: { image: `contentkit:${idC}` } },
      { insert: { image: "contentkit:i-dddddddd-dddd-4ddd-8ddd-dddddddddddd" } },
    ],
  });
  const resolvedDelta = resolveEditorInlineImages(delta, lookup);
  assert.equal(resolvedDelta.includes("&amp;"), false, "Quill Delta JSON must never corrupt & into &amp;");
  const parsed = JSON.parse(resolvedDelta) as { ops: Array<{ insert: string | { image: string } }> };
  assert.deepEqual(parsed.ops[1], { insert: { image: signed } });
  assert.deepEqual(parsed.ops[2], { insert: { image: localBlob } });
  assert.deepEqual(parsed.ops[3], { insert: { image: `contentkit:${idC}` } }, "unsafe scheme must not be substituted");
  assert.deepEqual(parsed.ops[4], { insert: { image: "contentkit:i-dddddddd-dddd-4ddd-8ddd-dddddddddddd" } }, "pending ref remains intact");

  // Bare ops array format works identically.
  const bare = JSON.stringify([{ insert: { image: `contentkit:${idA}` } }]);
  assert.deepEqual(JSON.parse(resolveEditorInlineImages(bare, lookup)), [{ insert: { image: signed } }]);

  // HTML resolution mutates only img[src] via DOMParser and leaves non-img text/attributes untouched.
  withDom((dom) => {
    const html = `<p>Ref contentkit:${idA}</p><img src="contentkit:${idA}" alt="A"><img src="contentkit:${idB}" alt="B"><img src="contentkit:${idC}" alt="C">`;
    const resolvedHtml = resolveEditorInlineImages(html, lookup);
    const doc = new dom.window.DOMParser().parseFromString(resolvedHtml, "text/html");
    assert.equal(doc.querySelector("p")?.textContent, `Ref contentkit:${idA}`);
    const imgs = [...doc.querySelectorAll("img")];
    assert.equal(imgs[0]?.getAttribute("src"), signed);
    assert.equal(imgs[1]?.getAttribute("src"), localBlob);
    assert.equal(imgs[2]?.getAttribute("src"), `contentkit:${idC}`);
  });
});
