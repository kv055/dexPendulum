import { test, expect, gotoAndWaitForData } from '../fixtures/base-fixture';
import { EDITION_META_NAME } from '../../src/edition';

test.describe('Resources (public edition)', () => {
  test.beforeEach(async ({ page }) => {
    // dexMonitor injects this meta tag when PUBLIC_EDITION=true; mimic it on the dev server.
    await page.route(url => url.pathname === '/', async route => {
      const response = await route.fetch();
      const html = (await response.text()).replace('<head>', `<head><meta name="${EDITION_META_NAME}" content="public">`);
      await route.fulfill({ response, body: html });
    });
  });

  test('shows the About and DEX Ecosystem pages', async ({ page }) => {
    await gotoAndWaitForData(page);
    await page.getByRole('button', { name: 'Resources', exact: true }).click();

    await expect(page.getByText(/public preview deployment of dexPendulum/)).toBeVisible();
    await expect(page.getByRole('link', { name: 'dexPendulum on GitHub' })).toHaveAttribute('href', 'https://github.com/kv055/dexPendulum');
    if (process.env.RESOURCES_SHOT_DIR) await page.screenshot({ path: `${process.env.RESOURCES_SHOT_DIR}/about.png` });

    await page.getByRole('tab', { name: 'DEX Ecosystem' }).click();
    for (const name of ['Bisq', 'Bisq 2 · Bisq Easy', 'RoboSats', 'Mostro', 'Hodl Hodl', 'Peach']) {
      await expect(page.getByRole('article', { name, exact: true })).toBeVisible();
    }
    if (process.env.RESOURCES_SHOT_DIR) await page.screenshot({ path: `${process.env.RESOURCES_SHOT_DIR}/ecosystem.png`, fullPage: true });
  });
});
