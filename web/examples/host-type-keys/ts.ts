// email-extension.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import { EngineError, type EnvironmentBuilder } from 'jed-ts/browser/worker';

const utf8 = new TextEncoder();
const text = new TextDecoder();

export function configure(builder: EnvironmentBuilder): void {
  // email keeps an address as written but compares it case-insensitively: its key is the address
  // lowercased, so jed compares, groups, sorts and indexes by the key while each value still prints
  // as it was entered. Bump the type version if the key changes.
  builder.registerType({
    name: 'email',
    componentId: 'example.com/email',
    version: 1,
    input: (address: string): Uint8Array => {
      if (!address.includes('@')) {
        throw new EngineError('invalid_text_representation', `invalid email: ${address}`);
      }
      return utf8.encode(address);
    },
    output: (body: Uint8Array): string => text.decode(body),
    // The key lowers ASCII A–Z; it must be a pure function of the body.
    key: (body: Uint8Array): Uint8Array => body.map((b) => (b >= 0x41 && b <= 0x5a ? b + 0x20 : b))
  });
}

// In a separate Node application module:
// import { readFile } from 'node:fs/promises';
// import { createMemoryDatabase, EngineError } from 'jed-ts';
//
// const db = await createMemoryDatabase({
//   extensionModule: new URL('./email-extension.ts', import.meta.url).href
// });
// await db.executeScript(await readFile('issue-tracker.sql', 'utf8'));
// await db.execute('CREATE TABLE person_email (id i64 PRIMARY KEY REFERENCES people(id), address email UNIQUE)');
// await db.execute("INSERT INTO person_email VALUES (1, 'Ada@Example.com'), (2, 'grace@example.com')");
// // The unique index compares keys, so a second spelling of the same address is a duplicate.
// try {
//   await db.execute("INSERT INTO person_email VALUES (3, 'ada@example.COM')");
// } catch (e) {
//   if (!(e instanceof EngineError)) throw e;
//   console.log(e.message); // 23505: duplicate key value violates unique constraint …
// }
//
// const rows = await db.all("SELECT id, address FROM person_email WHERE address = 'ADA@EXAMPLE.COM'");
// for (const row of rows) console.log(`${row.id} ${row.address}`); // 1 Ada@Example.com
// await db.close();
