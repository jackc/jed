// generic-functions.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import {
  arrayValueWithShape,
  intValue,
  nullValue,
  type EnvironmentBuilder
} from 'jed-ts/browser/worker';

export function configure(builder: EnvironmentBuilder): void {
  // last_item(anyarray) -> anyelement: the last element of an array of any type, returned as that
  // element type (i64 for an i64[], text for a text[]). An empty array gives NULL.
  builder.registerFunction({
    name: 'last_item',
    argTypes: ['anyarray'],
    result: 'anyelement',
    volatility: 'immutable',
    kernel: (_ctx, args) => {
      const a = args[0];
      return a.kind === 'array' && a.elements.length > 0
        ? a.elements[a.elements.length - 1]
        : nullValue();
    }
  });

  // Start each dimension at zero, preserving the elements in row-major order.
  builder.registerFunction({
    name: 'zero_based',
    argTypes: ['anyarray'],
    result: 'anyarray',
    volatility: 'immutable',
    kernel: (_ctx, args) => {
      const a = args[0];
      if (a.kind !== 'array') return nullValue();
      const lbounds = a.dims.map(() => 0);
      return arrayValueWithShape(a.dims, lbounds, a.elements);
    }
  });

  // halve(family:integer) -> same_as_input: any integer width at no conversion cost, the result of
  // the argument's own width (an i16 column gives an i16).
  builder.registerFunction({
    name: 'halve',
    argTypes: ['family:integer'],
    result: 'same_as_input',
    volatility: 'immutable',
    kernel: (_ctx, args) => intValue((args[0] as { kind: 'int'; int: bigint }).int / 2n)
  });

  // either(anycompatible, anycompatible) -> anycompatible: the arguments' common type, as COALESCE
  // unifies them. The kernel receives both converted to it (an i32 and a numeric arrive as numeric).
  builder.registerFunction({
    name: 'either',
    argTypes: ['anycompatible', 'anycompatible'],
    result: 'anycompatible',
    volatility: 'immutable',
    strict: false,
    kernel: (_ctx, args) => (args[0].kind !== 'null' ? args[0] : args[1])
  });
}

// In a separate Node application module:
// import { openDatabase } from 'jed-ts';
// const db = await openDatabase('tracker.jed', {
//   extensionModule: new URL('./generic-functions.ts', import.meta.url).href
// });
// const r = await db.get(`SELECT last_item(ARRAY(
//     SELECT person_id FROM assignments WHERE issue_id = 8 ORDER BY person_id
//   )) AS a,
//   halve(CAST(9 AS i16)) AS b,
//   either(NULL, 2.5) AS c, either(CAST(1 AS i32), 2.5) AS d,
//   (zero_based(ARRAY[ARRAY[1,2], ARRAY[3,4]]))[1][0] AS e`);
// console.log(r.a, r.b, String(r.c), String(r.d), r.e); // 18n 4n 2.5 1 3n
// await db.close();
