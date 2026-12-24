// tag-extension.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import { EngineError, type EnvironmentBuilder } from 'jed-ts/browser/worker';

const utf8 = new TextEncoder();
const text = new TextDecoder();

export function configure(builder: EnvironmentBuilder): void {
  // tag is text with an optional length, as varchar(n) is: tag(12) holds at most 12 characters.
  // typmod.in reads the modifier, typmod.out renders it back, and typmod.apply coerces a value to
  // it — an explicit cast cuts the text, a store into a tag(n) column raises 22001.
  builder.registerType({
    name: 'tag',
    componentId: 'example.com/tag',
    input: (s: string): Uint8Array => utf8.encode(s),
    output: (body: Uint8Array): string => text.decode(body),
    typmod: {
      in: (mods: bigint[]): number => {
        if (mods.length !== 1 || mods[0]! < 1n || mods[0]! > 255n) {
          throw new EngineError(
            'invalid_parameter_value',
            'length for type tag must be between 1 and 255'
          );
        }
        return Number(mods[0]);
      },
      out: (typmod: number): string => `(${typmod})`,
      apply: (body: Uint8Array, n: number, explicit: boolean): Uint8Array => {
        const chars = [...text.decode(body)];
        if (chars.length <= n) return body;
        if (!explicit) {
          throw new EngineError(
            'string_data_right_truncation',
            `value too long for type tag(${n})`
          );
        }
        return utf8.encode(chars.slice(0, n).join(''));
      }
    }
  });
  // Add the field widths. octets(pair,1,quad) keeps the first seven bytes.
  builder.registerType({
    name: 'octets',
    componentId: 'example.com/tag',
    codec: 'bytea_io',
    typmod: {
      textIn(mods: string[]) {
        let total = 0;
        for (const m of mods) {
          const width = m === 'pair' ? '2' : m === 'quad' ? '4' : m;
          const n = /^\+?[0-9]+$/.test(width) ? Number(width) : 0;
          if (n < 1 || n > 255 - total) {
            throw new EngineError(
              'invalid_parameter_value',
              'expected positive byte widths totaling at most 255'
            );
          }
          total += n;
        }
        return total;
      },
      out: (n: number) => `(${n})`,
      apply: (body: Uint8Array, n: number) => body.slice(0, n)
    }
  });
}

// In a separate Node application module:
// import { readFile } from 'node:fs/promises';
// import { createMemoryDatabase, EngineError } from 'jed-ts';
//
// const db = await createMemoryDatabase({
//   extensionModule: new URL('./tag-extension.ts', import.meta.url).href
// });
// await db.executeScript(await readFile('issue-tracker.sql', 'utf8'));
// await db.execute('CREATE TABLE issue_tags (id i64 PRIMARY KEY REFERENCES issues(id), tags tag(12)[])');
// await db.execute("INSERT INTO issue_tags VALUES (1, '{sql,embedded}')");
//
// // A store checks every element against tag(12).
// try {
//   await db.execute("INSERT INTO issue_tags VALUES (2, '{a-much-too-long-tag}')");
// } catch (e) {
//   if (!(e instanceof EngineError) || e.code() !== '22001') throw e;
// }
// // An explicit cast cuts instead, and jed_columns names the type with its modifier.
// const r = await db.get(
//   `SELECT 'a-much-too-long-tag'::tag(6) AS cut, octets(pair,1,quad) 'abcdefgh'::text AS prefix,
//      (SELECT type FROM jed_columns WHERE table_name = 'issue_tags' AND name = 'tags') AS type`
// );
// console.log(r.cut, r.prefix, r.type); // a-much \x61626364656667 tag(12)[]
// await db.close();
