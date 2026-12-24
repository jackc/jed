// typed-kernels.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import {
  boolValue,
  render,
  textValue,
  type EnvironmentBuilder,
  type HostContext,
  type Value
} from 'jed-ts/browser/worker';

export function configure(builder: EnvironmentBuilder): void {
  // type_of(anyelement) -> text: the kernel reads the type the call bound, an enum's labels
  // included.
  builder.registerFunction({
    name: 'type_of',
    argTypes: ['anyelement'],
    result: 'text',
    strict: false,
    volatility: 'immutable',
    kernel: (ctx) => {
      const t = ctx.argType(0);
      if (t.kind() === 'enum') {
        const labels: string[] = [];
        for (let i = 0; i < t.numLabels(); i++) labels.push(t.label(i));
        return textValue(`${t.name()}{${labels.join(',')}}`);
      }
      return textValue(t.name());
    }
  });

  // tagged(VARIADIC "any") -> text: each argument reaches the kernel as it is, of its own type.
  builder.registerFunction({
    name: 'tagged',
    argTypes: ['any'],
    result: 'text',
    variadic: true,
    strict: false,
    volatility: 'immutable',
    kernel: (ctx, args) =>
      textValue(args.map((a, i) => `${render(a)}::${ctx.argType(i).name()}`).join(' '))
  });

  // has_word(subject, words) -> boolean: a prepare hook splits a constant word list once per
  // statement; a word list from a column is split on every call.
  const split = (ctx: HostContext, words: string): string[] => {
    ctx.charge(5n);
    return words.split(',');
  };
  const str = (v: Value): string => (v.kind === 'text' ? v.text : '');
  builder.registerFunction({
    name: 'has_word',
    argTypes: ['text', 'text'],
    result: 'boolean',
    volatility: 'immutable',
    prepare: (ctx) => {
      const v = ctx.constArg(1);
      if (v === undefined || v.kind === 'null') return undefined; // not a constant: the kernel splits per call
      return split(ctx, str(v));
    },
    kernel: (ctx, args) => {
      const words = (ctx.prepared() as string[] | undefined) ?? split(ctx, str(args[1]));
      const subject = str(args[0]);
      return boolValue(words.some((w) => subject.includes(w)));
    }
  });
}

// In a separate Node application module:
// import { readFile } from 'node:fs/promises';
// import { createMemoryDatabase } from 'jed-ts';
// const db = await createMemoryDatabase({
//   extensionModule: new URL('./typed-kernels.ts', import.meta.url).href
// });
// await db.executeScript(await readFile('issue-tracker.sql', 'utf8'));
// await db.run("CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')");
// await db.run('CREATE TABLE issue_notes (id i64 PRIMARY KEY REFERENCES issues(id), body text, m mood)');
// await db.run("INSERT INTO issue_notes VALUES (1, 'fix login', 'ok'), (2, 'test passed', 'happy')");
// for (const r of await db.all(
//   "SELECT type_of(m) AS a, tagged(id::i32, body, m, 2.5) AS b, has_word(body, 'fix,bug') AS c FROM issue_notes ORDER BY id"
// )) {
//   console.log(`${r.a} | ${r.b} | ${r.c}`);
//   // mood{sad,ok,happy} | 1::i32 fix login::text ok::mood 2.5::decimal | true
//   // mood{sad,ok,happy} | 2::i32 test passed::text happy::mood 2.5::decimal | false
// }
// await db.close();
