// money-extension.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import { EngineError, type EnvironmentBuilder } from 'jed-ts/extension';

export function configure(builder: EnvironmentBuilder): void {
  // money is an amount written "$12.34", held as its cents. It claims the int64 layout class, so
  // jed's own int64 kernels can compute over it.
  builder.registerType({
    name: 'money',
    componentId: 'example.com/money',
    class: 'int64',
    input: (text: string): bigint => {
      const match = /^\$([0-9]+)\.([0-9]{2})$/.exec(text);
      if (match === null) {
        throw new EngineError('invalid_text_representation', `invalid money: ${text}`);
      }
      return BigInt(match[1]) * 100n + BigInt(match[2]);
    },
    output: (v: bigint): string => `$${v / 100n}.${(v % 100n).toString().padStart(2, '0')}`
  });

  // money_add names the engine kernel int64_add instead of supplying a callback: a call is evaluated
  // exactly as `i64 + i64` is, at the same cost, and returns a money — overflow is "value out of
  // range for type money". It takes the kernel's facts (immutable, strict, may trap). The operator
  // `money + money` is bound to it as any host operator is.
  builder.registerFunction({
    name: 'money_add',
    argTypes: ['money', 'money'],
    result: 'money',
    engineKernel: 'int64_add',
    componentId: 'example.com/money/money_add'
  });
  builder.registerOperator({
    symbol: '+',
    function: 'money_add',
    left: 'money',
    right: 'money',
    commutator: '+'
  });
  // A text kernel, reused under a name of your own.
  builder.registerFunction({
    name: 'shout',
    argTypes: ['text'],
    result: 'text',
    engineKernel: 'text_upper'
  });
}

// In a separate Node application module:
// import { readFile } from 'node:fs/promises';
// import { createMemoryDatabase } from 'jed-ts';
// import { engineKernels } from 'jed-ts/extension';
//
// // The kernels a function may name, with their contracts.
// const add = engineKernels().find((k) => k.name === 'int64_add')!;
// console.log(add.name, add.args[0].classes, add.args[0].types, 'cost', add.cost);
// // int64_add [ 'int16', 'int32', 'int64' ] [ 'i16', 'i32', 'i64' ] cost 1n
//
// const db = await createMemoryDatabase({
//   extensionModule: new URL('./money-extension.ts', import.meta.url).href
// });
// await db.executeScript(await readFile('issue-tracker.sql', 'utf8'));
// await db.run('CREATE TABLE issue_expense (id i64 PRIMARY KEY REFERENCES issues(id), item text, price money, tax money)');
// await db.run("INSERT INTO issue_expense VALUES (1, 'review', '$12.50', '$1.00'), (2, 'scan', '$1.50', NULL)");
// for (const r of await db.all('SELECT shout(item) AS item, price + tax AS total FROM issue_expense ORDER BY id')) {
//   console.log(r.item, r.total); // REVIEW $13.50, then SCAN null
// }
// await db.close();
