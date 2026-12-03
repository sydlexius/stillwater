// contrast-artwork-modal-primary-logo.spec.js - artwork modal a11y scan and
// painted-contrast sweep for the Primary and Logo kinds, plus the
// unavailable-image placeholder pair.
//
// Surface: the artwork modal opened on a SEEDED artist's detail page (#3475),
// in both themes. Primary and Backdrops are measured populated; Logo and Banner
// in their EMPTY state only (the fixture seeds neither). The fixture and every
// page step and assertion are shared with the sibling modal spec file through
// helpers/contrast-artwork-modal.js; the test() calls stay here.
//
// Split out of the former contrast.spec.js (#3665) so no single spec file sets
// the a11y CI floor; test titles are unchanged. Runs axe-core via
// @axe-core/playwright against an ephemeral Stillwater server (the `make
// test-a11y` target boots it). wcag2a + wcag2aa + color-contrast are ALL
// enabled (real CSS).
//
// Auth: a single login happens once in global-setup.js; the session is loaded
// into every test context via `use.storageState` (playwright.config.js).

import { test } from 'playwright/test';

import {
  kindOf, placeholderBody, scanBody, sweepBody, useArtworkModalFixture,
} from './helpers/contrast-artwork-modal.js';
import { useContrastHooks } from './helpers/contrast-hooks.js';

useContrastHooks();

test.describe('artwork modal', () => {
  const fixture = useArtworkModalFixture();

  for (const theme of ['dark', 'light']) {
    test(`artwork modal unavailable-image placeholder paints at AA (${theme})`, async ({ page }) => {
      await placeholderBody(fixture(), page, theme);
    });
  }

  for (const k of ['primary', 'logo'].map(kindOf)) {
    for (const theme of ['dark', 'light']) {
      test(`artwork modal passes a11y scan (${k.kind}, ${theme})`, async ({ page }) => {
        await scanBody(fixture(), page, k, theme);
      });

      test(`artwork modal text paints at AA (${k.kind}, ${theme})`, async ({ page }) => {
        await sweepBody(fixture(), page, k, theme);
      });
    }
  }
});
