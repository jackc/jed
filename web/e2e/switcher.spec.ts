import { expect, type Page, test } from '@playwright/test';

// Language switcher tests (Phase 3/5): the nav selector switches every CodeTabs site-wide, the
// choice persists across reload and client-side navigation, and a build-time-highlighted block is
// shown per language. Targets the API docs page, where CodeTabs lives (the SQL pages have no
// selector — that's the two-axis split).

const API = './docs/api/opening-a-database/';

// The page holds more than one CodeTabs, and the selector switches all of them: every block of
// the chosen language is visible, and every block of another language is hidden.
async function expectShown(page: Page, lang: string) {
  const blocks = page.getByTestId(`code-${lang}`);
  await expect(blocks.first()).toBeVisible();
  for (const block of await blocks.all()) await expect(block).toBeVisible();
}

async function expectHidden(page: Page, lang: string) {
  for (const block of await page.getByTestId(`code-${lang}`).all())
    await expect(block).toBeHidden();
}

test('default language (Rust) example is shown', async ({ page }) => {
  await page.goto(API);
  await expectShown(page, 'rust');
  await expect(page.getByTestId('code-rust').first()).toContainText('fn main');
  await expectHidden(page, 'go');
  await expectHidden(page, 'ts');
});

test('selecting a language reveals its variant and hides the others', async ({ page }) => {
  await page.goto(API);
  await page.getByTestId('lang-go').click();
  await expectShown(page, 'go');
  await expect(page.getByTestId('code-go').first()).toContainText('package main');
  await expectHidden(page, 'rust');

  await page.getByTestId('lang-ts').click();
  await expectShown(page, 'ts');
  await expect(page.getByTestId('code-ts').first()).toContainText('jed-ts');
  await expectHidden(page, 'go');
});

test('the choice persists across reload', async ({ page }) => {
  await page.goto(API);
  await page.getByTestId('lang-go').click();
  await expectShown(page, 'go');
  await page.reload();
  await expectShown(page, 'go');
  await expectHidden(page, 'rust');
});

test('the choice carries across client-side navigation', async ({ page }) => {
  await page.goto(API);
  await page.getByTestId('lang-ts').click();
  await expectShown(page, 'ts');
  // Navigate away (Home, no CodeTabs) and back via the sidebar — the selection survives.
  await page.getByRole('link', { name: 'Home' }).click();
  await page.getByRole('link', { name: 'Docs', exact: true }).click();
  await page.getByRole('link', { name: 'Opening a database', exact: true }).click();
  await expectShown(page, 'ts');
  await expectHidden(page, 'rust');
});
