import { expect, test } from '@playwright/test';
import { readFile } from 'node:fs/promises';

test('reset retries a failed sample download', async ({ page }) => {
  await page.route('**/issue-tracker.sql', (route) => route.fulfill({ status: 503 }), { times: 1 });
  await page.goto('./docs/reference/statements/select/');
  await expect(page.getByTestId('result-error')).toContainText('Cannot load issue tracker (503)');
  await expect(page.getByTestId('run-button')).toBeDisabled();
  await page.getByTestId('reset-button').click();
  await expect(page.getByTestId('result-rows').locator('tr')).toHaveCount(5);
});

test('the issue tracker download matches the schema and panels start independently', async ({
  page
}) => {
  await page.goto('./docs/sample-database/');
  const link = page.getByRole('link', { name: 'Download issue-tracker.sql' });
  const response = await page.request.get(await link.evaluate((a: HTMLAnchorElement) => a.href));
  const sql = await readFile('static/issue-tracker.sql', 'utf8');
  expect(await response.text()).toBe(sql);

  const tables = [...sql.matchAll(/CREATE TABLE (\w+) \(\n([^)]+)\);/g)];
  expect(tables.length).toBe(13);
  for (const [, name, definition] of tables) {
    const columns = definition!
      .trim()
      .split(',\n')
      .map((line) => line.trim().split(' ')[0]);
    await expect(page.locator('tr#' + name + ' td')).toHaveText(columns.join(', '));
  }
  await page.getByRole('combobox', { name: 'Show connections for' }).selectOption('dependencies');
  await expect(page.getByText('blocker_id → issues.id', { exact: true })).toBeVisible();

  const dashboard = page.locator('[data-demo="trackerDashboard"]');
  const details = page.locator('[data-demo="trackerDetails"]');
  await dashboard.scrollIntoViewIfNeeded();
  const counts = dashboard.getByTestId('result-rows').locator('td:nth-child(2)');
  const expected = ['3', '1', '1', '0', '0', '0', '0'];
  await expect(counts).toHaveText(expected);
  await dashboard.getByTestId('sql-input').fill('DELETE FROM issues RETURNING id');
  await dashboard.getByTestId('run-button').click();
  await expect(dashboard.getByTestId('result-rows').locator('tr')).toHaveCount(20);
  await details.scrollIntoViewIfNeeded();
  await expect(details.getByTestId('result-rows').locator('tr')).toHaveCount(3);
  await expect(details.getByTestId('result-rows')).toContainText('Document dashboard refresh');
  await details.getByTestId('sql-input').fill('SELECT count(*) FROM issues');
  await details.getByTestId('run-button').click();
  await expect(details.getByTestId('result-rows')).toHaveText('20');
  await dashboard.getByTestId('reset-button').click();
  await expect(counts).toHaveText(expected);
});
