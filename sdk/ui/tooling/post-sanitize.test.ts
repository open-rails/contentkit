import assert from "node:assert/strict";
import test from "node:test";
import { JSDOM } from "jsdom";
import { resolveInlineImageReferences } from "../src/client/inline-images.ts";
import { sanitizePostHtml } from "../src/components/content/sanitize-post-html.ts";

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
