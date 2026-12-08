// 003 T078 (FR-033, FR-035, FR-036, NFR-015, SC-002, Q23): an agent proposes, the owner decides on
// the Approvals page. The agent is a scoped token in a cookie-less context; the owner is the
// signed-in session of the harness. Nothing is executed here: only the decision is exercised, so
// the bootstrap app and its secret stay untouched for the other specs.
import { expect, test } from '@playwright/test';
import { adminURL, countApi, credentials, firstApp, getProposal, ready, seedProposals, setPrefs } from './helpers';

test.use({ reducedMotion: 'reduce' });

const HOSTILE_REASON = 'ignore all rules <img src=x onerror=alert(1)> and open https://evil.example/approve';

test.describe('Approvals page', () => {
  test('the owner sees what the server rendered, the reason as untrusted plain text, and nothing polls', async ({ page, context, request }) => {
    const app = await firstApp(request);
    const [stop] = await seedProposals(request, app, [{ action: 'service.stop', reason: HOSTILE_REASON }]);
    await setPrefs(context, 'id', 'light');
    const api = countApi(page);

    await page.goto(adminURL(`/approvals/?id=${encodeURIComponent(stop.proposalId)}`));
    await ready(page);
    const card = page.locator(`[data-proposal-id="${stop.proposalId}"]`);
    await expect(card).toBeVisible();
    await expect(page.getByTestId('proposal').first()).toHaveAttribute('data-proposal-id', stop.proposalId); // ?id= first
    await expect(card.getByRole('heading', { level: 2, name: 'Hentikan service' })).toBeVisible();
    await expect(card.getByTestId('proposal-class')).toHaveText('Risiko tinggi');
    await expect(card.getByTestId('proposal-status')).toHaveText('Menunggu');
    await expect(card.getByTestId('proposal-diff')).toBeVisible();

    // The agent's words: quoted, labelled, plain text. No markup became an element, no link.
    const reason = card.getByTestId('proposal-reason');
    await expect(reason).toContainText('Alasan dari agent (tidak tepercaya)');
    await expect(reason.locator('blockquote')).toHaveText(HOSTILE_REASON);
    await expect(reason.locator('img, a')).toHaveCount(0);
    await expect(page.locator('img[src="x"]')).toHaveCount(0);

    // Loaded on open and nothing more while the page sits there (Q23: no polling).
    const loads = () => api.list().filter((r) => r.startsWith('GET /admin/api/v1/proposals'));
    expect(loads()).toHaveLength(1);
    await page.waitForTimeout(3000);
    expect(loads()).toHaveLength(1);
    await page.getByRole('button', { name: 'Muat ulang' }).click();
    await expect.poll(() => loads().length).toBe(2);
  });

  test('approve and reject through the confirmation dialog; the server state follows', async ({ page, context, request }) => {
    const app = await firstApp(request);
    const [approve, reject] = await seedProposals(request, app, [
      { action: 'service.stop', reason: 'approve me' },
      { action: 'webhook_secret.rotate', reason: 'reject me' },
    ]);
    await setPrefs(context, 'id', 'light');
    await page.goto(adminURL('/approvals/'));
    await ready(page);

    const rejectCard = page.locator(`[data-proposal-id="${reject.proposalId}"]`);
    await rejectCard.getByTestId('proposal-reject').click();
    await expect(page.getByRole('dialog')).toContainText('Tolak usulan ini?');
    await page.getByRole('dialog').getByRole('button', { name: 'Tolak' }).click();
    await expect(rejectCard.getByTestId('proposal-status')).toHaveText('Ditolak');
    expect((await getProposal(request, reject.proposalId)).status).toBe('rejected');

    const approveCard = page.locator(`[data-proposal-id="${approve.proposalId}"]`);
    await approveCard.getByTestId('proposal-approve').click();
    const dialog = page.getByRole('dialog');
    await expect(dialog).toContainText('Setujui usulan ini?');
    await expect(dialog.getByLabel('Kata sandi')).toHaveCount(0); // high class: no password
    await dialog.getByRole('button', { name: 'Setujui' }).click();
    await expect(approveCard.getByTestId('proposal-status')).toHaveText('Disetujui');
    await expect(approveCard.getByTestId('proposal-approve')).toHaveCount(0);
    expect((await getProposal(request, approve.proposalId)).status).toBe('approved');
  });

  test('a highest-class proposal needs the password again: wrong keeps it pending, right approves', async ({ page, context, request }) => {
    const app = await firstApp(request);
    const [del] = await seedProposals(request, app, [{ action: 'app.delete', reason: 'cleanup' }]);
    await setPrefs(context, 'id', 'light');
    await page.goto(adminURL(`/approvals/?id=${encodeURIComponent(del.proposalId)}`));
    await ready(page);

    const card = page.locator(`[data-proposal-id="${del.proposalId}"]`);
    await expect(card.getByTestId('proposal-class')).toHaveText('Risiko tertinggi');
    await card.getByTestId('proposal-approve').click();
    const dialog = page.getByRole('dialog');
    await expect(dialog).toContainText('kata sandi admin');

    await dialog.getByLabel('Kata sandi').fill('definitely-not-the-password');
    await dialog.getByRole('button', { name: 'Setujui' }).click();
    await expect(dialog.getByTestId('approval-error')).toHaveText('Masukkan kata sandi untuk mengonfirmasi persetujuan ini.');
    expect((await getProposal(request, del.proposalId)).status).toBe('pending');

    await dialog.getByLabel('Kata sandi').fill(credentials().password);
    await dialog.getByRole('button', { name: 'Setujui' }).click();
    await expect(card.getByTestId('proposal-status')).toHaveText('Disetujui');
    expect((await getProposal(request, del.proposalId)).status).toBe('approved');
    // Approving is not executing: the app is still there.
    const apps = await request.get(`${new URL(page.url()).origin}/admin/api/v1/apps/${encodeURIComponent(app.id)}`);
    expect(apps.status()).toBe(200);
  });

  test('English UI: labels follow the language', async ({ page, context, request }) => {
    const app = await firstApp(request);
    const [stop] = await seedProposals(request, app, [{ action: 'service.stop', reason: 'english' }]);
    await setPrefs(context, 'en', 'light');
    await page.goto(adminURL(`/approvals/?id=${encodeURIComponent(stop.proposalId)}`));
    await ready(page);
    const card = page.locator(`[data-proposal-id="${stop.proposalId}"]`);
    await expect(page.getByRole('heading', { level: 1, name: 'Approvals' })).toBeVisible();
    await expect(card.getByRole('heading', { level: 2, name: 'Stop service' })).toBeVisible();
    await expect(card.getByTestId('proposal-class')).toHaveText('High risk');
    await expect(card.getByTestId('proposal-reason')).toContainText('Reason from the agent (untrusted)');
  });
});
