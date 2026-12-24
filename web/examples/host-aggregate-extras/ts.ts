// estimate-aggregates.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import { intValue, type EnvironmentBuilder, type Value } from 'jed-ts/browser/worker';

const intOf = (v: Value): bigint => (v.kind === 'int' ? v.int : 0n);

export function configure(builder: EnvironmentBuilder): void {
  // msum(i64) -> the sum, with a moving implementation for sliding window frames: when the frame's
  // start moves, jed removes each leaving row with the inverse instead of re-adding the frame.
  const add = (_ctx: unknown, state: Value, args: Value[]) =>
    intValue(intOf(state) + intOf(args[0]));
  builder.registerAggregate({
    name: 'msum',
    args: ['i64'],
    state: 'i64',
    result: 'i64',
    step: add,
    movingState: 'i64',
    movingStep: add,
    movingInverse: (_ctx, state, args) => intValue(intOf(state) - intOf(args[0]))
  });

  // missing(i64) -> how many rows have a NULL argument. A non-strict step sees every row, NULLs
  // included.
  builder.registerAggregate({
    name: 'missing',
    args: ['i64'],
    state: 'i64',
    result: 'i64',
    initial: intValue(0n),
    strict: false,
    step: (_ctx, state, args) => (args[0].kind === 'null' ? intValue(intOf(state) + 1n) : state)
  });

  // rows(*) -> the row count. An aggregate of no argument types is called with *, as count(*) is.
  builder.registerAggregate({
    name: 'rows',
    args: [],
    state: 'i64',
    result: 'i64',
    initial: intValue(0n),
    step: (_ctx, state) => intValue(intOf(state) + 1n)
  });
}

// In a separate Node application module:
// import { readFile } from 'node:fs/promises';
// import { createMemoryDatabase } from 'jed-ts';
// const db = await createMemoryDatabase({
//   extensionModule: new URL('./estimate-aggregates.ts', import.meta.url).href
// });
// await db.executeScript(await readFile('issue-tracker.sql', 'utf8'));
// await db.execute('CREATE TABLE issue_estimate (id i64 PRIMARY KEY REFERENCES issues(id), v i64)');
// await db.execute('INSERT INTO issue_estimate VALUES (1, 5), (2, NULL), (3, 7), (4, 1)');
// console.log(await db.all(`SELECT id, msum(v) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) AS s,
//   missing(v) OVER () AS m, rows(*) OVER () AS n FROM issue_estimate ORDER BY id`));
// // [{ id: 1n, s: 5n, m: 1n, n: 4n }, { id: 2n, s: 5n, m: 1n, n: 4n },
// //  { id: 3n, s: 7n, m: 1n, n: 4n }, { id: 4n, s: 8n, m: 1n, n: 4n }]
// await db.close();
