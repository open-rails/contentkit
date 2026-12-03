import assert from "node:assert/strict";
import { chromium, expect } from "../../../sdk/ui/node_modules/@playwright/test/index.mjs";
const fixture = JSON.parse(process.env.CONTENTKIT_CARD_FIXTURE);
const browser = await chromium.launch({ headless: true, ...(process.env.CONTENTKIT_CRITICAL_CHROMIUM ? { executablePath: process.env.CONTENTKIT_CRITICAL_CHROMIUM } : {}) });
for (const signal of ["SIGINT", "SIGTERM"]) process.once(signal, async () => { await browser.close(); process.exit(1); });
try {
  const page = await browser.newPage({ viewport: { width: 1100, height: 900 } });
  page.setDefaultTimeout(30000);
  const errors = [];
  page.on("pageerror", (error) => errors.push(String(error)));
  await page.goto(`${fixture.url}/card-layout.html`);
  await page.waitForFunction(() => !!window.cardLayout);
  const mount = (options) => page.evaluate((o) => window.cardLayout.mount(o), options);
  const card = (id) => page.locator(`[data-ckui="content-card"][data-id="${id}"]`);
  const tags = (id) => card(id).locator('[data-ckui="card-entities"] li[data-kind="tag"]');
  const compact = page.locator('[data-ckui="content-card"].ckui-compact-tags');

  // A "video" list labelled "home", host badges over the covers: the premium
  // card keeps its lock, the layout stays the default and names stay as stored.
  await mount({ key: "home", kind: fixture.kind, surface: "home", badge: true });
  await expect(card(fixture.open)).toBeVisible();
  await expect(card(fixture.premium).locator("[data-host-badge]")).toBeVisible();
  await expect(card(fixture.premium).locator('[data-ckui="card-lock"]')).toBeVisible();
  await expect(compact).toHaveCount(0);
  await expect(tags(fixture.open)).toHaveText([fixture.tag]);

  // The host asks: the compact layout, no lock over its premium tier, its own names.
  await mount({ key: "host", kind: fixture.kind, surface: "list", badge: true, compactVideo: true, hideLockTier: fixture.tier, upperNames: true });
  await expect(card(fixture.open)).toBeVisible();
  await expect(compact).toHaveCount(2);
  await expect(card(fixture.premium).locator('[data-ckui="card-lock"]')).toHaveCount(0);
  await expect(card(fixture.premium)).toHaveAttribute("data-locked", "");
  await expect(tags(fixture.open)).toHaveText([fixture.tag.toUpperCase()]);
  assert.deepEqual(errors, []);
  console.log(JSON.stringify({ status: "passed" }));
} finally {
  await browser.close();
}
