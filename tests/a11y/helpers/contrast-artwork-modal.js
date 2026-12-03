// contrast-artwork-modal.js - shared definition of the artwork-modal contrast
// tests (#3665).
//
// WHY THIS IS A HELPER. The artwork modal's axe scans and painted-contrast
// sweeps were the bulk of contrast.spec.js (~195s of its ~218s on firefox),
// and one spec file cannot be split across Playwright shards, so that file set
// the a11y CI floor. The tests now live in two spec files, each owning a
// disjoint set of kinds, so the CI sharding can place them on different
// runners. Test titles are unchanged.
//
// The test() calls stay in the spec files (Playwright attributes a test to the
// file that calls test(), and the shard checker keys on that); the fixture,
// the page steps and the assertion bodies are shared here. Each spec file boots
// its own seeded server through useArtworkModalFixture().
//
// The file-wide hooks every contrast spec file needs live in
// helpers/contrast-hooks.js.

import { test, expect } from 'playwright/test';

import { buildAxeBuilder, formatViolations, applyTheme, renderedContrast } from './axe.js';
import { seedArtworkModal, renderImageResults } from './seed-artwork-modal.js';

// The four kinds the modal manages, with the result fragment each one's "search
// providers" action returns and the selectors that prove it rendered. Primary,
// Logo and Banner share the image-card panel (#image-results); Backdrops has its
// own grid (#fanart-search-results). The scan and the painted sweep run over ALL
// of them: a defect one tab away from Primary is still a defect in the modal.
// Note the Logo and Banner entries run against their EMPTY state (the fixture
// seeds no logo or banner); the result cards are the same shared panel as
// Primary, but the populated current-image area is not measured for them.
const ALL_KINDS = [
  { kind: 'primary', fragment: 'images', cards: '#image-results [data-img-url]', count: 5, imgs: '#image-results img',
    needles: ['"Manage artwork"', '"Backdrops"', '"42 likes"', '"Unknown size"'] },
  { kind: 'logo', fragment: 'images', cards: '#image-results [data-img-url]', count: 5, imgs: '#image-results img',
    needles: ['"Manage artwork"', '"Backdrops"', '"42 likes"', '"Unknown size"', 'image yet'] },
  { kind: 'banner', fragment: 'images', cards: '#image-results [data-img-url]', count: 5, imgs: '#image-results img',
    needles: ['"Manage artwork"', '"Backdrops"', '"42 likes"', '"Unknown size"', 'image yet'] },
  { kind: 'backdrops', fragment: 'fanart', cards: '#fanart-search-results [data-img-url]', count: 2, imgs: '#fanart-search-results img',
    needles: ['"Manage artwork"', '"Backdrops"', '"42 likes"', '"1920x1080"', '"Crop"'] },
];

export function kindOf(name) {
  const k = ALL_KINDS.find((x) => x.kind === name);
  if (!k) throw new Error(`unknown artwork-modal kind: ${name}`);
  return k;
}

// useArtworkModalFixture registers beforeAll/afterAll (call it inside the
// spec's test.describe) and returns a getter for the seeded fixture.
export function useArtworkModalFixture() {
  let fx;
  test.beforeAll(async () => {
    test.setTimeout(120_000);
    fx = await seedArtworkModal();
  });
  test.afterAll(() => {
    fx?.server.stop();
  });
  return () => fx;
}

// openModal loads the seeded artist's detail page in the given theme, opens
// the modal on the given kind, and returns once that kind's lazy-loaded body
// has rendered. Each kind asserts its own fixture precondition on the live
// page, so a missing seed fails here instead of scanning the wrong surface.
async function openModal(fx, page, theme, kind) {
  const { server, artistId } = fx;
  await page.context().addCookies([
    { name: 'session', value: server.sessionCookie, url: server.rootURL },
    { name: 'csrf_token', value: server.csrfToken, url: server.rootURL },
  ]);
  await page.goto(`${server.baseURL}/artists/${artistId}`);
  // 'networkidle' never completes while the SSE event stream is live.
  await page.waitForLoadState('load');
  await applyTheme(expect, page, theme);

  // Fixture precondition, asserted on the page itself: the artist-detail page
  // rendered for the seeded artist and offers an artwork trigger.
  await expect(page.locator('.sw-next-artist-detail'), 'fixture: artist detail page must render').toHaveCount(1);
  const openBtn = page.locator('[data-sw-artwork-open]:visible').first();
  await expect(openBtn, 'artwork open trigger must exist').toBeVisible();
  await openBtn.click();

  const modal = page.locator('#artwork-modal');
  await expect(modal, 'artwork modal must open').toBeVisible({ timeout: 10_000 });

  // The modal opens on Primary; any other kind is reached through its real tab.
  const tab = page.locator(`.sw-artwork-kind-tab[data-artwork-kind="${kind}"]`);
  if (kind !== 'primary') {
    await tab.click();
  }
  await expect(tab, `${kind} tab must be the pressed one`).toHaveAttribute('aria-pressed', 'true');

  // The body starts as a "Loading" placeholder and is swapped for the editor;
  // scanning before that scans the placeholder, not the surface.
  // waitFor() BEFORE the assertion, for an element that may not exist yet:
  // under Playwright 1.65, an expect() that polls while its locator matches
  // nothing captures an aria snapshot of the whole page, which computes
  // accessible names in Playwright's isolated world. The axe scan that
  // follows then crashes Firefox (see buildAxeBuilder in helpers/axe.js).
  // waitFor() takes no snapshot, so the expect() below passes on its first
  // poll. The assertion itself is unchanged.
  const editor = page.locator('#artwork-modal-body [data-context-menu]').first();
  await editor.waitFor({ state: 'visible', timeout: 15_000 });
  await expect(editor, `${kind} editor must render`).toBeVisible({ timeout: 15_000 });
  const decoded = (img) => img.evaluate((el) => el.complete && el.naturalWidth > 0);

  if (kind === 'primary') {
    // The seeded artist's own thumb: the fixture's defining property.
    const current = page.locator('#artwork-modal-body img[src*="/images/thumb/file"]').first();
    await expect(current, 'modal must show the seeded artist thumb').toBeVisible({ timeout: 15_000 });
    await expect.poll(() => decoded(current), { message: 'seeded thumb must decode (naturalWidth > 0)' }).toBe(true);
  } else if (kind === 'backdrops') {
    // The seeded backdrops. This is what makes the fanart*.png seeds load-bearing:
    // with no backdrops the slot list is empty, there is no slot image and no
    // Crop / Fetch buttons, and this fails instead of scanning an empty tab.
    const slotImg = page.locator('#artwork-modal-body img[src*="/images/fanart/0/file"]').first();
    // waitFor() first for the same Firefox crash as the editor wait above.
    await slotImg.waitFor({ state: 'visible', timeout: 15_000 });
    await expect(slotImg, 'fixture: seeded backdrop must render as backdrop slot 0').toBeVisible({ timeout: 15_000 });
    await expect.poll(() => decoded(slotImg), { message: 'seeded backdrop must decode (naturalWidth > 0)' }).toBe(true);
    // Three seeded backdrops: Crop + Fetch on each slot = 6 buttons.
    await expect(
      page.locator('#artwork-modal-body .fanart-slot-action-btn'),
      'fixture: each of the three backdrop slots must offer Crop and Fetch',
    ).toHaveCount(6);
    // Move-up on slots 1 and 2, move-down on slots 0 and 1 = 4. Without this
    // a fixture that stops producing them would leave those buttons unscanned
    // and the sweep would still pass quietly.
    await expect(
      page.locator('#artwork-modal-body .fanart-move-btn'),
      'fixture: three backdrops must render four move-up / move-down buttons',
    ).toHaveCount(4);
  } else {
    // The seed has no logo or banner: the kind must show its empty state
    // (this is the only state of Logo and Banner the spec measures).
    await expect(
      page.locator('#artwork-modal-body'),
      `fixture: ${kind} must render its empty state (the artist has none)`,
    ).toContainText(/image yet/i);
  }
  return modal;
}

// loadResultCards runs the editor's real "search providers" action and renders
// genuine result markup into the kind's results panel. The harness is offline,
// so the search response is the REAL server-rendered fragment (see fixtures/
// render-image-results) served through page.route; every other step -- the
// menu, the HTMX request and swap, the results panel -- is the live page. The
// fragment carries a skipped and an errored provider, so the status banner
// above the cards is on the page too.
//
// broken=true points every card at an image URL that does not exist, so each
// card swaps in its "Image unavailable" placeholder (image_card.templ:90): the
// one card state the normal run, which needs decodable images, never shows.
async function loadResultCards(fx, page, k, { broken = false } = {}) {
  const { server, artistId } = fx;
  // The artist has a thumb but no logo, so its logo file answers 404.
  const imageURL = `${server.baseURL}/api/v1/artists/${artistId}/images/${broken ? 'logo' : 'thumb'}/file`;
  const fragment = renderImageResults(artistId, imageURL, k.fragment);
  await page.route('**/images/search**', (route) => route.fulfill({ status: 200, contentType: 'text/html', body: fragment }));
  await page.locator('#artwork-modal-body [data-context-menu] [aria-haspopup]').first().click();
  // Matched by text, NOT getByRole({ name }): a name-based role query followed
  // by an axe scan of the same page can crash the tab under Playwright 1.65
  // Firefox (see buildAxeBuilder in helpers/axe.js; expected to be fixed in a
  // future Firefox roll in Playwright, microsoft/playwright#43967, Mozilla bug
  // 2090055). These menu items carry no
  // aria-label, so their text IS their accessible name; visible: true matches
  // getByRole's default of skipping hidden elements (the page's own closed
  // Actions menu has a Fetch item earlier in the DOM). Same item either way.
  await page.locator('[role="menuitem"]').filter({ hasText: /search|fetch/i, visible: true }).first().click();
  // The renderer emits a fixed card count; fewer means the swap did not take.
  await expect(page.locator(k.cards), `${k.kind} provider result cards must render`).toHaveCount(k.count, { timeout: 10_000 });
  await expect(page.locator('#artwork-modal [data-sw-providers-skipped]'), 'provider status banner (skipped) must render').toHaveCount(1);
  await expect(page.locator('#artwork-modal [data-sw-provider-errored]'), 'provider status banner (errored) must render').toHaveCount(1);
  if (broken) return;
  await expect(page.locator(k.imgs).first(), 'card images must load').toBeVisible();
  await expect.poll(
    () => page.locator(k.imgs).evaluateAll((imgs) => imgs.every((i) => i.complete && i.naturalWidth > 0)),
    { message: 'card images must decode (a failed one swaps in a different placeholder)' },
  ).toBe(true);
}

// placeholderBody: image_card.templ:90 (#3474), the placeholder a result card
// shows when its image fails to load. Primary shares the card component with
// Logo and Banner, so one kind is enough. 5.0 like the sweep below (Linux
// Firefox paints small text lower than macOS).
export async function placeholderBody(fx, page, theme) {
  await openModal(fx, page, theme, 'primary');
  await loadResultCards(fx, page, kindOf('primary'), { broken: true });
  // Fixture property: all five cards failed to load and show the placeholder.
  const notes = page.locator('#image-results [data-img-url] span:text-is("Image unavailable")');
  await expect(notes, 'fixture: every card must show the Image unavailable placeholder').toHaveCount(5, { timeout: 10_000 });
  for (let i = 0; i < 5; i++) {
    await expect(notes.nth(i), `placeholder ${i} must be visible`).toBeVisible();
    await notes.nth(i).evaluate((e) => e.scrollIntoView({ block: 'center' }));
    const ratio = await renderedContrast(page, notes.nth(i));
    console.log(`CONTRAST ${theme} image_card.templ:90 placeholder[${i}] rest: ${ratio.toFixed(2)}`);
    expect(ratio, `placeholder ${i} painted at ${ratio.toFixed(2)}:1`).toBeGreaterThanOrEqual(5.0);
  }
}

// scanBody: axe does not score text that is clipped out of the modal's scroll
// viewport, so one pass at the top would skip the cards. Scan at the top, the
// middle and the bottom of the modal's scroll range instead.
export async function scanBody(fx, page, k, theme) {
  await openModal(fx, page, theme, k.kind);
  await loadResultCards(fx, page, k);
  // One merged entry per (rule id, node target): a node in view at two or
  // three stops would otherwise be reported once per stop and inflate the
  // count in the failure message. Pass/fail is unchanged (empty stays empty).
  const merged = new Map();
  for (const stop of [0, 0.5, 1]) {
    await page.locator('.sw-artwork-modal-surface').first().evaluate((el, f) => {
      el.scrollTop = (el.scrollHeight - el.clientHeight) * f;
    }, stop);
    const results = await buildAxeBuilder(page).include('#artwork-modal').analyze();
    for (const v of results.violations) {
      const entry = merged.get(v.id) || { ...v, nodes: [] };
      const seen = new Set(entry.nodes.map((n) => JSON.stringify(n.target)));
      for (const n of v.nodes) {
        if (!seen.has(JSON.stringify(n.target))) {
          seen.add(JSON.stringify(n.target));
          entry.nodes.push(n);
        }
      }
      merged.set(v.id, entry);
    }
  }
  const violations = [...merged.values()];
  expect(
    violations,
    `Artwork modal a11y violations (${k.kind}, ${theme}):\n${formatViolations(violations)}`,
  ).toHaveLength(0);
}

// sweepBody: the painted sweep is the only contrast check on content axe cannot
// score: text outside the modal's scrolled viewport (the result cards sit below
// the fold, and axe stayed green with their meta text at about 2.5:1), and text
// over the modal's translucent surface, which axe reports as "incomplete" (never
// pass/fail). It scores every visible text element by its PAINTED pixels
// (helpers/axe.js renderedContrast), so do not remove it as redundant with the
// scan above.
export async function sweepBody(fx, page, k, theme) {
  await openModal(fx, page, theme, k.kind);
  await loadResultCards(fx, page, k);

  // Tag every visible element that owns a text node, then score each one.
  // NOT measured: the Actions menu items (closed again by loadResultCards),
  // the Compare panel, the Crop dialog, the Fetch-from-URL dialog, the
  // conflict-gate banner, the Revert row (all display:none until a user
  // action opens them), <option> elements, every hover / focus /
  // disabled state, and the POPULATED Logo and Banner state (current image
  // on the checkered background, the dimensions/size line, enabled Crop and
  // Delete): the fixture seeds neither, so those kinds are measured empty. ':visible' plus 'owns a text node' skips them, so a
  // green result here says nothing about those surfaces.
  const names = await page.locator('#artwork-modal *:visible').evaluateAll((els) => els
    .filter((e) => [...e.childNodes].some((n) => n.nodeType === 3 && n.textContent.trim()))
    .map((e, i) => {
      e.setAttribute('data-sw-paint-probe', String(i));
      return `${e.tagName.toLowerCase()} ${JSON.stringify(e.textContent.trim().slice(0, 30))}`;
    }));
  // Precondition: the sweep must reach the header, the tab labels, the
  // provider banner and the kind's cards or slot. A count far below this
  // means a surface failed to render, not that the page is clean.
  expect(names.length, `sweep found only ${names.length} text elements`).toBeGreaterThanOrEqual(20);
  for (const needle of [...k.needles, 'Not searched', 'could not be']) {
    expect(names.some((n) => n.includes(needle)), `sweep must include ${needle}`).toBe(true);
  }

  // Floor is 5.0, not the 4.5 AA minimum: Linux Firefox in CI paints thin
  // small text about 1.0 lower than macOS, so a local 4.6 is not safe. The
  // old text-gray-500 secondary text painted 4.70 here in the light theme.
  const FLOOR = 5.0;
  const failures = [];
  let lowest = Infinity;
  let lowestName = '';
  for (let i = 0; i < names.length; i++) {
    const el = page.locator(`[data-sw-paint-probe="${i}"]`);
    await el.evaluate((e) => e.scrollIntoView({ block: 'center' }));
    const ratio = await renderedContrast(page, el);
    if (ratio < lowest) {
      lowest = ratio;
      lowestName = names[i];
    }
    if (ratio < FLOOR) failures.push(`${names[i]} ${ratio.toFixed(2)}:1`);
  }
  console.log(`CONTRAST ${k.kind} ${theme}: ${names.length} elements, lowest ${lowest.toFixed(2)} (${lowestName})`);
  expect(failures, `${failures.length} modal element(s) painted under ${FLOOR}:1 (${k.kind}, ${theme}):\n${failures.join('\n')}`).toEqual([]);
}
