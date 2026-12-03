// contrast-hooks.js - the two file-wide hooks shared by the contrast spec files
// (contrast.spec.js and the contrast-artwork-modal-* files, #3665).

import { test } from 'playwright/test';

import { disableTransitions } from './settle.js';
import { restorePersistedTheme } from './axe.js';

// Disable CSS transitions/animations so axe reads SETTLED colors (see
// helpers/settle.js): a synchronous getComputedStyle taken right after a theme
// flip can otherwise sample a mid-transition blended color and report a FALSE
// contrast failure even though the settled page is AA-compliant. Test-
// measurement only -- production theme switching is unchanged.
//
// Restore the SERVER-SIDE theme after every test. Tests that exercise the real
// toggle path persist their change, and spec files run in alphabetical order,
// so an unrestored light theme becomes the starting state for every later file
// and breaks scans that never touched the theme.
export function useContrastHooks() {
  test.beforeEach(async ({ page }) => {
    await disableTransitions(page);
  });
  test.afterEach(async ({ page }) => {
    await restorePersistedTheme(page);
  });
}
