// named-kernels.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import {
  kernelEnum,
  kernelType,
  render,
  textValue,
  type EnvironmentBuilder
} from 'jed-ts/browser/worker';

export function configure(builder: EnvironmentBuilder): void {
  // myapp.status_label: a kernel over an enum with exactly these labels. SQL binds it to a
  // database's enum type with CREATE FUNCTION; an enum with other labels is refused (22023).
  builder.registerKernel({
    name: 'myapp.status_label',
    args: [kernelEnum('new', 'paid', 'shipped')],
    result: kernelType('text'),
    kernel: (_ctx, args) => textValue(`order is ${render(args[0])}`),
    volatility: 'immutable',
    traps: false,
    version: 1
  });
}

// In a separate Node application module:
// const db = await createMemoryDatabase({
//   extensionModule: new URL('./named-kernels.ts', import.meta.url).href
// });
// // A migration creates the type and the functions over it; both are stored in the file.
// await db.run("CREATE TYPE order_status AS ENUM ('new', 'paid', 'shipped')");
// await db.run(
//   "CREATE FUNCTION status_label(order_status) RETURNS text LANGUAGE internal AS 'myapp.status_label' IMMUTABLE"
// );
// // One of jed's own kernels, with a defaulted parameter.
// // Choose the default before using bump in a stored expression such as an index.
// await db.run(
//   "CREATE FUNCTION bump(n i64, by i64 DEFAULT 1) RETURNS i64 LANGUAGE internal AS 'int64_add'"
// );
// await db.run('CREATE TABLE orders (id i64 PRIMARY KEY, status order_status)');
// await db.run("INSERT INTO orders VALUES (1, 'paid'), (2, 'new')");
// for (const r of await db.all(
//   'SELECT bump(id) AS a, bump(id, by => 10) AS b, status_label(status) AS c FROM orders ORDER BY id'
// )) {
//   console.log(`${r.a} | ${r.b} | ${r.c}`);
//   // 2 | 11 | order is paid
//   // 3 | 12 | order is new
// }
// await db.close();
