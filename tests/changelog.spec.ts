// Addendum 003-C (T134, FR-C02, FR-C03, SC-C01, NFR-C02): the Change logs page against the real
// server. The harness stamps the binary with a git-describe style version (see
// playwright/global-setup.js), so the notes embedded in it must mark that release "Terpasang".
import { expect, test } from '@playwright/test';
import path from 'node:path';
import { adminURL, baseURL, countApi, ready, setPrefs } from './helpers';

test.use({ reducedMotion: 'reduce' });

const PROOF = path.resolve(__dirname, '..', 'reference', 'proof', '003', 'T134-changelog.png');

test.describe('changelog: the Change logs page', () => {
  test('shows the release notes, marks the installed version and loads on open only', async ({ page, context, request }) => {
    await setPrefs(context, 'id', 'light');
    const api = countApi(page);

    await page.goto(adminURL('/changelog/'));
    await ready(page);

    await expect(page.getByRole('heading', { level: 1, name: 'Change logs' })).toBeVisible();
    const cards = page.getByTestId('changelog-entry');
    expect(await cards.count()).toBeGreaterThanOrEqual(1);
    await expect(cards.first().getByRole('heading', { level: 2 })).toHaveText(/^v\d+\.\d+\.\d+$/);

    // The binary is stamped v1.18.0-3-gabc1234: exactly one card is the installed one.
    const installed = page.getByTestId('changelog-installed');
    await expect(installed).toHaveCount(1);
    await expect(installed).toHaveText('Terpasang');
    await expect(page.locator('[data-current="true"]')).toHaveAttribute('data-version', 'v1.18.0');

    // Markup in the notes never became an element; no link leaves the page (FR-C05).
    await expect(page.getByTestId('changelog-page').locator('script, img, iframe, a')).toHaveCount(0);

    // The sidebar item leads here.
    await expect(page.getByRole('navigation', { name: 'Navigasi utama' }).getByRole('link', { name: 'Change logs' })).toHaveAttribute('aria-current', 'page');

    // Loaded when the page opened and nothing more while it sits there.
    const loads = () => api.list().filter((r) => r.startsWith('GET /admin/api/v1/changelog'));
    expect(loads()).toHaveLength(1);
    await page.waitForTimeout(1500);
    expect(loads()).toHaveLength(1);

    // The same data through the API (curl-style proof of SC-C01), newest first, one current.
    const res = await request.get(`${baseURL()}/admin/api/v1/changelog?limit=100`);
    expect(res.status()).toBe(200);
    const body = (await res.json()) as { entries: { version: string; current: boolean }[] };
    expect(body.entries.filter((e) => e.current).map((e) => e.version)).toEqual(['v1.18.0']);

    await page.screenshot({ path: PROOF, fullPage: true });
  });

  test('English UI: the marker and the change types follow the language', async ({ page, context }) => {
    await setPrefs(context, 'en', 'dark');
    await page.goto(adminURL('/changelog/'));
    await ready(page);
    await expect(page.getByTestId('changelog-installed')).toHaveText('Installed');
    await expect(page.getByRole('heading', { level: 1, name: 'Change logs' })).toBeVisible();
    await expect(page.getByText('Added').first()).toBeVisible();
  });
});
