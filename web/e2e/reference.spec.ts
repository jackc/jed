import { expect, test } from '@playwright/test';

test('docs search opens an indexed command under the deployment prefix', async ({ page }) => {
  await page.goto('./docs/');
  await page.getByTestId('search-input').fill('leakproof');
  await page
    .getByTestId('search-results')
    .locator('a[href*="/docs/reference/statements/create-function/"]')
    .click();
  await expect(page.locator('article h1')).toHaveText('CREATE FUNCTION');
});

test('browse by category, find an alias and follow it to the canonical command', async ({
  page
}) => {
  await page.goto('./docs/reference/statements/');
  const index = page.getByTestId('reference-index');
  await index.getByRole('checkbox').check();
  await expect(index.getByRole('heading', { name: 'Transactions' })).toBeVisible();
  await index.getByRole('searchbox').fill('start transaction');
  await index.getByRole('link', { name: /^START TRANSACTION/ }).click();
  await expect(page.locator('h1')).toHaveText('BEGIN');
  await expect(page.getByTestId('result-rows')).toContainText('dashboard refresh');
  await page.getByRole('link', { name: 'ROLLBACK', exact: true }).click();
  await expect(page.locator('h1')).toHaveText('ROLLBACK');
  await expect(page.getByTestId('sql-input')).toHaveValue(/ROLLBACK;/);
  await expect(page.getByTestId('result-rows')).toHaveText('3');
});

test('a filter set before the page loads its scripts survives', async ({ page }) => {
  let release = () => {};
  const held = new Promise<void>((resolve) => (release = resolve));
  await page.route('**/_app/**/*.js', async (route) => {
    await held;
    await route.continue();
  });
  await page.goto('./docs/reference/statements/', { waitUntil: 'commit' });
  const index = page.getByTestId('reference-index');
  await index.getByRole('checkbox').check();
  await index.getByRole('searchbox').fill('start transaction');
  release();
  await expect(index.getByRole('heading', { name: 'Transactions' })).toBeVisible();
  await expect(index.getByRole('checkbox')).toBeChecked();
  await expect(index.getByRole('searchbox')).toHaveValue('start transaction');
});

test('SQL keyword contexts separate executable forms from other parser terms', async ({ page }) => {
  await page.goto('./docs/reference/keywords/');
  const filter = page.getByRole('searchbox', { name: 'Filter keywords' });
  await filter.fill('usINg');
  for (const name of ['JOIN', 'MERGE', 'ALTER TABLE', 'CREATE INDEX', 'CYCLE']) {
    await expect(page.locator('#using').getByRole('link', { name, exact: true })).toBeVisible();
  }
  await filter.fill('NOTNULL');
  await expect(page.getByText('No supported context found.', { exact: false })).toBeVisible();
  await expect(page.locator('dt')).toHaveCount(0);
  await page.getByRole('button', { name: 'Clear filter' }).click();
  await page.locator('#using').getByRole('link', { name: 'JOIN', exact: true }).click();
  await expect(page.locator('h1')).toHaveText('JOIN');
  await page.locator('article').getByRole('link', { name: 'Querying' }).click();
  await expect(
    page
      .getByRole('navigation', { name: 'Related SQL reference' })
      .getByRole('link', { name: 'JOIN', exact: true })
  ).toBeVisible();
});

test('statement, clause and expression filters reset across indexes on a phone', async ({
  page
}) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto('./docs/reference/statements/');
  const index = page.getByTestId('reference-index');
  await index.getByRole('searchbox').fill('alter materialized');
  await expect(index.getByRole('link')).toHaveCount(1);
  for (const label of ['Clauses', 'Expressions']) {
    await page.getByRole('button', { name: 'Browse documentation' }).click();
    await page.getByRole('link', { name: label, exact: true }).click();
    await expect(page.locator('h1')).toHaveText(label);
    await expect(index.getByRole('searchbox')).toHaveValue('');
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(
      390
    );
  }
});
