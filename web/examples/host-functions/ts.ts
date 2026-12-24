// discount.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import { intValue, textValue, type EnvironmentBuilder } from 'jed-ts/browser/worker';

export function configure(builder: EnvironmentBuilder): void {
  // discount(cents, pct) -> the price after a whole-percent discount. STRICT — a NULL argument
  // short-circuits to NULL before the kernel runs, so the closure never sees one — and reached by an
  // EXACT (i64, i64) signature (no implicit promotion; a built-in of the same signature would win).
  // `cost: 2n` is charged once per call and gated against a session's maxCost before the kernel runs.
  // The host remains responsible for the kernel's actual work and memory use.
  builder.registerFunction({
    name: 'discount',
    argTypes: ['i64', 'i64'],
    result: 'i64',
    volatility: 'immutable', // same inputs ⇒ same output
    cost: 2n,
    traps: false, // never throws, so a filter on it may run early
    preservesEquality: true, // equal inputs ⇒ equal outputs
    // REINDEX refreshes this implementation while keeping the selected overload.
    componentId: 'com.example/discount',
    semanticVersion: 1, // bump when a formula change would invalidate stored index keys
    kernel: (_ctx, args) => {
      // strict + resolved (i64, i64), so both args are non-null ints
      const cents = args[0] as { kind: 'int'; int: bigint };
      const pct = args[1] as { kind: 'int'; int: bigint };
      return intValue(cents.int - (cents.int * pct.int) / 100n);
    }
  });

  // with_tax(cents) -> cents plus 8% tax, as a BATCH kernel: it receives a whole column of rows per
  // call (args[0][i] is row i's argument) and pushes one result per row to `out`. jed calls it once
  // per chunk where it already holds the rows, and one row at a time elsewhere — same rows, cost, and
  // errors either way.
  builder.registerFunction({
    name: 'with_tax',
    argTypes: ['i64'],
    result: 'i64',
    volatility: 'immutable',
    batchKernel: (_ctx, args, out) => {
      for (const v of args[0]) {
        const cents = (v as { kind: 'int'; int: bigint }).int;
        out.push(intValue(cents + (cents * 8n) / 100n));
      }
    }
  });

  // shout(text) -> the text upper-cased, metering its own work through the call context every kernel
  // receives first: one unit per 64 bytes against the statement's cost ceiling (54P01 past it), and
  // the result's size reserved against maxScalarBytes (54P04) before it is built. Each throws an
  // EngineError, which the kernel lets propagate.
  builder.registerFunction({
    name: 'shout',
    argTypes: ['text'],
    result: 'text',
    volatility: 'immutable',
    kernel: (ctx, args) => {
      const s = (args[0] as { kind: 'text'; text: string }).text;
      const bytes = BigInt(new TextEncoder().encode(s).length);
      ctx.charge(bytes / 64n + 1n);
      ctx.reserveScalar(bytes);
      return textValue(s.toUpperCase());
    }
  });
}

// In a separate Node application module:
// import { readFile } from 'node:fs/promises';
// import { createMemoryDatabase } from 'jed-ts';
// const db = await createMemoryDatabase({
//   extensionModule: new URL('./discount.ts', import.meta.url).href
// });
// await db.executeScript(await readFile('issue-tracker.sql', 'utf8'));
// console.log(await db.get('SELECT discount(1250, 15) AS sale')); // { sale: 1063n }
// await db.execute('CREATE TABLE issue_service (id i64 PRIMARY KEY REFERENCES issues(id), price_cents i64)');
// await db.execute('INSERT INTO issue_service VALUES (1, 1250), (2, 400)');
// await db.execute('CREATE INDEX sale_price ON issue_service (discount(price_cents, 10))');
// console.log(await db.get('SELECT id FROM issue_service WHERE discount(price_cents, 10) = 360')); // { id: 2n }
// await db.close();
//
// In database-worker.ts for the browser:
// import { startDatabaseWorker } from 'jed-ts/browser/worker';
// import { configure } from './discount.ts';
// startDatabaseWorker({ configure });
//
// In the browser application, serve issue-tracker.sql next to the page:
// import { createDatabase } from 'jed-ts/browser';
// const seed = await fetch('issue-tracker.sql');
// if (!seed.ok) throw new Error('Could not load the issue tracker');
// const db = await createDatabase('tracker.jed', {
//   workerFactory: () =>
//     new Worker(new URL('./database-worker.ts', import.meta.url), { type: 'module' })
// });
// await db.executeScript(await seed.text());
// console.log(await db.get('SELECT discount(1250, 15) AS sale')); // { sale: 1063n }
// await db.close();
