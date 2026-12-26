import { expect, test } from '@playwright/test';

test('PostgreSQL differences filter by SQL form and support', async ({ page }) => {
  await page.goto('./docs/reference/postgresql/');
  const feature = page.getByRole('link', { name: 'UPDATE FROM', exact: true });
  const search = page.getByRole('searchbox', { name: 'Find a feature' });
  const support = page.getByRole('combobox', { name: 'Support' });
  await search.fill('update from');
  await support.selectOption('Supported');
  await expect(feature).toBeVisible();
  await support.selectOption('Unsupported');
  await expect(feature).toHaveCount(0);
  await search.fill('unmatchedexample');
  await expect(page.getByText(/No matches\. Try a shorter/)).toBeVisible();
  await page.getByRole('button', { name: 'Clear filters' }).click();
  await expect(search).toHaveValue('');
  await expect(support).toHaveValue('');
  await feature.click();
  await expect(page).toHaveURL(/\/docs\/reference\/statements\/update\/$/);
});
