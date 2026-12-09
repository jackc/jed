// call-notation.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import { textValue, type EnvironmentBuilder, type Value } from 'jed-ts/browser/worker';

function str(v: Value): string {
  switch (v.kind) {
    case 'text':
      return v.text;
    case 'int':
      return String(v.int);
    default:
      return '';
  }
}

export function configure(builder: EnvironmentBuilder): void {
  // label(name text, prefix text DEFAULT 'item', sep text DEFAULT ': ') -> text. A call may omit
  // the trailing arguments, or pass any of them by name: label('x'), label('x', sep => '/').
  builder.registerFunction({
    name: 'label',
    argTypes: ['text', 'text', 'text'],
    result: 'text',
    paramNames: ['name', 'prefix', 'sep'],
    defaults: [textValue('item'), textValue(': ')],
    volatility: 'immutable',
    kernel: (_ctx, args) => textValue(str(args[1]) + str(args[2]) + str(args[0]))
  });

  // csv(VARIADIC anyarray) -> text: one or more arguments of one type, which the kernel receives
  // as one array: csv(1, 2, 3), or csv(VARIADIC ARRAY[1, 2, 3]) to pass an array as it is.
  builder.registerFunction({
    name: 'csv',
    argTypes: ['anyarray'],
    result: 'text',
    variadic: true,
    volatility: 'immutable',
    kernel: (_ctx, args) => {
      const a = args[0];
      return textValue(a.kind === 'array' ? a.elements.map(str).join(',') : '');
    }
  });
}

// In a separate Node application module:
// const db = await createMemoryDatabase({
//   extensionModule: new URL('./call-notation.ts', import.meta.url).href
// });
// const r = await db.get(
//   "SELECT label('x') AS a, label('x', sep => '/') AS b, label(prefix => 'tag', name => 'y') AS c, " +
//     "csv(1, 2, 3) AS d, csv(VARIADIC ARRAY['a', 'b']) AS e"
// );
// console.log(r.a, r.b, r.c, r.d, r.e); // item: x item/x tag: y 1,2,3 a,b
// await db.close();
