// Literal public-contract vectors against the shipped framework-free bundle.
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import * as sdk from "../../sdk/ui/dist/client.js";

const checks = new Map();
const check = (name, run) => checks.set(name, run);
const uuid = "019c6e27-e55b-73d1-87d8-4e01f1f75043";
const imageName = "i-af985306-d261-4499-8c67-eccdcde5612e";
const ref = { kind: "gallery", id: uuid };

check("imageRef", () => assert.equal(sdk.imageRef(imageName), `contentkit:${imageName}`));
check("imageRefs", () => {
  const input = `before contentkit:${imageName}, after contentkit:i-invalid`;
  assert.deepEqual([...input.matchAll(sdk.imageRefs())].map(match => match[1]), [imageName]);
  assert.deepEqual([...input.matchAll(sdk.imageRefs())].map(match => match[1]), [imageName]);
});
check("allowsEntityScope", () => {
  assert.equal(sdk.allowsEntityScope(undefined, "content"), true);
  assert.equal(sdk.allowsEntityScope(undefined, "version"), false);
  assert.equal(sdk.allowsEntityScope({}, "version"), false);
  assert.equal(sdk.allowsEntityScope({ membership_scopes: ["content"] }, "version"), false);
  assert.equal(sdk.allowsEntityScope({ membership_scopes: ["version"] }, "content"), false);
  assert.equal(sdk.allowsEntityScope({ membership_scopes: ["content", "version"] }, "version"), true);
});
check("isContentKitError", () => {
  assert.equal(sdk.isContentKitError(new sdk.ContentKitError("unauthorized", "Sign in")), true);
  assert.equal(sdk.isContentKitError({ name: "ContentKitError", code: "unauthorized" }), false);
  assert.equal(sdk.isContentKitError(new Error("other")), false);
});
check("toContentKitError", () => {
  const known = new sdk.ContentKitError("too_large", "Too large", { status: 413 });
  assert.equal(sdk.toContentKitError(known), known);
  const cause = new TypeError("fetch failed");
  const wrapped = sdk.toContentKitError(cause);
  assert.equal(wrapped.code, "network"); assert.equal(wrapped.cause, cause);
  assert.equal(sdk.toContentKitError("opaque failure").message, "opaque failure");
});
check("transportFailure", () => {
  assert.equal(sdk.transportFailure(new TypeError("Network connection failed")), "network");
  assert.equal(sdk.transportFailure(new TypeError("Invalid application argument")), undefined);
  assert.equal(sdk.transportFailure({ name: "TimeoutError" }), "server_unavailable");
  assert.equal(sdk.transportFailure({ code: "network_error" }), "network");
  assert.equal(sdk.transportFailure({ status: 502 }), "server_unavailable");
  assert.equal(sdk.transportFailure({ code: "forbidden", status: 403 }), undefined);
  assert.equal(sdk.transportFailure(new DOMException("Canceled", "AbortError")), undefined);
});
check("readContentKitError", async () => {
  const body = { code: "rate_limited", error: "Too many uploads", retry_after: 7, details: { max_bytes: 12 }, blobs: ["b1"], ban: { scope: "owner:x", reason: "policy" }, action: "upload", reason: "release_window", available_at: "2030-01-01T00:00:00Z" };
  const error = await sdk.readContentKitError(new Response(JSON.stringify(body), { status: 429, headers: { "Retry-After": "11" } }));
  assert.equal(error.code, body.code); assert.equal(error.message, body.error); assert.equal(error.status, 429); assert.equal(error.retryAfter, 7);
  assert.deepEqual(error.details, body.details); assert.deepEqual(error.blobs, body.blobs); assert.deepEqual(error.ban, body.ban);
  assert.equal(error.action, "upload"); assert.equal(error.reason, "release_window"); assert.equal(error.availableAt, body.available_at);
  const newer = await sdk.readContentKitError(new Response(JSON.stringify({ code: "future_server_code", error: "Specific future refusal" }), { status: 409 }));
  assert.equal(newer.code, "conflict"); assert.equal(newer.unknownCode, "future_server_code"); assert.equal(newer.message, "Specific future refusal");
  const proxy = await sdk.readContentKitError(new Response("<html>gateway unavailable</html>", { status: 503, headers: { "Retry-After": "5" } }));
  assert.equal(proxy.code, "server_unavailable"); assert.equal(proxy.retryAfter, 5); assert.equal(proxy.transient, true);
  for (const [status, code] of [[401,"unauthorized"],[403,"forbidden"],[404,"not_found"],[409,"conflict"],[410,"gone"],[413,"too_large"],[415,"type_not_allowed"],[429,"rate_limited"],[501,"not_configured"],[500,"internal_error"],[400,"invalid_request"]]) {
    const fallback = await sdk.readContentKitError(new Response(JSON.stringify({ error: "Specific refusal" }), { status }));
    assert.equal(fallback.status, status); assert.equal(fallback.code, code); assert.equal(fallback.message, "Specific refusal");
  }
});
check("failureError", () => {
  const error = sdk.failureError({ code: "too_large", message: "Stored failure", details: { max_bytes: 2 } });
  assert.equal(error.code, "too_large"); assert.equal(error.message, "Stored failure"); assert.deepEqual(error.details, { max_bytes: 2 });
  assert.equal(sdk.failureError({ code: "unknown_processing_failure", message: "Lost worker" }).code, "internal_error");
});
check("ContentKitError.refusal", () => {
  assert.equal(new sdk.ContentKitError("forbidden", "No", { status: 403 }).refusal, true);
  assert.equal(new sdk.ContentKitError("decode", "Image cannot decode").refusal, true);
  assert.equal(new sdk.ContentKitError("storage", "S3 expired", { status: 403 }).refusal, false);
  assert.equal(new sdk.ContentKitError("internal_error", "Server", { status: 500 }).refusal, false);
});
check("ContentKitError.isLimit", () => {
  assert.equal(new sdk.ContentKitError("rate_limited", "Limit").isLimit, true);
  assert.equal(new sdk.ContentKitError("too_large", "One file").isLimit, false);
});
check("ContentKitError.isCeiling", () => {
  assert.equal(new sdk.ContentKitError("too_many_files", "Remove a file", { status: 409 }).isCeiling, true);
  assert.equal(new sdk.ContentKitError("rate_limited", "Rate limit").isCeiling, false);
});
check("ContentKitError.blocksQueue", () => {
  for (const code of ["rate_limited", "unauthorized", "forbidden"]) assert.equal(new sdk.ContentKitError(code, "Stop").blocksQueue, true);
  assert.equal(new sdk.ContentKitError("too_large", "Only this file").blocksQueue, false);
});
check("ContentKitError.transient", () => {
  for (const code of ["network", "server_unavailable", "unavailable", "internal_error"]) assert.equal(new sdk.ContentKitError(code, "Retry").transient, true);
  for (const status of [403, 408, 429, 503]) assert.equal(new sdk.ContentKitError("storage", "Provider", { status }).transient, true);
  assert.equal(new sdk.ContentKitError("storage", "Bad object", { status: 400 }).transient, false);
  assert.equal(new sdk.ContentKitError("aborted", "Canceled").transient, false);
});
check("sha256Hex", async () => {
  const progress = [];
  assert.equal(await sdk.sha256Hex(new Blob(["abc"]), { onProgress: value => progress.push(value) }), "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad");
  assert.equal(progress.at(-1), 3);
  const bytes = Buffer.alloc(65 * 1024 * 1024, 97);
  assert.equal(await sdk.sha256Hex(new Blob([bytes])), createHash("sha256").update(bytes).digest("hex"));
  const abort = new AbortController(); abort.abort();
  await assert.rejects(() => sdk.sha256Hex(new Blob(["abc"]), { signal: abort.signal }), error => error.code === "aborted");
});
check("isContentId", () => {
  assert.equal(sdk.isContentId(uuid), true);
  for (const bad of [uuid.toUpperCase(), "af985306-d261-4499-8c67-eccdcde5612e", "00000000-0000-0000-0000-000000000000", "019c6e27-e55b-73d1-17d8-4e01f1f75043", "", ` ${uuid}`, `${uuid} `]) assert.equal(sdk.isContentId(bad), false);
});
check("itemKey", () => {
  assert.equal(sdk.itemKey(ref), `gallery/${uuid}`);
  assert.equal(sdk.itemKey({ kind: "article", id: "019c6e27-e55b-73d1-87d8-4e01f1f75044" }), "article/019c6e27-e55b-73d1-87d8-4e01f1f75044");
});
check("sameItem", () => {
  assert.equal(sdk.sameItem(ref, { ...ref }), true);
  assert.equal(sdk.sameItem(ref, { ...ref, kind: "article" }), false);
  assert.equal(sdk.sameItem(ref, { ...ref, id: "019c6e27-e55b-73d1-87d8-4e01f1f75044" }), false);
});
check("checkRef", () => {
  assert.doesNotThrow(() => sdk.checkRef(ref)); assert.doesNotThrow(() => sdk.checkRef(undefined));
  assert.throws(() => sdk.checkRef({ id: "../../another-item" }), error => error.code === "invalid_request");
  const accounts = new Set(["user"]), imported = "6d7289a0-5b6f-59b1-9518-692b3a9d83b8";
  assert.doesNotThrow(() => sdk.checkRef({ kind: "user", id: imported }, accounts)); assert.doesNotThrow(() => sdk.checkRef({ kind: "user", id: uuid }, accounts));
  assert.throws(() => sdk.checkRef({ kind: "gallery", id: imported }, accounts), error => error.code === "invalid_request" && error.message.includes("UUIDv7"));
  assert.throws(() => sdk.checkRef({ kind: "user", id: imported }), error => error.code === "invalid_request");
  for (const bad of [imported.toUpperCase(), "00000000-0000-0000-0000-000000000000", "../../another-item"]) assert.throws(() => sdk.checkRef({ kind: "user", id: bad }, accounts), error => error.code === "invalid_request" && error.message.includes("account id"));
});
const rules = [{ path: "pages/{name}", types: ["image/png"], max_bytes: 3, max: 2 }, { path: "pages/cover", types: ["image/png"], max_bytes: 3, max: 1 }];
check("uploadRules", () => {
  assert.equal(sdk.uploadRules({ uploads: rules }), rules);
  assert.deepEqual(sdk.uploadRules(null), []); assert.equal(sdk.uploadRules(null), sdk.uploadRules(undefined));
});
check("ruleFor", () => {
  assert.deepEqual(sdk.ruleFor(rules, "pages/a.png"), rules[0]); assert.deepEqual(sdk.ruleFor(rules, "pages/cover"), rules[1]);
  assert.equal(sdk.ruleFor(rules, "pages/nested/a.png"), undefined); assert.equal(sdk.ruleFor(rules, "other/a.png"), undefined);
});
check("filesFor", () => {
  const accepted = { path: "pages/a.png", upload: true };
  const read = { files: [accepted, { path: "pages/unattached.png", upload: true, unattached: true }, { path: "pages/output.webp", upload: false }, { path: "pages/cover", upload: true }] };
  assert.deepEqual(sdk.filesFor(read, rules[0], rules), [accepted]);
});
check("screenFiles", () => {
  const files = [new File(["ok"], "1.png", { type: "image/png" }), new File(["huge"], "2.png", { type: "image/png" }), new File(["x"], "3.txt", { type: "text/plain" }), new File(["ok"], "4.png", { type: "image/png" })];
  const screened = sdk.screenFiles(files, [rules[0]], () => 1);
  assert.equal(screened.accepted.length, 1); assert.equal(screened.accepted[0].file.name, "1.png"); assert.equal(screened.accepted[0].file.size, 2); assert.equal(screened.accepted[0].file.type, "image/png");
  assert.deepEqual(screened.refused.map(row => [row.error.code, row.error.status]), [["too_large", 413], ["type_not_allowed", 415], ["too_many_files", 409]]);
  assert.equal(screened.refused[0].error.details.max_bytes, 3);
});
check("uniqueName", () => {
  assert.equal(sdk.uniqueName("photo.jpg", ["photo.png", "photo-2.gif"]), "photo-3.jpg");
  assert.equal(sdk.uniqueName("new.png", ["photo.png"]), "new.png");
});
check("chunkOffsets", () => {
  assert.deepEqual(sdk.chunkOffsets(49, 51), [0, 50]); assert.deepEqual(sdk.chunkOffsets(50, 160, 101), [50, 100]);
  assert.deepEqual(sdk.chunkOffsets(-10, 10), [0]); assert.deepEqual(sdk.chunkOffsets(100, 90), []);
});
check("mergeReads", () => {
  const old = { expires: 100, offset: 0, limit: 1, files: [{ path: "a", url: "signed-a" }, { path: "removed", url: "retired" }] };
  const newer = { expires: 120, offset: 1, limit: 1, files: [{ path: "a", w: 42 }, { path: "b", url: "signed-b" }] };
  const snapshot = JSON.stringify([old, newer]);
  const merged = sdk.mergeReads([old, null, newer]);
  assert.deepEqual(merged.files, [{ path: "a", w: 42, url: "signed-a" }, { path: "b", url: "signed-b" }]);
  assert.equal(merged.expires, 100); assert.equal(merged.offset, 0); assert.equal(merged.limit, 2); assert.equal(JSON.stringify([old, newer]), snapshot);
  assert.equal(sdk.mergeReads([null, undefined]), null);
});
check("isProcessing", () => {
  assert.equal(sdk.isProcessing({ upload: true, staged: true }), true); assert.equal(sdk.isProcessing({ upload: true, pending: ["resize"] }), true);
  assert.equal(sdk.isProcessing({ upload: true, staged: true, failed: true }), false); assert.equal(sdk.isProcessing({ upload: false, pending: ["resize"] }), false);
});
check("processing", () => {
  assert.equal(sdk.processing({ state: "processing", files: [] }), true);
  assert.equal(sdk.processing({ state: "ready", files: [{ upload: true, staged: true }] }), true);
  assert.equal(sdk.processing({ status: { state: "failed" }, files: [{ upload: true, staged: true }] }), false);
  assert.equal(sdk.processing(null), false);
});
check("statusKind", () => {
  assert.equal(sdk.statusKind(403), "access"); assert.equal(sdk.statusKind(410), "not_found"); assert.equal(sdk.statusKind(429), "rate_limited"); assert.equal(sdk.statusKind(503), "network");
});
check("expiryDelay", () => {
  assert.equal(sdk.expiryDelay(undefined, 100_000), null); assert.equal(sdk.expiryDelay(200, 100_000), 40_000);
  assert.equal(sdk.expiryDelay(160, 100_000), 30_000); assert.equal(sdk.expiryDelay(90, 100_000), 30_000);
});
check("refreshable", () => {
  assert.equal(sdk.refreshable({ kind: "access", status: 403 }), true); assert.equal(sdk.refreshable({ kind: "not_found", status: 404 }), true);
  assert.equal(sdk.refreshable({ kind: "rate_limited", status: 429 }), false); assert.equal(sdk.refreshable({ kind: "network", status: 0 }), false);
});
check("publicURL", () => {
  assert.equal(sdk.publicURL("https://media.invalid/", "gallery", "parent", "cover.webp", "edition"), "https://media.invalid/v1/gallery/edition/public/cover.webp");
  assert.equal(sdk.publicURL("https://media.invalid", "gallery", "parent", "cover.webp"), "https://media.invalid/v1/gallery/parent/public/cover.webp");
  assert.equal(sdk.publicURL("https://media.invalid", "user", "owner", "small.webp", undefined, "_accounts/"), "https://media.invalid/v1/_accounts/user/owner/public/small.webp");
});
check("publicRenditions", () => {
  const renditions = [{ url: "wide-original-name.webp", w: 800 }, { url: "small-original-name.webp", w: 200 }];
  assert.deepEqual(sdk.publicRenditions({ renditions }), [renditions[1], renditions[0]]); assert.equal(renditions[0].w, 800); assert.deepEqual(sdk.publicRenditions(null), []);
});
check("isPending", () => {
  assert.equal(sdk.isPending({ status: "processing" }), true); assert.equal(sdk.isPending({ status: "processing", pages: [] }), false);
  assert.equal(sdk.isPending({ status: "processing", url: "ready" }), false); assert.equal(sdk.isPending(null), false);
});
check("acceptsFile", () => {
  const zipOnly = ".zip,application/zip";
  assert.equal(sdk.acceptsFile(zipOnly, { name: "Pages.ZIP", type: "" }), true);
  assert.equal(sdk.acceptsFile(zipOnly, { name: "pages", type: "application/zip" }), true);
  assert.equal(sdk.acceptsFile(zipOnly, { name: "pages.zip", type: "application/x-zip-compressed" }), true);
  assert.equal(sdk.acceptsFile(zipOnly, { name: "page-01.jpg", type: "image/jpeg" }), false);
  assert.equal(sdk.acceptsFile(zipOnly, { name: "zip", type: "application/zipx" }), false);
  assert.equal(sdk.acceptsFile("video/*", { name: "clip.mp4", type: "video/mp4" }), true);
  assert.equal(sdk.acceptsFile("video/*", { name: "Episode.MKV", type: "" }), true);
  assert.equal(sdk.acceptsFile("video/*", { name: "clip.mov", type: "" }), true);
  assert.equal(sdk.acceptsFile("video/*", { name: "notes.txt", type: "" }), false);
  assert.equal(sdk.acceptsFile("video/*", { name: "mkv", type: "" }), false);
  assert.equal(sdk.acceptsFile("video/*", { name: "poster.png", type: "image/png" }), false);
  assert.equal(sdk.acceptsFile(undefined, { name: "any.bin", type: "" }), true);
  assert.equal(sdk.acceptsFile(" , ", { name: "any.bin", type: "" }), true);
});
check("otherLevels", async () => {
  // An HDR source's ladder as hls.js sorts it: AV1 PQ and H.264 SDR rungs.
  const av1 = (h, r) => ({ codecSet: "av01,mp4a", videoCodec: "av01.0.08M.10.0.110.09.16.09.0", videoRange: r, width: h * 16 / 9, height: h, bitrate: h * 3000 });
  const avc = (h) => ({ codecSet: "avc1,mp4a", videoCodec: "avc1.640028", videoRange: "SDR", width: h * 16 / 9, height: h, bitrate: h * 5000 });
  const levels = [avc(480), av1(480, "PQ"), avc(1080), av1(1080, "PQ")];
  const asked = [];
  const env = (display, decodes) => ({
    matchMedia: (query) => ({ matches: query === "(dynamic-range: high)" && display }),
    navigator: { mediaCapabilities: { decodingInfo: async (c) => { asked.push(c); return { supported: decodes(c) }; } } },
  });
  const sdrOnly = [2, 0], hdrOnly = [3, 1];
  // An SDR screen plays SDR without asking the decoder.
  assert.deepEqual(await sdk.otherLevels(levels, 1, env(false, () => true)), hdrOnly);
  assert.deepEqual(asked, []);
  // An HDR screen plays HDR only when MediaCapabilities confirms PQ in BT.2020.
  assert.deepEqual(await sdk.otherLevels(levels, 1, env(true, () => true)), sdrOnly);
  assert.equal(asked.length, 2);
  assert.deepEqual(asked.map((c) => [c.type, c.video.transferFunction, c.video.colorGamut, c.video.contentType]),
    [["media-source", "pq", "rec2020", `video/mp4; codecs="${av1(480).videoCodec}"`], ["media-source", "pq", "rec2020", `video/mp4; codecs="${av1(480).videoCodec}"`]]);
  assert.deepEqual(await sdk.otherLevels(levels, 1, env(true, () => false)), hdrOnly);
  // A top rung the decoder refuses is dropped; HDR plays below it.
  assert.deepEqual(await sdk.otherLevels(levels, 1, env(true, (c) => c.video.height < 1080)), [3, 2, 0]);
  assert.deepEqual(await sdk.otherLevels(levels, 1, { matchMedia: () => ({ matches: true }) }), hdrOnly);
  // HLG asks for its own transfer; a ladder with no SDR keeps its HDR.
  asked.length = 0;
  const hlg = [av1(480, "HLG"), av1(1080, "HLG")];
  assert.deepEqual(await sdk.otherLevels([avc(480), ...hlg], 1, env(true, () => true)), [0]);
  assert.deepEqual(asked.map((c) => c.video.transferFunction), ["hlg", "hlg"]);
  assert.deepEqual(await sdk.otherLevels(hlg, 0, env(false, () => false)), []);
  // An SDR ladder keeps the first-listed codec set, as before.
  const sdr = [avc(480), { ...av1(480, "SDR"), videoCodec: "av01.0.08M.08" }, avc(1080), { ...av1(1080, "SDR"), videoCodec: "av01.0.08M.08" }];
  assert.deepEqual(await sdk.otherLevels(sdr, 1, env(true, () => true)), [2, 0]);
  assert.deepEqual(await sdk.otherLevels(sdr, -1, env(false, () => true)), [3, 1]);
  assert.equal(sdk.hdrDisplay(env(true, () => true)), true); assert.equal(sdk.hdrDisplay({}), false);
});
check("entitiesForVersion", () => {
  // One entry per entity and role: the edition's own replace an equal shared one.
  const shared = { id: "e-1", kind: "performer", slug: "one", name: "One" };
  const merged = sdk.entitiesForVersion(
    { entities: [shared, { ...shared, role: "Little Sister" }] },
    { entities: [{ ...shared, role: "レゼ" }, { ...shared, role: "Little Sister", name: "Edition" }] },
  );
  assert.deepEqual(merged.map((e) => [e.role, e.name]), [[undefined, "One"], ["Little Sister", "Edition"], ["レゼ", "One"]]);
  // One entity in two roles on one edition keeps both.
  const edition = [{ ...shared, role: "Little Sister" }, { ...shared, role: "レゼ" }];
  assert.deepEqual(sdk.entitiesForVersion({ entities: [] }, { entities: edition }), edition);
  assert.deepEqual(sdk.entitiesForVersion({ entities: [shared] }, null), [shared]);
});

const results = [];
for (const [name, run] of checks) {
  try { await run(); results.push({ name, passed: true }); }
  catch (error) { results.push({ name, passed: false, error: error?.stack ?? String(error) }); }
}
console.log(JSON.stringify(results));
