import assert from "node:assert/strict";
import { existsSync } from "node:fs";
import { registerHooks } from "node:module";
import test from "node:test";
import { fileURLToPath } from "node:url";
import type { ActivityEvent } from "../src/client/generated/wire.ts";

// The sources import each other as .js (bundler resolution); run them from .ts.
registerHooks({
  resolve(specifier, context, next) {
    if (specifier.startsWith(".") && specifier.endsWith(".js") && context.parentURL) {
      const ts = new URL(specifier.replace(/\.js$/, ".ts"), context.parentURL);
      if (existsSync(fileURLToPath(ts))) return next(ts.href, context);
    }
    return next(specifier, context);
  },
});

// A browser's local storage, shared by the tests.
const storage = new Map<string, string>();
Object.assign(globalThis, {
  localStorage: {
    getItem: (k: string) => storage.get(k) ?? null,
    setItem: (k: string, v: string) => void storage.set(k, v),
    removeItem: (k: string) => void storage.delete(k),
  },
});

const { ProgressTracker, ActivityReporter } = await import("../src/client/activity.ts");
const { ContentKitError } = await import("../src/client/errors.ts");
const { Http } = await import("../src/client/http.ts");
const { markPostRead } = await import("../src/react/post-reads.ts");

type Report = { active_ms: number; furthest: number; current: number; length: number; keepalive: boolean };

function tracker(o: { idleAfter?: number; every?: number } = {}) {
  let now = 0;
  const reports: Report[] = [];
  const t = new ProgressTracker({ contentId: "c", now: () => now, ...o, report: (p, keepalive) => reports.push({ ...p, keepalive }) });
  return { t, reports, advance: (ms: number) => { now += ms; } };
}

test("active time counts only while the tab is visible and the reader is active", () => {
  const { t, reports, advance } = tracker({ idleAfter: 60_000 });
  t.point(3, 20);
  advance(30_000);
  t.activity();
  advance(120_000); // idle after 60s of the last input
  assert.equal(t.pending(), 90_000);
  t.setVisible(false); // leaving reports at once, with keepalive
  assert.equal(reports.length, 1);
  assert.deepEqual(reports[0], { active_ms: 90_000, furthest: 3, current: 3, length: 20, keepalive: true });
  advance(600_000); // hidden: nothing accrues
  t.setVisible(true);
  advance(10_000);
  assert.equal(t.pending(), 10_000);
});

test("playback keeps the reader active without input", () => {
  const { t, advance } = tracker({ idleAfter: 1_000 });
  t.setPlaying(true);
  advance(240_000);
  t.point(240, 600);
  assert.equal(t.pending(), 240_000);
  t.setPlaying(false);
  advance(5_000); // one second of grace after playback stops
  assert.equal(t.pending(), 241_000);
});

test("reports every five active minutes and skips unchanged reports", () => {
  const { t, reports, advance } = tracker({ idleAfter: 60_000 });
  t.point(1, 10);
  for (let i = 0; i < 300; i++) { advance(1_000); t.activity(); t.tick(); }
  assert.equal(reports.length, 1);
  assert.equal(reports[0]!.active_ms, 300_000);
  assert.equal(reports[0]!.keepalive, false);
  t.leave(); // nothing changed since: no report
  assert.equal(reports.length, 1);
  t.point(4);
  t.leave();
  assert.equal(reports.length, 2);
  assert.deepEqual({ furthest: reports[1]!.furthest, current: reports[1]!.current }, { furthest: 4, current: 4 });
  t.point(2);
  t.stop();
  assert.deepEqual({ furthest: reports[2]!.furthest, current: reports[2]!.current }, { furthest: 4, current: 2 });
  t.point(9);
  t.leave(); // a stopped reading reports nothing more
  assert.equal(reports.length, 3);
});

test("points stay unreported until the length is known", () => {
  const { t, reports, advance } = tracker();
  t.point(5);
  advance(2_000);
  t.leave();
  assert.deepEqual(reports[0], { active_ms: 2_000, furthest: 0, current: 0, length: 0, keepalive: true });
});

test("the reporter batches opens, skips a repeated open and pauses when unauthorized or unavailable", async () => {
  const sent: ActivityEvent[][] = [];
  const client = {
    discovery: { activity: async (events: ActivityEvent[]) => void sent.push(events) } as never,
  };
  let now = 0;
  const r = new ActivityReporter(client, { delay: 60_000 }, () => now);
  r.open("a", { requestId: "11111111-1111-4111-8111-111111111111", surface: "search", position: 2 });
  r.open("a"); // the reader page's own open, just after the card's
  r.progress("a", { active_ms: 9_999_999, furthest: 1, current: 1, length: 3 });
  await r.flush();
  assert.equal(sent.length, 1);
  assert.deepEqual(sent[0], [
    { type: "open", content_id: "a", request_id: "11111111-1111-4111-8111-111111111111", surface: "search", position: 2 },
    { type: "progress", content_id: "a", active_ms: 360_000, furthest: 1, current: 1, length: 3 },
  ]);
  now += 31_000;
  r.open("a"); // a later open counts again
  await r.flush();
  assert.equal(sent.length, 2);
  for (const [code, pauses] of [["unauthorized", true], ["not_configured", true], ["unavailable", true], ["server_unavailable", true], ["rate_limited", false]] as const) {
    let attempts = 0;
    const off = new ActivityReporter(
      {
        discovery: {
          activity: async () => {
            attempts++;
            throw new ContentKitError(code, code);
          },
        } as never,
      },
      { delay: 60_000, recheck: 60_000 },
      () => now,
    );
    off.open("b");
    await off.flush();
    off.open("c");
    await off.flush();
    assert.equal(attempts, pauses ? 1 : 2, `${code} ${pauses ? "pauses" : "does not pause"} later sends`);
    now += 60_000;
    off.open("d");
    await off.flush();
    assert.equal(attempts, pauses ? 2 : 3, `sends resume after the recheck time (${code})`);
  }
});

test("requests do not carry anonymous tracking headers or post anonymous links on sign-in", async () => {
  storage.clear();
  const calls: { url: string; headers: Headers; body?: string }[] = [];
  const fetch = async (url: string | URL | Request, init?: RequestInit) => {
    calls.push({ url: String(url), headers: new Headers(init?.headers), body: init?.body ? String(init.body) : undefined });
    return new Response(null, { status: 204 });
  };
  const http = new Http({ baseUrl: "https://api.test", fetch: fetch as typeof globalThis.fetch });
  http.setViewer(null);
  await http.request("https://api.test/v1/contents", { guestPreferences: false });
  assert.equal(calls[0]!.headers.get("ContentKit-Anonymous-Id"), null);
  assert.equal(calls[0]!.headers.get("ContentKit-UTC-Offset"), null);

  http.setViewer("account-1");
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(calls.find((c) => c.url.endsWith("/v1/me/anonymous-link")), undefined);
});

test("the tracker says when its next periodic report is due", () => {
  const { t, reports, advance } = tracker({ every: 300_000, idleAfter: 600_000 });
  advance(120_000);
  assert.equal(t.due(), 180_000, "two of five active minutes have passed");
  advance(180_000);
  t.activity();
  assert.equal(t.due(), 0);
  t.tick();
  assert.equal(reports.length, 1);
  assert.equal(t.due(), 300_000, "a report starts the next five minutes");
});

test("an open's dedupe window holds only the opens inside it", async () => {
  const client = { kinds: async () => ({ signals: true }) as never, discovery: { activity: async () => {} } as never };
  let now = 0;
  const r = new ActivityReporter(client, { delay: 60_000 }, () => now);
  for (let i = 0; i < 200; i++) r.open(`c${i}`);
  now += 31_000;
  r.open("next");
  assert.equal((r as unknown as { opened: Map<string, number> }).opened.size, 1, "opens older than the window are forgotten");
  await r.flush(); // clears the pending send, which would hold the process open for its delay
});

test("a guest's post read-marks are one bounded record, whatever the language or filters", (t) => {
  storage.clear();
  Object.assign(globalThis, { window: globalThis });
  t.after(() => void delete (globalThis as { window?: unknown }).window);
  for (let i = 0; i < 600; i++) markPostRead(`post-${i}`);
  const keys = [...storage.keys()].filter((k) => k.startsWith("ckui:post-reads"));
  assert.deepEqual(keys, ["ckui:post-reads"]);
  const saved = JSON.parse(storage.get("ckui:post-reads")!) as { read: string[] };
  assert.equal(saved.read.length, 500);
  assert.equal(saved.read[0], "post-599", "the latest read is kept");
});

test("ActivityReporter skips POST /v1/activity when preferences report a signed-out guest and resumes after sign-in", async () => {
  const { ReaderPreferencesClient } = await import("../src/client/reader-preferences.ts");
  const http = new Http({ baseUrl: "https://api.test" });
  const preferences = new ReaderPreferencesClient(http);
  const sent: ActivityEvent[][] = [];
  const client = {
    preferences,
    discovery: { activity: async (events: ActivityEvent[]) => void sent.push(events) } as never,
  };
  const now = 0;
  const r = new ActivityReporter(client, { delay: 60_000 }, () => now);

  preferences.configure(null);
  r.open("c1", { surface: "home", position: 1 });
  r.progress("c1", { active_ms: 5_000, furthest: 1, current: 1, length: 1 }, true);
  await r.flush();
  assert.equal(sent.length, 0, "guest activity must never be sent");

  preferences.configure("account-1");
  r.open("c1", { surface: "home", position: 1 });
  await r.flush();
  assert.equal(sent.length, 1, "signed-in activity sends once authenticated");
  assert.equal(sent[0]![0]!.content_id, "c1");
});

test("usePostReading, useReadingProgress and useOpen never fire POST /v1/activity for anonymous or unresolved viewers", async () => {
  const { JSDOM } = await import("jsdom");
  const { act, createElement } = await import("react");
  const { createRoot } = await import("react-dom/client");
  const { ContentKitContext } = await import("../src/react/context.ts");
  const { usePostReading } = await import("../src/react/post-reads.ts");
  const { useReadingProgress } = await import("../src/react/use-reading.ts");
  const { useOpen, reporterFor } = await import("../src/react/discovery.ts");
  const { ReadStore } = await import("../src/react/store.ts");

  const dom = new JSDOM("<!doctype html><html><body><div id=\"root\"></div></body></html>", { url: "https://example.test/" });
  const globals: Record<string, unknown> = {
    window: dom.window,
    document: dom.window.document,
    HTMLElement: dom.window.HTMLElement,
    Node: dom.window.Node,
    IS_REACT_ACT_ENVIRONMENT: true,
  };
  const previous = new Map<string, PropertyDescriptor | undefined>();
  for (const [key, value] of Object.entries(globals)) {
    previous.set(key, Object.getOwnPropertyDescriptor(globalThis, key));
    Object.defineProperty(globalThis, key, { value, configurable: true, writable: true });
  }
  let root: ReturnType<typeof createRoot> | undefined;
  try {
    const sent: ActivityEvent[][] = [];
    const client = {
      discovery: { activity: async (events: ActivityEvent[]) => void sent.push(events) },
      subscribe: () => () => {},
      setReadScope: () => {},
    } as never;
    const store = new ReadStore(client);
    let triggerOpen: ((id: string) => void) | undefined;

    function Probe() {
      const ref = usePostReading("post-anon");
      useReadingProgress("reader-anon"); // on its own: usePostReading passes it `enabled`
      triggerOpen = useOpen();
      return createElement("div", { ref });
    }

    const container = dom.window.document.getElementById("root")!;
    root = createRoot(container);

    // Signed-out guest (viewer: null)
    await act(async () => {
      root!.render(createElement(ContentKitContext.Provider, { value: { client, viewer: null, readScope: "{}", store } }, createElement(Probe)));
    });
    triggerOpen?.("card-1");
    await reporterFor(client).flush();
    assert.equal(sent.length, 0, "viewer=null must never post activity");

    // Unresolved viewer (viewer: undefined)
    await act(async () => {
      root!.render(createElement(ContentKitContext.Provider, { value: { client, viewer: undefined, readScope: "{}", store } }, createElement(Probe)));
    });
    triggerOpen?.("card-2");
    await reporterFor(client).flush();
    assert.equal(sent.length, 0, "viewer=undefined must never post activity");

    // Signed-in viewer (viewer: "user-1")
    await act(async () => {
      root!.render(createElement(ContentKitContext.Provider, { value: { client, viewer: "user-1", readScope: "{}", store } }, createElement(Probe)));
    });
    triggerOpen?.("card-3");
    await reporterFor(client).flush();
    assert.ok(sent.length >= 1, "signed-in viewer should send activity");
    const ids = sent.flat().map((e) => e.content_id);
    assert.ok(ids.includes("post-anon") && ids.includes("reader-anon") && ids.includes("card-3"));
  } finally {
    // Also after a failed check: a mounted reader's timer would keep the run alive.
    await act(async () => root?.unmount());
    for (const [key, descriptor] of previous) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor);
      else delete (globalThis as Record<string, unknown>)[key];
    }
    dom.window.close();
  }
});
