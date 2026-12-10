// set-functions.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import {
  intValue,
  textValue,
  type EnvironmentBuilder,
  type HostRows,
  type Value
} from 'jed-ts/browser/worker';

const intOf = (v: Value): bigint => (v.kind === 'int' ? v.int : 0n);

export function configure(builder: EnvironmentBuilder): void {
  // countdown(n) RETURNS SETOF i64: n, n-1, …, 1. The kernel returns a row stream; jed asks it for
  // one row at a time, so a LIMIT stops the counting.
  builder.registerFunction({
    name: 'countdown',
    argTypes: ['i64'],
    result: 'i64',
    setKernel: (_ctx, args): HostRows => {
      let n = intOf(args[0]);
      return {
        next: () => {
          if (n <= 0n) return null;
          n--;
          return [intValue(n + 1n)];
        }
      };
    },
    volatility: 'immutable',
    rows: 10n // the planner's row estimate (PostgreSQL's ROWS)
  });

  // words(s) RETURNS TABLE(pos i64, word text): one row per space-separated word.
  builder.registerFunction({
    name: 'words',
    argTypes: ['text'],
    result: 'record',
    columns: [
      { name: 'pos', type: 'i64' },
      { name: 'word', type: 'text' }
    ],
    setKernel: (_ctx, args): HostRows => {
      const fields =
        args[0].kind === 'text' ? args[0].text.split(/\s+/).filter((w) => w !== '') : [];
      let i = 0;
      return {
        next: () => {
          if (i === fields.length) return null;
          i++;
          return [intValue(BigInt(i)), textValue(fields[i - 1])];
        }
      };
    },
    volatility: 'immutable'
  });
}

// In a separate Node application module:
// const db = await createMemoryDatabase({
//   extensionModule: new URL('./set-functions.ts', import.meta.url).href
// });
// await db.execute('CREATE TABLE notes (id i64 PRIMARY KEY, body text)');
// await db.execute("INSERT INTO notes VALUES (1, 'hello set world'), (2, 'two words')");
// // A set function is a FROM item; its arguments may read earlier FROM items (implicitly LATERAL).
// await db.all('SELECT n.id, w.pos, w.word FROM notes AS n, words(n.body) AS w ORDER BY n.id, w.pos');
// // [{ id: 1n, pos: 1n, word: 'hello' }, { id: 1n, pos: 2n, word: 'set' }, …, { id: 2n, pos: 2n, word: 'words' }]
// // LIMIT stops the stream: the kernel is asked for three rows of a billion.
// await db.all('SELECT * FROM countdown(1000000000) LIMIT 3');
// // [{ countdown: 1000000000n }, { countdown: 999999999n }, { countdown: 999999998n }]
// await db.close();
