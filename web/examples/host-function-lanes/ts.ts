// line-total.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import {
  EngineError,
  HostLaneError,
  type EnvironmentBuilder,
  type VarLane
} from 'jed-ts/browser/worker';

const I64_MIN = -(2n ** 63n);
const I64_MAX = 2n ** 63n - 1n;

export function configure(builder: EnvironmentBuilder): void {
  // line_total(price_cents, qty) -> the line's total, as a LANE kernel: each argument arrives as a
  // typed array for the whole batch (args[0] is a BigInt64Array of every row's i64, args[1] an
  // Int32Array of every row's i32), and the kernel writes row i's result into out[i] — a plain loop
  // over typed arrays, with no Value per row. A NULL argument never reaches it (the row's result is
  // NULL).
  builder.registerFunction({
    name: 'line_total',
    argTypes: ['i64', 'i32'],
    result: 'i64',
    volatility: 'immutable', // jed can batch calls, so avoid relying on invocation counts
    laneKernel: (_ctx, args, out) => {
      const prices = args[0] as BigInt64Array;
      const qtys = args[1] as Int32Array;
      const totals = out as BigInt64Array;
      for (let i = 0; i < prices.length; i++) {
        const total = prices[i] * BigInt(qtys[i]);
        if (total < I64_MIN || total > I64_MAX) {
          // Fail at this row: the rows before it stand, and the statement fails here, as a one-row
          // call would.
          throw new HostLaneError(
            i,
            new EngineError('numeric_value_out_of_range', 'line_total out of range')
          );
        }
        totals[i] = total;
      }
    }
  });

  // shout(text) -> the text with ASCII letters raised. A text lane is one byte array (blob) holding
  // every row's UTF-8 back to back, with ends[i] where row i stops; a text result is one byte array
  // per row.
  builder.registerFunction({
    name: 'shout',
    argTypes: ['text'],
    result: 'text',
    volatility: 'immutable',
    laneKernel: (_ctx, args, out) => {
      const { blob, ends } = args[0] as VarLane;
      const results = out as Uint8Array[];
      let start = 0;
      for (let i = 0; i < ends.length; i++) {
        const s = blob.slice(start, ends[i]);
        for (let k = 0; k < s.length; k++) {
          if (s[k] >= 0x61 && s[k] <= 0x7a) s[k] -= 0x20;
        }
        results[i] = s;
        start = ends[i];
      }
    }
  });
}

// In a separate Node application module:
// import { readFile } from 'node:fs/promises';
// import { createMemoryDatabase } from 'jed-ts';
// const db = await createMemoryDatabase({
//   extensionModule: new URL('./line-total.ts', import.meta.url).href
// });
// await db.executeScript(await readFile('issue-tracker.sql', 'utf8'));
// await db.execute("CREATE TABLE issue_expense (id i64 PRIMARY KEY REFERENCES issues(id), item text, price_cents i64, qty i32)");
// await db.execute("INSERT INTO issue_expense VALUES (1, 'review', 1250, 2), (2, 'audit', 400, 5), (3, 'scan', 150, NULL)");
// console.log(await db.all('SELECT shout(item) AS item, line_total(price_cents, qty) AS total FROM issue_expense ORDER BY id'));
// // [{ item: 'REVIEW', total: 2500n }, { item: 'AUDIT', total: 2000n }, { item: 'SCAN', total: null }]
// await db.close();
