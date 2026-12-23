import assert from "node:assert/strict";
import test from "node:test";
import { JSDOM } from "jsdom";
import { act, createElement } from "react";
import type { Root } from "react-dom/client";
import type { ContentKitClient } from "../src/client/client.ts";
import type { Content } from "../src/client/generated/wire.ts";

async function withJSDOM<T>(run: (dom: JSDOM, container: HTMLElement, root: Root) => Promise<T>): Promise<T> {
  const dom = new JSDOM('<!doctype html><html><body><div id="root"></div></body></html>', { url: "https://example.test/" });
    const PointerEventShim = class extends dom.window.MouseEvent {
      pointerType: string;
      pointerId: number;
      constructor(type: string, init: MouseEventInit & { pointerType?: string; pointerId?: number } = {}) {
        super(type, init);
        this.pointerType = init.pointerType ?? "mouse";
        this.pointerId = init.pointerId ?? 1;
      }
    };
    Object.defineProperty(dom.window, "PointerEvent", { value: PointerEventShim, configurable: true, writable: true });
    Object.defineProperty(dom.window, "requestAnimationFrame", { value: (cb: FrameRequestCallback) => setTimeout(() => cb(Date.now()), 0), configurable: true, writable: true });
    Object.defineProperty(dom.window, "cancelAnimationFrame", { value: (id: number) => clearTimeout(id), configurable: true, writable: true });
  const globals: Record<string, unknown> = {
    window: dom.window,
    document: dom.window.document,
    location: dom.window.location,
    history: dom.window.history,
    addEventListener: dom.window.addEventListener.bind(dom.window),
    removeEventListener: dom.window.removeEventListener.bind(dom.window),
    DOMParser: dom.window.DOMParser,
    HTMLElement: dom.window.HTMLElement,
    HTMLInputElement: dom.window.HTMLInputElement,
    HTMLTextAreaElement: dom.window.HTMLTextAreaElement,
    Node: dom.window.Node,
    SVGElement: dom.window.SVGElement,
    Element: dom.window.Element,
    Event: dom.window.Event,
    MouseEvent: dom.window.MouseEvent,
    KeyboardEvent: dom.window.KeyboardEvent,
    PointerEvent: PointerEventShim,
    ResizeObserver: class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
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
  const { createRoot } = await import("react-dom/client");
  const container = dom.window.document.getElementById("root")!;
  const root = createRoot(container);
  try {
    return await run(dom, container, root);
  } finally {
    try {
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
  }
}

function setInputValue(dom: JSDOM, input: HTMLInputElement | HTMLTextAreaElement, value: string) {
  const prev = input.value;
  const proto = input instanceof dom.window.HTMLTextAreaElement ? dom.window.HTMLTextAreaElement.prototype : dom.window.HTMLInputElement.prototype;
  const setter = Object.getOwnPropertyDescriptor(proto, "value")!.set!;
  setter.call(input, value);
  const tracker = (input as unknown as { _valueTracker?: { setValue: (v: string) => void } })._valueTracker;
  tracker?.setValue(prev);
  input.dispatchEvent(new dom.window.Event("input", { bubbles: true }));
  input.dispatchEvent(new dom.window.Event("change", { bubbles: true }));
}

test("EntityDirectory and EntityHeader pass displayLanguage separately from language", async () => {
  const listCalls: Array<Record<string, unknown>> = [];
  const getCalls: Array<{ id: string; opts?: unknown }> = [];
  const client = {
    subscribe: () => () => {},
    setReadScope: () => {},
    kinds: async () => ({ kinds: {}, entity_kinds: { tag: { named: true } }, languages: ["en", "ja"], tiers: [] }),
    entities: {
      list: async (q: Record<string, unknown>) => {
        listCalls.push(q);
        return [{ id: "e-1", code: "TAG1", kind: "tag", slug: "comedy", name: "コメディ", count: 42 }];
      },
      get: async (id: string, opts?: unknown) => {
        getCalls.push({ id, opts });
        return {
          id: "e-1",
          code: "TAG1",
          kind: "tag",
          slug: "comedy",
          name: "コメディ",
          name_language: "ja",
          text: [{ language: "ja", description: "コメディ作品" }],
          names: [{ language: "ja", name: "コメディ" }],
          attributes: {},
          children: [],
          count: 42,
          counts: [{ kind: "video", language: "", count: 42 }],
        };
      },
    },
  } as unknown as ContentKitClient;

  await withJSDOM(async (_dom, container, root) => {
    const { EntityDirectory } = await import(new URL("../dist/components/entities/directory.js", import.meta.url).href);
    const { EntityHeader } = await import(new URL("../dist/components/entities/header.js", import.meta.url).href);
    await act(async () => {
      root.render(
        createElement(
          "div",
          null,
          createElement(EntityDirectory, { kind: "tag", displayLanguage: "ja", client }),
          createElement(EntityHeader, { id: "e-1", displayLanguage: "ja", client }),
        ),
      );
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 30));
    });
    assert.equal(listCalls.length, 1);
    assert.equal(listCalls[0]!.display_language, "ja");
    assert.equal(listCalls[0]!.language, undefined);
    assert.equal(getCalls.length, 1);
    assert.deepEqual(getCalls[0], { id: "e-1", opts: { language: undefined, display_language: "ja" } });
    assert.ok(container.textContent?.includes("コメディ"));
    assert.ok(container.textContent?.includes("42"));
  });
});

test("Comments submits comment report and CommentModeration filters and resolves reports", async () => {
  const reportCalls: Array<{ id: string; input: unknown }> = [];
  const adminListCalls: Array<Record<string, unknown>> = [];
  const resolveCalls: Array<{ id: string; action: string }> = [];

  const client = {
    subscribe: () => () => {},
    setReadScope: () => {},
    comments: {
      standing: async () => ({
        user_id: "user-me",
        comments: "open",
        can_comment: true,
        anonymous: false,
        moderate: false,
        ban_scopes: [],
        max_length: 2000,
      }),
      list: async () => [
        {
          id: "c-1",
          user_id: "user-other",
          author: { id: "user-other", username: "other" },
          body: "Offensive spam comment",
          created_at: "2026-12-16T00:00:00Z",
          likes: 0,
          dislikes: 0,
          replies_count: 0,
          pinned: false,
          deleted: false,
        },
      ],
      report: async (id: string, input: unknown) => {
        reportCalls.push({ id, input });
        return {
          id: "rep-1",
          comment_id: id,
          reason: "spam",
          status: "open",
          created_at: "2026-12-16T00:01:00Z",
          ref: { content_kind: "video", content_id: "v-1" },
          comment_body: "Offensive spam comment",
          comment_status: "active",
        };
      },
      adminList: async (q: Record<string, unknown>) => {
        adminListCalls.push(q);
        return [
          {
            id: "c-1",
            ref: { content_kind: "video", content_id: "v-1" },
            author_id: "user-other",
            author: { id: "user-other", username: "other" },
            body: "Offensive spam comment",
            status: "active",
            created_at: "2026-12-16T00:00:00Z",
          },
        ];
      },
    },
    moderation: {
      commentReports: async () => ({
        items: [
          {
            id: "rep-1",
            comment_id: "c-1",
            reason: "spam",
            details: "Repeated promo links",
            status: "open",
            created_at: "2026-12-16T00:01:00Z",
            reporter: { id: "user-me", username: "me" },
            ref: { content_kind: "video", content_id: "v-1" },
            comment_body: "Offensive spam comment",
            comment_author: { id: "user-other", username: "other" },
            comment_status: "active",
          },
        ],
        has_more: false,
      }),
      resolveCommentReport: async (id: string, commentId: string, action: string) => {
        resolveCalls.push({ id, action: `${commentId}:${action}` });
        return { id, status: "actioned", resolution_action: action };
      },
      held: async () => ({ items: [], has_more: false }),
      bannedWords: async () => [],
      ipBans: async () => [],
    },
    bans: {
      list: async () => ({ bans: [], has_more: false }),
    },
    contents: {
      get: async () => ({ id: "v-1", title: "Episode 1" }),
      manage: async () => [{ id: "v-1", title: "Episode 1" }],
    },
  } as unknown as ContentKitClient;

  await withJSDOM(async (dom, container, root) => {
    const { Comments } = await import(new URL("../dist/components/social/comments.js", import.meta.url).href);
    const { CommentModeration } = await import(new URL("../dist/components/social/moderation.js", import.meta.url).href);
    await act(async () => {
      root.render(createElement(Comments, { item: { type: "video", id: "v-1" }, client }));
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 40));
    });
    const moreBtn = [...container.querySelectorAll("button")].find((b) => b.getAttribute("aria-label") === "Comment actions");
    assert.ok(moreBtn, "comment menu trigger rendered");
    await act(async () => {
      moreBtn.dispatchEvent(new (globalThis.PointerEvent as typeof PointerEvent)("pointerdown", { bubbles: true, cancelable: true, button: 0, pointerType: "mouse" }));
      moreBtn.dispatchEvent(new dom.window.MouseEvent("mousedown", { bubbles: true, cancelable: true, button: 0 }));
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 80));
    });
    const reportItem = [...dom.window.document.querySelectorAll('[role="menuitem"]')].find((el) => el.textContent?.trim() === "Report");
    assert.ok(reportItem, `Report menu item rendered; aria-expanded=${moreBtn.getAttribute("aria-expanded")} body=${dom.window.document.body.innerHTML}`);
    await act(async () => {
      (reportItem as HTMLElement).click();
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 80));
    });
    const dialog = dom.window.document.querySelector('[data-ckui="comment-report-dialog"]');
    assert.ok(dialog, "report dialog opened");
    const textarea = dialog.querySelector("textarea")!;
    await act(async () => {
      setInputValue(dom, textarea, "Spam links");
    });
    const submitBtn = [...dialog.querySelectorAll("button")].find((b) => b.getAttribute("type") === "submit")!;
    await act(async () => {
      submitBtn.click();
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 30));
    });
    assert.deepEqual(reportCalls, [{ id: "c-1", input: { reason: "spam", details: "Spam links" } }]);

    // Now render CommentModeration directly on the comments section and filter by query + target.
    await act(async () => {
      root.render(createElement(CommentModeration, { client, sections: ["comments", "reports"] }));
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 40));
    });
    const searchInput = container.querySelector('input[type="search"]') as HTMLInputElement;
    assert.ok(searchInput, "search filter input rendered in admin comment list");
    const form = searchInput.closest("form")!;
    const targetInput = [...form.querySelectorAll("input")].find((el) => el !== searchInput) as HTMLInputElement;
    assert.ok(targetInput, "target content ID filter input rendered");
    await act(async () => {
      setInputValue(dom, searchInput, "spam");
      setInputValue(dom, targetInput, "v-1");
    });
    await act(async () => {
      form.dispatchEvent(new dom.window.Event("submit", { bubbles: true, cancelable: true }));
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 40));
    });
    const lastQuery = adminListCalls.at(-1);
    assert.equal(lastQuery?.q, "spam");
    assert.equal(lastQuery?.contentId, "v-1");

    // Switch to Reports tab and resolve the open report by deleting the comment.
    const reportsTab = [...container.querySelectorAll('[role="tab"]')].find((el) => el.textContent?.trim() === "Reports") as HTMLElement;
    assert.ok(reportsTab, "Reports tab rendered");
    await act(async () => {
      reportsTab.click();
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 40));
    });
    assert.ok(container.textContent?.includes("Repeated promo links"), "report details displayed");
    const deleteCommentBtn = [...container.querySelectorAll<HTMLButtonElement>('[data-ckui="comment-report-item"] button')].find((b) => b.textContent?.trim() === "Delete")!;
    assert.ok(deleteCommentBtn, "Delete comment action rendered on report card");
    await act(async () => {
      deleteCommentBtn.click();
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 30));
    });
    assert.deepEqual(resolveCalls, [{ id: "rep-1", action: "c-1:delete" }]);
  });
});

test("ContentEditor cancels scheduled posts, persists publishAt edits on Save, and schedules on Create", async () => {
  const { ContentEditor } = await import(new URL("../dist/components/admin/content-manager.js", import.meta.url).href);
  const publishCalls: Array<{ id: string; at?: string }> = [];
  const unpublishCalls: string[] = [];
  const createCalls: unknown[] = [];

  const future1 = "2030-05-01T12:00:00.000Z";
  const future2Local = "2030-06-15T14:30";
  const future2Iso = new Date(future2Local).toISOString();

  let current: Content = {
    id: "post-1",
    code: "POST01",
    kind: "post",
    state: "published",
    live: false,
    publish_at: future1,
    title: "Scheduled Post",
    language: "en",
    comments: "open",
    access: { level: "public" },
    revision: 1,
    created_at: "2026-12-16T00:00:00Z",
    updated_at: "2026-12-16T00:00:00Z",
    versions: [
      {
        id: "ver-1",
        code: "VER01",
        position: 0,
        state: "published",
        live: false,
        languages: ["en"],
        traits: [],
        revision: 1,
        segments: [],
        text: { en: { title: "Scheduled Post", description: "", body: "<p>Hello</p>" } },
      },
    ],
  } as unknown as Content;

  const client = {
    subscribe: () => () => {},
    setReadScope: () => {},
    kinds: async () => ({
      kinds: {
        post: { presentation: "post", versions: { languages: "one", hidden: true }, access_levels: ["public"], comment_modes: ["open"] },
      },
      entity_kinds: {},
      languages: ["en"],
      tiers: [],
    }),
    contents: {
      get: async () => current,
      create: async (input: unknown) => {
        createCalls.push(input);
        return {
          ...current,
          id: "post-new",
          code: "POSTNEW",
          state: "draft",
          publish_at: undefined,
        };
      },
      updateVersion: async () => current.versions[0],
      publish: async (id: string, at?: string) => {
        publishCalls.push({ id, at });
        current = { ...current, id, state: "published", live: false, publish_at: at };
        return current;
      },
      unpublish: async (id: string) => {
        unpublishCalls.push(id);
        current = { ...current, state: "draft", live: false, publish_at: undefined };
        return current;
      },
    },
    media: {
      read: async () => ({ files: [], uploads: [] }),
    },
  } as unknown as ContentKitClient;

  await withJSDOM(async (dom, container, root) => {
    let leaveGuard: (() => Promise<boolean>) | undefined;
    await act(async () => {
      root.render(
        createElement(ContentEditor, {
          id: "post-1",
          kind: "post",
          languages: ["en"],
          client,
          onLeaveGuard: (g: (() => Promise<boolean>) | undefined) => {
            leaveGuard = g;
          },
        }),
      );
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 50));
    });

    const cancelBtn = [...container.querySelectorAll("button")].find((b) => b.textContent?.trim() === "Cancel schedule");
    assert.ok(cancelBtn, "Cancel schedule button renders for scheduled posts");
    assert.ok(container.textContent?.includes("Goes live"), "Header status strip shows scheduled time");

    // Changing publishAt marks the form dirty and Save persists the updated schedule.
    const dateInput = container.querySelector('input[type="datetime-local"]') as HTMLInputElement;
    assert.ok(dateInput, "publishAt input renders for scheduled hidden-version post");
    await act(async () => {
      setInputValue(dom, dateInput, future2Local);
    });
    assert.ok(leaveGuard, "leave guard registered");

    const saveBtn = [...container.querySelectorAll('button[type="submit"]')][0] as HTMLButtonElement;
    assert.ok(saveBtn, "Save submit button rendered");
    assert.equal(dateInput.value, future2Local, "date input value updated");
    await act(async () => {
      saveBtn.click();
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 40));
    });
    assert.equal(container.querySelector('[role="alert"]')?.textContent ?? "", "");
    assert.deepEqual(publishCalls, [{ id: "post-1", at: future2Iso }], `text=${container.textContent}`);

    // Clicking Cancel schedule calls unpublish and clears publishAt.
    await act(async () => {
      cancelBtn.click();
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 40));
    });
    assert.deepEqual(unpublishCalls, ["post-1"]);
    assert.equal(dateInput.value, "");

    // Create form with a future publishAt creates the item and schedules it.
    let createdItem: Content | null = null;
    await act(async () => {
      root.render(
        createElement(ContentEditor, {
          id: null,
          kind: "post",
          languages: ["en"],
          client,
          onCreated: (c: Content) => {
            createdItem = c;
          },
        }),
      );
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 40));
    });
    const newTitle = container.querySelector('input[required]') as HTMLInputElement;
    const newDate = container.querySelector('input[type="datetime-local"]') as HTMLInputElement;
    await act(async () => {
      setInputValue(dom, newTitle, "Future Post");
      setInputValue(dom, newDate, future2Local);
    });
    const createBtn = [...container.querySelectorAll('button[type="submit"]')][0] as HTMLButtonElement;
    assert.ok(createBtn, "Create submit button rendered");
    await act(async () => {
      createBtn.click();
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 40));
    });
    assert.equal(createCalls.length, 1);
    assert.deepEqual(publishCalls.at(-1), { id: "post-new", at: future2Iso });
    assert.equal((createdItem as Content | null)?.publish_at, future2Iso);
  });
});

test("PostList shows error alert with Retry on initial load failure and load-more failure", async () => {
  const { PostList } = await import(new URL("../dist/components/content/post-list.js", import.meta.url).href);
  const { ContentKitError } = await import(new URL("../dist/client/errors.js", import.meta.url).href);

  let initialAttempts = 0;
  let moreAttempts = 0;
  const page1Card = {
    id: "p-1",
    code: "P1",
    kind: "post",
    title: "First Post",
    path: "/blog/p1",
    language: "en",
    published_at: "2026-12-10T00:00:00Z",
    access: { level: "public", allowed: true },
  };
  const page2Card = {
    id: "p-2",
    code: "P2",
    kind: "post",
    title: "Second Post",
    path: "/blog/p2",
    language: "en",
    published_at: "2026-12-09T00:00:00Z",
    access: { level: "public", allowed: true },
  };

  const client = {
    subscribe: () => () => {},
    setReadScope: () => {},
    presets: async () => [],
    discovery: {
      list: async (q: { cursor?: string }) => {
        if (!q.cursor) {
          initialAttempts++;
          if (initialAttempts === 1) throw new ContentKitError("network", "offline");
          return { contents: [page1Card], next_cursor: "cur-2" };
        }
        moreAttempts++;
        if (moreAttempts === 1) throw new ContentKitError("server_unavailable", "upstream timeout");
        return { contents: [page2Card], next_cursor: null };
      },
    },
  } as unknown as ContentKitClient;

  await withJSDOM(async (_dom, container, root) => {
    await act(async () => {
      root.render(createElement(PostList, { kind: "post", sidebarSize: 0, client }));
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 40));
    });

    // Initial load failure renders role="alert" with Retry, not the empty state.
    const initialAlert = container.querySelector('[data-ckui="post-list-error"][role="alert"]');
    assert.ok(initialAlert, "initial load failure renders alert");
    assert.ok(!container.textContent?.includes("Nothing here yet"), "does not show empty state on error");
    const retryInitial = initialAlert.querySelector("button") as HTMLButtonElement;
    assert.ok(retryInitial, "Retry button rendered on initial failure");

    // Clicking Retry loads page 1 and shows Load more.
    await act(async () => {
      retryInitial.click();
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 40));
    });
    assert.ok(container.textContent?.includes("First Post"), "page 1 rendered after retry");
    const loadMoreBtn = [...container.querySelectorAll("button")].find((b) => b.textContent?.trim() === "Load more") as HTMLButtonElement;
    assert.ok(loadMoreBtn, "Load more button rendered");

    // First Load more fails: existing items stay visible and inline alert + Retry appear.
    await act(async () => {
      loadMoreBtn.click();
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 40));
    });
    assert.ok(container.textContent?.includes("First Post"), "existing items preserved on load-more error");
    const moreAlert = container.querySelector('[data-ckui="post-list-more-error"][role="alert"]');
    assert.ok(moreAlert, "load-more error renders inline alert");
    const retryMore = moreAlert.querySelector("button") as HTMLButtonElement;
    assert.ok(retryMore, "Retry button rendered on load-more failure");

    // Clicking Retry on load-more appends page 2 and clears the alert.
    await act(async () => {
      retryMore.click();
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 40));
    });
    assert.ok(container.textContent?.includes("Second Post"), "page 2 appended after retry");
    assert.equal(container.querySelector('[data-ckui="post-list-more-error"]'), null, "load-more alert cleared after retry");
  });
});

test("Comments hides row-level Reply button when closed, banned, or cannot comment", async () => {
  const { Comments } = await import(new URL("../dist/components/social/comments.js", import.meta.url).href);

  const sampleComment = {
    id: "c-1",
    user_id: "user-other",
    author: { id: "user-other", username: "other" },
    body: "Existing comment",
    created_at: "2026-12-16T00:00:00Z",
    likes: 0,
    dislikes: 0,
    reply_count: 1,
    pinned: false,
    deleted: false,
  };
  const sampleReply = {
    id: "r-1",
    user_id: "user-other-2",
    author: { id: "user-other-2", username: "other2" },
    body: "Existing reply",
    created_at: "2026-12-16T00:05:00Z",
    likes: 0,
    dislikes: 0,
    reply_count: 0,
    pinned: false,
    deleted: false,
  };

  const makeClient = (standing: Record<string, unknown>) =>
    ({
      subscribe: () => () => {},
      setReadScope: () => {},
      comments: {
        standing: async () => standing,
        list: async () => [sampleComment],
        replies: async () => [sampleReply],
      },
    }) as unknown as ContentKitClient;

  const replyButtons = (container: HTMLElement) =>
    [...container.querySelectorAll("button")].filter((b) => b.textContent?.trim() === "Reply");

  await withJSDOM(async (_dom, container, root) => {
    // 1. Closed comment section: no Reply button on top-level or replies.
    await act(async () => {
      root.render(
        createElement(Comments, {
          key: "closed",
          item: { type: "video", id: "v-closed" },
          client: makeClient({
            user_id: "user-me",
            comments: "closed",
            can_comment: false,
            anonymous: false,
            moderate: false,
            ban_scopes: [],
            max_length: 2000,
          }),
        }),
      );
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 40));
    });
    assert.equal(replyButtons(container).length, 0, "no Reply button when comments are closed");

    // Expand replies and verify reply row also has no Reply button.
    const showReplies = [...container.querySelectorAll("button")].find((b) => b.textContent?.includes("reply")) as HTMLButtonElement;
    assert.ok(showReplies, "Show replies button rendered");
    await act(async () => {
      showReplies.click();
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 40));
    });
    assert.ok(container.textContent?.includes("Existing reply"), "reply loaded");
    assert.equal(replyButtons(container).length, 0, "no Reply button on reply rows when closed");

    // 2. Banned user on an open thread: no Reply button.
    await act(async () => {
      root.render(
        createElement(Comments, {
          key: "banned",
          item: { type: "video", id: "v-banned" },
          client: makeClient({
            user_id: "user-me",
            comments: "open",
            can_comment: false,
            anonymous: false,
            moderate: false,
            ban_scopes: [],
            max_length: 2000,
            ban: { scope: "global", reason: "spam" },
          }),
        }),
      );
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 40));
    });
    assert.equal(replyButtons(container).length, 0, "no Reply button for banned commenter");

    // 3. Open thread where viewer can comment: Reply button is shown.
    await act(async () => {
      root.render(
        createElement(Comments, {
          key: "open",
          item: { type: "video", id: "v-open" },
          client: makeClient({
            user_id: "user-me",
            comments: "open",
            can_comment: true,
            anonymous: false,
            moderate: false,
            ban_scopes: [],
            max_length: 2000,
          }),
        }),
      );
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 40));
    });
    assert.equal(replyButtons(container).length, 1, "Reply button renders when viewer can comment");
  });
});

test("VersionDownloadButton surfaces archive HEAD failures and expired tickets", async () => {
  const { VersionDownloadButton } = await import(new URL("../dist/components/content/download-button.js", import.meta.url).href);

  const originalFetch = globalThis.fetch;
  const headRequests: Array<{ url: string; method?: string }> = [];
  let headStatus = 404;

  Object.defineProperty(globalThis, "fetch", {
    configurable: true,
    writable: true,
    value: async (input: RequestInfo | URL, init?: RequestInit) => {
      headRequests.push({ url: String(input), method: init?.method });
      return new Response(null, { status: headStatus });
    },
  });

  try {
    let expiresAt = new Date(Date.now() + 60_000).toISOString();
    const client = {
      subscribe: () => () => {},
      setReadScope: () => {},
      now: () => Date.now(),
      versions: {
        download: async () => ({
          url: "https://example.test/api/v1/versions/ver-1/archive?ticket=tok",
          name: "chapter-1.zip",
          type: "application/zip",
          expires_at: expiresAt,
        }),
      },
    } as unknown as ContentKitClient;

    await withJSDOM(async (_dom, container, root) => {
      const downloads: unknown[] = [];
      const errors: unknown[] = [];
      await act(async () => {
        root.render(
          createElement(VersionDownloadButton, {
            version: "ver-1",
            client,
            onDownload: (d: unknown) => downloads.push(d),
            onError: (e: unknown) => errors.push(e),
          }),
        );
      });

      const button = container.querySelector("button") as HTMLButtonElement;
      assert.ok(button, "download button rendered");

      // 1. 404 from archive HEAD surfaces alert and reports error without calling onDownload.
      headStatus = 404;
      await act(async () => {
        button.click();
      });
      await act(async () => {
        await new Promise((r) => setTimeout(r, 40));
      });
      assert.equal(headRequests.length, 1);
      assert.equal(headRequests[0]!.method, "HEAD");
      assert.equal(downloads.length, 0, "onDownload not called on 404");
      assert.equal(errors.length, 1, "onError called on 404");
      const alert = container.querySelector('[role="alert"]');
      assert.ok(alert?.textContent?.includes("couldn't start"), `error alert shown: ${alert?.textContent}`);

      // 2. Expired ticket fails immediately without firing HEAD.
      expiresAt = new Date(Date.now() - 10_000).toISOString();
      await act(async () => {
        button.click();
      });
      await act(async () => {
        await new Promise((r) => setTimeout(r, 40));
      });
      assert.equal(headRequests.length, 1, "expired ticket rejected before HEAD fetch");
      assert.equal(errors.length, 2, "onError called on expired ticket");
      assert.ok(container.querySelector('[role="alert"]')?.textContent?.includes("couldn't start"));

      // 3. Valid ticket + 200 OK succeeds and calls onDownload.
      expiresAt = new Date(Date.now() + 60_000).toISOString();
      headStatus = 200;
      await act(async () => {
        button.click();
      });
      await act(async () => {
        await new Promise((r) => setTimeout(r, 40));
      });
      assert.equal(headRequests.length, 2);
      assert.equal(downloads.length, 1, "onDownload called when HEAD succeeds");
      assert.equal(container.querySelector('[role="alert"]'), null, "alert cleared on successful download");
    });
  } finally {
    Object.defineProperty(globalThis, "fetch", { configurable: true, writable: true, value: originalFetch });
  }
});

test("ContentAdmin enables reports tab, CommentModeration translates spoilers and expands long held comments", async () => {
  const { ContentAdmin } = await import(new URL("../dist/components/admin/content-admin.js", import.meta.url).href);
  const { CommentModeration } = await import(new URL("../dist/components/social/moderation.js", import.meta.url).href);
  const longBody = Array.from({ length: 8 }, (_, i) => `Paragraph ${i + 1}: long moderation text line to ensure line clamping triggers cleanly.`).join("\n\n");
  const client = {
    subscribe: () => () => {},
    setReadScope: () => {},
    kinds: async () => ({
      languages: ["en"],
      tiers: [],
      kinds: { blog: { route: "posts", presentation: "article", title_policy: "localized", access_levels: ["public"], access_scope: "content", comment_modes: ["open"], versions: { hidden: true, max: 1, languages: "single" }, entities: [] } },
      entity_kinds: {},
    }),
    comments: {
      adminList: async () => [],
    },
    moderation: {
      commentReports: async () => ({
        items: [
          {
            id: "rep-1",
            comment_id: "cmt-1",
            reason: "spoilers",
            details: "Spoils the twist",
            status: "open",
            reporter_id: "u-rep",
            created_at: new Date().toISOString(),
            ref: { content_kind: "video", content_id: "vid-1" },
            comment_body: "Ending spoiler text",
            comment_author_id: "u-bad",
            comment_deleted: false,
            comment_moderation: "approved",
          },
        ],
        has_more: false,
      }),
      held: async () => ({
        items: [
          {
            kind: "comment",
            revision: 1,
            id: "held-1",
            ref: { content_kind: "blog", content_id: "post-1" },
            author_id: "u-7",
            body: longBody,
            reason: "flagged_policy",
            held_at: new Date().toISOString(),
            created_at: new Date().toISOString(),
          },
        ],
        has_more: false,
      }),
      bannedWords: async () => [],
      ipBans: async () => [],
    },
    bans: { list: async () => [] },
    contents: { get: async () => ({ id: "post-1", title: "Demo" }), manage: async () => [] },
  } as unknown as ContentKitClient;

  await withJSDOM(async (_dom, container, root) => {
    const navReports = { pathname: "/admin/moderation/reports", search: "", navigate: () => {} };
    await act(async () => {
      root.render(createElement(ContentAdmin, { client, basePath: "/admin", navigation: navReports }));
    });
    await act(async () => { await new Promise((r) => setTimeout(r, 40)); });
    assert.equal(container.textContent?.includes("not available"), false, "ContentAdmin renders reports view instead of unavailable");
    assert.ok(container.textContent?.includes("Unmarked spoilers"), "spoilers report reason is translated");

    const navQueue = { pathname: "/mod/queue", search: "", navigate: () => {} };
    await act(async () => {
      root.render(createElement(CommentModeration, { client, basePath: "/mod", navigation: navQueue }));
    });
    await act(async () => { await new Promise((r) => setTimeout(r, 40)); });
    const expandBtn = container.querySelector('[data-ckui="moderation-expand-body"]') as HTMLButtonElement | null;
    assert.ok(expandBtn, "long held comment offers expand toggle");
    assert.equal(expandBtn?.getAttribute("aria-expanded"), "false");
    await act(async () => { expandBtn!.click(); });
    assert.equal(expandBtn?.getAttribute("aria-expanded"), "true");
  });
});

test("UserCommentStanding closes ban dialog on user switch without duplicate keys", async () => {
  const { UserCommentStanding } = await import(new URL("../dist/components/admin/user-comment-standing.js", import.meta.url).href);
  const client = {
    subscribe: () => () => {},
    setReadScope: () => {},
    comments: { adminList: async () => [] },
    bans: { list: async () => [], get: async () => null },
  } as unknown as ContentKitClient;

  await withJSDOM(async (dom, container, root) => {
    await act(async () => {
      root.render(createElement(UserCommentStanding, { client, user: "user-alice", name: "Alice" }));
    });
    await act(async () => { await new Promise((r) => setTimeout(r, 40)); });
    const banBtn = Array.from(container.querySelectorAll("button")).find((b) => b.textContent?.includes("Ban from commenting"));
    assert.ok(banBtn, "ban button rendered for Alice");
    await act(async () => { banBtn!.click(); });
    assert.ok(dom.window.document.querySelector('[data-ckui="comment-ban-dialog"]'), "ban dialog opens for Alice");

    await act(async () => {
      root.render(createElement(UserCommentStanding, { client, user: "user-bob", name: "Bob" }));
    });
    await act(async () => { await new Promise((r) => setTimeout(r, 40)); });
    assert.equal(dom.window.document.querySelector('[data-ckui="comment-ban-dialog"]'), null, "ban dialog closes when switching users");
    assert.equal(container.querySelectorAll('[data-ckui="standing-ban"]').length, 1, "no duplicate standing-ban sections");
  });
});

test("MediaItemPanel excludes source/poster from top-level subtitles and MediaFolderEditor shows retry alert on read error", async () => {
  const { MediaItemPanel } = await import(new URL("../dist/components/admin/media-item-panel.js", import.meta.url).href);
  const { MediaFolderEditor } = await import(new URL("../dist/components/media-folder-editor.js", import.meta.url).href);
  const { ContentKitError } = await import(new URL("../dist/client/errors.js", import.meta.url).href);
  const client = {
    subscribe: () => () => {},
    setReadScope: () => {},
    now: () => Date.now(),
    media: {
      presets: async () => [],
      read: async (ref: { kind: string; id: string }) => {
        if (ref.kind === "comic") throw new ContentKitError("internal_error", "HTTP 500", { status: 500 });
        return {
          access: "editor",
          expires: Math.floor(Date.now() / 1000) + 3600,
          total: 3,
          offset: 0,
          limit: 50,
          uploads: [
            { path: "source", types: ["video/mp4"], max_bytes: 500_000_000 },
            { path: "poster", types: ["image/jpeg"], max_bytes: 10_000_000, frames: "source" },
            { path: "{name}", types: ["text/vtt", "application/x-subrip"], max_bytes: 2_000_000 },
          ],
          files: [
            { path: "source.mp4", type: "video/mp4", size: 42_000_000, upload: true, dur: 120 },
            { path: "poster.jpg", type: "image/jpeg", size: 280_000, upload: true },
            { path: "en.srt", type: "text/vtt", size: 4_200, upload: true, meta: { language: "en", label: "English" } },
          ],
        };
      },
    },
  } as unknown as ContentKitClient;

  await withJSDOM(async (_dom, container, root) => {
    await act(async () => {
      root.render(createElement(MediaItemPanel, { client, item: { kind: "video", id: "01940000-0000-7000-8000-000000000501" } }));
    });
    await act(async () => { await new Promise((r) => setTimeout(r, 40)); });
    const subs = container.querySelector('[data-ckui="media-subtitles"]');
    assert.ok(subs, "subtitles section rendered");
    const items = Array.from(subs!.querySelectorAll('[data-ckui="subtitle"]')).map((el) => el.textContent ?? "");
    assert.equal(items.length, 1, "only the real subtitle file is listed");
    assert.equal(items.some((text) => text.includes("source.mp4") || text.includes("poster.jpg")), false, "source.mp4 and poster.jpg excluded from subtitles");

    await act(async () => {
      root.render(createElement(MediaFolderEditor, { client, item: { kind: "comic", id: "01940000-0000-7000-8000-000000000901" } }));
    });
    await act(async () => { await new Promise((r) => setTimeout(r, 40)); });
    const loadErr = container.querySelector('[data-ckui="folder-load-error"]');
    assert.ok(loadErr, "MediaFolderEditor renders error alert on failed read");
    assert.ok(loadErr!.querySelector("button"), "MediaFolderEditor offers retry button");
  });
});

test("ContentDetailsEditor preserves attributes when /kinds fails, ReactionButtons shows retry on error, and Spanish deleted author is localized", async () => {
  const { ContentDetailsEditor } = await import(new URL("../dist/components/content/editors.js", import.meta.url).href);
  const { ReactionButtons } = await import(new URL("../dist/components/social/engagement.js", import.meta.url).href);
  const { Comments } = await import(new URL("../dist/components/social/comments.js", import.meta.url).href);
  const { VideoPoster } = await import(new URL("../dist/components/video-poster.js", import.meta.url).href);
  const { ContentKitUiProvider } = await import(new URL("../dist/provider.js", import.meta.url).href);
  const { es } = await import(new URL("../dist/locales/es.js", import.meta.url).href);
  const { ContentKitError } = await import(new URL("../dist/client/errors.js", import.meta.url).href);

  const patches: Record<string, unknown>[] = [];
  const client = {
    subscribe: () => () => {},
    setReadScope: () => {},
    kinds: async () => { throw new ContentKitError("unavailable", "down", { status: 503 }); },
    contents: {
      update: async (_id: string, patch: Record<string, unknown>) => {
        patches.push(patch);
        return { id: "c-1", comments: patch.comments, attributes: { rating: "mature" }, revision: 2 };
      },
    },
    reactions: {
      get: async () => { throw new ContentKitError("unavailable", "down", { status: 503 }); },
    },
    comments: {
      standing: async () => ({ can_comment: true, comments: "open", count: 1, locked: false, anonymous: false, max_length: 2000, user_id: "v-1", moderate: false, ban_scopes: [] }),
      list: async () => [{ id: "cm-1", body: "Hola", deleted: false, likes: 1, dislikes: 0, mine: 0, reply_count: 0, author: { id: "u-del", deleted: true }, created_at: new Date().toISOString() }],
    },
  } as unknown as ContentKitClient;

  await withJSDOM(async (dom, container, root) => {
    const content = {
      id: "c-1", kind: "blog", code: "c-1", path: "/posts/c-1", language: "en", title: "Demo",
      decision: { allowed: true }, state: "published", comments: "open", live: true,
      access: { level: "public" }, restrictions: [], attributes: { rating: "mature" },
      creators: [], entities: [], versions: [], editor: true, revision: 1,
    } as unknown as Content;

    await act(async () => {
      root.render(createElement(ContentDetailsEditor, { client, content }));
    });
    await act(async () => { await new Promise((r) => setTimeout(r, 40)); });
    const submitBtn = Array.from(container.querySelectorAll("button")).find((b) => b.type === "submit");
    assert.ok(submitBtn, "Save button present");
    await act(async () => { submitBtn!.click(); });
    await act(async () => { await new Promise((r) => setTimeout(r, 40)); });
    assert.equal(patches.length, 1);
    assert.equal("attributes" in patches[0]!, false, "attributes omitted when /kinds unavailable");

    await act(async () => {
      root.render(createElement(ContentKitUiProvider, null, createElement(ReactionButtons, { client, item: { type: "contents", kind: "blog", id: "c-1" } })));
    });
    await act(async () => { await new Promise((r) => setTimeout(r, 40)); });
    const reactErr = container.querySelector('[data-ckui="reaction-buttons"][data-state="error"]');
    assert.ok(reactErr, "ReactionButtons renders error state instead of null on read failure");
    assert.ok(reactErr!.querySelector("button"), "ReactionButtons error state offers retry button");

    await act(async () => {
      root.render(
        createElement(
          ContentKitUiProvider,
          { language: "es", messages: es },
          createElement(Comments, { client, item: { type: "contents", kind: "blog", id: "c-1" } }),
        ),
      );
    });
    await act(async () => { await new Promise((r) => setTimeout(r, 40)); });
    assert.equal(container.textContent?.includes("<Deleted>"), false, "no hard-coded English <Deleted> in Spanish UI");
    assert.ok(container.textContent?.includes("Cuenta eliminada"), "Spanish deleted author label rendered");

    await act(async () => {
      root.render(createElement(ContentKitUiProvider, null, createElement(VideoPoster, { poster: "https://example.test/broken.jpg", alt: "Broken" })));
    });
    const posterImg = container.querySelector("img");
    assert.ok(posterImg, "direct poster img initially rendered");
    await act(async () => { posterImg!.dispatchEvent(new dom.window.Event("error")); });
    assert.equal(container.querySelector("img"), null, "broken direct poster img replaced by fallback");
  });
});

test("Batch 2: external links, pagination reset, cross-kind sorts, rail errors, scoped pagination, own default avatar, untyped .srt, and merged entity saves", async () => {
  const { ContentKitUiProvider, ContentCard, ContentGrid, ContentListing, ContentRail, ScopedEntities } = await import(new URL("../dist/index.js", import.meta.url).href);
  const { ContentKitProvider, useAvatar, useEntity } = await import(new URL("../dist/react.js", import.meta.url).href);
  const { createContentKitClient } = await import(new URL("../dist/client.js", import.meta.url).href);

  const patchedIds: string[] = [];
  const presignedTypes: string[] = [];
  const entityCursors: (string | null)[] = [];
  let failRail503 = true;

  const sampleCard = (id: string, title: string) => ({
    id,
    kind: "blog",
    code: id,
    path: `/posts/${id}`,
    title,
    language: "en",
    cover: [],
    version: { id: `${id}-v`, code: "v1", languages: ["en"], traits: [] },
    entities: {},
    counts: { views: 1, likes: 0, dislikes: 0, favorites: 0, comments: 0 },
    access: { allowed: true, level: "public" },
    attributes: {},
  });

  const makeClient = () =>
    createContentKitClient({
      baseUrl: "https://example.test",
      fetch: async (input: RequestInfo | URL, init?: RequestInit) => {
        const u = new URL(typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url, "https://example.test");
        const p = u.pathname.replace(/^\/v1/, "");
        const m = (init?.method ?? "GET").toUpperCase();
        const j = (d: unknown, status = 200) => new Response(JSON.stringify(d), { status, headers: { "Content-Type": "application/json" } });
        if (p === "/kinds") {
          return j({
            languages: ["en"],
            tiers: [],
            avatars: {
              kind: "avatar", name: "avatar", from: "avatar", base: "", root: "", to: "", widths: [128],
              default_image: { from: "avatar", preset: "avatar", renditions: [{ url: "https://example.test/default-avatar.png", w: 128, h: 128 }] },
            },
            kinds: { blog: { route: "posts", presentation: "article", title_policy: "localized", access_levels: ["public"], access_scope: "content", comment_modes: ["open"], versions: { hidden: true, max: 1, languages: "single" }, attributes: {}, entities: ["tag"] } },
            entity_kinds: { series: { route: "series" }, character: { route: "characters", scoped_by: "series" }, tag: { route: "tags" } },
          });
        }
        if (p === "/media/presets") return j([]);
        if (p === "/contents") {
          if (u.searchParams.get("kind") === "comic" && failRail503) return j({ code: "service_unavailable", error: "Temporary outage" }, 503);
          if (u.searchParams.get("kind") === "comic") return j({ contents: [], summary: { total: 0 } });
          if (u.searchParams.get("sort") === "popular" && !u.searchParams.get("kind")) return j({ code: "invalid_request", error: "popular needs kind" }, 400);
          const page = Number(u.searchParams.get("page") ?? "1");
          const grp = u.search.includes("comedy") ? "Comedy" : "Action";
          return j({ contents: [sampleCard(`${grp}-${page}`, `${grp} Page ${page}`)], summary: { total: 2 } });
        }
        if (p === "/entities") {
          const cursor = u.searchParams.get("cursor");
          entityCursors.push(cursor);
          if (cursor === "p2") return j({ entities: [{ id: "ch-3", kind: "character", slug: "ch-3", internal: false, state: "active", name: "Char 3", count: 1, attributes: {} }], total: 3 });
          return j({
            entities: [
              { id: "ch-1", kind: "character", slug: "ch-1", internal: false, state: "active", name: "Char 1", count: 3, attributes: {} },
              { id: "ch-2", kind: "character", slug: "ch-2", internal: false, state: "active", name: "Char 2", count: 2, attributes: {} },
            ],
            next_cursor: "p2",
            total: 3,
          });
        }
        if (m === "GET" && p === "/manage/entities/old-id") {
          return j({ id: "survivor-id", kind: "tag", slug: "sci-fi", internal: false, state: "active", attributes: {}, revision: 2, name: "Sci-Fi", names: [], text: [] });
        }
        if (m === "PATCH" && p.startsWith("/entities/")) {
          patchedIds.push(p.slice("/entities/".length));
          return j({ id: "survivor-id", kind: "tag", slug: "sci-fi-2", internal: false, state: "active", attributes: {}, revision: 3 });
        }
        if (m === "GET" && p.startsWith("/media/avatar/")) {
          return j({ access: "public", expires: 9999999999, total: 0, offset: 0, limit: 50, public: [], files: [] });
        }
        if (m === "POST" && p.endsWith("/presign")) {
          const body = JSON.parse(String(init?.body ?? "{}"));
          presignedTypes.push(body.type);
          return j({ path: body.path, blob: "b-1", exists: true });
        }
        return j({ code: "not_found", error: `unmocked ${m} ${p}` }, 404);
      },
    });

  await withJSDOM(async (_dom, container, root) => {
    const client = makeClient();
    const navCalls: string[] = [];

    // 1. SDK-6: ContentCard leaves cross-origin links to browser, handles same-origin in SPA
    await act(async () => {
      root.render(
        createElement(
          ContentKitUiProvider,
          null,
          createElement(
            ContentKitProvider,
            { client, viewer: "u-me", navigate: (u: string) => navCalls.push(u) },
            createElement(ContentCard, { card: sampleCard("ext", "External"), href: () => "https://partner.example.com/promo" }),
            createElement(ContentCard, { card: sampleCard("int", "Internal"), href: () => "/posts/int" }),
          ),
        ),
      );
    });
    const links = Array.from(container.querySelectorAll("a"));
    const extLink = links.find((a) => a.getAttribute("href") === "https://partner.example.com/promo")!;
    const intLink = links.find((a) => a.getAttribute("href") === "/posts/int")!;
    await act(async () => {
      extLink.addEventListener("click", (e) => e.preventDefault(), { once: true });
      extLink.click();
      intLink.click();
    });
    assert.deepEqual(navCalls, ["/posts/int"], "only same-origin links pass through SPA navigate()");

    // 2. CK-080.1: ContentGrid resets page on filter A (p2) -> B -> A
    const renderGrid = async (group: string) => {
      await act(async () => {
        root.render(
          createElement(
            ContentKitUiProvider,
            null,
            createElement(ContentKitProvider, { client, viewer: "u-me" }, createElement(ContentGrid, { pagination: "pages", pageSize: 1, query: { groups: [group] } })),
          ),
        );
      });
      await act(async () => { await new Promise((r) => setTimeout(r, 30)); });
    };
    await renderGrid("action");
    const page2Btn = Array.from(container.querySelectorAll("button")).find((b) => b.textContent?.trim() === "2")!;
    await act(async () => { page2Btn.click(); });
    await act(async () => { await new Promise((r) => setTimeout(r, 30)); });
    assert.ok(container.textContent?.includes("Action Page 2"), "moved to page 2 on filter A");
    await renderGrid("comedy");
    assert.ok(container.textContent?.includes("Comedy Page 1"), "filter B starts on page 1");
    await renderGrid("action");
    assert.ok(container.textContent?.includes("Action Page 1"), "returning to filter A resets to page 1");

    // 3. CK-080.2: Cross-kind ContentListing does not request popular sort
    await act(async () => {
      root.render(
        createElement(
          ContentKitUiProvider,
          null,
          createElement(ContentKitProvider, { client, viewer: "u-me" }, createElement(ContentListing, { query: { sort: "popular", window: "week" } })),
        ),
      );
    });
    await act(async () => { await new Promise((r) => setTimeout(r, 30)); });
    assert.equal(container.querySelector('[role="alert"]'), null, "cross-kind listing avoids popular HTTP 400");

    // 4. CK-082.2: ContentRail shows error + Retry on 503, hides when empty
    await act(async () => {
      root.render(
        createElement(
          ContentKitUiProvider,
          null,
          createElement(ContentKitProvider, { client, viewer: "u-me" }, createElement(ContentRail, { title: "Recommended", list: { kind: "comic" } })),
        ),
      );
    });
    await act(async () => { await new Promise((r) => setTimeout(r, 40)); });
    assert.ok(container.querySelector('[role="alert"]'), "ContentRail renders error alert on 503");
    failRail503 = false;
    const retryBtn = container.querySelector('[role="alert"] button') as HTMLButtonElement | null;
    assert.ok(retryBtn, "ContentRail renders retry button on 503");
    await act(async () => { retryBtn!.click(); });
    await act(async () => { await new Promise((r) => setTimeout(r, 40)); });
    assert.equal(container.querySelector('[data-ckui="content-rail"]'), null, "ContentRail still hides when legitimately empty");

    // 5. CK-086.3: ScopedEntities shows Show more & loads page 2 on first click when items.length === limit
    await act(async () => {
      root.render(
        createElement(
          ContentKitUiProvider,
          null,
          createElement(ContentKitProvider, { client, viewer: "u-me" }, createElement(ScopedEntities, { entity: { id: "s-1", kind: "series" }, limit: 2 })),
        ),
      );
    });
    await act(async () => { await new Promise((r) => setTimeout(r, 40)); });
    const showMore = Array.from(container.querySelectorAll("button")).find((b) => /show more/i.test(b.textContent ?? ""));
    assert.ok(showMore, "ScopedEntities renders Show more when items.length === limit and hasMore");
    await act(async () => { showMore!.click(); });
    await act(async () => { await new Promise((r) => setTimeout(r, 40)); });
    assert.ok(entityCursors.includes("p2") && container.textContent?.includes("Char 3"), "first click loads next cursor page");

    // 6. CK-018.4 & CK-034.2: useAvatar returns default_image for own viewer; useEntity updates surviving ID
    const viewerUuid = "01940000-0000-7000-8000-000000000111";
    let avatarUrl: string | undefined;
    let entityUpdate: ((patch: { slug: string }) => Promise<unknown>) | undefined;
    function Probe() {
      const av = useAvatar(viewerUuid);
      const ent = useEntity("old-id", { management: true });
      avatarUrl = av?.renditions?.[0]?.url;
      entityUpdate = ent.update;
      return createElement("div", null, ent.entity?.id ?? "loading");
    }
    await act(async () => {
      root.render(createElement(ContentKitProvider, { client, viewer: viewerUuid }, createElement(Probe)));
    });
    await act(async () => { await new Promise((r) => setTimeout(r, 50)); });
    assert.equal(avatarUrl, "https://example.test/default-avatar.png", "own empty avatar falls back to configured default_image");
    await act(async () => { await entityUpdate!({ slug: "sci-fi-2" }); });
    assert.deepEqual(patchedIds, ["survivor-id"], "useEntity PATCHes surviving entity ID instead of old merged ID");

    // 7. CK-099.2: MediaClient.upload infers application/x-subrip for untyped .srt files
    const srt = new File(["1\n00:00:01,000 --> 00:00:02,000\nHi"], "en.srt", { type: "" });
    const uploaded = await client.media.upload(srt, { ref: { kind: "video", id: "01940000-0000-7000-8000-000000000505" }, path: "subtitles/en" });
    assert.equal(uploaded.type, "application/x-subrip");
    assert.deepEqual(presignedTypes, ["application/x-subrip"]);
  });
});
