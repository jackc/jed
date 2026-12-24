// slug-extension.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import { EngineError, textValue, type EnvironmentBuilder } from 'jed-ts/browser/worker';

const utf8 = new TextEncoder();
const text = new TextDecoder();

export function configure(builder: EnvironmentBuilder): void {
  // slug is a URL slug: lowercase ASCII letters, digits and hyphens. It is a string type (category
  // S, as text is), and an implicit cast to text lets it sit beside text in COALESCE, CASE and
  // UNION and fill a built-in function's text argument.
  builder.registerType({
    name: 'slug',
    componentId: 'example.com/slug',
    input: (s: string): Uint8Array => {
      if (!/^[a-z0-9-]*$/.test(s)) {
        throw new EngineError('invalid_text_representation', `invalid slug: ${s}`);
      }
      return utf8.encode(s);
    },
    output: (body: Uint8Array): string => text.decode(body),
    category: 'S'
  });
  builder.registerFunction({
    name: 'slug_text',
    argTypes: ['slug'],
    result: 'text',
    volatility: 'immutable',
    kernel: (_ctx, args) => {
      const v = args[0] as { kind: 'host'; body: Uint8Array };
      return textValue(text.decode(v.body));
    }
  });
  builder.registerCast({
    source: 'slug',
    target: 'text',
    function: 'slug_text',
    context: 'implicit'
  });
}

// In a separate Node application module:
// import { readFile } from 'node:fs/promises';
// import { createMemoryDatabase } from 'jed-ts';
//
// const db = await createMemoryDatabase({
//   extensionModule: new URL('./slug-extension.ts', import.meta.url).href
// });
// await db.executeScript(await readFile('issue-tracker.sql', 'utf8'));
// await db.execute('CREATE TABLE project_page (id i64 PRIMARY KEY REFERENCES projects(id), slug slug, title text NOT NULL)');
// await db.execute("INSERT INTO project_page VALUES (1, 'getting-started', 'Getting Started'), (2, NULL, 'Drafts')");
//
// // COALESCE(slug, title) is text: slug is not its category's preferred type and casts implicitly
// // to text, as varchar does in PostgreSQL. length(slug) reads the slug through the same cast.
// const rows = await db.all('SELECT COALESCE(slug, title) AS name, length(slug) AS n FROM project_page ORDER BY id');
// for (const r of rows) console.log(`${r.name} ${r.n}`); // getting-started 15, then Drafts null
// await db.close();
