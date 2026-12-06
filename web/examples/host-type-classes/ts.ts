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
}

// In a separate Node application module:
// import { createMemoryDatabase, hostIntValue, render } from 'jed-ts';
//
// const db = await createMemoryDatabase({
//   extensionModule: new URL('./cents-extension.ts', import.meta.url).href
// });
// await db.execute('CREATE TABLE price (sku text PRIMARY KEY, amount cents NOT NULL)');
// await db.execute('CREATE INDEX price_amount ON price (amount)');
// // A value built from the type is bound as a parameter like any other.
// await db.execute("INSERT INTO price VALUES ('tea', '$4.50'), ('cake', '$12.00'), ('jam', $1)",
//   [hostIntValue('cents', 375n)]);
//
// // The comparison seeks the index as it would an i64 key; the order is numeric. A raw row keeps
// // the host value: render() gives its text, .int its bigint.
// const rows = await db.query("SELECT sku, amount FROM price WHERE amount < '$10.00' ORDER BY amount");
// for await (const [sku, amount] of rows) {
//   const n = amount.kind === 'host' ? amount.int : undefined;
//   // jam $3.75 (375), tea $4.50 (450)
//   console.log(`${render(sku)} ${render(amount)} (${n})`);
// }
// await db.close();
