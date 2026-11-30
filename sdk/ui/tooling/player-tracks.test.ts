import assert from "node:assert/strict";
import test from "node:test";
import { pickSubtitles } from "../src/client/player.ts";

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
