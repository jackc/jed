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
// import { readFile } from 'node:fs/promises';
// import { createMemoryDatabase } from 'jed-ts';
// const db = await createMemoryDatabase({
//   extensionModule: new URL('./named-kernels.ts', import.meta.url).href
// });
// await db.executeScript(await readFile('issue-tracker.sql', 'utf8'));
// // A migration creates the type and stores the functions over it in the database.
// await db.run("CREATE TYPE order_status AS ENUM ('new', 'paid', 'shipped')");
// await db.run(
//   "CREATE FUNCTION status_label(order_status) RETURNS text LANGUAGE internal AS 'myapp.status_label' IMMUTABLE"
// );
// // One of jed's own kernels, with a defaulted parameter.
// // Choose the default before using bump in a stored expression such as an index.
// await db.run(
//   "CREATE FUNCTION bump(n i64, by i64 DEFAULT 1) RETURNS i64 LANGUAGE internal AS 'int64_add'"
// );
// await db.run(
//   "CREATE FUNCTION bump(n i32, by i32 DEFAULT 1) RETURNS i32 LANGUAGE internal AS 'int32_add'"
// );
// await db.run('CREATE TABLE issue_orders (id i64 PRIMARY KEY REFERENCES issues(id), status order_status)');
// // The view calls bump(i64, i64), so dropping the i32 overload is safe.
// await db.run('CREATE VIEW order_bumps AS SELECT id, bump(id) AS next_id, status FROM issue_orders');
// await db.run('DROP FUNCTION bump(i32, i32)');
// await db.run("INSERT INTO issue_orders VALUES (1, 'paid'), (2, 'new')");
// for (const r of await db.all(
//   'SELECT next_id AS a, bump(id, by => 10) AS b, status_label(status) AS c FROM order_bumps ORDER BY id'
// )) {
//   console.log(`${r.a} | ${r.b} | ${r.c}`);
//   // 2 | 11 | order is paid
//   // 3 | 12 | order is new
// }
// await db.close();
