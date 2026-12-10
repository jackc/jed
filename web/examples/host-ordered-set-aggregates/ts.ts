// ordered-set-aggregates.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import {
  arrayValue,
  intValue,
  nullValue,
  type EnvironmentBuilder,
  type Value
} from 'jed-ts/browser/worker';

const intOf = (v: Value): bigint => (v.kind === 'int' ? v.int : 0n);
const values = (state: Value): bigint[] =>
  state.kind === 'array' ? state.elements.map(intOf) : [];

export function configure(builder: EnvironmentBuilder): void {
  // collect appends each row's value to an array state. jed feeds the step the group's rows
  // sorted by the WITHIN GROUP keys, so the array ends up in key order.
  const collect = (_ctx: unknown, state: Value, args: Value[]) =>
    arrayValue([...(state.kind === 'array' ? state.elements : []), args[0]]);

  // nth_smallest(n) WITHIN GROUP (ORDER BY x): the n-th value in key order, NULL past the end.
  // n is a direct argument: evaluated once per group and passed to the final function.
  builder.registerAggregate({
    name: 'nth_smallest',
    orderedSet: true,
    directArgs: ['i64'],
    args: ['i64'],
    state: 'i64[]',
    result: 'i64',
    step: collect,
    initial: arrayValue([]),
    keepsInputs: true,
    orderedSetFinal: (_ctx, state, direct) => {
      const vals = values(state);
      const n = intOf(direct[0]);
      if (n < 1n || n > BigInt(vals.length)) return nullValue();
      return intValue(vals[Number(n) - 1]);
    }
  });

  // below(h) WITHIN GROUP (ORDER BY x): a hypothetical-set aggregate, as rank(h) is — how many
  // values sort before the hypothetical value h. hypothetical checks that the last direct argument
  // has the aggregated argument's type.
  builder.registerAggregate({
    name: 'below',
    orderedSet: true,
    directArgs: ['i64'],
    args: ['i64'],
    state: 'i64[]',
    result: 'i64',
    step: collect,
    initial: arrayValue([]),
    keepsInputs: true,
    hypothetical: true,
    orderedSetFinal: (_ctx, state, direct) => {
      const h = intOf(direct[0]);
      return intValue(BigInt(values(state).filter((v) => v < h).length));
    }
  });
}

// In a separate Node application module:
// const db = await createMemoryDatabase({
//   extensionModule: new URL('./ordered-set-aggregates.ts', import.meta.url).href
// });
// await db.execute('CREATE TABLE scores (id i64 PRIMARY KEY, team text, points i64)');
// await db.execute("INSERT INTO scores VALUES (1, 'a', 30), (2, 'a', 10), (3, 'a', 20), (4, 'b', 7), (5, 'b', 9)");
// await db.all(`SELECT team,
//   nth_smallest(2) WITHIN GROUP (ORDER BY points) AS second,
//   nth_smallest(1) WITHIN GROUP (ORDER BY points DESC) AS top,
//   below(15) WITHIN GROUP (ORDER BY points) AS under
//   FROM scores GROUP BY team ORDER BY team`);
// // [{ team: 'a', second: 20n, top: 30n, under: 1n }, { team: 'b', second: 9n, top: 9n, under: 2n }]
// await db.close();
