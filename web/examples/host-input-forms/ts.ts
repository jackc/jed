// input-forms-extension.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import { EngineError, type EnvironmentBuilder, type HostContext } from 'jed-ts/browser/worker';

const I64_MIN = -(2n ** 63n);
const I64_MAX = 2n ** 63n - 1n;

function readInt(text: string): bigint {
  if (!/^-?[0-9]+$/.test(text)) throw new Error('invalid input');
  return BigInt(text);
}

export function configure(builder: EnvironmentBuilder): void {
  // ticks counts seconds; its typmod is a unit, so ticks(60) holds whole minutes. typmod.apply cuts
  // a value to the unit, and typmod.input reads text under the typmod as a count of units:
  // '5'::ticks(60) is 300 seconds, where the input followed by typmod.apply would give 0.
  builder.registerType({
    name: 'ticks',
    componentId: 'example.com/ticks',
    class: 'int64',
    input: readInt,
    output: (v: bigint): string => `${v}s`,
    typmod: {
      in: (mods: bigint[]): number => {
        if (mods.length !== 1 || mods[0]! < 1n || mods[0]! > 86400n) {
          throw new EngineError(
            'invalid_parameter_value',
            'unit for type ticks must be between 1 and 86400'
          );
        }
        return Number(mods[0]);
      },
      out: (unit: number): string => `(${unit})`,
      apply: (v: bigint, unit: number): bigint => v - (v % BigInt(unit)),
      input: (text: string, unit: number): bigint => {
        const n = readInt(text) * BigInt(unit);
        if (n < I64_MIN || n > I64_MAX) {
          throw new EngineError('numeric_value_out_of_range', 'value out of range for type ticks');
        }
        return n;
      }
    }
  });

  // stamp is seconds since the epoch. Its sessionInput reads the session: 'N local' is a wall clock
  // in the session time zone and 'now' the transaction clock, so the input is STABLE, as
  // timestamptz's is. A type with a sessionInput needs no input.
  builder.registerType({
    name: 'stamp',
    componentId: 'example.com/stamp',
    class: 'int64',
    output: (v: bigint): string => `@${v}`,
    sessionInput: (ctx: HostContext, text: string): bigint => {
      if (text === 'now') return ctx.transactionTime() / 1_000_000n;
      const local = text.endsWith(' local');
      const n = readInt(local ? text.slice(0, -' local'.length) : text);
      return local ? n - BigInt(ctx.timeZoneOffset(n * 1_000_000n)) : n;
    }
  });
}

// In a separate Node application module:
// import { readFile } from 'node:fs/promises';
// import { createMemoryDatabase, EngineError } from 'jed-ts';
//
// const db = await createMemoryDatabase({
//   extensionModule: new URL('./input-forms-extension.ts', import.meta.url).href
// });
// await db.executeScript(await readFile('issue-tracker.sql', 'utf8'));
// await db.execute('CREATE TABLE issue_reminder (id i64 PRIMARY KEY REFERENCES issues(id), every ticks(60))');
// // A store of text reads it under the column's typmod; a ticks value takes typmod.apply.
// await db.execute("INSERT INTO issue_reminder VALUES (1, '5'), (2, '125'::ticks)");
// for (const r of await db.all('SELECT every::text AS every FROM issue_reminder ORDER BY id')) {
//   console.log(r.every); // 300s, 120s
// }
//
// // The same prepared literal reads the wall clock in each session time zone.
// const session = await db.session();
// const stmt = await session.prepare("SELECT '0 local'::stamp::text AS at");
// for (const timeZone of ['UTC', '-02:00']) {
//   await session.configure({ timeZone });
//   console.log(timeZone, (await stmt.get())?.at); // UTC @0, -02:00 @-7200
// }
// await stmt.close();
// await session.close();
//
// // A STABLE input cannot back an index expression (42P17), as timestamptz's cannot.
// await db.execute('CREATE TABLE ev (id i64 PRIMARY KEY REFERENCES issues(id), at stamp, t text)');
// try {
//   await db.execute('CREATE INDEX ev_t ON ev ((t::stamp))');
// } catch (e) {
//   if (!(e instanceof EngineError) || e.code() !== '42P17') throw e;
// }
// await db.close();
