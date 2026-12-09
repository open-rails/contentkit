import assert from "node:assert/strict";
import { existsSync } from "node:fs";
import { registerHooks } from "node:module";
import test from "node:test";
import { fileURLToPath } from "node:url";

registerHooks({
  resolve(specifier, context, next) {
    if (specifier.startsWith(".") && specifier.endsWith(".js") && context.parentURL) {
      const ts = new URL(specifier.replace(/\.js$/, ".ts"), context.parentURL);
      if (existsSync(fileURLToPath(ts))) return next(ts.href, context);
    }
    return next(specifier, context);
  },
});

const { parseSpriteVtt, pickSubtitles } = await import("../src/client/player.ts");

const tracks = [{ lang: "en" }, { lang: "ja", default: true }, { lang: "pt-BR" }];

test("a viewer's choice wins: a language, or off", () => {
  assert.equal(pickSubtitles(tracks, "pt", undefined), 2);
  assert.equal(pickSubtitles(tracks, "off", "en"), -1);
  assert.equal(pickSubtitles(tracks, "off", undefined), -1);
});

test("without one, the host's language, then the playlist's default", () => {
  assert.equal(pickSubtitles(tracks, undefined, "en"), 0);
  assert.equal(pickSubtitles(tracks, undefined, "de"), 1);
  assert.equal(pickSubtitles(tracks, undefined, undefined), 1);
  assert.equal(pickSubtitles(tracks, "de", undefined), 1);
});

test("a host that asks for none, and a playlist with no default, show none", () => {
  assert.equal(pickSubtitles(tracks, undefined, null), -1);
  assert.equal(pickSubtitles([{ lang: "en" }], undefined, undefined), -1);
  assert.equal(pickSubtitles([], undefined, undefined), -1);
});

test("parseSpriteVtt keeps http/https tile URLs and rejects unsafe schemes", () => {
  const vtt = [
    "WEBVTT",
    "",
    "00:00.000 --> 00:05.000",
    "sprite-0.jpg#xywh=0,0,160,90",
    "",
    "00:05.000 --> 00:10.000",
    "javascript:alert(1)#xywh=0,0,160,90",
    "",
    "00:10.000 --> 00:15.000",
    "data:image/svg+xml,<svg/>#xywh=0,0,160,90",
    "",
    "00:15.000 --> 00:20.000",
    "https://cdn.example.test/sprite-1.webp?sig=a&exp=1#xywh=160,0,160,90",
  ].join("\n");
  const cues = parseSpriteVtt(vtt, "https://media.example.test/hls/abc/sprite.vtt");
  assert.equal(cues.length, 2);
  assert.equal(cues[0]?.url, "https://media.example.test/hls/abc/sprite-0.jpg");
  assert.equal(cues[1]?.url, "https://cdn.example.test/sprite-1.webp?sig=a&exp=1");
});
