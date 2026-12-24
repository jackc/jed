// window-functions.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import { intValue, nullValue, type EnvironmentBuilder, type Value } from 'jed-ts/browser/worker';

const intOf = (v: Value): bigint => (v.kind === 'int' ? v.int : 0n);

export function configure(builder: EnvironmentBuilder): void {
  // prev(value, n DEFAULT 1): the value n rows before the current one in its partition, NULL
  // before the first row (PostgreSQL's lag). The kernel runs once per row and reads the partition
  // through its window accessor.
  builder.registerFunction({
    name: 'prev',
    argTypes: ['anyelement', 'i64'],
    result: 'anyelement',
    windowKernel: (_ctx, w) => {
      const off = w.argCurrent(1);
      if (off.kind === 'null') return nullValue();
      return w.argInPartition(0, -Number(intOf(off)), 'current') ?? nullValue();
    },
    volatility: 'immutable',
    paramNames: ['value', 'n'],
    defaults: [intValue(1n)]
  });

  // spread(x): the largest minus the smallest value in the current row's frame. Declared
  // frame-sensitive, it may read its frame; argInFrame counts only the rows EXCLUDE keeps.
  builder.registerFunction({
    name: 'spread',
    argTypes: ['i64'],
    result: 'i64',
    windowKernel: (_ctx, w) => {
      let lo = 0n;
      let hi = 0n;
      let seen = false;
      for (let i = 0; ; i++) {
        const v = w.argInFrame(0, i, 'head');
        if (v === null) break; // past the frame
        if (v.kind !== 'int') continue;
        if (!seen || v.int < lo) lo = v.int;
        if (!seen || v.int > hi) hi = v.int;
        seen = true;
      }
      return seen ? intValue(hi - lo) : nullValue();
    },
    volatility: 'immutable',
    frameSensitive: true
  });
}

// In a separate Node application module:
// import { openDatabase } from 'jed-ts';
// const db = await openDatabase('tracker.jed', {
//   extensionModule: new URL('./window-functions.ts', import.meta.url).href
// });
// // A window function is called with OVER, as row_number or lag is.
// console.log(await db.all(`SELECT id, prev(priority) OVER w AS p, spread(priority) OVER (w ROWS 1 PRECEDING) AS s
//   FROM issues WHERE id <= 5 WINDOW w AS (PARTITION BY project_id ORDER BY id) ORDER BY id`));
// // [{ id: 1n, p: null, s: 0n }, { id: 2n, p: 0n, s: 1n }, { id: 3n, p: null, s: 0n },
// //  { id: 4n, p: 1n, s: 0n }, { id: 5n, p: null, s: 0n }]
// await db.close();
