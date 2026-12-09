import assert from "node:assert/strict";
import { existsSync } from "node:fs";
import { registerHooks } from "node:module";
import test, { mock } from "node:test";
import { fileURLToPath } from "node:url";
import type { ContentKitClient } from "../src/client/client.ts";
import type { ReadResult, ReaderPlan } from "../src/client/generated/wire.ts";

// The sources import each other as .js (bundler resolution) and the hash
// worker through Vite; run them from .ts with the worker stubbed.
registerHooks({
  resolve(specifier, context, next) {
    if (specifier.endsWith("?worker&inline")) return { url: "stub:worker", shortCircuit: true };
    if (specifier.startsWith(".") && specifier.endsWith(".js") && context.parentURL) {
      const ts = new URL(specifier.replace(/\.js$/, ".ts"), context.parentURL);
      if (existsSync(fileURLToPath(ts))) return next(ts.href, context);
    }
    return next(specifier, context);
  },
  load(url, context, next) {
    if (url === "stub:worker") return { format: "module", source: "export default class {}", shortCircuit: true };
    return next(url, context);
  },
});
const { ContentKitError } = await import("../src/client/errors.ts");
const { KEEP, MAX_KEPT, ResourceStore } = await import("../src/react/resources.ts");
const { ReadStore } = await import("../src/react/store.ts");
const { mergePlanRead, nextPlanRead, nextReaderRefresh, overdueAttempts, overdueDelay, wakePlanPoll } = await import("../src/react/versions.ts");
const { ItemUploadQueue } = await import("../src/client/media/queue.ts");
const { loadSprite } = await import("../src/react/player.ts");

// A document whose visibility a test sets; listeners hear visibilitychange.
const page = { hidden: false, listeners: new Set<() => void>() };
Object.assign(globalThis, {
  document: {
    get visibilityState() { return page.hidden ? "hidden" : "visible"; },
    addEventListener: (_: string, l: () => void) => page.listeners.add(l),
    removeEventListener: (_: string, l: () => void) => page.listeners.delete(l),
  },
  addEventListener: () => {},
  removeEventListener: () => {},
});
const show = (visible: boolean) => {
  page.hidden = !visible;
  for (const l of [...page.listeners]) l();
};

const settle = () => new Promise((resolve) => setImmediate(resolve));
const outage = () => new ContentKitError("server_unavailable", "down", { status: 503 });

test("a retried failed resource keeps its error until the retry succeeds", async () => {
  const store = new ResourceStore({ subscribe: () => () => {} } as unknown as ContentKitClient);
  let answer: () => Promise<string> = () => Promise.reject(outage());
  store.subscribe("plan", { type: "reader-plan" }, () => {});
  store.bind("plan", () => answer());
  store.load("plan");
  await settle();
  const failed = store.snapshot("plan").error;
  assert.equal(failed?.code, "server_unavailable");

  let release!: (plan: string) => void;
  answer = () => new Promise((resolve) => (release = resolve));
  store.load("plan", true);
  assert.equal(store.snapshot("plan").loading, true);
  assert.equal(store.snapshot("plan").error, failed, "the error must not blink while the retry is in flight");

  release("plan");
  await settle();
  assert.equal(store.snapshot("plan").data, "plan");
  assert.equal(store.snapshot("plan").error, undefined);
});

test("a transient refresh failure keeps the unexpired read and retries; a refusal drops it", async (t) => {
  mock.timers.enable({ apis: ["setTimeout"], now: Date.now() });
  t.after(() => mock.timers.reset());
  const grant = (url: string): ReadResult => ({ access: "full", expires: Math.floor(Date.now() / 1000) + 90, total: 1, offset: 0, limit: 1, files: [{ path: "p/1.jpg", url }] } as ReadResult);
  const answers: (() => Promise<ReadResult>)[] = [async () => grant("first"), () => Promise.reject(outage()), async () => grant("second")];
  let calls = 0;
  const client = { subscribe: () => () => {}, now: () => Date.now(), media: { read: () => answers[calls++]!() } } as unknown as ContentKitClient;
  const store = new ReadStore(client);
  const ref = { kind: "gallery", id: "g1" };
  store.subscribe("read", ref, {}, () => {}, { refresh: true });
  store.load("read");
  await settle();
  const first = store.snapshot("read").read;
  assert.equal(first?.files[0]?.url, "first");

  // The scheduled pre-expiry refresh hits an outage.
  mock.timers.tick(30_000);
  await settle();
  assert.equal(calls, 2);
  assert.equal(store.snapshot("read").error?.code, "server_unavailable");
  assert.equal(store.snapshot("read").read, first, "the still-valid grant must stay shown");

  // The kept read is retried before it expires.
  mock.timers.tick(30_000);
  await settle();
  assert.equal(calls, 3);
  assert.equal(store.snapshot("read").read?.files[0]?.url, "second");
  assert.equal(store.snapshot("read").error, undefined);

  answers.push(() => Promise.reject(new ContentKitError("forbidden", "no", { status: 403 })));
  store.load("read", "reload");
  await settle();
  assert.equal(store.snapshot("read").read, null);
  assert.equal(store.snapshot("read").error?.code, "forbidden");
});


test("an active aborted resource settles without leaking a departed account or retrying itself", async () => {
  const store = new ResourceStore({ subscribe: () => () => {} } as unknown as ContentKitClient);
  let releaseAlice!: (value: { favorited: boolean }) => void;
  const leaveAlice = store.subscribe("alice-favorite", { type: "favorite", readScope: "alice" }, () => {});
  store.bind("alice-favorite", () => new Promise((resolve) => { releaseAlice = resolve; }));
  store.load("alice-favorite");
  leaveAlice();
  await settle();

  let calls = 0;
  const aborted = new ContentKitError("aborted", "The account changed.");
  store.subscribe("bob-favorite", { type: "favorite", readScope: "bob" }, () => {});
  const unbind = store.bind("bob-favorite", async () => { calls++; throw aborted; });
  store.load("bob-favorite");
  await settle();
  assert.equal(store.snapshot("bob-favorite").loading, false);
  assert.equal(store.snapshot("bob-favorite").loaded, true);
  assert.equal(store.snapshot("bob-favorite").error, aborted);
  assert.equal(store.snapshot("bob-favorite").data, undefined);
  assert.equal(calls, 1, "an abort must not start an automatic retry loop");

  releaseAlice({ favorited: true });
  await settle();
  assert.equal(store.snapshot("bob-favorite").data, undefined, "late Alice data cannot fill Bob's slot");
  unbind();
  store.bind("bob-favorite", async () => ({ favorited: false }));
  store.load("bob-favorite", true);
  assert.equal(store.snapshot("bob-favorite").error, aborted, "explicit retry retains the failure until it settles");
  await settle();
  assert.deepEqual(store.snapshot("bob-favorite").data, { favorited: false });
  assert.equal(store.snapshot("bob-favorite").error, undefined);
  assert.equal(store.snapshot("bob-favorite").loading, false);
});

test("an overdue release or pending plan is re-read with a capped back-off", () => {
  const now = Date.parse("2026-10-28T12:00:00Z");
  const past = new Date(now - 60_000).toISOString();
  const future = new Date(now + 3_600_000).toISOString();
  const plan = (release: string, next?: string) =>
    ({ content_id: "c", version_id: "v", publication_id: release, segments: [], previews: [], directories: [], next_release_at: next }) as ReaderPlan;
  const intervals = (answer: Parameters<typeof overdueAttempts>[0], count: number) => {
    let state = { mark: null as string | null, attempt: 0 };
    return Array.from({ length: count }, () => overdueDelay((state = overdueAttempts(answer, state, now)).attempt));
  };
  // A waiting request keeps its past time: back off.
  assert.deepEqual(intervals(plan("r1", past), 8), [2500, 5000, 10000, 20000, 40000, 60000, 60000, 60000]);
  assert.deepEqual(intervals({ status: "pending" }, 7), [2500, 5000, 10000, 20000, 40000, 60000, 60000]);
  assert.equal(nextReaderRefresh(plan("r1", past), now, overdueDelay(3)), now + 20000);

  let state = { mark: null as string | null, attempt: 0 };
  for (let i = 0; i < 6; i++) state = overdueAttempts(plan("r1", past), state, now);
  assert.equal(state.attempt, 5);
  state = overdueAttempts(plan("r2", past), state, now);
  assert.equal(state.attempt, 0, "a new live release starts again at the short interval");
  state = overdueAttempts(plan("r2", past), state, now);
  state = overdueAttempts(plan("r2", future), state, now);
  assert.deepEqual(state, { mark: null, attempt: 0 }, "a future release resets the back-off");
  assert.equal(nextReaderRefresh(plan("r2", future), now, overdueDelay(4)), Date.parse(future), "a future release waits for its own time");
  assert.equal(nextReaderRefresh(plan("r2"), now), null, "nothing scheduled, nothing to observe");
});

test("a reaction updates cards in rails and content pages and leaves other card-tagged data alone", async () => {
  let emit!: (change: unknown, scope: string | null) => void;
  const store = new ResourceStore({ subscribe: (listener: typeof emit) => ((emit = listener), () => {}) } as unknown as ContentKitClient);
  const card = (id: string) => ({ id, counts: { likes: 0, dislikes: 0 } });
  const cached: Record<string, unknown> = { page: { contents: [card("a"), card("b")] }, rail: [card("a")], count: 3 };
  for (const [key, data] of Object.entries(cached)) {
    store.subscribe(key, { type: "cards" }, () => {});
    store.bind(key, async () => data);
    store.load(key);
  }
  await settle();
  emit({ type: "reaction.changed", target: { type: "contents", id: "a" }, counts: { likes: 1, dislikes: 0 } }, "{}");
  const likes = (list: { id: string; counts: { likes: number } }[]) => list.map((c) => `${c.id}:${c.counts.likes}`).join(" ");
  assert.equal(likes((store.snapshot("page").data as { contents: never[] }).contents), "a:1 b:0");
  assert.equal(likes(store.snapshot("rail").data as never[]), "a:1");
  assert.equal(store.snapshot("count").data, 3);
});

test("a burst of commits reads once more after the burst, not once per commit", async (t) => {
  mock.timers.enable({ apis: ["setTimeout", "Date"], now: 1_000_000 });
  t.after(() => mock.timers.reset());
  let emit!: (change: unknown, scope: string | null) => void;
  let calls = 0;
  const read = (): ReadResult => ({ access: "full", expires: 0, total: calls, offset: 0, limit: 0, files: [] } as ReadResult);
  const client = { subscribe: (listener: typeof emit) => ((emit = listener), () => {}), media: { read: async () => (calls++, read()) } } as unknown as ContentKitClient;
  const store = new ReadStore(client);
  const ref = { kind: "gallery", id: "v1" };
  store.subscribe("pages", ref, { editor: true }, () => {});
  store.load("pages");
  await settle();
  assert.equal(calls, 1);

  for (let page = 0; page < 5; page++) emit({ type: "media.committed", ref }, "{}");
  await settle();
  assert.equal(calls, 1, "commits right after a read wait for one trailing read");
  assert.equal(store.snapshot("pages").loading, true, "a newer read is owed");

  mock.timers.tick(1000);
  await settle();
  assert.equal(calls, 2);
  assert.equal(store.snapshot("pages").loading, false);
  assert.equal(store.snapshot("pages").read?.total, 2, "the trailing read is shown");
});

test("a burst of page events re-reads page notices once a second and once after the burst", async (t) => {
  mock.timers.enable({ apis: ["setTimeout", "Date"], now: 1_000_000 });
  t.after(() => mock.timers.reset());
  let emit!: (change: unknown, scope: string | null) => void;
  const store = new ResourceStore({ subscribe: (listener: typeof emit) => ((emit = listener), () => {}) } as unknown as ContentKitClient);
  let calls = 0;
  store.subscribe("notices", { type: "page-notices", id: "v1" }, () => {});
  store.bind("notices", async () => ++calls);
  store.load("notices");
  await settle();
  assert.equal(calls, 1);

  const ref = { kind: "gallery", id: "v1" };
  for (let page = 0; page < 5; page++) emit({ type: page % 2 ? "media.processed" : "media.committed", ref }, "{}");
  emit({ type: "media.committed", ref: { ...ref, id: "v2" } }, "{}");
  await settle();
  assert.equal(calls, 1, "events right after a read wait for one trailing read");
  assert.equal(store.snapshot("notices").loading, true, "a newer read is owed");

  mock.timers.tick(1000);
  await settle();
  assert.equal(calls, 2);
  assert.equal(store.snapshot("notices").data, 2, "the trailing read is shown");
  assert.equal(store.snapshot("notices").loading, false);

  mock.timers.tick(1000);
  emit({ type: "media.committed", ref }, "{}");
  await settle();
  assert.equal(calls, 3, "an event a gap after the last read reads at once");
});

test("a read that predates a processed page never replaces it; a set() read stands", async (t) => {
  mock.timers.enable({ apis: ["setTimeout", "Date"], now: 1_000_000 });
  t.after(() => mock.timers.reset());
  let emit!: (change: unknown, scope: string | null) => void;
  const page = (pending: boolean) => ({ path: "pages/1.jpg", upload: true, ...(pending ? { pending: ["reader"] } : {}) });
  const result = (pending: boolean): ReadResult => ({ access: "full", expires: 0, total: 1, offset: 0, limit: 0, uploads: [], files: [page(pending)] } as unknown as ReadResult);
  let release!: (r: ReadResult) => void;
  let calls = 0;
  const client = { subscribe: (listener: typeof emit) => ((emit = listener), () => {}), media: { read: () => (calls++, new Promise<ReadResult>((resolve) => (release = resolve))) } } as unknown as ContentKitClient;
  const store = new ReadStore(client);
  const ref = { kind: "gallery", id: "v1" };
  const pendingOf = () => !!(store.snapshot("pages").read?.files[0] as { pending?: string[] } | undefined)?.pending;
  store.subscribe("pages", ref, { editor: true }, () => {}, {}, "{}");
  store.load("pages");
  release(result(true));
  await settle();
  assert.equal(pendingOf(), true);

  // A read starts, the page finishes processing, then the older read lands.
  mock.timers.tick(1000);
  emit({ type: "media.committed", ref }, "{}");
  assert.equal(calls, 2);
  emit({ type: "media.processed", ref, file: page(false) }, "{}");
  assert.equal(pendingOf(), false);
  release(result(true));
  await settle();
  assert.equal(pendingOf(), false, "the older read must not flip the page back to processing");

  mock.timers.tick(1000);
  assert.equal(calls, 3, "the owed read follows");
  store.set("pages", result(false));
  mock.timers.tick(1000);
  assert.equal(calls, 3, "a set() read cancels the owed one");
  assert.equal(store.snapshot("pages").loading, false);
});

const plan = (o: Partial<ReaderPlan> = {}) => ({ content_id: "c", version_id: "v", publication_id: "p1", segments: [], previews: [], directories: [], ...o }) as ReaderPlan;
const delays = (answer: Parameters<typeof nextPlanRead>[0], error: Parameters<typeof nextPlanRead>[1] | (() => Parameters<typeof nextPlanRead>[1]), count: number, poll = { mark: null, attempt: 0, failures: 0 }, now = 1_000_000) =>
  Array.from({ length: count }, () => {
    // Each read answers a new object.
    const at = nextPlanRead(answer && { ...answer }, typeof error === "function" ? error() : error, poll, now);
    return at === null ? null : at - now;
  });

test("a failed plan read backs off, honours Retry-After and stops until the page wakes", () => {
  const poll = { mark: null, attempt: 0, failures: 0 };
  // Each failed read is a new error.
  assert.deepEqual(delays(plan(), () => outage(), 9, poll), [5000, 10000, 20000, 40000, 80000, 160000, 300000, 300000, null]);
  wakePlanPoll(poll);
  assert.deepEqual(delays(plan(), () => outage(), 1, poll), [5000], "shown again, it retries soon");
  const limited = () => new ContentKitError("rate_limited", "slow down", { status: 429, retryAfter: 120 });
  assert.deepEqual(delays(plan(), limited, 2), [120000, 120000], "Retry-After outranks a shorter back-off");
  const same = outage();
  assert.deepEqual(delays(plan(), same, 3), [5000, 5000, 5000], "re-rendering one failure counts it once");
  const recovered = { mark: null, attempt: 0, failures: 4 };
  assert.equal(nextPlanRead(plan(), undefined, recovered, 0), null, "a plan with nothing to wait for asks nothing");
  assert.equal(recovered.failures, 0, "an answer resets the failures");
});

test("an overdue release is asked about a few times; a pending or unidentified plan keeps asking", () => {
  const now = 1_000_000;
  const overdue = plan({ next_release_at: new Date(now - 60_000).toISOString() });
  assert.deepEqual(delays(overdue, undefined, 8), [2500, 5000, 10000, 20000, 40000, 60000, null, null]);
  const renewing = plan({ next_release_at: new Date(now - 60_000).toISOString(), expires: now / 1000 + 600 });
  assert.deepEqual(delays(renewing, undefined, 8).slice(6), [540000, 540000], "an inspection grant still renews");
  assert.deepEqual(delays({ status: "pending" } as never, undefined, 8), [2500, 5000, 10000, 20000, 40000, 60000, 60000, 60000]);
  const hashing = plan({ segments: [{ start: 0, end: 1, released: true, locked: false, pages: [{ id: "", name: "1.jpg", w: 1, h: 1, files: {} }] }] });
  assert.deepEqual(delays(hashing, undefined, 8), [2500, 5000, 10000, 20000, 40000, 60000, 60000, 60000], "unidentified pages are pending");
  const preview = plan({ previews: [{ id: "", index: 0, name: "1.jpg", url: "/1.jpg", w: 1, h: 1 }] });
  assert.equal(delays(preview, undefined, 1)[0], 2500, "an unidentified preview is pending");
  assert.deepEqual(delays(plan(), undefined, 1), [null], "an identified plan with nothing due waits");
});

test("this client's media change for a version re-reads its plan", async (t) => {
  mock.timers.enable({ apis: ["setTimeout", "Date"], now: 1_000_000 });
  t.after(() => mock.timers.reset());
  let emit!: (change: unknown, scope: string | null) => void;
  const store = new ResourceStore({ subscribe: (listener: typeof emit) => ((emit = listener), () => {}) } as unknown as ContentKitClient);
  let calls = 0;
  store.subscribe("plan", { type: "reader-plan", id: "G1CODE" }, () => {});
  store.bind("plan", async () => ({ content_id: "g1", version_id: "v1", read: ++calls }));
  store.load("plan");
  await settle();
  emit({ type: "media.processed", ref: { kind: "gallery", id: "v2" }, file: { path: "p/1.jpg" } }, "{}");
  mock.timers.tick(1000);
  await settle();
  assert.equal(calls, 1, "another version's media leaves the plan alone");
  emit({ type: "media.processed", ref: { kind: "gallery", id: "v1" }, file: { path: "p/1.jpg" } }, "{}");
  await settle();
  assert.equal(calls, 2, "a processed page re-reads the plan");
});

test("a signed URL refresh waits while the tab is hidden and follows the server's clock", async (t) => {
  mock.timers.enable({ apis: ["setTimeout", "Date"], now: 1_000_000_000 });
  t.after(() => { mock.timers.reset(); show(true); });
  // The server's clock is ten minutes ahead of this browser's; its grants last 90 s.
  const skew = 600_000;
  const serverNow = () => Date.now() + skew;
  let calls = 0;
  const grant = (): ReadResult => ({ access: "full", expires: Math.floor(serverNow() / 1000) + 90, total: 1, offset: 0, limit: 1, files: [{ path: "p/1.jpg", url: `u${calls}` }] } as ReadResult);
  const client = { subscribe: () => () => {}, now: serverNow, media: { read: async () => (calls++, grant()) } } as unknown as ContentKitClient;
  const store = new ReadStore(client);
  store.subscribe("read", { kind: "gallery", id: "g1" }, {}, () => {}, { refresh: true });
  store.load("read");
  await settle();
  assert.equal(calls, 1);
  mock.timers.tick(30_000);
  await settle();
  assert.equal(calls, 2, "the refresh comes a minute before the server's expiry, not the browser's");

  show(false);
  mock.timers.tick(30_000);
  await settle();
  assert.equal(calls, 2, "a hidden tab asks for no fresh URLs");
  mock.timers.tick(300_000);
  await settle();
  assert.equal(calls, 2);
  show(true);
  await settle();
  assert.equal(calls, 3, "showing the tab refreshes at once");
});

function queueClient(o: { read: () => Promise<ReadResult> }) {
  let reads = 0;
  const media = {
    upload: async (file: File, u: { path: string }) => ({ path: u.path, sourceName: file.name, blob: "b".repeat(64), type: "image/jpeg", size: 1, exists: false, processOnUpload: true }),
    commit: async (_ref: unknown, ops: { path: string; create_id?: string }[]) => ops.map((op) => ({ path: op.path, create_id: op.create_id, unattached: true, upload: true, pending: ["reader"] })),
    read: () => (reads++, o.read()),
  };
  return { media, reads: () => reads };
}

const processing = (pending: boolean): ReadResult => ({ access: "full", expires: 0, total: 1, offset: 0, limit: 0, files: [{ path: "pages/a.jpg", upload: true, unattached: true, ...(pending ? { pending: ["reader"] } : {}) }] } as unknown as ReadResult);

test("a processing poll backs off while nothing changes and stops when disposed", async (t) => {
  mock.timers.enable({ apis: ["setTimeout", "Date"], now: 1_000_000 });
  t.after(() => mock.timers.reset());
  const c = queueClient({ read: async () => processing(true) });
  const q = new ItemUploadQueue(c.media as never, { ref: { kind: "gallery", id: "g1" }, path: "pages/{name}" });
  q.add([new File(["x"], "a.jpg")]);
  for (let i = 0; i < 10; i++) await settle();
  const at: number[] = [];
  let last = c.reads();
  for (let ms = 0; ms < 90_000; ms += 125) {
    mock.timers.tick(125);
    for (let i = 0; i < 3; i++) await settle();
    if (c.reads() === last) continue;
    last = c.reads();
    at.push(ms + 125);
  }
  const gaps = at.map((ms, i) => ms - (at[i - 1] ?? 0));
  // The first read finds the processing state new; later unchanged ones back off.
  assert.deepEqual(gaps.slice(0, 6), [2000, 2000, 3000, 4500, 6750, 10125], "unchanged polls back off");
  assert.ok(gaps.length > 7 && gaps.slice(6).every((gap) => gap === 15000), "to once every 15 s");

  q.dispose();
  const before = c.reads();
  mock.timers.tick(120_000);
  await settle();
  assert.equal(c.reads(), before, "a disposed queue polls no more");
});

test("a refused processing poll stops", async (t) => {
  mock.timers.enable({ apis: ["setTimeout", "Date"], now: 1_000_000 });
  t.after(() => mock.timers.reset());
  const c = queueClient({ read: () => Promise.reject(new ContentKitError("forbidden", "no", { status: 403 })) });
  const q = new ItemUploadQueue(c.media as never, { ref: { kind: "gallery", id: "g1" }, path: "pages/{name}" });
  q.add([new File(["x"], "a.jpg")]);
  for (let i = 0; i < 10; i++) await settle();
  mock.timers.tick(2000);
  for (let i = 0; i < 3; i++) await settle();
  assert.equal(c.reads(), 1);
  mock.timers.tick(600_000);
  await settle();
  assert.equal(c.reads(), 1, "a refusal is not asked again");
  q.dispose();
});

test("sprites stay cached for the latest 32 sheets only", async () => {
  Object.assign(globalThis, {
    Image: class {
      naturalWidth = 160;
      naturalHeight = 90;
      onload?: () => void;
      set src(_: string) { queueMicrotask(() => this.onload?.()); }
    },
  });
  const fetched: string[] = [];
  const vtt = "WEBVTT\n\n00:00.000 --> 00:02.000\nsheet.jpg#xywh=0,0,160,90\n\n00:02.000 --> 00:04.000\nsheet.jpg#xywh=160,0,160,90\n";
  const loader = { playlist: async (url: string) => (fetched.push(url), new Response(vtt)), segment: () => {} };
  const url = (i: number) => `https://media.test/v/${i}/sprite.vtt`;
  const first = await loadSprite(url(0), loader);
  assert.equal(first?.cues.length, 2);
  for (let i = 1; i <= 32; i++) await loadSprite(url(i), loader);
  assert.equal(fetched.length, 33);
  await loadSprite(url(32), loader);
  assert.equal(fetched.length, 33, "a recent sprite is reused");
  await loadSprite(url(0), loader);
  assert.equal(fetched.length, 34, "the oldest was let go");
});

test("a settled read stays 30 s after its last hook leaves, bounded, and goes when changed", async (t) => {
  mock.timers.enable({ apis: ["setTimeout", "Date"], now: 1_000_000 });
  t.after(() => mock.timers.reset());
  let emit!: (change: unknown, scope: string | null) => void;
  const store = new ResourceStore({ subscribe: (listener: typeof emit) => ((emit = listener), () => {}) } as unknown as ContentKitClient);
  const calls: Record<string, number> = {};
  const show = (key: string, tag = { type: "content-detail", id: key }) => {
    const off = store.subscribe(key, tag, () => {});
    store.bind(key, async () => ({ id: key, read: (calls[key] = (calls[key] ?? 0) + 1) }));
    store.load(key);
    return off;
  };
  show("a")();
  await settle();
  mock.timers.tick(29_000);
  assert.deepEqual(store.snapshot("a").data, { id: "a", read: 1 }, "kept while going back is likely");
  show("a");
  await settle();
  assert.equal(calls.a, 1, "coming back shows the kept read without asking");

  show("b")();
  await settle();
  mock.timers.tick(30_000);
  assert.equal(store.snapshot("b").loaded, false, "forgotten after 30 s");
  show("b");
  await settle();
  assert.equal(calls.b, 2, "read again after it was forgotten");

  for (let i = 0; i <= MAX_KEPT; i++) show(`n${i}`)();
  await settle();
  assert.equal(store.snapshot("n0").loaded, false, "the oldest goes past the bound");
  assert.equal(store.snapshot(`n${MAX_KEPT}`).loaded, true);

  show("c")();
  await settle();
  emit({ type: "content.changed", id: "c" }, "{}");
  assert.equal(store.snapshot("c").loaded, false, "a change drops a kept read");

  const failing = store.subscribe("f", { type: "content-detail", id: "f" }, () => {});
  store.bind("f", () => Promise.reject(outage()));
  store.load("f");
  await settle();
  failing();
  await settle();
  assert.equal(store.snapshot("f").loaded, false, "a failure is not kept");
  assert.equal(KEEP, 30_000);
});

test("a plan's first-window read serves its files; only the rest is read", () => {
  const first = { access: "full", expires: 2000, total: 2, offset: 0, limit: 2, files: [{ path: "low/1.webp", url: "u1" }, { path: "thumb/1.webp", url: "t1" }] } as ReadResult;
  assert.deepEqual(mergePlanRead(first, ["low/1.webp"], null)?.files, [{ path: "low/1.webp", url: "u1" }], "nothing else asked: the plan alone answers");
  const rest = { access: "full", expires: 1500, total: 3, offset: 0, limit: 1, files: [{ path: "low/1.webp" }, { path: "low/2.webp", url: "u2" }, { path: "low/3.webp" }] } as ReadResult;
  const merged = mergePlanRead(first, ["low/1.webp", "low/2.webp"], rest)!;
  assert.deepEqual(merged.files.map((f) => [f.path, f.url]), [["low/1.webp", "u1"], ["low/2.webp", "u2"], ["low/3.webp", undefined]]);
  assert.equal(merged.expires, 1500, "the earlier grant bounds the merged read");
  assert.equal(mergePlanRead(null, ["low/1.webp"], rest), rest);
});

test("ReadStore.load returns a Promise that settles only after the in-flight or started read finishes", async () => {
  let resolveRead!: (r: ReadResult) => void;
  let calls = 0;
  const grant = (url: string): ReadResult =>
    ({ access: "full", expires: Math.floor(Date.now() / 1000) + 300, total: 1, offset: 0, limit: 1, files: [{ path: "v/master.m3u8", url }] }) as ReadResult;
  const client = {
    subscribe: () => () => {},
    now: () => Date.now(),
    media: {
      read: () => {
        calls++;
        return new Promise<ReadResult>((resolve) => {
          resolveRead = resolve;
        });
      },
    },
  } as unknown as ContentKitClient;
  const store = new ReadStore(client);
  const off = store.subscribe("hls", { kind: "video", id: "v1" }, {}, () => {});

  let settled1 = false;
  let settled2 = false;
  const p1 = store.load("hls", "initial").then(() => {
    settled1 = true;
  });
  const p2 = store.load("hls", "refresh").then(() => {
    settled2 = true;
  });
  assert.equal(calls, 1, "refresh joins the read already in flight");
  await settle();
  assert.equal(settled1, false, "must not settle before the read completes");
  assert.equal(settled2, false, "joined refresh must await the in-flight read");

  resolveRead(grant("https://cdn.example.test/v1/fresh.m3u8"));
  await Promise.all([p1, p2]);
  assert.equal(settled1, true);
  assert.equal(settled2, true);
  assert.equal(store.snapshot("hls").read?.files[0]?.url, "https://cdn.example.test/v1/fresh.m3u8");

  // Starting a fresh refresh waits for the new request, and unsubscribing settles without hanging.
  let settled3 = false;
  const p3 = store.load("hls", "refresh").then(() => {
    settled3 = true;
  });
  assert.equal(calls, 2);
  await settle();
  assert.equal(settled3, false);
  off();
  await p3;
  assert.equal(settled3, true, "dropping the slot settles pending callers");
});

test("ResourceStore optimistic double-failure rolls back to confirmed baseline and set() cancels stale GETs", async () => {
  const store = new ResourceStore({ subscribe: () => () => {} } as unknown as ContentKitClient);
  let resolveGet!: (v: { likes: number; mine: number }) => void;
  let aborted = false;
  store.subscribe("rx", { type: "reaction" }, () => {});
  store.bind(
    "rx",
    (signal) =>
      new Promise((resolve) => {
        signal.addEventListener("abort", () => {
          aborted = true;
        });
        resolveGet = resolve;
      }),
  );

  // Stale in-flight GET must be aborted when set() writes a newer state.
  store.load("rx");
  store.set("rx", { likes: 10, mine: 0 });
  assert.equal(aborted, true, "set() aborts older in-flight GET");
  resolveGet({ likes: 999, mine: 0 });
  await settle();
  assert.deepEqual(store.snapshot("rx").data, { likes: 10, mine: 0 });

  // Double optimistic failure: write 1 (like) and write 2 (dislike) both fail -> restores original {10, 0}.
  const base = { likes: 10, mine: 0 };
  const t1 = store.mark("rx", base);
  store.set("rx", { likes: 11, mine: 1 });
  const t2 = store.mark("rx", { likes: 11, mine: 1 });
  store.set("rx", { likes: 10, mine: -1 });
  store.rollback("rx", t1, base);
  assert.deepEqual(store.snapshot("rx").data, { likes: 10, mine: -1 }, "superseded write 1 rollback does not clobber write 2");
  store.rollback("rx", t2, { likes: 11, mine: 1 });
  assert.deepEqual(store.snapshot("rx").data, base, "write 2 rollback restores confirmed baseline, not failed write 1");

  // Confirmed write 1 followed by failed write 2 -> restores write 1's confirmed state.
  const t3 = store.mark("rx", base);
  store.set("rx", { likes: 11, mine: 1 });
  const t4 = store.mark("rx", { likes: 11, mine: 1 });
  store.set("rx", { likes: 10, mine: -1 });
  store.commit("rx", t3, { likes: 11, mine: 1 });
  store.rollback("rx", t4, base);
  assert.deepEqual(store.snapshot("rx").data, { likes: 11, mine: 1 }, "rollback restores latest confirmed write");
});
