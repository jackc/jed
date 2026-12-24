// units-extension.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import { EngineError, type EnvironmentBuilder } from 'jed-ts/browser/worker';

export function configure(builder: EnvironmentBuilder): void {
  // celsius is a float64-class type with its own text form: '21.5C' or '21.5'. It is stored, keyed,
  // ordered and estimated as an f64, but it is not f64: no float operator applies to it. The input
  // and output see a number.
  builder.registerType({
    name: 'celsius',
    componentId: 'example.com/units',
    class: 'float64',
    input: (text: string): number => {
      const num = text.endsWith('C') ? text.slice(0, -1) : text;
      if (!/^-?[0-9]+(\.[0-9]+)?$/.test(num)) {
        throw new EngineError(
          'invalid_text_representation',
          `invalid input syntax for type celsius: "${text}"`
        );
      }
      return Number(num);
    },
    output: (v: number): string => `${v}C`
  });
  // money2 takes numeric's input, output and (p,s) typmod from the decimal_io codec, and lapse
  // interval's from interval_io (its typmod is a precision: lapse(1)).
  builder.registerType({ name: 'money2', componentId: 'example.com/units', codec: 'decimal_io' });
  builder.registerType({ name: 'lapse', componentId: 'example.com/units', codec: 'interval_io' });
}

// In a separate Node application module:
// import { readFile } from 'node:fs/promises';
// import { createMemoryDatabase, hostFloat, hostFloatValue, render } from 'jed-ts';
//
// const db = await createMemoryDatabase({
//   extensionModule: new URL('./units-extension.ts', import.meta.url).href
// });
// await db.executeScript(await readFile('issue-tracker.sql', 'utf8'));
// await db.execute('CREATE TABLE issue_conditions (issue_id i64 REFERENCES issues(id), temp celsius PRIMARY KEY, price money2(8,2), took lapse(1))');
// await db.execute('CREATE INDEX reading_price ON issue_conditions (price)');
// await db.execute(
//   "INSERT INTO issue_conditions VALUES (1, '21.5C', '19.994', '1 hour 2.37 seconds'), (2, '-40', '3', '90 seconds')"
// );
//
// // A parameter bound as a host value: the number is the class's form. A raw row keeps the host
// // values: hostFloat() reads a celsius back as a number, render() gives any value's text.
// const rows = await db.query(
//   'SELECT temp, price, took FROM issue_conditions WHERE temp > $1 ORDER BY temp',
//   [hostFloatValue('celsius', -50)]
// );
// for await (const [temp, price, took] of rows) {
//   console.log(hostFloat(temp), render(price), render(took)); // -40 3.00 00:01:30, then 21.5 19.99 01:00:02.4
// }
// await db.close();
