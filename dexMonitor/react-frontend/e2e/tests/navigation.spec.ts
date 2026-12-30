import { test, expect, gotoAndWaitForData } from '../fixtures/base-fixture';

test.describe('Tab URLs', () => {
  test('the default URL opens dex Monitor, and tabs work with the back button', async ({ page }) => {
    await gotoAndWaitForData(page);
    await expect(page.getByRole('link', { name: 'dex Monitor' })).toHaveAttribute('aria-current', 'page');

    await page.getByRole('link', { name: 'Trading Accounts', exact: true }).click();
    await expect(page).toHaveURL(/\/#\/trading-accounts$/);
    await expect(page.getByTestId('trading-accounts-panel')).toBeVisible();

    await page.goBack();
    await expect(page.getByTestId('live-offers-row').first()).toBeVisible();
    await expect(page.getByTestId('trading-accounts-panel')).toHaveCount(0);
  });

  test('a deep link opens its tab and survives a reload', async ({ page }) => {
    await page.goto('/#/trading-accounts');
    await expect(page.getByTestId('trading-accounts-panel')).toBeVisible();
    await page.reload();
    await expect(page.getByTestId('trading-accounts-panel')).toBeVisible();
  });
});
