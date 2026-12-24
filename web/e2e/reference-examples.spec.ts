import { expect, test } from '@playwright/test';
import { topics } from '../src/lib/content/reference/catalog.ts';
import { indexes } from '../src/lib/content/reference/model.ts';

// Pin representative results from each section, including an empty project,
// a partial rollback and a newly generated issue number.
const cells: Record<string, string[]> = {
  'create-table': ['8', '15', '1'],
  'create-sequence': ['21', 'Check the dashboard'],
  savepoint: ['1', '2', 'NULL'],
  join: [
    'Project 2',
    '3',
    'Project 1',
    '1',
    'Project 4',
    '1',
    'Project 3',
    '0',
    'Project 5',
    '0',
    'Project 6',
    '0',
    'Project 7',
    '0'
  ],
  constructors: ['1', '{}', '8', '{17,18}']
};

// Use the same catalog as the build so a new topic gets tested automatically.
// Each navigation creates an independent issue tracker in the browser.
for (const section of Object.keys(indexes)) {
  const pages = topics.filter((t) => t.section === section);
  const batch = 6;
  for (let i = 0; i < pages.length; i += batch) {
    const group = pages.slice(i, i + batch);
    test(`reference ${section} examples ${i + 1}–${i + group.length}`, async ({ page }) => {
      for (const topic of group) {
        const { slug } = topic;
        await test.step(topic.title, async () => {
          await page.goto(`./docs/reference/${section}/${slug}/`);
          await expect(page.locator('h1')).toHaveText(topic.title);
          const panel = page.locator(`[data-demo="${slug}"]`);
          await expect(panel.getByTestId('sql-input')).toHaveValue(topic.example);
          const error = panel.getByTestId('result-error');
          const log = panel.getByTestId('result-log');
          await expect(log.or(error)).toBeVisible();
          if (topic.error) {
            await expect(error.getByTestId('error-code')).toHaveText(topic.error);
          } else {
            expect(await error.allTextContents(), slug).toEqual([]);
            await expect(log).toContainText('cost');
            if (cells[slug]) {
              await expect(panel.getByTestId('result-rows').locator('td')).toHaveText(cells[slug]);
            }
          }
        });
      }
    });
  }
}

test('lexical structure combines quoted labels, a hex ID and a typed date', async ({ page }) => {
  await page.goto('./docs/reference/lexical/');
  const panel = page.locator('[data-demo="lexicalIssue"]');
  await expect(panel.locator('th').first()).toContainText('Issue #');
  await expect(panel.getByTestId('result-rows').locator('td')).toHaveText([
    '14',
    'Investigate archived project filters',
    '2025-12-14'
  ]);
});
