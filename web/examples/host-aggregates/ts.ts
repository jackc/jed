// issue-aggregates.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import { intValue, textValue, type EnvironmentBuilder } from 'jed-ts/browser/worker';

export function configure(builder: EnvironmentBuilder): void {
  // sum_sq(i64) -> the sum of squares. The state is an ordinary SQL value (here an i64) that starts
  // at the initial state 0; the step folds one row into it. A NULL argument is skipped, so the step
  // never sees one, and a group with no rows ends in the initial state.
  builder.registerAggregate({
    name: 'sum_sq',
    args: ['i64'],
    state: 'i64',
    result: 'i64',
    initial: intValue(0n),
    step: (_ctx, state, args) => {
      const acc = (state as { kind: 'int'; int: bigint }).int;
      const x = (args[0] as { kind: 'int'; int: bigint }).int;
      return intValue(acc + x * x);
    }
  });

  // tags(text) -> "[a, b, …]". The state is the text joined so far; the final function turns it
  // into the result. The result depends on the order rows arrive, so the aggregate says so; give it
  // an order with ORDER BY inside the call.
  builder.registerAggregate({
    name: 'tags',
    args: ['text'],
    state: 'text',
    result: 'text',
    initial: textValue(''),
    step: (_ctx, state, args) => {
      const acc = (state as { kind: 'text'; text: string }).text;
      const x = (args[0] as { kind: 'text'; text: string }).text;
      return textValue(acc === '' ? x : `${acc}, ${x}`);
    },
    final: (_ctx, state) => textValue(`[${(state as { kind: 'text'; text: string }).text}]`),
    orderDependent: true
  });

  // tags(prefix, tag) runs once per row. The unary tags above collects the results.
  builder.registerFunction({
    name: 'tags',
    argTypes: ['text', 'text'],
    result: 'text',
    engineKernel: 'text_concat'
  });
}

// In a separate Node application module:
// import { openDatabase } from 'jed-ts';
// const db = await openDatabase('tracker.jed', {
//   extensionModule: new URL('./issue-aggregates.ts', import.meta.url).href
// });
// console.log(await db.all(`SELECT project_id, sum_sq(priority) AS sq, tags(tags('#', id::text) ORDER BY id) FILTER (WHERE priority >= 1) AS tags
//   FROM issues WHERE id <= 6 AND project_id <= 2 GROUP BY project_id ORDER BY project_id`));
// // [{ project_id: 1n, sq: 4n, tags: '[#3]' }, { project_id: 2n, sq: 2n, tags: '[#2, #4]' }]
// await db.close();
