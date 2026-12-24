// cents-extension.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import { EngineError, type EnvironmentBuilder } from 'jed-ts/browser/worker';

export function configure(builder: EnvironmentBuilder): void {
  // cents is a non-negative amount of money written "$12.34". It claims the int64 layout class, so
  // jed stores, keys, sorts and costs it exactly like an i64, and the input and output see a bigint,
  // not bytes.
  builder.registerType({
    name: 'cents',
    componentId: 'example.com/money',
    class: 'int64',
    input: (text: string): bigint => {
      const match = /^\$([0-9]+)\.([0-9]{2})$/.exec(text);
      if (match === null) {
        throw new EngineError('invalid_text_representation', `invalid cents: ${text}`);
      }
      // A value past the int64 class's range is the engine's 22003.
      return BigInt(match[1]) * 100n + BigInt(match[2]);
    },
    output: (v: bigint): string => `$${v / 100n}.${(v % 100n).toString().padStart(2, '0')}`
  });
  // yesno is a "yes" or "no" answer. It claims the bool layout class, so jed stores, keys and sorts
  // it exactly like a boolean (false before true), and the input and output see a boolean. It is
  // still not a boolean: WHERE wants a comparison (taxed = 'yes'), not the bare column.
  builder.registerType({
    name: 'yesno',
    componentId: 'example.com/money',
    class: 'bool',
    input: (text: string): boolean => {
      if (text === 'yes') return true;
      if (text === 'no') return false;
      throw new EngineError('invalid_text_representation', `invalid yesno: ${text}`);
    },
    output: (v: boolean): string => (v ? 'yes' : 'no')
  });
}

// In a separate Node application module:
// import { readFile } from 'node:fs/promises';
// import { createMemoryDatabase, hostBoolValue, hostIntValue, render } from 'jed-ts';
//
// const db = await createMemoryDatabase({
//   extensionModule: new URL('./cents-extension.ts', import.meta.url).href
// });
// await db.executeScript(await readFile('issue-tracker.sql', 'utf8'));
// await db.execute('CREATE TABLE issue_price (issue_id i64 REFERENCES issues(id), sku text PRIMARY KEY, amount cents NOT NULL, taxed yesno NOT NULL)');
// await db.execute('CREATE INDEX price_amount ON issue_price (amount)');
// // Values built from the types are bound as parameters like any other.
// await db.execute(
//   "INSERT INTO issue_price VALUES (1, 'triage', '$4.50', 'yes'), (2, 'review', '$12.00', 'yes'), (3, 'test', $1, $2)",
//   [hostIntValue('cents', 375n), hostBoolValue('yesno', false)]
// );
//
// // The comparison seeks the index as it would an i64 key; the order is numeric. A raw row keeps
// // the host values: render() gives their text, .int a cents bigint, .bool a yesno boolean.
// const rows = await db.query(
//   "SELECT sku, amount, taxed FROM issue_price WHERE amount < '$10.00' ORDER BY amount"
// );
// for await (const [sku, amount, taxed] of rows) {
//   const n = amount.kind === 'host' ? amount.int : undefined;
//   const b = taxed.kind === 'host' ? taxed.bool : undefined;
//   // test $3.75 (375) no (false), triage $4.50 (450) yes (true)
//   console.log(`${render(sku)} ${render(amount)} (${n}) ${render(taxed)} (${b})`);
// }
// // WHERE taxed alone is 42804 (a yesno is not a boolean); compare it instead.
// const { n } = await db.get("SELECT count(*) AS n FROM issue_price WHERE taxed = 'yes'"); // 2n
// await db.close();
