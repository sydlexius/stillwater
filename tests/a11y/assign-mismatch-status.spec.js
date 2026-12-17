// assign-mismatch-status.spec.js - a stale backdrop assign answers 412 and the
// browser treats it as a plain error (#3704), while a genuine paused-writes 409
// keeps the artwork modal's gate banner.
//
// Scope: the page's own error listeners (the layout's htmx:responseError toast
// and the artwork modal's 409 banner), driven by a stand-in assign button
// inside the open modal. No page mounts the platform backdrops panel today, the
// stand-in omits the real button's hx-vals and hx-confirm, and the endpoint is
// mocked with page.route. The 412 body, headers and no-write guarantee are
// covered by the Go tests, not here.
//
// Fixture: seed-google-images-link.js scans one artist (the detail page and
// its artwork modal need one). The harness boots an empty database, so the
// artist is built in beforeAll.

import { test, expect } from 'playwright/test';

import { disableTransitions } from './helpers/settle.js';
import { seedGoogleImagesLinkArtist } from './helpers/seed-google-images-link.js';

const STALE = 'The images on the media server changed since this page loaded, so nothing was assigned. Reload the page and try again.';
const ASSIGN = '**/api/v1/artists/*/images/fanart/*/assign';
const BANNER = '#artwork-gate-banner';
const TOASTS = '#error-toast-container > *';
const BTN = '#test-assign';

let artistId;

test.beforeAll(async ({ request }) => {
  artistId = await seedGoogleImagesLinkArtist(request);
});
test.beforeEach(async ({ page }) => { await disableTransitions(page); });

/**
 * Opens the artwork modal and puts an assign button inside its body, wired the
 * way the panel's button is (hx-post, hx-swap="none"). Resolves once the editor
 * has loaded, so a later body swap cannot remove the button.
 */
async function openModalWithAssignButton(page) {
  await page.goto(`/artists/${artistId}`);
  await page.waitForLoadState('load');
  await page.evaluate(() => window.swArtworkModal.open('backdrops'));
  await expect(page.locator('#artwork-modal'), 'precondition: modal open').toBeVisible();
  await expect(page.locator('#artwork-modal-body'), 'precondition: editor loaded').toContainText('Fanart Gallery');
  await page.evaluate(([id, sel]) => {
    const btn = document.createElement('button');
    btn.id = sel.slice(1);
    btn.type = 'button';
    btn.textContent = 'Assign';
    btn.setAttribute('hx-post', `/api/v1/artists/${id}/images/fanart/1/assign`);
    btn.setAttribute('hx-swap', 'none');
    document.getElementById('artwork-modal-body').appendChild(btn);
    window.htmx.process(btn);
    // Count swaps: an error answer must swap nothing.
    window.__swaps = 0;
    document.body.addEventListener('htmx:afterSwap', () => { window.__swaps++; });
  }, [artistId, BTN]);
  await expect(page.locator(BTN), 'precondition: assign button inside the modal').toBeVisible();
}

function answerWith(page, status, body) {
  return page.route(ASSIGN, (route) => route.fulfill({
    status,
    contentType: 'application/json',
    body: JSON.stringify(body),
  }));
}

test('412: one error toast with the server message, no gate banner, no swap or reload', async ({ page }) => {
  await openModalWithAssignButton(page);
  await answerWith(page, 412, { error: STALE });
  let navigations = 0;
  page.on('framenavigated', () => { navigations++; });
  await page.evaluate((sel) => { document.querySelector(sel).__sameNode = true; }, BTN);

  await page.locator(BTN).click();

  await expect(page.locator(TOASTS)).toHaveCount(1);
  await expect(page.locator(TOASTS).first()).toHaveText(new RegExp(STALE.slice(0, 40)));
  await expect(page.locator(BANNER), 'a stale image is not a paused-writes block').toBeHidden();
  expect(await page.evaluate(() => window.__swaps), 'nothing may be swapped').toBe(0);
  expect(navigations, 'the page must not navigate or reload after the error').toBe(0);
  await expect(page.locator(BTN), 'the panel must stay in place').toBeVisible();
  expect(await page.evaluate((sel) => document.querySelector(sel).__sameNode, BTN), 'the very same node, not a re-render').toBe(true);
  await expect(page.locator('#artwork-modal-body')).toContainText('Fanart Gallery');
});

test('409: a genuine write block still shows the gate banner with its reason', async ({ page }) => {
  await openModalWithAssignButton(page);
  await answerWith(page, 409, { error: 'image_write_blocked', axis: 'image', reason: 'writes paused for test', ledger: {} });

  await page.locator(BTN).click();

  await expect(page.locator(BANNER)).toBeVisible();
  await expect(page.locator('#artwork-gate-reason')).toHaveText('writes paused for test');
});
