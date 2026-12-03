// contrast.spec.js - Playwright a11y smoke set.
//
// Runs axe-core via @axe-core/playwright against an ephemeral Stillwater
// server (the `make test-a11y` target boots it). This tier catches computed-
// style violations -- especially color-contrast -- that jsdom cannot detect.
//
// Surfaces covered:
//   1. Dashboard (/next/)         - stat cards always visible, no interaction
//   2. Bulk-action bar            - artists list, strip visible at page load
//   3. Prefs drawer               - open via the prefs button on any next/ page
//   4. /next/settings             - dark and light mode
//
// The artwork modal surface (a seeded artist, all four kinds, axe scan +
// painted-contrast sweep) used to be section 3 here. It was ~195s of this
// file's ~218s on firefox and one file cannot be split across CI shards, so
// it moved to contrast-artwork-modal-primary-logo.spec.js and
// contrast-artwork-modal-banner-backdrops.spec.js (#3665), sharing
// helpers/contrast-artwork-modal.js. Test titles are unchanged.
//
// Auth: beforeAll authenticates once via the API (setup + login) and stores
// the session cookie in Playwright's storageState for all tests.
//
// a11y rules: wcag2a + wcag2aa + color-contrast are ALL enabled here (real CSS).

import { test, expect } from 'playwright/test';

import { buildAxeBuilder, formatViolations, applyTheme } from './helpers/axe.js';
import { useContrastHooks } from './helpers/contrast-hooks.js';
import { assertOnlyKnownViolations } from './helpers/known-violations.js';

// Auth: a single login happens once in global-setup.js; the session is loaded
// into every test context via `use.storageState` (playwright.config.js), so no
// per-file login or per-test cookie injection is needed here.

// File-wide hooks: disable CSS transitions/animations so axe reads SETTLED
// colors, and restore the server-side theme after every test (both explained
// on useContrastHooks in helpers/contrast-hooks.js).
useContrastHooks();

// ---------------------------------------------------------------------------
// Helper: build an AxeBuilder scan scoped to the target rules.
//
// We run wcag2a + wcag2aa which includes:
//   - color-contrast (4.5:1 normal text, 3:1 large/UI components)
//   - button-name, label, aria-* rules (same as the jsdom tier)
//
// Exclusions:
//   - 'html-has-lang': templ generates <html lang="..."> -- suppressed here in
//     case fixtures load without the full layout; the browser tier is about
//     contrast, not structural completeness.
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// 1. Dashboard (/next/) - stat cards
// ---------------------------------------------------------------------------

test('dashboard stat cards pass a11y scan', async ({ page }) => {
  await page.goto('/next/');
  // Wait for the header strip (stat cards) to be present.
  await page.waitForSelector('.sw-next-header-strip', { timeout: 10_000 });

  const results = await buildAxeBuilder(page).analyze();
  // Allows ONLY the tracked #2875 timestamp contrast defect; anything else
  // still fails, and the allowance itself fails once #2875 is fixed. See
  // helpers/known-violations.js for why this is not an axe exclude.
  assertOnlyKnownViolations(expect, results.violations, 'Dashboard', formatViolations);
});

// ---------------------------------------------------------------------------
// 2. Bulk-action bar (artists list, /next/artists?view=grid)
//
// Grid view (contextual=false) renders #bulk-action-bar without the
// sw-next-bulk-strip-contextual class, so the strip is always visible.
// Default table view (contextual=true) hides the strip via
// display:none until a row is selected -- waitForSelector would time out
// on an empty ephemeral DB with no rows to select.
// ---------------------------------------------------------------------------

test('bulk-action bar passes a11y scan', async ({ page }) => {
  await page.goto('/next/artists?view=grid');
  // Grid view: #bulk-action-bar is always visible (no contextual hide).
  await page.waitForSelector('#bulk-action-bar', { timeout: 10_000 });

  // Scope the scan to the toolbar region for focused contrast coverage.
  const results = await buildAxeBuilder(page)
    .include('#bulk-action-bar')
    .analyze();
  expect(
    results.violations,
    `Bulk-bar a11y violations:\n${formatViolations(results.violations)}`,
  ).toHaveLength(0);
});

// ---------------------------------------------------------------------------
// 3. Prefs drawer
// ---------------------------------------------------------------------------

test('prefs drawer passes a11y scan', async ({ page }) => {
  await page.goto('/next/');
  // 'networkidle' never completes while the SSE event stream is live.
  await page.waitForLoadState('load');

  // Open the drawer through the real trigger (the sidebar Preferences link,
  // which the Ctrl+, shortcut also routes to). Both are hard requirements: a
  // missing trigger or a drawer that never opens fails the test rather than
  // skipping it (#3475).
  const trigger = page.locator('[data-sw-prefs-trigger]:visible').first();
  await expect(trigger, 'prefs trigger must exist').toBeVisible();
  await trigger.click();

  // The drawer is lazy-mounted over HTMX on first open and is open once its
  // aria-hidden flips to "false".
  const drawer = page.locator('#sw-prefs-drawer');
  // waitFor() first: until HTMX mounts it the drawer does not exist, and an
  // expect() polling an absent element crashes the axe scan below under
  // Playwright 1.65 Firefox (see buildAxeBuilder in helpers/axe.js; expected
  // to be fixed in a future Firefox roll in Playwright, microsoft/playwright#43967,
  // Mozilla bug 2090055).
  await drawer.waitFor({ state: 'attached', timeout: 10_000 });
  await expect(drawer, 'prefs drawer must open').toHaveAttribute('aria-hidden', 'false', { timeout: 10_000 });

  const results = await buildAxeBuilder(page)
    .include('.sw-prefs-drawer')
    .analyze();
  expect(
    results.violations,
    `Prefs drawer a11y violations:\n${formatViolations(results.violations)}`,
  ).toHaveLength(0);
});

// ---------------------------------------------------------------------------
// 4. /next/settings (dark mode)
//
// Settings is the primary surface for M55 #1339. This test verifies the
// fully-rendered settings rail + pane in DARK mode. Light-mode contrast
// regressions are caught by static-analysis snapshots; dark is where the
// reused stable bodies carry inverted-muted and blue-ink debt fixed in #1339.
//
// Dark mode is activated by driving the app's OWN theme path
// (window.swPreferences.applySingle), never by adding the .dark class directly.
//
// WHY THAT MATTERS -- this test reported a false contrast failure for exactly
// that reason (#2872). preferences.js keeps an inline --sw-glass-bg on :root
// whose COLOUR is theme-dependent: the bg_opacity branch reads
// classList.contains('dark') at the moment it runs and writes rgba(30,41,59,a)
// or rgba(255,255,255,a) to match. An inline style on :root outranks both
// theme scopes.
//
// The old form here added the class with a raw classList.add, which fires no
// preference change, so nothing re-ran that branch. The page ended up
// half-themed: .dark applied, but the LIGHT glass value still pinned inline.
// axe then correctly reported dark-theme text (#f3f4f6, #9ca3af, ...) against
// a light surface (#dbdcdf) at ratios as bad as 1.07:1 -- a real violation of
// a state no user can reach, on a page that is fine in both actual themes.
//
// Measured at the moment of the scan: running animations 0, readyState
// complete, opacity 1 -- so this was never a fade/settling race, which is what
// the retry-flakiness made it look like.
//
// applySingle is the documented apply-without-persist entry point, and it
// re-applies bg_opacity after toggling the class, so the class and the inline
// token stay consistent. emulateMedia stays because the 'system' branch
// resolves through matchMedia.
// ---------------------------------------------------------------------------

test('/next/settings passes a11y scan in dark mode', async ({ page }) => {
  // Force dark-mode media query so preferences.js resolves 'system' as dark.
  await page.emulateMedia({ colorScheme: 'dark' });

  await page.goto('/next/settings');
  await page.waitForSelector('.sw-next-settings-pane', { timeout: 10_000 });

  await applyTheme(expect, page, 'dark');

  const results = await buildAxeBuilder(page).analyze();
  expect(
    results.violations,
    `/next/settings dark-mode a11y violations:\n${formatViolations(results.violations)}`,
  ).toHaveLength(0);
});

// ---------------------------------------------------------------------------
// 4b. /next/settings (light mode)
//
// Pairs with the dark spec above and with item 1 (rail glass surface): the
// light spec only goes green once the rail has a legible frosted surface above
// the ambient backdrop (WCAG 1.4.3 on the rail group labels / items).
//
// Light mode is activated via the real sidebar theme toggle so the full
// preference path is exercised (swPreferences.set -> applySingle -> classList):
//   (a) Seed the preference to 'dark' so cycleTheme() deterministically lands
//       on 'light' (dark -> light is step 1 in the ORDER cycle).
//   (b) Call window.swSidebar.cycleTheme() -- the same call the sidebar button
//       uses -- which drives swPreferences.set('theme', 'light') synchronously.
//   (c) waitForFunction confirms the .dark class is absent before scanning so
//       there is no axe/DOM race.
// ---------------------------------------------------------------------------

test('/next/settings passes a11y scan in light mode', async ({ page }) => {
  await page.goto('/next/settings');
  await page.waitForSelector('.sw-next-settings-pane', { timeout: 10_000 });

  // Switch to light via the real sidebar theme toggle (not classList forcing).
  // Wait for the sidebar JS to be wired first: cycleTheme() silently no-ops if
  // swSidebar isn't ready yet, which on a slow/loaded runner leaves the theme
  // stuck on dark and the scan never reaches light mode (a pre-existing flake
  // that only surfaces now that the suite actually reaches this test). Seed to
  // 'dark' so one cycleTheme() call deterministically lands on 'light'.
  await page.waitForFunction(
    () => !!(window.swPreferences && window.swSidebar
      && typeof window.swSidebar.cycleTheme === 'function'),
    { timeout: 10_000 },
  );
  // cycleTheme() runs swPreferences.set() synchronously, including the
  // glass/opacity token recompute, so page.evaluate() only returns once the
  // DOM mutation is already applied. That evaluate call has no timeout of its
  // own, though: under CPU starvation it can block the page's event loop long
  // enough to consume the whole 60s test timeout before the settle wait below
  // ever arms (root cause of #2223). Race it against a short deadline so a
  // starved run fails fast, feeding a retry, instead of riding to the global
  // timeout.
  // Track the evaluate promise and the race's timer independently: if the
  // timeout wins, the evaluate call is still running against a page that may
  // close during retry teardown. Attach a no-op catch so that later
  // rejection ("Target closed") never surfaces as an unhandled rejection, and
  // clearTimeout the timer in a finally so it can't fire after the race has
  // already settled.
  const themeTogglePromise = page.evaluate(() => {
    window.swPreferences.set('theme', 'dark');
    window.swSidebar.cycleTheme();
  });
  themeTogglePromise.catch(() => {});
  let themeToggleTimeoutId;
  try {
    await Promise.race([
      themeTogglePromise,
      new Promise((_, reject) => {
        themeToggleTimeoutId = setTimeout(
          () => reject(new Error('theme-toggle evaluate did not return within 5s (CPU-starved run)')),
          5_000,
        );
      }),
    ]);
  } finally {
    clearTimeout(themeToggleTimeoutId);
  }
  // Single bounded settle poll: the theme swap is synchronous, so this
  // confirms it landed rather than waiting out a fixed sleep.
  await page.waitForFunction(
    () => !document.documentElement.classList.contains('dark'),
    { timeout: 5_000 },
  );

  const results = await buildAxeBuilder(page).analyze();
  expect(
    results.violations,
    `/next/settings light-mode a11y violations:\n${formatViolations(results.violations)}`,
  ).toHaveLength(0);
});


// ---------------------------------------------------------------------------
// Helper: format violations for assertion messages.
// ---------------------------------------------------------------------------
