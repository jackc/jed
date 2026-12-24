import { expect, test } from '@playwright/test';

// Engine bridge smoke tests: each in-memory database runs in its dedicated execution worker via
// the shared browser runtime. Results render in the grid, structured SQLSTATE errors surface,
// and the cost ceiling stops a runaway query.

test('home hero autoruns a seeded query and renders rows', async ({ page }) => {
  await page.goto('./');
  const rows = page.getByTestId('result-rows');
  await expect(rows.getByRole('row')).toHaveCount(3);
  await expect(rows.getByRole('row').first().locator('td')).toHaveText(['Project 2', '3']);
  await expect(rows).toContainText('Project 4');
  await expect(rows).not.toContainText('Project 7');
});

test('editing and running executes against the same in-memory database', async ({ page }) => {
  await page.goto('./');
  await expect(page.getByTestId('run-button')).toBeEnabled();
  await page.getByTestId('sql-input').fill('SELECT count(*) AS n FROM issues');
  await page.getByTestId('run-button').click();
  await expect(page.getByTestId('result-rows')).toHaveText('20');
});

test('a SQL error surfaces its SQLSTATE code', async ({ page }) => {
  await page.goto('./');
  await expect(page.getByTestId('run-button')).toBeEnabled();
  await page.getByTestId('sql-input').fill('SELECT * FROM nonexistent_table');
  await page.getByTestId('run-button').click();
  await expect(page.getByTestId('result-error')).toBeVisible();
  // Undefined table is 42P01.
  await expect(page.getByTestId('error-code')).toHaveText('42P01');
});

test('a runaway query trips the cost ceiling (54P01), not a hang', async ({ page }) => {
  await page.goto('./');
  await expect(page.getByTestId('run-button')).toBeEnabled();
  await page.getByTestId('sql-input').fill('SELECT * FROM generate_series(1, 100000000)');
  await page.getByTestId('run-button').click();
  await expect(page.getByTestId('error-code')).toHaveText('54P01');
});

test('reset restores the widget to its seed + initial query', async ({ page }) => {
  await page.goto('./');
  await expect(page.getByTestId('run-button')).toBeEnabled();
  await page.getByTestId('sql-input').fill('DROP TABLE issues');
  await page.getByTestId('run-button').click();
  await page.getByTestId('reset-button').click();
  // After reset the seed re-creates issues and the initial query runs again.
  await expect(page.getByTestId('result-rows')).toContainText('Project 2');
});

test('scripts preserve quoted identifier delimiters and reject incomplete quoting before execution', async ({
  page
}) => {
  await page.goto('./');
  await expect(page.getByTestId('run-button')).toBeEnabled();
  await page.getByTestId('sql-input').fill(`CREATE TABLE "semi;--/*quote""'" (v text);
INSERT INTO "semi;--/*quote""'" VALUES ('kept;value');
SELECT v FROM "semi;--/*quote""'";`);
  await page.getByTestId('run-button').click();
  await expect(page.getByTestId('result-rows')).toContainText('kept;value');

  await page.getByTestId('sql-input').fill('DROP TABLE issues; SELECT "unfinished');
  await page.getByTestId('run-button').click();
  await expect(page.getByTestId('result-error')).toContainText('unterminated quoted identifier');
  await page.getByTestId('sql-input').fill('SELECT count(*) AS n FROM issues');
  await page.getByTestId('run-button').click();
  await expect(page.getByTestId('result-rows')).toHaveText('20');
});
