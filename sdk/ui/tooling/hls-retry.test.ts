import assert from "node:assert/strict";
import { existsSync } from "node:fs";
import { registerHooks } from "node:module";
import test from "node:test";
import { fileURLToPath } from "node:url";

interface FakeHlsInstance {
  src: string | null;
  media: HTMLVideoElement | null;
  destroyed: boolean;
  startLoadCalls: number[];
  emit: (event: string, data?: unknown) => void;
}

const fakeHlsState: { instances: FakeHlsInstance[] } = { instances: [] };
(globalThis as Record<string, unknown>).__ckuiFakeHlsState = fakeHlsState;

registerHooks({
  resolve(specifier, context, next) {
    if (specifier === "hls.js") return { url: "stub:hls.js", shortCircuit: true };
    if (specifier.startsWith(".") && specifier.endsWith(".js") && context.parentURL) {
      const ts = new URL(specifier.replace(/\.js$/, ".ts"), context.parentURL);
      if (existsSync(fileURLToPath(ts))) return next(ts.href, context);
    }
    return next(specifier, context);
  },
  load(url, context, next) {
    if (url === "stub:hls.js") {
      const source = `
        const state = globalThis.__ckuiFakeHlsState;
        export default class FakeHls {
          static Events = {
            AUDIO_TRACKS_UPDATED: "audioTracksUpdated",
            AUDIO_TRACK_SWITCHED: "audioTrackSwitched",
            SUBTITLE_TRACKS_UPDATED: "subtitleTracksUpdated",
            SUBTITLE_TRACK_SWITCH: "subtitleTrackSwitch",
            ERROR: "hlsError",
            BUFFER_FLUSHED: "bufferFlushed",
            LEVEL_SWITCHED: "levelSwitched",
            FRAG_LOADED: "fragLoaded",
            MANIFEST_PARSED: "manifestParsed",
          };
          static DefaultConfig = { capLevelController: undefined };
          static isSupported() { return true; }
          constructor(config) {
            this.config = { ...config };
            this.handlers = new Map();
            this.levels = [{ width: 1920, height: 1080, bitrate: 4_000_000, codecSet: "avc1" }];
            this.firstLevel = 0;
            this.audioTracks = [];
            this.audioTrack = -1;
            this.subtitleTracks = [];
            this.subtitleTrack = -1;
            this.bandwidthEstimate = 8_000_000;
            this.subtitleDisplay = false;
            this.src = null;
            this.media = null;
            this.destroyed = false;
            this.startLoadCalls = [];
            state.instances.push(this);
          }
          on(event, fn) {
            const list = this.handlers.get(event) ?? [];
            list.push(fn);
            this.handlers.set(event, list);
          }
          emit(event, data = {}) {
            for (const fn of [...(this.handlers.get(event) ?? [])]) fn(event, data);
          }
          loadSource(src) { this.src = src; }
          attachMedia(media) { this.media = media; }
          removeLevel() {}
          startLoad(pos) { this.startLoadCalls.push(pos); }
          destroy() {
            this.destroyed = true;
            if (this.media) this.media.currentTime = 0;
          }
        }
      `;
      return { format: "module", source, shortCircuit: true };
    }
    return next(url, context);
  },
});

import { JSDOM } from "jsdom";
import { act, createElement } from "react";
import { createRoot } from "react-dom/client";
import type { HlsPlayerOptions, UseHlsPlayer } from "../src/react/hls-player.ts";

const { useHlsPlayer } = await import("../src/react/hls-player.ts");

const flush = () => new Promise((resolve) => setTimeout(resolve, 15));

async function withVideoDom<T>(run: (dom: JSDOM, container: HTMLElement) => Promise<T>): Promise<T> {
  const dom = new JSDOM('<!doctype html><html><body><div id="root"></div></body></html>', { url: "https://example.test/" });
  const globals: Record<string, unknown> = {
    window: dom.window,
    document: dom.window.document,
    location: dom.window.location,
    HTMLElement: dom.window.HTMLElement,
    HTMLVideoElement: dom.window.HTMLVideoElement,
    Node: dom.window.Node,
    Event: dom.window.Event,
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

function patchVideo(video: HTMLVideoElement) {
  let time = 0;
  let paused = true;
  Object.defineProperty(video, "currentTime", {
    configurable: true,
    get: () => time,
    set: (v: number) => {
      time = Number(v);
    },
  });
  Object.defineProperty(video, "paused", {
    configurable: true,
    get: () => paused,
  });
  Object.defineProperty(video, "ended", {
    configurable: true,
    get: () => false,
  });
  Object.defineProperty(video, "play", {
    configurable: true,
    value: () => {
      paused = false;
      video.dispatchEvent(new Event("play"));
      return Promise.resolve();
    },
  });
  Object.defineProperty(video, "pause", {
    configurable: true,
    value: () => {
      paused = true;
      video.dispatchEvent(new Event("pause"));
    },
  });
  Object.defineProperty(video, "getBoundingClientRect", {
    configurable: true,
    value: () => ({ width: 1280, height: 720, top: 0, left: 0, bottom: 720, right: 1280 }),
  });
}

test("useHlsPlayer retry preserves currentTime across terminal fail, awaits refresh, and deduplicates concurrent retries", async () => {
  fakeHlsState.instances = [];
  await withVideoDom(async (dom, container) => {
    const root = createRoot(container);
    let latest!: UseHlsPlayer;
    let videoEl: HTMLVideoElement | null = null;
    let refreshCalls = 0;
    let resolveRefresh!: () => void;
    const refresh = () => {
      refreshCalls += 1;
      return new Promise<void>((resolve) => {
        resolveRefresh = resolve;
      });
    };

    function Harness(props: HlsPlayerOptions) {
      const player = useHlsPlayer(props);
      latest = player;
      return createElement("video", {
        ref: (node: HTMLVideoElement | null) => {
          if (node && node !== videoEl) {
            patchVideo(node);
            videoEl = node;
          }
          player.ref(node);
        },
      });
    }

    await act(async () => {
      root.render(createElement(Harness, { src: "https://cdn.test/video/master.m3u8", refresh, qualityKey: null, volumeKey: null, trackKey: null }));
    });
    await act(async () => {
      latest.play();
      await flush();
    });

    assert.equal(fakeHlsState.instances.length, 1);
    const first = fakeHlsState.instances[0]!;
    await act(async () => {
      first.emit("manifestParsed");
      await flush();
    });
    assert.deepEqual(first.startLoadCalls, [-1]);

    // Advance playback to 42.5s and trigger a terminal non-refreshable network failure (500).
    await act(async () => {
      videoEl!.currentTime = 42.5;
      videoEl!.dispatchEvent(new dom.window.Event("playing"));
      first.emit("hlsError", { type: "networkError", details: "fragLoadError", fatal: true, response: { code: 500 } });
      await flush();
    });

    assert.equal(first.destroyed, true, "terminal fail destroys hls instance");
    assert.equal(videoEl!.currentTime, 0, "destroy resets video currentTime to 0");
    assert.equal(latest.status, "error");
    assert.equal(latest.error?.kind, "network");

    // Click retry twice while refresh() is still pending.
    await act(async () => {
      latest.retry();
      latest.retry();
      await flush();
    });
    assert.equal(refreshCalls, 1, "concurrent retry double-click invokes refresh once");
    assert.equal(fakeHlsState.instances.length, 1, "new session waits for refresh to settle");
    assert.equal(latest.status, "loading");

    // Resolve refresh -> second session mounts and resumes at 42.5s.
    await act(async () => {
      resolveRefresh();
      await flush();
    });
    assert.equal(fakeHlsState.instances.length, 2, "new HLS session created after refresh");
    const second = fakeHlsState.instances[1]!;
    await act(async () => {
      second.emit("manifestParsed");
      await flush();
    });
    assert.deepEqual(second.startLoadCalls, [42.5], "retry resumes playback at saved timestamp");

    // If session 2 fails BEFORE playing (currentTime still 0), another retry still preserves 42.5s.
    await act(async () => {
      second.emit("hlsError", { type: "networkError", details: "fragLoadError", fatal: true, response: { code: 502 } });
      await flush();
    });
    assert.equal(latest.status, "error");
    await act(async () => {
      latest.retry();
      await flush();
      resolveRefresh();
      await flush();
    });
    assert.equal(fakeHlsState.instances.length, 3);
    const third = fakeHlsState.instances[2]!;
    await act(async () => {
      third.emit("manifestParsed");
      await flush();
    });
    assert.deepEqual(third.startLoadCalls, [42.5], "consecutive retry before playing keeps saved timestamp");

    await act(async () => {
      root.unmount();
    });
  });
});

test("useHlsPlayer stall watchdog saves currentTime for retry; a retry pending when src changes is dropped", async (t) => {
  fakeHlsState.instances = [];
  const origSetInterval = globalThis.setInterval;
  const origClearInterval = globalThis.clearInterval;
  const origDateNow = Date.now;
  let now = 1_000_000;
  let intervalCb: (() => void) | null = null;
  Date.now = () => now;
  globalThis.setInterval = ((fn: () => void) => {
    intervalCb = fn;
    return 1 as unknown as ReturnType<typeof setInterval>;
  }) as typeof setInterval;
  globalThis.clearInterval = (() => {
    intervalCb = null;
  }) as typeof clearInterval;
  t.after(() => {
    globalThis.setInterval = origSetInterval;
    globalThis.clearInterval = origClearInterval;
    Date.now = origDateNow;
  });

  await withVideoDom(async (dom, container) => {
    const root = createRoot(container);
    let latest!: UseHlsPlayer;
    let videoEl: HTMLVideoElement | null = null;
    let resolveRefresh!: () => void;
    let refreshCalls = 0;
    const refresh = () => {
      refreshCalls += 1;
      return new Promise<void>((resolve) => {
        resolveRefresh = resolve;
      });
    };

    function Harness(props: HlsPlayerOptions) {
      const player = useHlsPlayer(props);
      latest = player;
      return createElement("video", {
        ref: (node: HTMLVideoElement | null) => {
          if (node && node !== videoEl) {
            patchVideo(node);
            videoEl = node;
          }
          player.ref(node);
        },
      });
    }

    await act(async () => {
      root.render(createElement(Harness, { src: "https://cdn.test/v1/master.m3u8", refresh, stallTimeout: 5_000, qualityKey: null, volumeKey: null, trackKey: null }));
    });
    await act(async () => {
      latest.play();
      await flush();
    });
    const first = fakeHlsState.instances[0]!;
    await act(async () => {
      first.emit("manifestParsed");
      await flush();
      videoEl!.currentTime = 88.25;
      videoEl!.dispatchEvent(new dom.window.Event("playing"));
      await flush();
    });
    assert.ok(intervalCb, "stall watchdog interval registered");

    // First tick observes 88.25s; advance clock past stallTimeout with no progress.
    await act(async () => {
      intervalCb!();
      now += 6_000;
      intervalCb!();
      await flush();
    });
    assert.equal(latest.status, "error");
    assert.equal(latest.error?.kind, "stalled");

    // Simulate media element resetting currentTime to 0 before retry runs.
    videoEl!.currentTime = 0;
    await act(async () => {
      latest.retry();
      await flush();
      resolveRefresh();
      await flush();
    });
    assert.equal(refreshCalls, 1);
    assert.equal(fakeHlsState.instances.length, 2);
    const second = fakeHlsState.instances[1]!;
    await act(async () => {
      second.emit("manifestParsed");
      await flush();
    });
    assert.deepEqual(second.startLoadCalls, [88.25], "stall watchdog preserved currentTime for retry");

    // Another video is chosen while a retry waits for its refresh.
    await act(async () => {
      second.emit("hlsError", { type: "networkError", details: "fragLoadError", fatal: true, response: { code: 500 } });
      await flush();
      latest.retry();
      await flush();
    });
    assert.equal(refreshCalls, 2);
    await act(async () => {
      root.render(createElement(Harness, { src: "https://cdn.test/v2/master.m3u8", refresh, stallTimeout: 5_000, qualityKey: null, volumeKey: null, trackKey: null }));
      await flush();
    });
    const sessions = fakeHlsState.instances.length;
    assert.equal(fakeHlsState.instances.at(-1)!.src, "https://cdn.test/v2/master.m3u8");
    await act(async () => {
      resolveRefresh();
      await flush();
    });
    assert.equal(fakeHlsState.instances.length, sessions, "the old video's retry does not restart the new one");

    await act(async () => {
      root.unmount();
    });
  });
});
