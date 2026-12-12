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

  // resolveAuthorTarget resolves visible usernames, guest names, and user IDs
  const comments = [
    { user_id: "u-1234", author: { id: "u-1234", username: "SpamBot99" } },
    { anon_name: "GuestViewer" },
  ];
  assert.deepEqual(resolveAuthorTarget("spambot99", comments), { kind: "user", value: "u-1234" });
  assert.deepEqual(resolveAuthorTarget("u-9999", comments), { kind: "user", value: "u-9999" });
  assert.deepEqual(resolveAuthorTarget("guestviewer", comments), { kind: "anon", value: "GuestViewer" });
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

    // 9. CommentModeration renders h1 heading, Guest badge on anonymous comments, and selection checkboxes
    const modClient = {
      ...staffClient,
      comments: {
        adminList: async () => ([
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
        ]),
      },
      moderation: {
        held: async () => ({ items: [] }),
        bannedWords: async () => [],
        ipBans: async () => [],
      },
    } as unknown as ContentKitClient;
    await act(async () => {
      root.render(createElement(CommentModeration, { client: modClient, sections: ["comments"] }));
    });
    assert.equal(container.querySelector("h1")?.textContent?.trim(), "Comment moderation", "CommentModeration uses PageHeading h1");
    assert.equal(container.querySelector('[data-ckui="guest-badge"]')?.textContent?.trim(), "Guest", "anonymous comment shows Guest badge");
    assert.ok(container.querySelector('[data-ckui="comments-bulk-bar"] input[type="checkbox"]'), "All comments renders bulk selection checkbox bar");

    await act(async () => {
      root.unmount();
    });
  });
});
