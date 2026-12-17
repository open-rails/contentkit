// What a host's bundle carries of the built package (run after `pnpm build`):
// the stylesheet only as dist/styles.css, and no admin English in public pages.
import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, statSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { JSDOM } from "jsdom";
import { act, createElement, useState } from "react";
import { createRoot } from "react-dom/client";
import { renderToStaticMarkup } from "react-dom/server";
import { build } from "vite";
import type { ContentKitClient } from "../src/client/client.ts";
import type { Content } from "../src/client/generated/wire.ts";

const pkgRoot = fileURLToPath(new URL("../", import.meta.url));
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
    location: dom.window.location,
    history: dom.window.history,
    addEventListener: dom.window.addEventListener.bind(dom.window),
    removeEventListener: dom.window.removeEventListener.bind(dom.window),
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

async function withJSDOM<T>(run: (dom: JSDOM, container: HTMLElement) => Promise<T>): Promise<T> {
  const dom = new JSDOM("<!doctype html><html><body><div id=\"root\"></div></body></html>", { url: "https://example.test/" });
  const globals: Record<string, unknown> = {
    window: dom.window,
    document: dom.window.document,
    location: dom.window.location,
    history: dom.window.history,
    addEventListener: dom.window.addEventListener.bind(dom.window),
    removeEventListener: dom.window.removeEventListener.bind(dom.window),
    DOMParser: dom.window.DOMParser,
    HTMLElement: dom.window.HTMLElement,
    Node: dom.window.Node,
    SVGElement: dom.window.SVGElement,
    Element: dom.window.Element,
    Event: dom.window.Event,
    MouseEvent: dom.window.MouseEvent,
    KeyboardEvent: dom.window.KeyboardEvent,
    PointerEvent: dom.window.MouseEvent,
    getComputedStyle: dom.window.getComputedStyle.bind(dom.window),
    requestAnimationFrame: (cb: FrameRequestCallback) => setTimeout(() => cb(Date.now()), 0),
    cancelAnimationFrame: (id: number) => clearTimeout(id),
    IS_REACT_ACT_ENVIRONMENT: true,
  };
  const previous = new Map<string, PropertyDescriptor | undefined>();
  for (const [key, value] of Object.entries(globals)) {
    previous.set(key, Object.getOwnPropertyDescriptor(globalThis, key));
    Object.defineProperty(globalThis, key, { value, configurable: true, writable: true });
  }
  try {
    return await run(dom, dom.window.document.getElementById("root")!);
  } finally {
    for (const [key, descriptor] of previous) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor);
      else delete (globalThis as Record<string, unknown>)[key];
    }
    dom.window.close();
  }
}

test("RenditionImg emits deterministic src, srcSet, sizes and fetchPriority on first render without layout measurement", async () => {
  const { RenditionImg } = await import(new URL("../dist/components/rendition-img.js", import.meta.url).href);
  const outputs = [
    { w: 320, h: 427, url: "https://cdn.example.test/320.webp" },
    { w: 640, h: 853, url: "https://cdn.example.test/640.webp" },
    { w: 1280, h: 1707, url: "https://cdn.example.test/1280.webp" },
  ];
  const ssr = renderToStaticMarkup(createElement(RenditionImg, { outputs, alt: "Cover", loading: "eager", fetchPriority: "high", sizes: "240px" }));
  assert.ok(ssr.includes('src="https://cdn.example.test/640.webp"'), "emits real src on first render");
  assert.ok(ssr.includes('srcSet="https://cdn.example.test/320.webp 320w, https://cdn.example.test/640.webp 640w, https://cdn.example.test/1280.webp 1280w"'));
  assert.ok(ssr.includes('sizes="240px"'));
  assert.ok(ssr.includes('loading="eager"'));
  assert.ok(ssr.includes('fetchPriority="high"') || ssr.includes('fetchpriority="high"'));

  const emptySsr = renderToStaticMarkup(createElement(RenditionImg, { outputs: [], fallback: createElement("span", { "data-fallback": "1" }, "No img") }));
  assert.ok(emptySsr.includes('data-fallback="1"'));
});

test("ContentCard prioritizes LCP images, renders CSS-only chipFit, and ContentSummaryTile omits multi-item titles without bg-black", async () => {
  const { ContentCard } = await import(new URL("../dist/components/content/card.js", import.meta.url).href);
  const { ContentSummaryTile } = await import(new URL("../dist/components/content/summary-tile.js", import.meta.url).href);
  const client = {
    media: { presets: async () => [] },
    subscribe: () => () => {},
    setReadScope: () => {},
  } as unknown as ContentKitClient;
  const card = {
    id: "c1",
    kind: "gallery",
    code: "c1",
    path: "/g/c1",
    title: "Sample Gallery Title",
    language: "en",
    cover: [
      { w: 320, h: 427, url: "https://cdn.example.test/c1-320.webp" },
      { w: 640, h: 853, url: "https://cdn.example.test/c1-640.webp" },
    ],
    version: { id: "v1", code: "v1", languages: ["en"], traits: [], pages: 24, has_audio: false },
    entities: {
      tag: [
        { id: "t1", slug: "tag-1", name: "Tag One", path: "/tag/1" },
        { id: "t2", slug: "tag-2", name: "Tag Two", path: "/tag/2" },
        { id: "t3", slug: "tag-3", name: "Tag Three", path: "/tag/3" },
        { id: "t4", slug: "tag-4", name: "Tag Four", path: "/tag/4" },
      ],
    },
    counts: { favorites: 12, likes: 3 },
    access: { allowed: true, level: "public" },
    attributes: {},
  };

  const eagerHtml = renderToStaticMarkup(createElement(ContentCard, { card, client, priority: true, chipFit: true, chipOverflow: true, chips: 2 }));
  assert.ok(eagerHtml.includes('loading="eager"'));
  assert.ok(eagerHtml.includes('fetchPriority="high"') || eagerHtml.includes('fetchpriority="high"'));
  assert.ok(eagerHtml.includes('data-fit=""'));
  assert.ok(eagerHtml.includes("+2"), "CSS chipFit with chipOverflow shows +N without DOM measurement");

  const lazyHtml = renderToStaticMarkup(createElement(ContentCard, { card, client, priority: false }));
  assert.ok(lazyHtml.includes('loading="lazy"'));
  assert.equal(lazyHtml.includes('fetchpriority="high"'), false);

  const multiTile = renderToStaticMarkup(createElement(ContentSummaryTile, {
    tileKey: "premium-summary",
    kind: "premium",
    count: 16,
    preview: card,
    open: true,
    label: "16 premium galleries",
    onClick: () => {},
    cardProps: { client },
  }));
  assert.equal(multiTile.includes("Sample Gallery Title"), false, "multi-item summary tile omits single item title");
  assert.equal(multiTile.includes("bg-black"), false, "summary tile uses subtle framed surface instead of pure bg-black");

  const singleTile = renderToStaticMarkup(createElement(ContentSummaryTile, {
    tileKey: "premium-summary",
    kind: "premium",
    count: 1,
    preview: card,
    open: true,
    label: "1 premium gallery",
    onClick: () => {},
    cardProps: { client },
  }));
  assert.ok(singleTile.includes("Sample Gallery Title"), "single-item summary tile may display its title");
});

test("isRedundantSidebar detects duplicate post sidebar lists", async () => {
  const { isRedundantSidebar } = await import(new URL("../dist/components/content/post-list.js", import.meta.url).href);
  const main = [{ id: "1" }, { id: "2" }, { id: "3" }, { id: "4" }, { id: "5" }];
  assert.equal(isRedundantSidebar([{ id: "1" }, { id: "2" }, { id: "3" }], main), true, "identical prefix is redundant");
  assert.equal(isRedundantSidebar([{ id: "3" }, { id: "1" }, { id: "2" }, { id: "5" }, { id: "4" }], main), true, "same complete set on small catalog is redundant");
  assert.equal(isRedundantSidebar([{ id: "9" }, { id: "2" }, { id: "1" }], main), false, "distinct trending items stay visible");
});

test("Admin helpers: contentSubtitle, resolveAuthorTarget, AttributeFields hints, SegmentsEditor, EntityEditor, and audit fixes", async () => {
  const { contentSubtitle } = await import(new URL("../dist/components/admin/content-label.js", import.meta.url).href);
  const { resolveAuthorTarget, CommentModeration } = await import(new URL("../dist/components/social/moderation.js", import.meta.url).href);
  const { AttributeFields } = await import(new URL("../dist/components/entities/fields.js", import.meta.url).href);
  const { ContentDetailsEditor, AccessEditor, SegmentsEditor } = await import(new URL("../dist/components/content/editors.js", import.meta.url).href);
  const { EditorSaveContext } = await import(new URL("../dist/components/content/editor-save.js", import.meta.url).href);
  const { EntityMembers } = await import(new URL("../dist/components/entities/entity-members.js", import.meta.url).href);
  const { EntityEditor } = await import(new URL("../dist/components/entities/editor.js", import.meta.url).href);
  const { EntityManager } = await import(new URL("../dist/components/admin/entity-manager.js", import.meta.url).href);
  const { LocationRuleManager } = await import(new URL("../dist/components/admin/location-rules.js", import.meta.url).href);
  const { defaultBulkEntityKinds } = await import(new URL("../dist/components/admin/bulk-drafts.js", import.meta.url).href);
  const { labelOf } = await import(new URL("../dist/components/entities/parts.js", import.meta.url).href);

  // contentSubtitle distinguishes multi-episode videos and ordered-entity positions cleanly
  const ep = (n: string) => `Episode ${n}`;
  const ch = (n: string) => `Chapter ${n}`;
  assert.equal(contentSubtitle({ title: "Series Title", attributes: { episode: 2 } }, undefined, ep), "Episode 2");
  assert.equal(contentSubtitle({ title: "Series Title", attributes: { episode_name: "The Finale" } }, undefined, ep), "The Finale");
  assert.equal(contentSubtitle({ title: "Series Title", attributes: {}, entities: { season: [{ position: 4 }] } }, undefined, ep), "Episode 4");
  assert.equal(contentSubtitle({ title: "Manga Title", attributes: {}, entities: { series: [{ position: 3 }] } }, undefined, ch), "Chapter 3");
  assert.equal(contentSubtitle({ title: "Series Title", attributes: {} }, { label: "OVA Special" }, ep), "OVA Special");
  assert.equal(contentSubtitle({ title: "Series Title Episode 2", attributes: { episode: 2 } }, undefined, ep), undefined);
  assert.equal(contentSubtitle({ title: "Series Title", attributes: {} }, { ordinal: 3 }, ep), "Episode 3");

  // labelOf pluralizes default English kind identifiers for "other" form
  assert.equal(labelOf(undefined, "artist", "other"), "Artists");
  assert.equal(labelOf(undefined, "series", "other"), "Series");
  assert.equal(labelOf(undefined, "category", "other"), "Categories");
  assert.equal(labelOf(undefined, "artist", "one"), "Artist");

  // resolveAuthorTarget resolves visible usernames, guest names, and user IDs, ignoring erased-account sentinel <Deleted>
  const comments = [
    { user_id: "u-1234", author: { id: "u-1234", username: "SpamBot99" } },
    { anon_name: "GuestViewer" },
    { anon_name: "<Deleted>" },
  ];
  assert.deepEqual(resolveAuthorTarget("spambot99", comments), { kind: "user", value: "u-1234" });
  assert.deepEqual(resolveAuthorTarget("u-9999", comments), { kind: "user", value: "u-9999" });
  assert.deepEqual(resolveAuthorTarget("guestviewer", comments), { kind: "anon", value: "GuestViewer" });
  assert.deepEqual(resolveAuthorTarget("<Deleted>", comments), { kind: "unmatched", value: "<Deleted>" });
  assert.deepEqual(resolveAuthorTarget("<deleted>", comments), { kind: "unmatched", value: "<deleted>" });
  assert.deepEqual(resolveAuthorTarget("3fa85f64-5717-4562-b3fc-2c963f66afa6", comments), { kind: "user", value: "3fa85f64-5717-4562-b3fc-2c963f66afa6" });
  assert.deepEqual(resolveAuthorTarget("UnknownPerson", comments), { kind: "unmatched", value: "UnknownPerson" });

  // defaultBulkEntityKinds picks artist when declared, else primary non-scoped kinds (ordered first)
  assert.deepEqual(defaultBulkEntityKinds({
    languages: ["en"], tiers: [],
    kinds: {
      gallery: { route: "/g", presentation: "reader", versions: { languages: "one" }, entities: ["artist", "tag"] },
      video: { route: "/v", presentation: "player", versions: { languages: "one" }, entities: ["tag", "season", "character"] },
    },
    entity_kinds: {
      artist: { artist: true, membership_scopes: ["content"] },
      season: { ordered: true, membership_scopes: ["content"] },
      tag: { membership_scopes: ["content"] },
      character: { scoped_by: "series", membership_scopes: ["content"] },
    },
  }, "gallery"), ["artist"]);
  assert.deepEqual(defaultBulkEntityKinds({
    languages: ["en"], tiers: [],
    kinds: {
      video: { route: "/v", presentation: "player", versions: { languages: "one" }, entities: ["tag", "season", "character"] },
    },
    entity_kinds: {
      season: { ordered: true, membership_scopes: ["content"] },
      tag: { membership_scopes: ["content"] },
      character: { scoped_by: "series", membership_scopes: ["content"] },
    },
  }, "video"), ["season", "tag"]);

  // AttributeFields renders helper hints for categorical and listed toggles
  const attrHtml = renderToStaticMarkup(createElement(AttributeFields, {
    declared: { categorical: { type: "bool" }, listed: { type: "bool" } },
    form: { categorical: false, listed: true },
    onChange: () => {},
  }));
  assert.ok(attrHtml.includes("Broad category used to group and filter listings."), "categorical toggle has helper hint");
  assert.ok(attrHtml.includes("Shown in public directories and browse lists."), "listed toggle has helper hint");

  // JSDOM checks for coordinated ContentDetailsEditor, AccessEditor, SegmentsEditor, EntityMembers, EntityEditor, EntityManager
  await withJSDOM(async (_dom, container) => {
    const model = {
      languages: ["en", "ja", "zh", "ko"],
      tiers: ["premium"],
      kinds: {
        video: { route: "/v", presentation: "player", versions: { languages: "one" }, segments: true, access_levels: ["public", "tier"], entities: ["tag"] },
        gallery: { route: "/g", presentation: "reader", versions: { languages: "one" }, segments: true, access_levels: ["public", "tier"], entities: ["character", "tag"] },
        blog: { route: "/b", presentation: "post", versions: { languages: "one", hidden: true }, entities: ["tag"] },
      },
      entity_kinds: {
        character: { membership_scopes: ["content"], attributes: { categorical: { type: "bool" }, listed: { type: "bool" } } },
        tag: { membership_scopes: ["content"] },
      },
    };
    const videoContent = {
      id: "vid-1",
      kind: "video",
      code: "vid-1",
      path: "/v/vid-1",
      language: "en",
      title: "My Video",
      decision: "allow",
      state: "published",
      comments: "open",
      live: true,
      access: { level: "public" },
      restrictions: [],
      attributes: {},
      creators: [],
      entities: [],
      versions: [{ id: "ver-1", code: "ver-1", position: 0, languages: ["en"], traits: [], live: true, access: { level: "public" }, attributes: {}, entities: [], has_audio: false, segments: [], decision: "allow" }],
      editor: true,
      revision: 1,
    };
    const entityDetail = {
      id: "ent-1",
      kind: "character",
      slug: "2b",
      name: "2B",
      code: "ent-1",
      path: "/c/2b",
      count: 0,
      internal: false,
      state: "active",
      revision: 1,
      names: [{ language: "en", kind: "name", name: "2B" }],
      text: [{ language: "en", description: "YoRHa No.2 Type B" }],
      attributes: { categorical: false, listed: true },
    };
    const client = {
      now: () => Date.now(),
      kinds: async () => model,
      media: { presets: async () => [], read: async () => ({ files: [], uploads: [] }) },
      entities: {
        getForManagement: async () => entityDetail,
        members: async () => ({ memberships: [], next_cursor: undefined }),
        manage: async () => ({ entities: [], next_cursor: undefined }),
      },
      contents: {
        manage: async () => [],
      },
      preferences: {
        browser: { subscribe: () => () => {}, snapshot: () => ({ filters: [] }) },
        configure: () => {},
        identity: () => "staff-1",
        subscribeIdentity: () => () => {},
      },
      subscribe: () => () => {},
      setReadScope: () => {},
    } as unknown as ContentKitClient;

    const root = createRoot(container);

    // 1. Coordinated ContentDetailsEditor and AccessEditor omit orphan Cancel / duplicate Save buttons;
    //    SegmentsEditor renders for video kind when spec.segments is true (Owner decision 2026-12-11)
    //    and returns null when spec.segments is false.
    const blogContent = { ...videoContent, id: "blog-1", kind: "blog", code: "blog-1" };
    const ctx = { register: () => () => {}, changed: () => {} };
    await act(async () => {
      root.render(createElement(
        EditorSaveContext.Provider,
        { value: ctx },
        createElement("div", null,
          createElement(ContentDetailsEditor, { content: videoContent, client }),
          createElement(AccessEditor, { content: videoContent, client }),
          createElement(SegmentsEditor, { content: videoContent, version: videoContent.versions[0], client }),
        ),
      ));
    });
    const detailsButtons = [...container.querySelectorAll('[data-ckui="content-details"] button')].map((b) => b.textContent?.trim());
    assert.equal(detailsButtons.includes("Cancel"), false, "coordinated Details card must not render an orphan Cancel button");
    const accessButtons = [...container.querySelectorAll('[data-ckui="access-editor"] button')].map((b) => b.textContent?.trim());
    assert.equal(accessButtons.includes("Save"), false, "coordinated Access card omits duplicate Save button");
    assert.ok(container.querySelector('[data-ckui="segments-editor"]'), "SegmentsEditor renders chapters on video kind when spec.segments is true");
    await act(async () => {
      root.render(createElement(SegmentsEditor, { content: blogContent, version: blogContent.versions[0], client }));
    });
    assert.equal(container.querySelector('[data-ckui="segments-editor"]'), null, "SegmentsEditor returns null when spec.segments is falsy");

    // 2. EntityMembers only renders "New <Kind> in 2B" for kinds whose schema allows "character" (gallery, NOT blog/video)
    await act(async () => {
      root.render(createElement(EntityMembers, {
        entity: entityDetail,
        client,
        newContentHref: (kind: string) => `/admin/${kind}/new?with=${entityDetail.code}`,
      }));
    });
    const newButtons = [...container.querySelectorAll('[data-ckui="entity-member-new"]')].map((a) => a.textContent?.trim());
    assert.deepEqual(newButtons, ["New Gallery in 2B"], "must not show New Blog post or New Video for character entity");

    // 3. EntityEditor collapses multi-language Description/Sort-as into a tabbed single-textarea view
    await act(async () => {
      root.render(createElement(EntityEditor, { id: entityDetail.id, kind: "character", management: true, client }));
    });
    const textareas = container.querySelectorAll('[data-ckui="entity-text"] textarea');
    assert.equal(textareas.length, 1, "EntityEditor Texts renders one active language textarea instead of stacking every language");
    const langTabs = container.querySelectorAll('[data-ckui="entity-text"] [role="tab"]');
    assert.equal(langTabs.length, 4, "all 4 languages are offered as compact tabs");

    // 4. ContentEditor hides rich-text Body for video (presentation: "player") and shows it for blog (presentation: "post")
    const { ContentEditor } = await import(new URL("../dist/components/admin/content-manager.js", import.meta.url).href);
    const { AdminQuickSearch } = await import(new URL("../dist/components/admin/quick-search.js", import.meta.url).href);
    await act(async () => {
      root.render(createElement(ContentEditor, { id: null, kind: "video", client }));
    });
    assert.equal(container.querySelector('[data-ckui="content-body"]'), null, "video ContentEditor hides rich-text Body");
    await act(async () => {
      root.render(createElement(ContentEditor, { id: null, kind: "blog", client }));
    });
    assert.ok(container.querySelector('[data-ckui="content-body"]'), "blog ContentEditor shows rich-text Body");

    // 5. EntityManager shows kind tabs by default and hides them when hideKindTabs={true}
    const staffClient = {
      ...client,
      config: async () => ({}),
      entities: { ...client.entities, manage: async () => ({ entities: [], next_cursor: undefined }) },
      comments: { adminList: async () => [] },
      bans: { list: async () => [] },
    } as unknown as ContentKitClient;
    await act(async () => {
      root.render(createElement(EntityManager, { client: staffClient }));
    });
    assert.ok(container.querySelector('[role="tablist"]'), "EntityManager renders horizontal kind tabs by default");
    await act(async () => {
      root.render(createElement(EntityManager, { client: staffClient, hideKindTabs: true }));
    });
    assert.equal(container.querySelector('[role="tablist"]'), null, "hideKindTabs omits horizontal kind tabs");

    // 6. AdminQuickSearch shows episode subtitle and icon fallback when cover is empty
    const searchClient = {
      ...client,
      discovery: {
        adminSuggestions: async () => ({
          contents: [{
            id: "v2",
            kind: "video",
            code: "v2",
            path: "/v/v2",
            title: "Anime OVA",
            language: "en",
            cover: [],
            version: { id: "vv2", code: "vv2", languages: ["en"], traits: [], has_audio: false },
            entities: {},
            counts: {},
            access: { allowed: true, level: "public" },
            attributes: { episode: 2 },
          }],
          entities: [],
        }),
      },
    } as unknown as ContentKitClient;
    await act(async () => {
      root.render(createElement(AdminQuickSearch, {
        client: searchClient,
        contentKinds: ["video"],
        entityKinds: [],
        contentHref: (item: { code: string }) => `/admin/videos/${item.code}`,
        entityHref: () => undefined,
        defaultValue: "Anime",
      }));
    });
    const input = container.querySelector<HTMLInputElement>('input[role="combobox"]');
    assert.ok(input);
    await act(async () => {
      input.focus();
      input.click();
      await new Promise((r) => setTimeout(r, 220));
    });
    assert.equal(container.querySelector('[data-ckui="suggestion-subtitle"]')?.textContent?.trim(), "· Episode 2");
    assert.ok(container.querySelector('[data-ckui="suggestion-fallback"]'), "missing cover renders type icon fallback");
    assert.equal(container.querySelector('[data-ckui="suggestion-thumb"]')?.getAttribute("data-landscape"), "true", "video quick-search renders landscape thumbnail");
    assert.equal(container.querySelector('[data-ckui="suggestion-status"]')?.textContent?.trim(), "Draft", "unpublished suggestion shows Draft status badge");

    // 7. New ContentEditor renders visible "Will be added to:" chip strip for starting entities
    const tagCard = { id: "t-1", kind: "tag", slug: "action", name: "Action", code: "t1", path: "/t/action", count: 5, internal: false, state: "active" };
    await act(async () => {
      root.render(createElement(ContentEditor, { id: null, kind: "video", client, entities: [tagCard] }));
    });
    const startingStrip = container.querySelector('[data-ckui="starting-entities"]');
    assert.ok(startingStrip, "starting entities strip renders on new content form");
    assert.ok(startingStrip?.textContent?.includes("Will be added to:"), "strip explains starting entities");
    assert.ok(startingStrip?.textContent?.includes("Action"), "strip shows starting entity name");

    // 8. LocationRuleManager shows warning banner when server reports lookup_configured: false
    const locClient = {
      ...staffClient,
      moderation: {
        locationRules: async () => ({ items: [], total: 0, domains: ["main"], lookup_configured: false }),
      },
    } as unknown as ContentKitClient;
    await act(async () => {
      root.render(createElement(LocationRuleManager, { client: locClient }));
    });
    assert.ok(container.querySelector('[data-ckui="geoip-unconfigured"]'), "LocationRuleManager warns when GeoIP database is unconfigured");

    // 9. CommentModeration renders h1 heading, Guest vs Deleted account badges, gates Delete visible to concrete user filters,
    //    and distinguishes author-deleted vs moderator-removed comments (hiding Restore for author-deleted rows).
    const allAdminComments = [
      {
        id: "c-1",
        anon_name: "AnonFox",
        body: "Nice episode!",
        deleted: false,
        likes: 0,
        dislikes: 0,
        mine: 0,
        reply_count: 0,
        tenant_id: "t",
        content_kind: "video",
        content_id: "vid-1",
        author_hidden: false,
      },
      {
        id: "c-erased",
        anon_name: "<Deleted>",
        body: "Erased account comment",
        deleted: false,
        likes: 0,
        dislikes: 0,
        mine: 0,
        reply_count: 0,
        tenant_id: "t",
        content_kind: "video",
        content_id: "vid-1",
        author_hidden: false,
      },
      {
        id: "c-author-del",
        user_id: "u-1",
        author: { id: "u-1", username: "Alice" },
        body: "Self-deleted comment",
        deleted: true,
        deleted_by_author: true,
        deleted_by: "u-1",
        restorable: false,
        likes: 0,
        dislikes: 0,
        mine: 0,
        reply_count: 0,
        tenant_id: "t",
        content_kind: "video",
        content_id: "vid-1",
        author_hidden: false,
      },
      {
        id: "c-mod-del",
        user_id: "u-1",
        author: { id: "u-1", username: "Alice" },
        body: "Moderator-removed comment",
        deleted: true,
        deleted_by_author: false,
        deleted_by: "mod-42",
        restorable: true,
        likes: 0,
        dislikes: 0,
        mine: 0,
        reply_count: 0,
        tenant_id: "t",
        content_kind: "video",
        content_id: "vid-1",
        author_hidden: false,
      },
      {
        id: "c-restored",
        user_id: "u-1",
        author: { id: "u-1", username: "Alice" },
        body: "Restored comment",
        deleted: false,
        restored_by: "mod-42",
        restored_at: "2026-12-17T00:00:00Z",
        likes: 0,
        dislikes: 0,
        mine: 0,
        reply_count: 0,
        tenant_id: "t",
        content_kind: "video",
        content_id: "vid-1",
        author_hidden: false,
      },
    ];
    const modClient = {
      ...staffClient,
      comments: {
        adminList: async (q: { author?: string; anonName?: string }) => {
          if (q?.author) return allAdminComments.filter((c) => c.user_id === q.author);
          if (q?.anonName) return allAdminComments.filter((c) => !c.user_id && c.anon_name?.toLowerCase() === q.anonName!.toLowerCase());
          return allAdminComments;
        },
      },
      moderation: {
        held: async () => ({ items: [] }),
        bannedWords: async () => [],
        ipBans: async () => [],
      },
    } as unknown as ContentKitClient;
    let modLocation = "/admin/comments";
    const modNav = {
      get pathname() { return modLocation.split("?")[0]!; },
      get search() {
        const i = modLocation.indexOf("?");
        return i >= 0 ? modLocation.slice(i) : "";
      },
      navigate: (to: string) => { modLocation = to; },
    };
    const renderMod = () => root.render(createElement(CommentModeration, { client: modClient, sections: ["comments"], basePath: "/admin/comments", navigation: { pathname: modNav.pathname, search: modNav.search, navigate: modNav.navigate } }));
    await act(async () => {
      renderMod();
    });
    assert.equal(container.querySelector("h1")?.textContent?.trim(), "Comment moderation", "CommentModeration uses PageHeading h1");
    assert.equal(container.querySelector('[data-ckui="guest-badge"]')?.textContent?.trim(), "Guest", "anonymous comment shows Guest badge");
    assert.equal(container.querySelector('[data-ckui="deleted-account-badge"]')?.textContent?.trim(), "Deleted account", "erased account shows Deleted account badge");
    assert.ok(container.querySelector('[data-ckui="comments-bulk-bar"] input[type="checkbox"]'), "All comments renders bulk selection checkbox bar");

    const rows = [...container.querySelectorAll<HTMLLIElement>('[data-ckui="admin-comment"]')];
    const erasedRow = rows.find((r) => r.textContent?.includes("Erased account comment"))!;
    assert.ok(erasedRow, "erased account row rendered");
    assert.equal(erasedRow.querySelector('[data-ckui="guest-badge"]'), null, "erased account does not render Guest badge");
    assert.equal([...erasedRow.querySelectorAll("button")].some((b) => b.textContent?.trim() === "Their comments"), false, "erased account row hides Their comments");

    const authorDelRow = rows.find((r) => r.textContent?.includes("Self-deleted comment"))!;
    assert.ok(authorDelRow.querySelector('[data-ckui="comment-delete-audit"]')?.textContent?.includes("Deleted by author"), "author-deleted row labels Deleted by author");
    assert.equal([...authorDelRow.querySelectorAll("button")].some((b) => b.textContent?.trim() === "Restore"), false, "author-deleted row hides Restore");

    const modDelRow = rows.find((r) => r.textContent?.includes("Moderator-removed comment"))!;
    assert.ok(modDelRow.querySelector('[data-ckui="comment-delete-audit"]')?.textContent?.includes("Removed by moderator (mod-42)"), "moderator-deleted row shows moderator actor");
    assert.equal([...modDelRow.querySelectorAll("button")].some((b) => b.textContent?.trim() === "Restore"), true, "moderator-deleted row keeps Restore");

    const restoredRow = rows.find((r) => r.textContent?.includes("Restored comment"))!;
    assert.ok(restoredRow.querySelector('[data-ckui="comment-restore-audit"]')?.textContent?.includes("Restored by moderator (mod-42)"), "restored row shows restoring moderator");

    // Filtering by anon name omits Delete visible and clarifies shared guest display name.
    modLocation = "/admin/comments?anon=AnonFox";
    await act(async () => {
      renderMod();
    });
    const anonBanner = container.querySelector('[data-ckui="author-filter"]');
    assert.ok(anonBanner?.textContent?.includes("shared display name"), "anon banner explains shared guest display name");
    assert.equal(container.querySelector('[data-ckui="delete-visible"]'), null, "anon filter omits Delete visible button");

    // Filtering by concrete user_id keeps Delete visible.
    modLocation = "/admin/comments?author=u-1";
    await act(async () => {
      renderMod();
    });
    assert.ok(container.querySelector('[data-ckui="delete-visible"]'), "concrete user filter keeps Delete visible button");

    // 10. Public Comments thread hides Restore menu for author-deleted tombstones and keeps it for moderator-deleted ones.
    const { Comments } = await import(new URL("../dist/components/social/comments.js", import.meta.url).href);
    const threadClient = {
      subscribe: () => () => {},
      setReadScope: () => {},
      comments: {
        standing: async () => ({
          user_id: "mod-42",
          comments: "open",
          can_comment: true,
          anonymous: false,
          moderate: true,
          ban_scopes: [],
          max_length: 2000,
        }),
        list: async () => [
          { id: "t-author-del", body: "[deleted]", deleted: true, deleted_by_author: true, restorable: false, likes: 0, dislikes: 0, mine: 0, reply_count: 1 },
          { id: "t-mod-del", body: "[deleted]", deleted: true, deleted_by_author: false, restorable: true, likes: 0, dislikes: 0, mine: 0, reply_count: 1 },
        ],
      },
    } as unknown as ContentKitClient;
    await act(async () => {
      root.render(createElement(Comments, { item: { type: "video", id: "vid-1" }, client: threadClient }));
    });
    const authorDelArticle = container.querySelector('[data-comment="t-author-del"]')!;
    const modDelArticle = container.querySelector('[data-comment="t-mod-del"]')!;
    assert.equal(authorDelArticle.querySelector('button[aria-label="Comment actions"]'), null, "author-deleted tombstone has no Restore actions menu");
    assert.ok(modDelArticle.querySelector('button[aria-label="Comment actions"]'), "moderator-deleted tombstone keeps actions menu for Restore");

    await act(async () => {
      root.unmount();
    });
  });
});

interface ConsumerBundleResult {
  entry: { fileName: string; code: string; moduleIds: string[] };
  dynamic: Array<{ fileName: string; code: string; moduleIds: string[] }>;
}

/** Realistic host Vite production build resolving `@openrails/contentkit-ui` via package.json exports and sideEffects, React externalized. */
async function consumerBundle(source: string): Promise<ConsumerBundleResult> {
  const dir = mkdtempSync(path.join(tmpdir(), "ckui-consumer-"));
  try {
    const nm = path.join(dir, "node_modules");
    mkdirSync(path.join(nm, "@openrails"), { recursive: true });
    for (const dep of readdirSync(path.join(pkgRoot, "node_modules"))) {
      if (dep === "@openrails") continue;
      symlinkSync(path.join(pkgRoot, "node_modules", dep), path.join(nm, dep));
    }
    symlinkSync(pkgRoot, path.join(nm, "@openrails", "contentkit-ui"));
    const main = path.join(dir, "main.js");
    writeFileSync(main, source);
    const out = await build({
      configFile: false,
      logLevel: "silent",
      root: dir,
      build: {
        write: false,
        minify: true,
        rollupOptions: {
          input: main,
          external: ["react", "react-dom", "react/jsx-runtime", "react-dom/client"],
        },
      },
    });
    const chunks = (Array.isArray(out) ? out : [out])
      .flatMap((o) => ("output" in o ? o.output : []))
      .filter((o) => o.type === "chunk");
    const entry = chunks.find((c) => c.isEntry);
    assert.ok(entry, "consumer build produced an entry chunk");
    return {
      entry: { fileName: entry.fileName, code: entry.code, moduleIds: entry.moduleIds },
      dynamic: chunks.filter((c) => !c.isEntry).map((c) => ({ fileName: c.fileName, code: c.code, moduleIds: c.moduleIds })),
    };
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

const hasModule = (moduleIds: readonly string[], needle: string) => moduleIds.some((id) => id.includes(needle));

test("package exports ./admin and ./player cleanly with sideEffects limited to CSS", async () => {
  const pkg = JSON.parse(readFileSync(path.join(pkgRoot, "package.json"), "utf8"));
  assert.deepEqual(pkg.sideEffects, ["**/*.css"]);
  assert.deepEqual(pkg.exports["./admin"], { types: "./dist/admin.d.ts", import: "./dist/admin.js" });
  assert.deepEqual(pkg.exports["./player"], { types: "./dist/player.d.ts", import: "./dist/player.js" });

  const player = await import(new URL("../dist/player.js", import.meta.url).href);
  for (const name of ["VideoPlayer", "VideoMiniPlayer", "VideoPoster", "VideoPosterPicker", "SpriteFrame", "HoverPreview", "EncodeProgress", "playerButtonClass", "qualityLabel", "formatTime"]) {
    assert.ok(name in player, `./player exports ${name}`);
  }

  const admin = await import(new URL("../dist/admin.js", import.meta.url).href);
  for (const name of [
    "ContentAdmin", "ContentManager", "ContentEditor", "EntityManager", "CommentModeration",
    "LocationRuleManager", "AdminQuickSearch", "ContentUpload", "MediaItemPanel", "VideoMediaEditor",
    "ReaderManifestEditor", "PageNotices", "UploadQueue", "MediaProcessingPanel", "MediaFolderEditor",
    "ImageCropDialog", "SortableList", "UserCommentStanding", "NoAccess", "Pager", "useConfirm",
  ]) {
    assert.ok(name in admin, `./admin exports ${name}`);
  }
});

test("tree-shaking: lightweight browse imports stay free of admin, player/hls, crop, dnd and calendar code", async () => {
  const browse = await consumerBundle(`
    import { RenditionImg, HoverPreview, SlotImage, LazyMount, ContentKitUiProvider } from "@openrails/contentkit-ui";
    console.log(RenditionImg, HoverPreview, SlotImage, LazyMount, ContentKitUiProvider);
  `);
  for (const forbidden of ["hls.js", "react/hls-player", "@dnd-kit", "react-day-picker", "react-easy-crop", "dompurify", "@base-ui/react", "components/admin/"]) {
    assert.equal(hasModule(browse.entry.moduleIds, forbidden), false, `browse entry must not include ${forbidden}`);
  }
  assert.equal(browse.entry.code.includes(ADMIN_TEXT), false, "browse entry must not include admin English");

  const homepage = await consumerBundle(`
    import { ContentCard, ContentGrid, ContentKitUiProvider } from "@openrails/contentkit-ui";
    console.log(ContentCard, ContentGrid, ContentKitUiProvider);
  `);
  for (const forbidden of [
    "hls.js",
    "react/hls-player",
    "@base-ui/react/alert-dialog",
    "@base-ui/react/dialog",
    "@base-ui/react/switch",
    "floating-ui-react",
    "@dnd-kit",
    "react-day-picker",
    "react-easy-crop",
    "dompurify",
    "components/admin/",
    "components/social/parts",
  ]) {
    assert.equal(hasModule(homepage.entry.moduleIds, forbidden), false, `homepage grid entry must not include ${forbidden}`);
  }
  assert.equal(homepage.entry.code.includes(ADMIN_TEXT), false, "homepage grid entry must not include admin English");
  assert.ok(homepage.dynamic.some((c) => hasModule(c.moduleIds, "filter-dialog-panel")), "filter dialog panel is code-split");
  assert.ok(homepage.dynamic.some((c) => hasModule(c.moduleIds, "hover-preview-player")), "hover preview HLS player is code-split");

  const gallery = await consumerBundle(`
    import { MediaGallery } from "@openrails/contentkit-ui";
    console.log(MediaGallery);
  `);
  for (const forbidden of ["hls.js", "react/hls-player", "components/video-player", "@dnd-kit", "react-day-picker", "react-easy-crop", "components/admin/"]) {
    assert.equal(hasModule(gallery.entry.moduleIds, forbidden), false, `MediaGallery entry must not include ${forbidden}`);
  }
  assert.ok(gallery.dynamic.some((c) => hasModule(c.moduleIds, "media-gallery-video")), "MediaGallery video slide/tile is code-split");
});

test("tree-shaking: ./player isolates hls.js dynamically and pulls no admin code; ./admin isolates crop/hls dynamically", async () => {
  const player = await consumerBundle(`
    import { VideoPlayer } from "@openrails/contentkit-ui/player";
    console.log(VideoPlayer);
  `);
  for (const forbidden of ["hls.js", "@dnd-kit", "react-day-picker", "react-easy-crop", "components/admin/"]) {
    assert.equal(hasModule(player.entry.moduleIds, forbidden), false, `./player entry must not eagerly include ${forbidden}`);
  }
  assert.equal(player.entry.code.includes(ADMIN_TEXT), false, "./player entry must not include admin English");
  assert.ok(player.dynamic.some((c) => hasModule(c.moduleIds, "hls.js")), "./player loads hls.js lazily");

  const admin = await consumerBundle(`
    import { ContentAdmin } from "@openrails/contentkit-ui/admin";
    console.log(ContentAdmin);
  `);
  assert.ok(admin.entry.code.includes(ADMIN_TEXT), "./admin brings admin English");
  assert.equal(hasModule(admin.entry.moduleIds, "hls.js"), false, "./admin must not eagerly include hls.js");
  assert.equal(hasModule(admin.entry.moduleIds, "react-easy-crop"), false, "./admin must not eagerly include react-easy-crop");
});

test("lazy wrappers: HoverPreview renders inert video before activation and ContentFilterDialog mounts only when opened", async () => {
  const { HoverPreview } = await import(new URL("../dist/components/hover-preview.js", import.meta.url).href);
  const { ContentFilterDialog } = await import(new URL("../dist/components/content/filter-dialog.js", import.meta.url).href);
  const client = {
    media: { hlsBase: () => "https://cdn.example.test/v/hls/", hls: undefined },
    subscribe: () => () => {},
    setReadScope: () => {},
    preferences: { browser: { subscribe: () => () => {}, snapshot: () => ({ filters: [] }) }, configure: () => {}, identity: () => "", subscribeIdentity: () => () => {} },
    kinds: async () => ({ languages: ["en"], tiers: [], kinds: {}, entity_kinds: {} }),
  } as unknown as ContentKitClient;

  const hoverHtml = renderToStaticMarkup(createElement(HoverPreview, { item: { kind: "video", id: "v1" }, duration: 120, client }));
  assert.ok(hoverHtml.includes('data-ckui="hover-preview"'), "HoverPreview emits video element on initial render");
  assert.ok(hoverHtml.includes('preload="none"'), "HoverPreview stays inert before hover");

  const closedDialogHtml = renderToStaticMarkup(createElement(ContentFilterDialog, { open: false, onOpenChange: () => {}, client }));
  assert.equal(closedDialogHtml, "", "closed ContentFilterDialog mounts nothing");
});

test("tree-shaking: contentStatus from ./client is tiny (< 2 KB) with zero React or admin modules", async () => {
  const clientStatus = await consumerBundle(`
    import { contentStatus } from "@openrails/contentkit-ui/client";
    console.log(contentStatus);
  `);
  assert.ok(clientStatus.entry.code.length < 2048, `contentStatus from ./client should be < 2 KB raw JS, got ${clientStatus.entry.code.length} bytes`);
  for (const forbidden of ["react", "components/admin/", "@base-ui/react", "hls.js"]) {
    assert.equal(hasModule(clientStatus.entry.moduleIds, forbidden), false, `./client contentStatus must not pull ${forbidden}`);
  }
  assert.equal(clientStatus.entry.code.includes(ADMIN_TEXT), false, "./client contentStatus must not include admin English");

  const rootStatus = await consumerBundle(`
    import { contentStatus } from "@openrails/contentkit-ui";
    console.log(contentStatus);
  `);
  assert.equal(hasModule(rootStatus.entry.moduleIds, "components/admin/"), false, "root contentStatus must not pull admin modules");
  assert.equal(rootStatus.entry.code.includes(ADMIN_TEXT), false, "root contentStatus must not include admin English");

  const clientMod = await import(new URL("../dist/client.js", import.meta.url).href);
  const adminMod = await import(new URL("../dist/admin.js", import.meta.url).href);
  assert.equal(clientMod.contentStatus, adminMod.contentStatus, "./client and ./admin export the same contentStatus");
  const base = { state: "published", live: true, versions: [{ state: "published" }] } as unknown as Content;
  assert.equal(clientMod.contentStatus(base), "published");
  assert.equal(clientMod.contentStatus({ ...base, state: "draft", live: false }), "draft");
  assert.equal(clientMod.contentStatus({ ...base, live: false, versions: [{ state: "draft" }] }), "draft");
  assert.equal(clientMod.contentStatus({ ...base, live: false, publish_at: new Date(Date.now() + 3600_000).toISOString() }), "scheduled");
  assert.equal(clientMod.contentStatus({ ...base, live: false, publish_at: new Date(Date.now() - 3600_000).toISOString() }), "publishing");
});

test("consumer UX v2: hover-only inline preview, preview HLS cap, VideoPlayer poster/play stability, CLS & touch targets", async () => {
  const { PREVIEW_HLS_CONFIG } = await import(new URL("../dist/client.js", import.meta.url).href);
  assert.equal(PREVIEW_HLS_CONFIG.startLevel, 0, "preview starts at lowest rendition");
  assert.equal(PREVIEW_HLS_CONFIG.autoLevelCapping, 0, "preview caps ABR to lowest rendition");
  assert.equal(PREVIEW_HLS_CONFIG.capLevelToPlayerSize, false, "preview disables capLevelToPlayerSize override");
  assert.ok(PREVIEW_HLS_CONFIG.maxBufferLength <= 8, "preview caps maxBufferLength");
  assert.ok(PREVIEW_HLS_CONFIG.maxMaxBufferLength <= 12, "preview caps maxMaxBufferLength");

  const css = readFileSync(path.join(dist, "styles.css"), "utf8");
  assert.match(css, /pointer:\s*coarse/, "dist/styles.css emits pointer-coarse media rules");

  const { useInlinePreview } = await import(new URL("../dist/react/inline-preview.js", import.meta.url).href);
  const { VideoPlayer } = await import(new URL("../dist/components/video-player.js", import.meta.url).href);
  const { ReleaseDateIndex } = await import(new URL("../dist/components/content/filters.js", import.meta.url).href);
  const { PostArticle } = await import(new URL("../dist/components/content/post-article.js", import.meta.url).href);
  const { ReactionButtons, FavoriteButton } = await import(new URL("../dist/components/social/engagement.js", import.meta.url).href);
  const { EntityDirectory } = await import(new URL("../dist/components/entities/directory.js", import.meta.url).href);
  const { Pagination } = await import(new URL("../dist/components/content/pagination.js", import.meta.url).href);
  const { SortMenu } = await import(new URL("../dist/components/content/listing.js", import.meta.url).href);

  // 1. Touch / non-hover devices must NEVER auto-activate useInlinePreview via IntersectionObserver
  await withJSDOM(async (_dom, container) => {
    const prevMatchMedia = globalThis.matchMedia;
    const prevIO = globalThis.IntersectionObserver;
    let ioConstructed = 0;
    let started = 0;
    globalThis.matchMedia = ((q: string) => ({
      matches: false,
      media: q,
      onchange: null,
      addEventListener: () => {},
      removeEventListener: () => {},
      addListener: () => {},
      removeListener: () => {},
      dispatchEvent: () => false,
    })) as typeof globalThis.matchMedia;
    globalThis.IntersectionObserver = class {
      constructor() {
        ioConstructed++;
      }
      observe() {}
      unobserve() {}
      disconnect() {}
      takeRecords() { return []; }
      readonly root = null;
      readonly rootMargin = "";
      readonly thresholds = [];
    } as unknown as typeof IntersectionObserver;

    function Probe() {
      const [el, setEl] = useState<HTMLDivElement | null>(null);
      useInlinePreview({ available: true, target: el, start: () => { started++; }, stop: () => {} });
      return createElement("div", { ref: setEl, "data-probe": "1" });
    }

    const root = createRoot(container);
    try {
      await act(async () => {
        root.render(createElement(Probe));
        await new Promise((r) => setTimeout(r, 200));
      });
      assert.equal(ioConstructed, 0, "touch device must not construct IntersectionObserver for inline preview");
      assert.equal(started, 0, "touch device must never auto-start inline preview");

      // 2. Main Watch VideoPlayer never auto-previews even on fine-pointer hover and keeps Play button visible
      globalThis.matchMedia = ((q: string) => ({
        matches: q.includes("hover: hover") && q.includes("pointer: fine"),
        media: q,
        onchange: null,
        addEventListener: () => {},
        removeEventListener: () => {},
        addListener: () => {},
        removeListener: () => {},
        dispatchEvent: () => false,
      })) as typeof globalThis.matchMedia;
      await act(async () => {
        root.render(createElement(VideoPlayer, {
          base: "https://cdn.example.test/v/hls/",
          poster: "https://cdn.example.test/v/poster.webp",
          duration: 120,
          inlinePreview: true,
        }));
      });
      const playerEl = container.querySelector<HTMLElement>('[data-ckui="video-player"]');
      assert.ok(playerEl, "VideoPlayer mounted");
      await act(async () => {
        playerEl.dispatchEvent(new MouseEvent("pointerenter", { bubbles: true }));
        await new Promise((r) => setTimeout(r, 560));
      });
      assert.equal(playerEl.hasAttribute("data-previewing"), false, "VideoPlayer must not auto-preview on hover");
      assert.ok(playerEl.querySelector('button[aria-label="Play video"]'), "VideoPlayer keeps Play button overlay visible");

      // 3. ReleaseDateIndex renders compact collapsible toggle (<lg) and bounded desktop panel (lg+)
      let selectedDate = "";
      const dateClient = {
        discovery: {
          releaseDates: async () => ({
            dates: [
              { date: "2026-12", count: 14, free: 10 },
              { date: "2026-11", count: 8, free: 8 },
            ],
            next_cursor: undefined,
          }),
        },
        subscribe: () => () => {},
        setReadScope: () => {},
      } as unknown as ContentKitClient;
      await act(async () => {
        root.render(createElement(ReleaseDateIndex, {
          client: dateClient,
          onSelect: (d: string) => { selectedDate = d; },
        }));
      });
      const toggle = container.querySelector<HTMLButtonElement>('[data-ckui="release-dates-toggle"]');
      const panel = container.querySelector<HTMLElement>('[data-ckui="release-dates-panel"]');
      assert.ok(toggle, "ReleaseDateIndex renders compact mobile toggle");
      assert.equal(toggle.getAttribute("aria-expanded"), "false", "mobile toggle starts collapsed");
      assert.ok(toggle.textContent?.includes("All dates"), "toggle shows All dates when nothing selected");
      assert.ok(panel?.className.includes("hidden lg:grid"), "date list is hidden on <lg while collapsed");
      assert.ok(panel?.className.includes("lg:max-h-[70vh]"), "desktop date list has bounded height");
      await act(async () => {
        toggle.click();
      });
      assert.equal(toggle.getAttribute("aria-expanded"), "true", "clicking toggle expands date list");
      const firstDate = container.querySelector<HTMLButtonElement>('[data-ckui="release-date"][data-date="2026-12"]');
      assert.ok(firstDate, "date row rendered");
      await act(async () => {
        firstDate.click();
      });
      assert.equal(selectedDate, "2026-12");
      assert.equal(toggle.getAttribute("aria-expanded"), "false", "selecting a date collapses mobile drawer");

      await act(async () => {
        root.unmount();
      });
    } finally {
      globalThis.matchMedia = prevMatchMedia;
      globalThis.IntersectionObserver = prevIO;
    }
  });

  // 4. PostArticle cover reserves aspect ratio & explicit width/height from renditions, or aspect-video fallback
  const dummyClient = {
    subscribe: () => () => {},
    setReadScope: () => {},
    reactions: { get: () => new Promise(() => {}) },
    favorites: { get: () => new Promise(() => {}) },
    entities: { list: () => new Promise(() => {}) },
  } as unknown as ContentKitClient;

  const sizedPost = renderToStaticMarkup(createElement(PostArticle, {
    content: {
      id: "p-sized",
      kind: "blog",
      title: "Cover With Renditions",
      cover: {
        url: "https://cdn.example.test/cover.webp",
        renditions: [{ url: "https://cdn.example.test/cover.webp", w: 1200, h: 800 }],
      },
      body: "<p>Body</p>",
    } as unknown as Content,
    client: dummyClient,
    engagement: false,
    relatedSize: 0,
  }));
  assert.ok(sizedPost.includes("aspect-ratio:1200 / 800"), "PostArticle figure reserves exact cover aspect ratio");
  assert.ok(sizedPost.includes('width="1200"') && sizedPost.includes('height="800"'), "PostArticle img includes explicit width and height");
  assert.ok(sizedPost.includes("max-h-[36rem]"), "PostArticle figure caps cover max-height");

  const fallbackPost = renderToStaticMarkup(createElement(PostArticle, {
    content: {
      id: "p-fallback",
      kind: "blog",
      title: "Cover Without Renditions",
      cover: { url: "https://cdn.example.test/raw.webp" },
      body: "<p>Body</p>",
    } as unknown as Content,
    client: dummyClient,
    engagement: false,
    relatedSize: 0,
  }));
  assert.ok(fallbackPost.includes("aspect-video"), "PostArticle figure falls back to aspect-video when dimensions are absent");

  // 5. ReactionButtons & FavoriteButton reserve tabular count width during loading & include coarse touch targets
  const reactionsHtml = renderToStaticMarkup(createElement(ReactionButtons, { item: { type: "contents", id: "c1" }, client: dummyClient }));
  assert.ok(reactionsHtml.includes("min-w-[2ch]") && reactionsHtml.includes("tabular-nums"), "ReactionButtons reserves tabular count width before load");
  assert.ok(reactionsHtml.includes("pointer-coarse:min-h-11") && reactionsHtml.includes("pointer-coarse:min-w-11"), "ReactionButtons has coarse-pointer touch targets");

  const favHtml = renderToStaticMarkup(createElement(FavoriteButton, { item: { type: "contents", id: "c1" }, count: 42, client: dummyClient }));
  assert.ok(favHtml.includes("42") && favHtml.includes("min-w-[2ch]") && favHtml.includes("tabular-nums"), "FavoriteButton displays initial count with reserved tabular width");
  assert.ok(favHtml.includes("pointer-coarse:min-h-11") && favHtml.includes("pointer-coarse:min-w-11"), "FavoriteButton has coarse-pointer touch targets");

  // 6. EntityDirectory A-Z fade cue & touch targets, Pagination & SortMenu touch targets
  const dirHtml = renderToStaticMarkup(createElement(EntityDirectory, { kind: "tag", client: dummyClient }));
  assert.ok(dirHtml.includes("max-sm:[mask-image:linear-gradient(to_right,black_calc(100%-24px),transparent)]"), "EntityDirectory A-Z bar includes right-edge scroll fade mask");
  assert.ok(dirHtml.includes("pointer-coarse:min-h-11 pointer-coarse:min-w-11"), "EntityDirectory letter buttons include coarse-pointer touch targets");

  const pagerHtml = renderToStaticMarkup(createElement(Pagination, { page: 2, total: 100, pageSize: 20, onPageChange: () => {} }));
  assert.ok(pagerHtml.includes("pointer-coarse:min-h-11 pointer-coarse:min-w-11"), "Pagination buttons include coarse-pointer touch targets");

  const sortHtml = renderToStaticMarkup(createElement(SortMenu, { value: "newest", sorts: ["newest", "oldest"], onChange: () => {} }));
  assert.ok(sortHtml.includes("pointer-coarse:min-h-11 pointer-coarse:min-w-11"), "SortMenu trigger includes coarse-pointer touch targets");
});

test("PostArticle sidebar renders cover thumbnails for both newest and trending sections", async () => {
  const { PostArticle } = await import(new URL("../dist/components/content/post-article.js", import.meta.url).href);
  const card = (id: string, title: string, coverUrl: string) => ({
    id,
    kind: "blog",
    code: id.toUpperCase(),
    path: `/blog/${id}`,
    title,
    language: "en",
    cover: [{ url: coverUrl, w: 640, h: 450 }],
    version: { id: `v-${id}`, number: 1 },
    entities: {},
    counts: { likes: 0, dislikes: 0, comments: 0, favorites: 0 },
    access: { allowed: true, level: "public" },
    published_at: "2026-12-15T00:00:00Z",
    attributes: {},
  });
  const newestCards = [
    card("n1", "Newest Post One", "https://cdn.example.test/newest-1.webp"),
    card("n2", "Newest Post Two", "https://cdn.example.test/newest-2.webp"),
  ];
  const trendingCards = [
    card("t1", "Trending Post One", "https://cdn.example.test/trending-1.webp"),
    card("t2", "Trending Post Two", "https://cdn.example.test/trending-2.webp"),
  ];
  const sidebarClient = {
    subscribe: () => () => {},
    setReadScope: () => {},
    media: { presets: async () => [] },
    discovery: {
      list: async (query: { sort?: string }) => ({
        contents: query.sort === "popular" ? trendingCards : newestCards,
        next_cursor: "",
      }),
    },
  } as unknown as ContentKitClient;

  await withJSDOM(async (_dom, container) => {
    const root = createRoot(container);
    await act(async () => {
      root.render(createElement(PostArticle, {
        content: {
          id: "n1",
          kind: "blog",
          title: "Newest Post One",
          body: "<p>Body</p>",
        } as unknown as Content,
        client: sidebarClient,
        engagement: false,
        relatedSize: 2,
      }));
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20));
    });
    const newestSection = container.querySelector('[data-ckui="post-related-newest"]');
    const trendingSection = container.querySelector('[data-ckui="post-related-trending"]');
    assert.ok(newestSection, "newest sidebar section rendered");
    assert.ok(trendingSection, "trending sidebar section rendered");
    const newestImgs = Array.from(newestSection.querySelectorAll("img")).map((img) => img.getAttribute("src"));
    const trendingImgs = Array.from(trendingSection.querySelectorAll("img")).map((img) => img.getAttribute("src"));
    assert.deepEqual(newestImgs, ["https://cdn.example.test/newest-1.webp", "https://cdn.example.test/newest-2.webp"]);
    assert.deepEqual(trendingImgs, ["https://cdn.example.test/trending-1.webp", "https://cdn.example.test/trending-2.webp"]);
    await act(async () => {
      root.unmount();
    });
  });
});

test("rawVersionParam, isVersionFallback, useContentDetail versionFallback, and VersionFallbackNotice detect stale editions", async () => {
  const { rawVersionParam, versionParam } = await import(new URL("../dist/urls.js", import.meta.url).href);
  const { isVersionFallback, useContentDetail } = await import(new URL("../dist/react.js", import.meta.url).href);
  const { VersionFallbackNotice } = await import(new URL("../dist/index.js", import.meta.url).href);

  assert.equal(rawVersionParam("/en/g/ABC123DEF"), null);
  assert.equal(rawVersionParam("/en/g/ABC123DEF?v="), null);
  assert.equal(rawVersionParam("/en/g/ABC123DEF?v=abcd&p=2"), "abcd");
  assert.equal(rawVersionParam("/en/g/ABC123DEF?v=stale-code&p=2"), "stale-code");
  assert.equal(versionParam("/en/g/ABC123DEF?v=stale-code&p=2"), null);

  const live = { id: "ver-1", code: "ABCD", position: 0, languages: ["en"], traits: [], label: "English", live: true, decision: { allowed: true } };
  const content = { id: "c-1", selected_version_id: "ver-1", versions: [live] } as unknown as Content;
  assert.equal(isVersionFallback(null, null, "ZZZZ"), false, "loading state is not fallback");
  assert.equal(isVersionFallback(content, live, null), false, "omitted ?v= is not fallback");
  assert.equal(isVersionFallback(content, live, "abcd"), false, "matching case-insensitive code is not fallback");
  assert.equal(isVersionFallback(content, live, "ver-1"), false, "matching id is not fallback");
  assert.equal(isVersionFallback(content, live, "ZZZZ"), true, "unmatched canonical code flags fallback");
  assert.equal(isVersionFallback(content, live, "stale-code"), true, "unmatched invalid ?v= flags fallback");

  const getCalls: Array<{ id: string; version: string | null | undefined }> = [];
  const detailClient = {
    subscribe: () => () => {},
    setReadScope: () => {},
    contents: {
      get: async (id: string, opts: { version?: string | null }) => {
        getCalls.push({ id, version: opts.version });
        return content;
      },
    },
  } as unknown as ContentKitClient;

  await withJSDOM(async (_dom, container) => {
    const root = createRoot(container);
    const latest: { current: { versionFallback: boolean; requestedVersion: string | null; version: unknown } | null } = { current: null };
    let clicked = 0;

    function Probe({ loc }: { loc: string }) {
      const detail = useContentDetail("c-1", { language: "en", location: loc, client: detailClient });
      latest.current = { versionFallback: detail.versionFallback, requestedVersion: detail.requestedVersion, version: detail.version };
      return createElement(VersionFallbackNotice, {
        version: detail.version,
        fallback: detail.versionFallback,
        onUseFallback: () => {
          clicked++;
        },
      });
    }

    await act(async () => {
      root.render(createElement(Probe, { loc: "/en/g/ABC123DEF?v=ZZZZ&p=5" }));
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20));
    });
    assert.equal(latest.current?.versionFallback, true);
    assert.equal(latest.current?.requestedVersion, "ZZZZ");
    assert.equal(getCalls.at(-1)?.version, "ZZZZ");
    const notice = container.querySelector('[data-ckui="version-fallback"]');
    assert.ok(notice, "renders VersionFallbackNotice for unmatched ?v=");
    assert.ok(notice.textContent?.includes("The requested edition is no longer available."));
    const btn = notice.querySelector("button");
    assert.ok(btn?.textContent?.includes("Open English"));
    await act(async () => {
      btn!.click();
    });
    assert.equal(clicked, 1);

    await act(async () => {
      root.render(createElement(Probe, { loc: "/en/g/ABC123DEF?v=badcode&p=5" }));
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20));
    });
    assert.equal(latest.current?.versionFallback, true, "malformed ?v= also flags versionFallback");
    assert.equal(latest.current?.requestedVersion, "badcode");
    assert.equal(getCalls.at(-1)?.version, null, "malformed ?v= does not send invalid version code to API");

    await act(async () => {
      root.render(createElement(Probe, { loc: "/en/g/ABC123DEF?v=abcd&p=5" }));
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20));
    });
    assert.equal(latest.current?.versionFallback, false, "matching ?v= clears versionFallback");
    assert.equal(container.querySelector('[data-ckui="version-fallback"]'), null);

    await act(async () => {
      root.render(createElement(VersionFallbackNotice, { version: null, fallback: true, onUseFallback: () => {} }));
    });
    const noFallbackNotice = container.querySelector('[data-ckui="version-fallback"]');
    assert.ok(noFallbackNotice, "renders unavailable notice even when no live fallback version exists");
    assert.equal(noFallbackNotice.querySelector("button"), null, "omits action button when no fallback version exists");

    await act(async () => {
      root.unmount();
    });
  });
});

test("PostList renders localized error with retry on failed fetch instead of empty state", async () => {
  const { PostList } = await import(new URL("../dist/index.js", import.meta.url).href);

  let mode: "fail" | "loaded" | "empty" = "fail";
  let listCalls = 0;
  const postCard = {
    id: "post-1",
    code: "POST00001",
    kind: "blog",
    title: "Release Notes",
    excerpt: "Summary of updates.",
    path: "/blog/release-notes",
    published_at: "2026-01-01T00:00:00Z",
    access: { allowed: true },
  };
  const client = {
    subscribe: () => () => {},
    setReadScope: () => {},
    public: {
      config: async () => ({ presets: [], kinds: [], languages: ["en"] }),
    },
    discovery: {
      list: async () => {
        listCalls++;
        if (mode === "fail") throw new Error("upstream unavailable");
        if (mode === "empty") return { contents: [], summary: { total: 0 } };
        return { contents: [postCard], summary: { total: 1 } };
      },
    },
  } as unknown as ContentKitClient;

  await withJSDOM(async (_dom, container) => {
    const root = createRoot(container);

    // Paged mode: failure shows error + retry, never the empty message.
    await act(async () => {
      root.render(createElement(PostList, { kind: "blog", pagination: "pages", sidebarSize: 0, empty: "No blog posts yet.", client }));
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 30));
    });
    const errorEl = container.querySelector('[data-ckui="post-list-error"]');
    assert.ok(errorEl, "renders error container on failed paged fetch");
    assert.equal(errorEl.getAttribute("role"), "alert");
    assert.equal(container.textContent?.includes("No blog posts yet."), false, "does not render empty message on failure");
    const retryBtn = errorEl.querySelector("button");
    assert.ok(retryBtn, "renders Retry button on failure");

    // Clicking Retry succeeds and renders the loaded post.
    mode = "loaded";
    const callsBeforeRetry = listCalls;
    await act(async () => {
      retryBtn.click();
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 30));
    });
    assert.ok(listCalls > callsBeforeRetry, "clicking Retry refetches the page");
    assert.equal(container.querySelector('[data-ckui="post-list-error"]'), null);
    assert.ok(container.textContent?.includes("Release Notes"), "renders recovered post after retry");

    // Cursor mode: failure shows error + retry; successful zero-result shows empty state.
    mode = "fail";
    await act(async () => {
      root.render(createElement(PostList, { kind: "blog", sidebarSize: 0, empty: "No blog posts yet.", client }));
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 30));
    });
    const cursorErr = container.querySelector('[data-ckui="post-list-error"]');
    assert.ok(cursorErr, "renders error container on failed cursor fetch");
    assert.equal(container.textContent?.includes("No blog posts yet."), false);

    mode = "empty";
    await act(async () => {
      cursorErr.querySelector("button")!.click();
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 30));
    });
    assert.equal(container.querySelector('[data-ckui="post-list-error"]'), null);
    assert.ok(container.textContent?.includes("No blog posts yet."), "renders empty message on successful empty response");

    await act(async () => {
      root.unmount();
    });
  });
});
