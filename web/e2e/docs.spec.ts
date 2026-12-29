import { expect, test, type Locator, type Page } from '@playwright/test';

// SQL docs live-panel tests (Phase 5): the language-neutral SQL pages embed real in-memory jed
// databases that autorun, enforce constraints live, surface SQLSTATE codes, and reset to seed.

// A LiveSql panel located by its `demo` name (rendered as `data-demo`), not its position on the page:
// adding a panel above it then cannot silently retarget the test at a neighbouring demo.
function livePanel(page: Page, demo: string): Locator {
  return page.locator(`[data-testid="live-sql"][data-demo="${demo}"]`);
}

test('the types page autoruns a decimal demo (0.1 + 0.2 = 0.3, exactly)', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // The decimals demo; exact decimal so the sum is 0.3, not 0.30000000004.
  await expect(livePanel(page, 'decimalDemo').getByTestId('result-rows')).toContainText('0.3');
});

test('the types page runs the signed numeric scale demos', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // numeric(5,-2) keeps whole hundreds, -150 rounds away from zero, numeric(2,5) keeps a fraction.
  const rows = livePanel(page, 'decimalScaleDemo').getByTestId('result-rows');
  await expect(rows).toContainText('12300');
  await expect(rows).toContainText('-200');
  await expect(rows).toContainText('0.00012');
  // 99950 rounds to 100000, six digits where numeric(3,-2) allows five.
  await expect(livePanel(page, 'decimalScaleErrorDemo').getByTestId('error-code')).toHaveText(
    '22003'
  );
});

test('the types page shows the integer overflow trap (22003)', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // The i16 overflow demo; it autoruns to a 22003 error.
  const overflowPanel = livePanel(page, 'overflowDemo');
  await expect(overflowPanel.getByTestId('error-code')).toHaveText('22003');
});

test('the types page runs the array typmod demos', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // Each element takes the element typmod: rounded numerics, a trailing-space cut, an explicit cut.
  const rows = livePanel(page, 'arrayTypmodDemo').getByTestId('result-rows');
  await expect(rows.getByRole('cell', { name: '{1.01,20.00,NULL}', exact: true })).toBeVisible();
  await expect(rows.getByRole('cell', { name: '{new,test}', exact: true })).toBeVisible();
  await expect(rows.getByRole('cell', { name: '{abc,xy}', exact: true })).toBeVisible();
  // Storing an over-long varchar(n) element is 22001.
  await expect(livePanel(page, 'arrayTypmodErrorDemo').getByTestId('error-code')).toHaveText(
    '22001'
  );
});

test('the types page compares enum labels and checks record field widths', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  await expect(livePanel(page, 'recordComparison').getByTestId('error-code')).toHaveText('42804');
  const rows = livePanel(page, 'enumDemo').getByTestId('result-rows');
  await expect(rows.getByRole('row').filter({ hasText: 'ann' })).toContainText('happy');
});

test('a scalar function in FROM reads each project name', async ({ page }) => {
  await page.goto('./docs/sql/select/');
  const rows = livePanel(page, 'scalarFrom').getByTestId('result-rows');
  await expect(rows.getByRole('row').nth(1).locator('td')).toHaveText([
    'Project 2',
    'project 2',
    'project 1'
  ]);
});

test('the types page runs the domain demos', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // A domain is its base type in expressions; its column default applies when the column has none.
  const rows = livePanel(page, 'domainDemo').getByTestId('result-rows');
  await expect(rows).toContainText('bob@example.com');
  await expect(rows.getByRole('cell', { name: '30', exact: true })).toBeVisible();
  // A value failing the domain's CHECK is 23514.
  await expect(livePanel(page, 'domainErrorDemo').getByTestId('error-code')).toHaveText('23514');
  const projected = livePanel(page, 'domainOutputDemo').getByTestId('result-rows');
  await expect(projected.getByRole('cell', { name: 'quantity', exact: true })).toBeVisible();
  await expect(projected.getByRole('cell', { name: 'i32', exact: true })).toBeVisible();
  // A NOT VALID constraint leaves the stored -5 alone and checks the new cast.
  const altered = livePanel(page, 'domainAlterDemo').getByTestId('result-rows');
  await expect(altered.getByRole('cell', { name: '1', exact: true })).toBeVisible();
  await expect(altered.getByRole('cell', { name: '3', exact: true })).toBeVisible();
});

test('the types page runs float input and extreme rounding demos', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  const inputs = livePanel(page, 'floatInputDemo').getByTestId('result-rows');
  await expect(inputs).toContainText('NaN');
  await expect(inputs).toContainText('1.0000001');
  const rounded = livePanel(page, 'floatRoundDemo').getByTestId('result-rows');
  await expect(rounded).toContainText('1e+308');
  await expect(rounded.getByRole('cell', { name: '0', exact: true })).toBeVisible();
});

test('the types page autoruns the boolean ⇄ i32 cast demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // The boolean⇄i32 cast demo: true→1, false→0, 0→false, -5→true.
  const boolCastPanel = livePanel(page, 'boolCastDemo');
  const rows = boolCastPanel.getByTestId('result-rows');
  await expect(rows).toContainText('1');
  await expect(rows).toContainText('false');
  await expect(rows).toContainText('true');
});

test('the types page autoruns the runtime text → number/boolean cast demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // The runtime text→scalar cast demo: '42'→42, '  -7 '→-7, '3.14159'→3.14, 'yes'→true.
  const textNumPanel = livePanel(page, 'textNumCastDemo');
  const rows = textNumPanel.getByTestId('result-rows');
  await expect(rows).toContainText('42');
  await expect(rows).toContainText('-7');
  await expect(rows).toContainText('3.14');
  await expect(rows).toContainText('true');
});

test('the types page autoruns the varchar(n) truncation demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // The varchar(n) demo: 'hello world'::varchar(5) truncates to 'hello', 'café'
  // fits varchar(4) by code point, 'ok' is within varchar(8), and the two-word
  // 'jedi'::character varying(3) truncates to 'jed'.
  const varcharPanel = livePanel(page, 'varcharDemo');
  const rows = varcharPanel.getByTestId('result-rows');
  await expect(rows).toContainText('hello');
  await expect(rows).not.toContainText('hello world');
  await expect(rows).toContainText('café');
  await expect(rows).toContainText('ok');
  await expect(rows).toContainText('jed');
  await expect(rows).not.toContainText('jedi');
});

test('the types page runs the char(n) demos', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // char(4) pads to four code points; length ignores the padding, octet_length counts it; || strips.
  const rows = livePanel(page, 'bpcharDemo').getByTestId('result-rows');
  await expect(rows).toContainText('[ab  ]');
  await expect(rows).toContainText('[xyz ]');
  await expect(rows).toContainText('ab!');
  await expect(rows.getByRole('cell', { name: '4', exact: true }).first()).toBeVisible();
  // 'ab  ' is the key 'ab' already holds.
  await expect(livePanel(page, 'bpcharErrorDemo').getByTestId('error-code')).toHaveText('23505');
  await expect(livePanel(page, 'recordLengthDemo').getByTestId('error-code')).toHaveText('22001');
});

test('the types page autoruns the timestamp precision / interval fields demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // timestamp(1) rounds .678 to .7; timestamp(0) rounds .5 up (after 2000); interval HOUR cuts to
  // 1 day 02:00:00; '2:03' MINUTE TO SECOND is 00:02:03; '5' DAY is 5 days; interval(2) rounds.
  const rows = livePanel(page, 'precisionDemo').getByTestId('result-rows');
  await expect(rows).toContainText('2024-01-15 10:30:45.7');
  await expect(rows).toContainText('2024-01-15 10:30:46');
  await expect(rows).toContainText('1 day 02:00:00');
  await expect(rows).toContainText('00:02:03');
  await expect(rows).toContainText('5 days');
  await expect(rows).toContainText('00:00:01.23');
  // interval(1) '1.25' — the precision typed literal rounds half away from zero.
  await expect(rows).toContainText('00:00:01.3');
});

test('the types page reports timestamp calendar-step overflow', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  await expect(livePanel(page, 'timestampStepOverflowDemo').getByTestId('error-code')).toHaveText(
    '22008'
  );
});

test('the types page autoruns the uuid ⇄ text/bytea cast demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // The uuid cast demo: text→uuid (canonical lowercase), uuid→text, uuid→bytea
  // (\x + 16 hex bytes), bytea→uuid (back to the canonical uuid).
  const uuidCastPanel = livePanel(page, 'uuidCastDemo');
  const rows = uuidCastPanel.getByTestId('result-rows');
  await expect(rows).toContainText('550e8400-e29b-41d4-a716-446655440000');
  await expect(rows).toContainText('\\x550e8400e29b41d4a716446655440000');
});

test('the types page autoruns the text concatenation demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // 'jed' || '-' || 'db', 'row ' || 42, 1.50 || ' USD' (the numeric keeps its scale).
  const rows = livePanel(page, 'concatDemo').getByTestId('result-rows');
  await expect(rows).toContainText('jed-db');
  await expect(rows).toContainText('row 42');
  await expect(rows).toContainText('1.50 USD');
});

test('the types page autoruns the concat / format demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // concat skips the NULL and renders true as t; %L quotes the decimal; %I quotes the identifier.
  const rows = livePanel(page, 'formatDemo').getByTestId('result-rows');
  await expect(rows).toContainText('order 42 t');
  await expect(rows).toContainText('a, b');
  await expect(rows).toContainText("tea costs '1.50'");
  await expect(rows).toContainText('SELECT * FROM "Order Lines"');
});

test('the types page autoruns the bytea input demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // hex input '\xdead beef' (whitespace between pairs) = \xdeadbeef, escape-format 'abc' =
  // \x616263, 'a\\b\101' = \x615c6241.
  const panel = livePanel(page, 'byteaInputDemo');
  const rows = panel.getByTestId('result-rows');
  await expect(rows).toContainText('\\xdeadbeef');
  await expect(rows).toContainText('\\x616263');
  await expect(rows).toContainText('\\x615c6241');
});

test('the types page autoruns the bytea functions demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // The bytea demo: length 3, \x0102 || \xff = \x0102ff, SUBSTRING(… FROM 2 FOR 3) = \x020304,
  // get_byte(…, 2) = 255.
  const byteaPanel = livePanel(page, 'byteaDemo');
  const rows = byteaPanel.getByTestId('result-rows');
  await expect(rows).toContainText('\\x0102ff');
  await expect(rows).toContainText('\\x020304');
  await expect(rows).toContainText('255');
});

test('the types page autoruns the interval input forms demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // SQL-standard '1-2' = 1 year 2 mons and '1 1:00' = 1 day 01:00:00; both ISO 8601 spellings
  // = 1 year 2 mons 3 days 04:05:06.
  const panel = livePanel(page, 'intervalInputDemo');
  const rows = panel.getByTestId('result-rows');
  await expect(rows).toContainText('1 day 01:00:00');
  await expect(rows).toContainText('1 year 2 mons 3 days 04:05:06');
});

test('the types page autoruns the interval justify demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // justify_hours('50 hours') = 2 days 02:00:00, justify_days('45 days') = 1 mon 15 days,
  // justify_interval('1 mon -1 hour') = 29 days 23:00:00.
  const justifyPanel = livePanel(page, 'justifyDemo');
  const rows = justifyPanel.getByTestId('result-rows');
  await expect(rows).toContainText('2 days 02:00:00');
  await expect(rows).toContainText('1 mon 15 days');
  await expect(rows).toContainText('29 days 23:00:00');
});

test('the types page autoruns the age demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // age keeps years and months (43 years 9 mons 27 days; Jan 31 → Mar 1 = 1 mon 1 day) where plain
  // subtraction counts days (30 days).
  const panel = livePanel(page, 'ageDemo');
  const rows = panel.getByTestId('result-rows');
  await expect(rows).toContainText('43 years 9 mons 27 days');
  await expect(rows).toContainText('1 mon 1 day');
  await expect(rows).toContainText('30 days');
});

test('the types page autoruns the bytea position / overlay demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // position = 3, overlay(… PLACING \xaabb FROM 2) = \x01aabb0405, set_byte(…, 0, 255) = \xff0203,
  // get_bit(\x0102, 9) = 1, btrim(…, \x0001) = \x02.
  const panel = livePanel(page, 'byteaEditDemo');
  const rows = panel.getByTestId('result-rows');
  await expect(rows).toContainText('\\x01aabb0405');
  await expect(rows).toContainText('\\xff0203');
  await expect(rows).toContainText('\\x02');
});

test('the types page autoruns the bytea digest demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // md5 of text and of the same bytes agree; sha256('abc') is the FIPS 180-4 vector; sha512 is 64 bytes.
  const panel = livePanel(page, 'byteaHashDemo');
  const rows = panel.getByTestId('result-rows');
  await expect(rows).toContainText('900150983cd24fb0d6963f7d28e17f72');
  await expect(rows).toContainText(
    'ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad'
  );
  await expect(rows).toContainText('64');
});

test('the types page autoruns the time-of-day demos', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // time ± interval wraps at midnight, time − time is an interval, date + time a timestamp,
  // ::time(1) rounds .25 up, EXTRACT(hour FROM '24:00') is 24, make_time takes fractional seconds.
  const rows = livePanel(page, 'timeDemo').getByTestId('result-rows');
  await expect(rows).toContainText('10:00:00');
  await expect(rows).toContainText('01:00:00');
  await expect(rows).toContainText('08:30:00');
  await expect(rows).toContainText('2024-01-15 12:34:56');
  await expect(rows).toContainText('22:05:30.3');
  await expect(rows).toContainText('09:05:30.5');
  // time with time zone is not implemented.
  await expect(livePanel(page, 'timeErrorDemo').getByTestId('error-code')).toHaveText('0A000');
});

test('the types page autoruns the to_char demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // to_char over a timestamp (FM, TH, AM), an ISO week, an interval, grouping, PR, and RN.
  const panel = livePanel(page, 'toCharDemo');
  const rows = panel.getByTestId('result-rows');
  await expect(rows).toContainText('Tuesday, 5th March 2024 01:04 PM');
  await expect(rows).toContainText('2024-W10-2');
  await expect(rows).toContainText('26:05');
  await expect(rows).toContainText('1,234,567.89');
  await expect(rows).toContainText('<42.5>');
  await expect(rows).toContainText('MCMLXXXVII');
});

test('the types page autoruns the template parsing demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // to_timestamp with and without an offset, to_date by day of year, to_number, and epoch seconds.
  const panel = livePanel(page, 'parseDemo');
  const rows = panel.getByTestId('result-rows');
  await expect(rows).toContainText('2024-03-05 13:04:00+00');
  await expect(rows).toContainText('2024-03-05 07:34:00+00');
  await expect(rows).toContainText('-1234.56');
  await expect(rows).toContainText('2023-11-14 22:13:20+00');
});

test('the types page autoruns the array cast demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // The array cast demo: array→text ({1,2,3}), text→i32[], i32[]→i64[] widening, and
  // numeric[]→i32[] element rounding (1.7→2, 2.2→2, -2.5→-3, half away from zero).
  const arrayCastPanel = livePanel(page, 'arrayCastDemo');
  const rows = arrayCastPanel.getByTestId('result-rows');
  await expect(rows).toContainText('{1,2,3}');
  await expect(rows).toContainText('{10,20,30}');
  await expect(rows).toContainText('{2,2,-3}');
});

test('an array subquery collects issue IDs and returns an empty array for an empty project', async ({
  page
}) => {
  await page.goto('./docs/sql/select/');
  const rows = livePanel(page, 'issueIds').getByTestId('result-rows');
  await expect(rows.getByRole('row').filter({ hasText: 'Project 2' })).toContainText(
    '{1,2,4,8,9,12}'
  );
  await expect(rows.getByRole('row').filter({ hasText: 'Project 7' })).toContainText('{}');
});

test('the types page updates json/jsonb through the shared assignment rule', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // The jsonb expression assignment plus jsonb → json assignment from the OLD row.
  const jsonUpdatePanel = livePanel(page, 'jsonUpdateDemo');
  const rows = jsonUpdatePanel.getByTestId('result-rows');
  await expect(rows).toContainText('{"a": 1, "active": true}');
  await expect(rows).toContainText('{"a": 1}');
});

test('the types page autoruns the jsonb_set_lax demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // jsonb_set replaces a; jsonb_set_lax stores a JSON null by default, or deletes the key by name.
  const rows = livePanel(page, 'jsonSetLaxDemo').getByTestId('result-rows');
  await expect(rows).toContainText('{"a": 99, "b": 2}');
  await expect(rows).toContainText('{"a": null, "b": 2}');
  await expect(rows).toContainText('{"b": 2}');
});

test('the types page autoruns the jsonpath column demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // A stored path reads back as its canonical text and evaluates from the column.
  const rows = livePanel(page, 'jsonpathColumnDemo').getByTestId('result-rows');
  await expect(rows).toContainText('$."a"');
  await expect(rows).toContainText('[1]');
  await expect(rows).toContainText('["xy", "xz"]');
});

test('the types page autoruns the verbatim json accessor demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // json -> keeps the last duplicate's exact text; jsonb -> is canonical; #>> renders 1.50 verbatim.
  const rows = livePanel(page, 'jsonReadDemo').getByTestId('result-rows');
  await expect(rows).toContainText('{"b" :  1.50}');
  await expect(rows).toContainText('{"b": 1.50}');
});

test('the types page autoruns the row_to_json demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // A named composite keys by field name; an anonymous ROW by f1, f2, …; a timestamp is ISO 8601.
  const rows = livePanel(page, 'rowToJsonDemo').getByTestId('result-rows');
  await expect(rows).toContainText('{"street":"Main","zip":90210}');
  await expect(rows).toContainText('{"f1":1,"f2":null,"f3":[1,2],"f4":{"b": 2}}');
  await expect(rows).toContainText('{"f1":"2024-01-15T10:30:00"}');
});

test('the types page autoruns the whole-row demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // A derived table's alias is its whole row, keyed by its column names.
  const rows = livePanel(page, 'wholeRowDemo').getByTestId('result-rows');
  await expect(rows).toContainText('{"id":1,"project_name":"Project 1"}');
  await expect(rows).toContainText('{"id":2,"project_name":"Project 2"}');
});

test('the types page autoruns the to_json demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // A jsonb object sorts its keys; arrays nest; a date key and value take the ISO 8601 form.
  const rows = livePanel(page, 'toJsonDemo').getByTestId('result-rows');
  await expect(rows).toContainText('{"f1": "b", "f2": 1}');
  await expect(rows).toContainText('[[1,2],[3,4]]');
  await expect(rows).toContainText('{"2024-01-15" : "1 day"}');
  await expect(rows).toContainText('["2024-01-15", "2024-02-15"]');
});

test('the types page autoruns the jsonpath item method demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // .type() per element; .integer() unwraps the array and rounds 3.7 → 4; .keyvalue().key lists keys.
  const rows = livePanel(page, 'jsonpathMethodDemo').getByTestId('result-rows');
  await expect(rows).toContainText('["number", "string", "number"]');
  await expect(rows).toContainText('[12, 4, -4]');
  await expect(rows).toContainText('["x", "y"]');
});

test('the types page autoruns the jsonpath arithmetic demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // 2.50 * 3 keeps the scale (7.50); the filter keeps even numbers; last - 1 is the second-to-last.
  const rows = livePanel(page, 'jsonpathArithDemo').getByTestId('result-rows');
  await expect(rows).toContainText('7.50');
  await expect(rows).toContainText('[2, 4]');
  await expect(rows).toContainText('"number"');
});

test('the types page autoruns the jsonpath variables demo', async ({ page }) => {
  await page.goto('./docs/sql/types/');
  // vars bound $min/$max; silent stopped at "x" keeping [1]; PASSING bound $qty (2.50 * 4).
  const rows = livePanel(page, 'jsonpathVarsDemo').getByTestId('result-rows');
  await expect(rows).toContainText('[8, 12]');
  await expect(rows).toContainText('[1]');
  await expect(rows).toContainText('10.00');
});

test('the tables page rejects narrowing an array with an overlong tag', async ({ page }) => {
  await page.goto('./docs/sql/tables/');
  await expect(livePanel(page, 'narrowLabels').getByTestId('error-code')).toHaveText('22001');
});

test('the tables page decodes Unicode-escape literals and names live', async ({ page }) => {
  await page.goto('./docs/sql/tables/');
  // U&'caf\00e9' is café in a column named näme; the UESCAPE '!' form decodes to data.
  const panel = livePanel(page, 'unicodeEscapeDemo');
  await expect(panel.getByTestId('result-rows')).toContainText('café');
  await expect(panel.getByTestId('result-rows')).toContainText('data');
  await expect(panel).toContainText('näme');
});

test('the tables page enforces a CHECK constraint live and resets to seed', async ({ page }) => {
  await page.goto('./docs/sql/tables/');
  const panel = livePanel(page, 'budgetDemo');
  await expect(panel.getByTestId('result-rows')).toContainText('User 1');

  await panel.getByTestId('sql-input').fill("INSERT INTO project_budget VALUES (3, 'User 4', -5)");
  await panel.getByTestId('run-button').click();
  await expect(panel.getByTestId('error-code')).toHaveText('23514');

  await panel.getByTestId('reset-button').click();
  await expect(panel.getByTestId('result-rows')).toContainText('User 1');
});

test('the tables page enforces a FOREIGN KEY and cascades parent deletes', async ({ page }) => {
  await page.goto('./docs/sql/tables/');
  const panel = livePanel(page, 'budgetDemo');
  await expect(panel.getByTestId('result-rows')).toContainText('User 1');

  // A child row referencing a non-existent project_budget traps 23503.
  await panel.getByTestId('sql-input').fill('INSERT INTO expense VALUES (3, 99, 5)');
  await panel.getByTestId('run-button').click();
  await expect(panel.getByTestId('error-code')).toHaveText('23503');

  // The parent side follows the declared ON DELETE CASCADE and removes expense 1 with project_budget 1.
  await panel
    .getByTestId('sql-input')
    .fill('DELETE FROM project_budget WHERE id = 1; SELECT budget_id FROM expense ORDER BY id');
  await panel.getByTestId('run-button').click();
  await expect(panel.getByTestId('error-code')).toHaveCount(0);
  await expect(panel.getByTestId('result-rows').locator('td')).toHaveText(['2']);

  await panel.getByTestId('reset-button').click();
  await expect(panel.getByTestId('result-rows')).toContainText('User 1');
});

test('the tables page creates a table from a query with CREATE TABLE AS live', async ({ page }) => {
  await page.goto('./docs/sql/tables/');
  const panel = livePanel(page, 'budgetDemo');
  await expect(panel.getByTestId('result-rows')).toContainText('User 1');

  // The new table takes the query's rows, and its balance column keeps numeric(12,2): 1.234 is
  // stored as 1.23 (create-table-as.md §2).
  await panel
    .getByTestId('sql-input')
    .fill(
      "CREATE TABLE large_budget AS SELECT owner, balance FROM project_budget WHERE balance > 60; INSERT INTO large_budget VALUES ('User 3', 1.234); SELECT owner, balance FROM large_budget ORDER BY owner"
    );
  await panel.getByTestId('run-button').click();
  await expect(panel.getByTestId('error-code')).toHaveCount(0);
  await expect(panel.getByTestId('result-rows').locator('td')).toHaveText([
    'User 1',
    '100.00',
    'User 3',
    '1.23'
  ]);

  await panel.getByTestId('reset-button').click();
  await expect(panel.getByTestId('result-rows')).toContainText('User 1');
});

test('the tables page upserts with ON CONFLICT DO UPDATE (excluded) live', async ({ page }) => {
  await page.goto('./docs/sql/tables/');
  const panel = livePanel(page, 'budgetDemo');
  await expect(panel.getByTestId('result-rows')).toContainText('User 1');

  // Budget 1 already exists, so instead of a 23505 the row is updated: balance 100 + 100 = 200.
  await panel
    .getByTestId('sql-input')
    .fill(
      "INSERT INTO project_budget VALUES (1, 'User 1', 100.00) ON CONFLICT (id) DO UPDATE SET balance = project_budget.balance + excluded.balance RETURNING id, balance"
    );
  await panel.getByTestId('run-button').click();
  await expect(panel.getByTestId('result-rows')).toContainText('200.00');

  await panel.getByTestId('reset-button').click();
  await expect(panel.getByTestId('result-rows')).toContainText('User 1');
});

test('the tables page upserts with DO UPDATE SET col = DEFAULT live', async ({ page }) => {
  await page.goto('./docs/sql/tables/');
  const panel = livePanel(page, 'budgetDemo');
  await expect(panel.getByTestId('result-rows')).toContainText('User 1');

  // The conflicting job keeps its key, takes the proposed state, and resets attempts to its
  // declared default 0 (upsert.md §5).
  await panel
    .getByTestId('sql-input')
    .fill(
      "CREATE TABLE job (id i32 PRIMARY KEY, state text NOT NULL DEFAULT 'queued', attempts i32 DEFAULT 0); INSERT INTO job VALUES (1, 'running', 3); INSERT INTO job (id, state) VALUES (1, 'retry') ON CONFLICT (id) DO UPDATE SET state = excluded.state, attempts = DEFAULT RETURNING state, attempts"
    );
  await panel.getByTestId('run-button').click();
  await expect(panel.getByTestId('error-code')).toHaveCount(0);
  await expect(panel.getByTestId('result-rows').locator('td')).toHaveText(['retry', '0']);

  await panel.getByTestId('reset-button').click();
  await expect(panel.getByTestId('result-rows')).toContainText('User 1');
});

test('the tables page upserts through an INSERT target alias live', async ({ page }) => {
  await page.goto('./docs/sql/tables/');
  const panel = livePanel(page, 'budgetDemo');
  await expect(panel.getByTestId('result-rows')).toContainText('User 1');

  // The alias replaces the table's name (upsert.md §5): balance 100 + 5 = 105 through `a`.
  await panel
    .getByTestId('sql-input')
    .fill(
      "INSERT INTO project_budget AS a VALUES (1, 'User 1', 5.00) ON CONFLICT (id) DO UPDATE SET balance = a.balance + excluded.balance RETURNING a.balance"
    );
  await panel.getByTestId('run-button').click();
  await expect(panel.getByTestId('result-rows')).toContainText('105.00');

  // ... and the table's own name is no longer visible.
  await panel
    .getByTestId('sql-input')
    .fill("INSERT INTO project_budget AS a VALUES (9, 'Zed', 1.00) RETURNING project_budget.id");
  await panel.getByTestId('run-button').click();
  await expect(panel.getByTestId('error-code')).toHaveText('42P01');

  await panel.getByTestId('reset-button').click();
  await expect(panel.getByTestId('result-rows')).toContainText('User 1');
});

test('the select page names a column with a bare label (no AS)', async ({ page }) => {
  await page.goto('./docs/sql/select/');
  const panel = livePanel(page, 'grouped');
  await expect(panel.locator('thead')).toContainText('items');
  await expect(panel.getByTestId('result-rows').locator('td')).toHaveText([
    'Project 2',
    '3',
    '1',
    'Project 1',
    '1',
    '3',
    'Project 4',
    '1',
    '1'
  ]);
});

test('the select page orders an aggregate input live', async ({ page }) => {
  await page.goto('./docs/sql/select/');
  const panel = livePanel(page, 'aggOrder');
  await expect(panel.getByTestId('result-rows').locator('td')).toHaveText([
    '1',
    '[14]',
    '2',
    '[8, 12, 1]',
    '4',
    '[10]'
  ]);
  await panel
    .getByTestId('sql-input')
    .fill('SELECT jsonb_agg(id ORDER BY id) FROM issues WHERE status = 1');
  await panel.getByTestId('run-button').click();
  await expect(panel.getByTestId('result-rows')).toContainText('[1, 8, 10, 12, 14]');
});

test('the catalog lists composites, domains and enums together', async ({ page }) => {
  await page.goto('./docs/sql/introspection/');
  const rows = livePanel(page, 'typeKinds').getByTestId('result-rows');
  await expect(rows).toContainText('composite');
  await expect(rows).toContainText('enum');
  await expect(rows).toContainText('domain');
});

test('the select page keeps one row per group with DISTINCT ON live', async ({ page }) => {
  await page.goto('./docs/sql/select/');
  const panel = livePanel(page, 'distinctOn');
  const rows = panel.getByTestId('result-rows');
  await expect(rows.locator('td')).toHaveText([
    '1',
    'Investigate archived project filters',
    '3',
    '2',
    'Investigate dashboard refresh',
    '1'
  ]);
  await panel
    .getByTestId('sql-input')
    .fill(
      'SELECT DISTINCT ON (project_id) project_id, title FROM issues WHERE status = 1 ORDER BY project_id, priority, id LIMIT 1 OFFSET 1'
    );
  await panel.getByTestId('run-button').click();
  await expect(rows.locator('td')).toHaveText(['2', 'Document dashboard refresh']);
});

test('the select page inserts the rows of a set operation live', async ({ page }) => {
  await page.goto('./docs/sql/select/');
  const panel = livePanel(page, 'setOps');
  const rows = panel.getByTestId('result-rows');
  await expect(rows).toContainText('Document dashboard refresh');
  await panel
    .getByTestId('sql-input')
    .fill(
      "INSERT INTO labels SELECT id + 100, org_id, label_name || '-review' FROM labels WHERE id IN (1, 2) UNION ALL SELECT 200, 1, 'ready' RETURNING id, label_name"
    );
  await panel.getByTestId('run-button').click();
  await expect(rows).toContainText('bug-review');
  await expect(rows).toContainText('urgent-review');
  await expect(rows).toContainText('ready');
  await panel.getByTestId('reset-button').click();
  await expect(rows).toContainText('Document dashboard refresh');
});

test('the select page runs a VALUES query as a set-operation operand live', async ({ page }) => {
  await page.goto('./docs/sql/select/');
  // A VALUES list as a query (spec/design/grammar.md §25): append literal issues to the backlog.
  const panel = livePanel(page, 'valuesQuery');
  await expect(panel.getByTestId('result-rows')).toContainText('Review pull request');
  await expect(panel.getByTestId('result-rows')).toContainText('Write tests');
  await panel
    .getByTestId('sql-input')
    .fill("VALUES (1, 'one'), (2, 'two'), (3, 'three') ORDER BY column2 LIMIT 1");
  await panel.getByTestId('run-button').click();
  await expect(panel.getByTestId('result-rows')).toContainText('one');
  await expect(panel.getByTestId('result-rows')).not.toContainText('three');
});

test('the select page runs the data-modifying CTE demo live', async ({ page }) => {
  await page.goto('./docs/sql/select/');
  const rows = livePanel(page, 'dataModifying').getByTestId('result-rows');
  await expect(rows.locator('td')).toHaveText([
    'Investigate dashboard refresh',
    '2',
    'Fix team permissions',
    '2',
    'Document dashboard refresh',
    '1'
  ]);
});

test('the assignment CTE returns the new assignee once', async ({ page }) => {
  await page.goto('./docs/sql/select/');
  const panel = livePanel(page, 'assign');
  const rows = panel.getByTestId('result-rows');
  await expect(rows.locator('td')).toHaveText(['Document dashboard refresh', 'User 17']);
  await panel.getByTestId('run-button').click();
  await expect(rows).toContainText('(0 rows)');
});

test('the select page runs the WITH RECURSIVE series demo live', async ({ page }) => {
  await page.goto('./docs/sql/select/');
  // The WITH RECURSIVE demo: the recursive series 1..5 (spec/design/recursive-cte.md).
  const panel = livePanel(page, 'recursive');
  await expect(panel.getByTestId('result-rows')).toContainText('1');
  await expect(panel.getByTestId('result-rows')).toContainText('5');
});

test('the select page runs the SEARCH / CYCLE demo live', async ({ page }) => {
  await page.goto('./docs/sql/select/');
  const rows = livePanel(page, 'searchCycle').getByTestId('result-rows');
  await expect(rows.getByRole('row').last().locator('td')).toHaveText([
    '3',
    'true',
    '{(4),(3),(2),(1),(3)}'
  ]);
});

test('the select page runs the nested WITH demo live', async ({ page }) => {
  await page.goto('./docs/sql/select/');
  const rows = livePanel(page, 'nestedWith').getByTestId('result-rows');
  await expect(rows.locator('td')).toHaveText(['1', '3', '3', '2', '0', '0', '4', '1', '1']);
});

test('the mixed-width float subquery matches only the exact estimate', async ({ page }) => {
  await page.goto('./docs/sql/select/');
  const rows = livePanel(page, 'floatPick').getByTestId('result-rows');
  await expect(rows).toContainText('Test');
  await expect(rows).not.toContainText('Review');
});

test('the select page runs the LATERAL top-N-per-group demo live', async ({ page }) => {
  await page.goto('./docs/sql/select/');
  const rows = livePanel(page, 'lateral').getByTestId('result-rows');
  await expect(rows).toContainText('Investigate archived project filters');
  await expect(rows).toContainText('Investigate dashboard refresh');
  await expect(rows).not.toContainText('Project 7');
});

test('the select page runs the parenthesized-join demo live', async ({ page }) => {
  await page.goto('./docs/sql/select/');
  const rows = livePanel(page, 'parenthesized').getByTestId('result-rows');
  await expect(rows).toContainText('Optimize dashboard refresh');
  await expect(rows.getByRole('row').last().locator('td')).toHaveText([
    'Project 7',
    'NULL',
    'NULL'
  ]);
});

test('the select page runs the CASE/COALESCE conditional demo live', async ({ page }) => {
  await page.goto('./docs/sql/select/');
  const rows = livePanel(page, 'conditional').getByTestId('result-rows');
  await expect(rows).toContainText('urgent');
  await expect(rows).toContainText('normal');
  await expect(rows).toContainText('Unassigned');
});

test('the select page runs the array containment operators live (@> / <@ / &&)', async ({
  page
}) => {
  await page.goto('./docs/sql/select/');
  // The @>/<@/&& demo; every column is true (the array sets contain/overlap).
  const panel = livePanel(page, 'containmentExample');
  await expect(panel.getByTestId('result-rows')).toContainText('true');
});

test('the select page runs the ANY/ALL quantified comparisons live', async ({ page }) => {
  await page.goto('./docs/sql/select/');
  // The = ANY / > ALL demo: any_match true, all_greater true, no_match false.
  const panel = livePanel(page, 'quantifiedExample');
  await expect(panel.getByTestId('result-rows')).toContainText('true');
  await expect(panel.getByTestId('result-rows')).toContainText('false');
});

test('the select page runs the VARIADIC num_nulls demo live', async ({ page }) => {
  await page.goto('./docs/sql/select/');
  // The num_nulls demo: spread 1, variadic 1, non_nulls 2 (both forms agree).
  const panel = livePanel(page, 'variadicExample');
  await expect(panel.locator('thead')).toContainText('non_nulls');
  await expect(panel.getByTestId('result-rows')).toContainText('1');
  await expect(panel.getByTestId('result-rows')).toContainText('2');
});

test('the select page runs the array-of-composite demo live (field access into array elements)', async ({
  page
}) => {
  await page.goto('./docs/sql/select/');
  // The addr[] demo: row 1's first element renders (Main,90210), its street
  // is Main and zip 90210 — array-of-composite construction, subscript, and field access (§12 AC1).
  const panel = livePanel(page, 'arrayCompositeExample');
  await expect(panel.getByTestId('result-rows')).toContainText('(Main,90210)');
  await expect(panel.getByTestId('result-rows')).toContainText('Main');
  await expect(panel.getByTestId('result-rows')).toContainText('90210');
});

test('the select page runs the composite-with-array-field demo live (field access + subscript)', async ({
  page
}) => {
  await page.goto('./docs/sql/select/');
  // The trend(name, pts i32[]) demo: row 1 renders its array field
  // {10,20,30}, (p).pts reads the whole array, and (p).pts[1] reads the first element 10 —
  // a composite type with an array-typed field (array.md §12, the mirror of array-of-composite).
  const panel = livePanel(page, 'compositeArrayFieldExample');
  await expect(panel.getByTestId('result-rows')).toContainText('{10,20,30}');
  await expect(panel.getByTestId('result-rows')).toContainText('10');
});

test('the select page runs the date demo live', async ({ page }) => {
  await page.goto('./docs/sql/select/');
  // The date demo: WHERE on_day < '2024-03-01' ORDER BY on_day keeps
  // only the two early dates, chronologically — review (2023-11-02) then launch (2024-01-15); the
  // 2024-06-15 and infinity rows are filtered out (spec/design/date.md).
  const panel = livePanel(page, 'dateExample');
  await expect(panel.getByTestId('result-rows')).toContainText('review');
  await expect(panel.getByTestId('result-rows')).toContainText('launch');
  await expect(panel.getByTestId('result-rows')).not.toContainText('kickoff');
  await expect(panel.getByTestId('result-rows')).not.toContainText('someday');
});

test('the indexes page runs an ordered-index lookup live', async ({ page }) => {
  await page.goto('./docs/sql/indexes/');
  const rows = livePanel(page, 'orderedQuery').getByTestId('result-rows');
  await expect(rows.locator('td')).toHaveText(['Reproduce team permissions']);
});

test('the indexes page runs the expression-index lookup live', async ({ page }) => {
  await page.goto('./docs/sql/indexes/');
  // The UNIQUE index on lower(email): WHERE lower(email) = 'ada@example.com'
  // seeks the expression index to Ada's row (id 1); grace's row (id 2) is excluded.
  const panel = livePanel(page, 'exprQuery');
  await expect(panel.getByTestId('result-rows')).toContainText('1');
  await expect(panel.getByTestId('result-rows')).not.toContainText('2');
});

test('the indexes page runs the partial-index lookup live', async ({ page }) => {
  await page.goto('./docs/sql/indexes/');
  const rows = livePanel(page, 'partialQuery').getByTestId('result-rows');
  await expect(rows.locator('td')).toHaveText([
    '8',
    'Investigate dashboard refresh',
    '10',
    'Simplify comment notifications',
    '12',
    'Fix team permissions'
  ]);
});

test('the indexes page runs the full partial-index walk live', async ({ page }) => {
  await page.goto('./docs/sql/indexes/');
  // The soft-delete task_live index walked in priority order: the two live tasks with the lowest
  // priority are plan (1) and ship (2); review (3) is past the LIMIT and triage is deleted.
  const panel = livePanel(page, 'softQuery');
  await expect(panel.getByTestId('result-rows')).toContainText('plan');
  await expect(panel.getByTestId('result-rows')).toContainText('ship');
  await expect(panel.getByTestId('result-rows')).not.toContainText('review');
  await expect(panel.getByTestId('result-rows')).not.toContainText('triage');
});

test('the indexes page runs the DESC index leaderboard live', async ({ page }) => {
  await page.goto('./docs/sql/indexes/');
  const rows = livePanel(page, 'sortQuery').getByTestId('result-rows');
  await expect(rows.locator('td')).toHaveText(['User 2', 'NULL', 'User 4', '98', 'User 1', '90']);
});

test('the indexes page runs the GIN @> contains scan live', async ({ page }) => {
  await page.goto('./docs/sql/indexes/');
  const rows = livePanel(page, 'containsQuery').getByTestId('result-rows');
  await expect(rows.locator('td')).toHaveText([
    'Document dashboard refresh',
    'Simplify import retry'
  ]);
});

test('the indexes page runs the GIN && overlaps scan live', async ({ page }) => {
  await page.goto('./docs/sql/indexes/');
  const rows = livePanel(page, 'overlapsQuery').getByTestId('result-rows');
  await expect(rows.locator('td')).toHaveText([
    'Document dashboard refresh',
    'Investigate Unicode search',
    'Optimize comment notifications'
  ]);
});

test('the indexes page runs the GIN = ANY membership scan live', async ({ page }) => {
  await page.goto('./docs/sql/indexes/');
  const rows = livePanel(page, 'memberQuery').getByTestId('result-rows');
  await expect(rows.locator('td')).toHaveText([
    'Document dashboard refresh',
    'Investigate Unicode search',
    'Simplify import retry'
  ]);
});

test('the indexes page runs the GIN = array-equality scan live', async ({ page }) => {
  await page.goto('./docs/sql/indexes/');
  const rows = livePanel(page, 'equalQuery').getByTestId('result-rows');
  await expect(rows.locator('td')).toHaveText(['Simplify import retry']);
});

test('the indexes page runs the GIN <@ scan live', async ({ page }) => {
  await page.goto('./docs/sql/indexes/');
  const rows = livePanel(page, 'containedQuery').getByTestId('result-rows');
  await expect(rows.locator('td')).toHaveText([
    'Document dashboard refresh',
    'Simplify import retry',
    'Reproduce team permissions'
  ]);
});

test('the indexes page runs the jsonb GIN @> and ? scans live', async ({ page }) => {
  await page.goto('./docs/sql/indexes/');
  // jsonb_ops containment: only event 3 is a login from ios (event 4's device is android).
  const contains = livePanel(page, 'jsonbContainsQuery');
  await expect(contains.getByTestId('result-rows')).toContainText('3');
  await expect(contains.getByTestId('result-rows')).not.toContainText('4');
  // jsonb_ops key existence: events 1 and 4 carry a top-level "tags" key.
  const key = livePanel(page, 'jsonbKeyQuery');
  await expect(key.getByTestId('result-rows')).toContainText('1');
  await expect(key.getByTestId('result-rows')).toContainText('4');
  await expect(key.getByTestId('result-rows')).not.toContainText('2');
});

test('the indexes page runs REINDEX live without changing the answer', async ({ page }) => {
  await page.goto('./docs/sql/indexes/');
  const rows = livePanel(page, 'reindexQuery').getByTestId('result-rows');
  await expect(rows).toContainText('Document dashboard refresh');
  await expect(rows).toContainText('Fix team permissions');
  await expect(rows).not.toContainText('Reproduce team permissions');
});

test('the views page reads views live and rejects bad writes and breaking drops', async ({
  page
}) => {
  await page.goto('./docs/sql/views/');
  const panel = livePanel(page, 'query');
  await expect(panel.getByTestId('result-rows')).toContainText('Document dashboard refresh');
  await expect(panel.getByTestId('result-rows')).not.toContainText('Investigate Unicode search');

  // A grouped view is not updatable (55000), and a table a view reads cannot be dropped (2BP01).
  await panel.getByTestId('sql-input').fill('DELETE FROM project_stats');
  await panel.getByTestId('run-button').click();
  await expect(panel.getByTestId('error-code')).toHaveText('55000');
  await panel.getByTestId('sql-input').fill('DROP TABLE issues');
  await panel.getByTestId('run-button').click();
  await expect(panel.getByTestId('error-code')).toHaveText('2BP01');

  await panel.getByTestId('reset-button').click();
  await expect(panel.getByTestId('result-rows')).toContainText('Document dashboard refresh');
});

test('the materialized views page shows stale rows until a refresh', async ({ page }) => {
  await page.goto('./docs/sql/materialized-views/');
  const stale = livePanel(page, 'query');
  await expect(stale.getByTestId('result-rows').locator('td')).toHaveText([
    '1',
    '1',
    '2',
    '3',
    '4',
    '1'
  ]);
  const fresh = livePanel(page, 'refresh');
  await expect(fresh.getByTestId('result-rows').locator('td')).toHaveText([
    '1',
    '1',
    '2',
    '2',
    '4',
    '1'
  ]);

  // A materialized view refuses writes (42809) and protects the table it reads (2BP01).
  await stale.getByTestId('sql-input').fill('DELETE FROM project_totals');
  await stale.getByTestId('run-button').click();
  await expect(stale.getByTestId('error-code')).toHaveText('42809');
  await stale.getByTestId('sql-input').fill('DROP TABLE issues');
  await stale.getByTestId('run-button').click();
  await expect(stale.getByTestId('error-code')).toHaveText('2BP01');
});

test('the materialized views page reads an unpopulated view as 55000', async ({ page }) => {
  await page.goto('./docs/sql/materialized-views/');
  const panel = livePanel(page, 'noData');
  await expect(panel.getByTestId('result-rows')).toContainText('false');
  await panel.getByTestId('sql-input').fill('SELECT * FROM project_totals');
  await panel.getByTestId('run-button').click();
  await expect(panel.getByTestId('error-code')).toHaveText('55000');
  // The index on the stored rows is a table index the planner uses.
  const explain = livePanel(page, 'explain');
  await expect(explain.getByTestId('result-rows')).toContainText('using peak_duration_by_job');
});

test('the views page plans a view like its derived table', async ({ page }) => {
  await page.goto('./docs/sql/views/');
  // EXPLAIN over the view: a Subquery node whose outer id = 1 became a PK lookup.
  const panel = livePanel(page, 'explain');
  await expect(panel.getByTestId('result-rows')).toContainText('Subquery open_issues');
  await expect(panel.getByTestId('result-rows')).toContainText('PK bound: id = 1');
});

test('the views page freezes * at CREATE VIEW', async ({ page }) => {
  await page.goto('./docs/sql/views/');
  // The new pinned column is absent from the saved view.
  const panel = livePanel(page, 'starQuery');
  await expect(panel.getByTestId('result-rows').getByRole('row')).toHaveCount(3);
  await expect(panel.locator('thead')).toContainText('body');
  await expect(panel.locator('thead')).not.toContainText('pinned');
});

test('the views page rewrites view definitions on RENAME', async ({ page }) => {
  await page.goto('./docs/sql/views/');
  // RENAME COLUMN + RENAME TO, then jed_views: the stored text now reads the renamed
  // table under its old label with a column alias list keeping the old column name (views.md §7).
  const panel = livePanel(page, 'rename');
  await expect(panel.getByTestId('result-rows')).toContainText('"tickets" as "issues"');
  await expect(panel.getByTestId('error-code')).toHaveCount(0);
});

test('the views page replaces a view and refuses dropping its columns', async ({ page }) => {
  await page.goto('./docs/sql/views/');
  // CREATE OR REPLACE VIEW appending priority and narrowing to Project 2 (views.md §1.2).
  const panel = livePanel(page, 'replace');
  await expect(panel.getByTestId('result-rows')).toContainText('Document dashboard refresh');
  await expect(panel.locator('thead')).toContainText('priority');
  await expect(panel.getByTestId('result-rows')).not.toContainText('Investigate archived');

  // Dropping an existing column is 42P16.
  await panel
    .getByTestId('sql-input')
    .fill('CREATE OR REPLACE VIEW open_issues AS SELECT id, title FROM issues');
  await panel.getByTestId('run-button').click();
  await expect(panel.getByTestId('error-code')).toHaveText('42P16');
});

test('the views page renames a view and rewrites its dependents', async ({ page }) => {
  await page.goto('./docs/sql/views/');
  // ALTER VIEW RENAME TO + RENAME COLUMN, then jed_views: the dependent view reads the
  // renamed view under its old label, with a column alias list keeping the old column name (§7.1).
  const panel = livePanel(page, 'renameView');
  await expect(panel.getByTestId('result-rows')).toContainText('"backlog" as "open_issues"');
  await expect(panel.getByTestId('error-code')).toHaveCount(0);
});

test('the views page writes through an updatable view', async ({ page }) => {
  await page.goto('./docs/sql/views/');
  // UPDATE / INSERT / DELETE through open_tasks, then the table (views.md §15): task 1
  // renamed, task 4 inserted with done defaulted to false, Ken's open task 3 deleted, and the done
  // task 2 untouched.
  const panel = livePanel(page, 'writeQuery');
  await expect(panel.getByTestId('result-rows')).toContainText('write more docs');
  await expect(panel.getByTestId('result-rows')).toContainText('plan');
  await expect(panel.getByTestId('result-rows')).toContainText('ship it');
  await expect(panel.getByTestId('result-rows')).not.toContainText('review');
  await expect(panel.getByTestId('error-code')).toHaveCount(0);

  // A computed view column is read-only (0A000).
  await panel.getByTestId('sql-input').fill("UPDATE open_tasks SET owner_tag = 'X'");
  await panel.getByTestId('run-button').click();
  await expect(panel.getByTestId('error-code')).toHaveText('0A000');
});

test('the views page upserts through an updatable view', async ({ page }) => {
  await page.goto('./docs/sql/views/');
  // INSERT … ON CONFLICT through open_tasks (views.md §15.7): task 1 is updated and task 5 is
  // inserted.
  const panel = livePanel(page, 'upsertQuery');
  await expect(panel.getByTestId('result-rows')).toContainText('write more docs');
  await expect(panel.getByTestId('result-rows')).toContainText('triage');
  await expect(panel.getByTestId('error-code')).toHaveCount(0);

  // The done task 2 is hidden by the view, so DO UPDATE on it is 55000.
  await panel
    .getByTestId('sql-input')
    .fill(
      "INSERT INTO open_tasks (id, title) VALUES (2, 'x') ON CONFLICT (id) DO UPDATE SET title = excluded.title"
    );
  await panel.getByTestId('run-button').click();
  await expect(panel.getByTestId('error-code')).toHaveText('55000');

  // A computed view column matches no unique constraint (42P10).
  await panel
    .getByTestId('sql-input')
    .fill("INSERT INTO open_tasks (id, title) VALUES (1, 'x') ON CONFLICT (owner_tag) DO NOTHING");
  await panel.getByTestId('run-button').click();
  await expect(panel.getByTestId('error-code')).toHaveText('42P10');
});

test('the views page enforces WITH CHECK OPTION', async ({ page }) => {
  await page.goto('./docs/sql/views/');
  // INSERT through ada_tasks of a row the view shows succeeds (views.md §15.6).
  const panel = livePanel(page, 'checkQuery');
  await expect(panel.getByTestId('result-rows')).toContainText('blog post');
  await expect(panel.getByTestId('error-code')).toHaveCount(0);

  // A row the view would hide, inserted or moved there by an UPDATE, is 44000.
  await panel.getByTestId('sql-input').fill("INSERT INTO ada_tasks VALUES (4, 'triage', 'ken')");
  await panel.getByTestId('run-button').click();
  await expect(panel.getByTestId('error-code')).toHaveText('44000');
  await panel.getByTestId('sql-input').fill("UPDATE ada_tasks SET owner = 'ken' WHERE id = 1");
  await panel.getByTestId('run-button').click();
  await expect(panel.getByTestId('error-code')).toHaveText('44000');
});

test('the queries API page wires up the idiomatic example for each language', async ({ page }) => {
  await page.goto('./docs/api/queries/');
  // Rust accepts SQL text and prepared statements through the same methods.
  await expect(page.getByTestId('code-rust')).toBeVisible();
  await expect(page.getByTestId('code-rust')).toContainText('db.execute(insert, args)');
  await expect(page.getByTestId('code-rust')).toContainText('session.execute(&replay');
  await expect(page.getByTestId('code-rust')).toContainText('query_row');
  await expect(page.getByTestId('code-rust')).toContainText('rows.stats()');
  await expect(page.getByTestId('code-rust')).toContainText('op.actual_cost');
  await expect(page.getByTestId('code-rust')).toContainText('op.actual_rows');

  // Go: the database/sql-style Exec/QueryRow + struct mapping.
  await page.getByTestId('lang-go').click();
  await expect(page.getByTestId('code-go')).toContainText('db.Exec');
  await expect(page.getByTestId('code-go')).toContainText('RowToStructByName');
  await expect(page.getByTestId('code-go')).toContainText('byName.Stats()');
  await expect(page.getByTestId('code-go')).toContainText('op.ActualCost');
  await expect(page.getByTestId('code-go')).toContainText('op.ActualRows');

  // TypeScript: async preparation and iteration through the public worker API.
  await page.getByTestId('lang-ts').click();
  await expect(page.getByTestId('code-ts')).toContainText('session.prepare');
  await expect(page.getByTestId('code-ts')).toContainText('rows.stats');
  await expect(page.getByTestId('code-ts')).toContainText('op.actualCost');
  await expect(page.getByTestId('code-ts')).toContainText('op.actualRows');
  await expect(page.getByTestId('code-ts')).toContainText('jed-ts');
});

test('the host-functions API page wires up the idiomatic example for each language', async ({
  page
}) => {
  await page.goto('./docs/api/host-functions/');
  // The page has three examples: registering a function (first), a lane kernel (second) and an
  // aggregate (third).
  const code = (lang: string, n: number) => page.getByTestId(`code-${lang}`).nth(n);
  // Default (Rust): build an Environment and register a HostFunction.
  await expect(code('rust', 0)).toBeVisible();
  await expect(code('rust', 0)).toContainText('Environment::builder');
  await expect(code('rust', 0)).toContainText('register_function');
  await expect(code('rust', 1)).toContainText('HostFunction::lanes');
  await expect(code('rust', 2)).toContainText('HostAggregate::new');
  await expect(code('rust', 2)).toContainText('register_aggregate');

  // Go: NewHostFunction + RegisterFunction on the environment builder.
  await page.getByTestId('lang-go').first().click();
  await expect(code('go', 0)).toContainText('NewHostFunction');
  await expect(code('go', 0)).toContainText('RegisterFunction');
  await expect(code('go', 1)).toContainText('NewHostLaneFunction');
  await expect(code('go', 2)).toContainText('NewHostAggregate');
  await expect(code('go', 2)).toContainText('RegisterAggregate');

  // TypeScript: registerFunction runs inside the database worker's configure callback.
  await page.getByTestId('lang-ts').first().click();
  await expect(code('ts', 0)).toContainText('registerFunction');
  await expect(code('ts', 0)).toContainText('jed-ts');
  await expect(code('ts', 1)).toContainText('laneKernel');
  await expect(code('ts', 2)).toContainText('registerAggregate');
});

test('the reference pages are generated from the spec', async ({ page }) => {
  await page.goto('./docs/reference/errors/');
  // 54P01 (cost limit) and 23514 (check violation) come straight from spec/errors/registry.toml.
  await expect(page.getByRole('cell', { name: '54P01' })).toBeVisible();
  await expect(page.getByRole('cell', { name: '23514', exact: true })).toBeVisible();
});

test('docs search (Pagefind) returns results from the built index', async ({ page }) => {
  // Hold the Pagefind runtime back so the query is typed before the index has loaded: the box is
  // enabled at once, and a query typed early must still run once the runtime is ready.
  await page.route('**/pagefind/pagefind.js', async (route) => {
    await new Promise((resolve) => setTimeout(resolve, 1500));
    await route.continue();
  });
  await page.goto('./docs/');
  const input = page.getByTestId('search-input');
  await expect(input).toBeEnabled();
  await input.fill('decimal');
  // Pagefind loads index shards on demand; results appear asynchronously.
  await expect(page.getByTestId('search-results')).toBeVisible();
  await expect(page.getByTestId('search-results')).toContainText('Types');
  // Match a result by its title, not a substring of any result (`Host types` also says decimal).
  await page
    .getByTestId('search-results')
    .getByRole('link')
    .filter({ has: page.getByText(/^(Types|Type reference)$/) })
    .first()
    .click();
  await expect(page).toHaveURL(/\/docs\/(?:sql|reference)\/types\//);
  await expect(page.locator('article h1')).toBeVisible();
});

test('the explain page renders a live plan with the PK-bound access path', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  // EXPLAIN SELECT ... WHERE id = 3: a PK point lookup under the residual Filter.
  const panel = livePanel(page, 'pkBound');
  await expect(panel.getByTestId('result-rows')).toContainText('Scan issues');
  await expect(panel.getByTestId('result-rows')).toContainText('PK bound: id = 3');
  await expect(panel.getByTestId('result-rows')).toContainText('Filter');
  await expect(panel).toContainText('est_rows');
  await expect(panel).toContainText('est_cost');
});

test('the explain page shows bounded top-k on a blocking sort', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  const panel = livePanel(page, 'fullScan');
  await expect(panel.getByTestId('result-rows')).toContainText('Sort');
  await expect(panel.getByTestId('result-rows')).toContainText('keys=1, top-k=2');
});

test('the explain page shows the OR / IN-list interval-set access path', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  // EXPLAIN SELECT ... WHERE id IN (1, 3, 5): a union of point probes, labelled
  // "PK interval set" (cost.md §3 "OR / IN-list").
  const panel = livePanel(page, 'pointSet');
  await expect(panel.getByTestId('result-rows')).toContainText('Scan issues');
  await expect(panel.getByTestId('result-rows')).toContainText('PK interval set: id; intervals=3');
});

test('the explain page shows key = ANY(array) as an interval set', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  // EXPLAIN SELECT ... WHERE id = ANY(ARRAY[1, 3, 5]): one array disjunct whose elements are the
  // point probes (cost.md §3 "OR / IN-list").
  const panel = livePanel(page, 'anyPointSet');
  await expect(panel.getByTestId('result-rows')).toContainText('Scan issues');
  await expect(panel.getByTestId('result-rows')).toContainText(
    'PK interval set: id; intervals=1; arrays=1'
  );
});

test('the explain page shows a composite-key tuple set', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  // EXPLAIN ... WHERE issue_id = 3 AND day_no = ANY(ARRAY[7, 42, 99]): one tuple probe per (issue_id, day_no)
  // pair (cost.md §3 "Composite primary keys").
  const panel = livePanel(page, 'tupleSet');
  await expect(panel.getByTestId('result-rows')).toContainText('Scan issue_metrics');
  await expect(panel.getByTestId('result-rows')).toContainText(
    'PK interval set: issue_id, day_no; intervals=1; arrays=1'
  );
});

test('the explain page shows a multi-column index tuple set', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  // EXPLAIN ... WHERE issue_id = 3 AND day_no = ANY(ARRAY[7, 42, 99]) over an index on (issue_id, day_no): one
  // index probe per (issue_id, day_no) pair (cost.md §3 "Multi-column secondary indexes").
  const panel = livePanel(page, 'indexTupleSet');
  await expect(panel.getByTestId('result-rows')).toContainText('Scan issue_history');
  await expect(panel.getByTestId('result-rows')).toContainText(
    'Index interval set: using event_by_issue_day (issue_id, day_no); intervals=1; arrays=1'
  );
});

test('the explain page shows the index-nested-loop access path on a join', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  // The demo authors issues first, but P7 physically drives comments and makes issues the per-outer-row
  // PK seek, labelled Index-nested-loop.
  const panel = livePanel(page, 'indexNestedLoop');
  await expect(panel.getByTestId('result-rows')).toContainText('Nested Loop');
  await expect(panel.getByTestId('result-rows')).toContainText(
    'Index-nested-loop PK bound: id = join'
  );
});

test('the explain page shows the deterministic hash-join operator', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  // An equality join between two columns with no usable index.
  const panel = livePanel(page, 'hashJoin');
  await expect(panel.getByTestId('result-rows')).toContainText('Hash Join');
  await expect(panel.getByTestId('result-rows')).toContainText('inner; keys=1; on:conjuncts=1');
});

test('the explain page shows both existence joins on the issue filter', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  const rows = livePanel(page, 'existence').getByTestId('result-rows');
  await expect(rows).toContainText('Hash Semi Join');
  await expect(rows).toContainText('Hash Anti Join');
  await expect(livePanel(page, 'firstMatch').getByTestId('result-rows')).toContainText(
    'Index Only Anti Join'
  );
});

test('the explain page costs a LEFT join driven by a series', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  const rows = livePanel(page, 'leftHash').getByTestId('result-rows');
  await expect(rows).toContainText('Hash Join');
  await expect(rows).toContainText('left; keys=1');
  await expect(rows).toContainText('SRF generate_series');
});

test('the explain page shows a bounded N-way physical join tree', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  const panel = livePanel(page, 'nwayJoin');
  await expect(panel.getByTestId('result-rows')).toContainText('Scan issues');
  await expect(panel.getByTestId('result-rows')).toContainText('Scan comments');
  await expect(panel.getByTestId('result-rows')).toContainText('Scan projects');
});

test('the explain page shows a WHERE conjunct pushed into its scan', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  // a join whose single-table conjuncts run inside each table's scan (planner.md §3.2).
  const panel = livePanel(page, 'pushdown');
  await expect(panel.getByTestId('result-rows')).toContainText('filter:conjuncts=1');
  await expect(panel.getByTestId('result-rows')).not.toContainText('Filter');
});

test('the explain page folds constant expressions', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  // `1 + 2` folds to 3 and bounds the primary key; `1 = 1` drops out; VERBOSE prints the folded
  // select-list item (planner.md §3.7).
  const panel = livePanel(page, 'constantFolding');
  await expect(panel.getByTestId('result-rows')).toContainText('PK bound: id = 3');
  await expect(panel.getByTestId('result-rows')).toContainText("'01:00:00'");
  await expect(panel.getByTestId('result-rows')).toContainText('100]');
});

test('the explain page shows a proven WHERE contradiction', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  // `priority > 5 AND priority < 3`: nothing is read (planner.md §3.1).
  const panel = livePanel(page, 'contradiction');
  await expect(panel.getByTestId('result-rows')).toContainText('conjuncts=2; contradiction');
});

test('the explain page shows a WHERE conjunct moved into a FROM subquery', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  // The subquery's body plans the moved `id = 3` as a PK lookup (planner.md §3.2).
  const panel = livePanel(page, 'derivedPushdown');
  await expect(panel.getByTestId('result-rows')).toContainText('Subquery v');
  await expect(panel.getByTestId('result-rows')).toContainText('PK bound: id = 3');
});

test('the explain page shows a WHERE conjunct moved below a grouped subquery', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  // The grouping-column `project_id = 2` filters the scan of issues under the Aggregate (§3.2).
  const panel = livePanel(page, 'groupedPushdown');
  await expect(panel.getByTestId('result-rows')).toContainText('Aggregate');
  await expect(panel.getByTestId('result-rows')).toContainText('Filter');
});

test('the explain page shows a WHERE conjunct moved below a window', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  // `project_id = 2` is every window's PARTITION BY key, so it filters the scan of issues below the Window (§3.2).
  const panel = livePanel(page, 'windowPushdown');
  await expect(panel.getByTestId('result-rows')).toContainText('Window');
  await expect(panel.getByTestId('result-rows')).toContainText('Filter');
});

test('the explain page shows a WHERE conjunct moved into an inlined CTE', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  // The single-reference CTE is planned at its CTE Scan, where `id = 3` is a PK lookup (§3.4).
  const panel = livePanel(page, 'ctePushdown');
  await expect(panel.getByTestId('result-rows')).toContainText('CTE Scan c');
  await expect(panel.getByTestId('result-rows')).toContainText('PK bound: id = 3');
});

test('the explain page shows a WHERE conjunct moved into every set-operation branch', async ({
  page
}) => {
  await page.goto('./docs/sql/explain/');
  // `x.id = 3` seeks the PK of issues in one UNION branch and filters comments in the other.
  const panel = livePanel(page, 'setopPushdown');
  await expect(panel.getByTestId('result-rows')).toContainText('Union');
  await expect(panel.getByTestId('result-rows')).toContainText('PK bound: id = 3');
  await expect(panel.getByTestId('result-rows')).toContainText('Scan comments');
});

test('the explain page shows an ON conjunct pushed to the NULL-extended side', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  // `c.id > 5` runs in the scan of comments; the LEFT join keeps one ON conjunct (§3.3).
  const panel = livePanel(page, 'onPushdown');
  await expect(panel.getByTestId('result-rows')).toContainText('left; keys=1; on:conjuncts=1');
  await expect(panel.getByTestId('result-rows')).toContainText('filter:conjuncts=1');
});

test('the explain page runs EXPLAIN ANALYZE with a deterministic cost', async ({ page }) => {
  await page.goto('./docs/sql/explain/');
  // EXPLAIN ANALYZE: the Analyze root reports the real accrued cost + row count.
  const panel = livePanel(page, 'analyze');
  await expect(panel.getByTestId('result-rows')).toContainText('Analyze');
  await expect(panel.getByTestId('result-rows')).toContainText('cost=');
  await expect(panel.getByTestId('result-grid')).toContainText('actual_rows');
  await expect(panel.getByTestId('result-grid')).toContainText('rows_removed');
});

test('the pattern-matching page autoruns the regexp_matches and split demos', async ({ page }) => {
  await page.goto('./docs/sql/pattern-matching/');
  // regexp_matches with `g`: one row per key=value pair.
  const matchesRows = livePanel(page, 'regexpMatches').getByTestId('result-rows');
  await expect(matchesRows).toContainText('port');
  await expect(matchesRows).toContainText('5432');
  // regexp_split_to_table: the runs of whitespace split the words.
  const tableRows = livePanel(page, 'regexpSplitTable').getByTestId('result-rows');
  await expect(tableRows).toContainText('quick');
  await expect(tableRows).toContainText('brown');
  // regexp_split_to_array over a seeded column.
  const arrayRows = livePanel(page, 'regexpSplitArray').getByTestId('result-rows');
  await expect(arrayRows).toContainText('{bob,work,example,org}');
});
