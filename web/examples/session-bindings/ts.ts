// Run this file in Node. The database worker loads it again to call configure.
import { isMainThread } from 'node:worker_threads';
import { openDatabase } from 'jed-ts';
import { intValue, nullValue, SessionKey, type EnvironmentBuilder } from 'jed-ts/browser/worker';

const project = 'com.example/project';
const days = 'com.example/retention-days';

export function configure(builder: EnvironmentBuilder) {
  for (const [id, name, key] of [
    [project, 'current_project_id', new SessionKey<bigint>()],
    [days, 'retention_days', new SessionKey(() => 30n)]
  ] as const) {
    builder.registerSessionBinding(id, key, (data) => {
      if (typeof data !== 'bigint' || data < 1n || data > (1n << 63n) - 1n) {
        throw new Error('Expected a positive i64');
      }
      return data;
    });
    builder.registerFunction({
      name,
      argTypes: [],
      result: 'i64',
      volatility: 'stable',
      kernel: (ctx) => {
        const n = key.get(ctx);
        return n === undefined ? nullValue() : intValue(n);
      }
    });
  }
}

if (isMainThread) {
  const db = await openDatabase('tracker.jed', { extensionModule: import.meta.url });
  try {
    for (const bindings of [
      [{ id: project, data: 2n }], // first read initializes 30 days
      [
        { id: project, data: 7n },
        { id: days, data: 90n } // skips the initializer
      ]
    ]) {
      const s = await db.session({ bindings, timeZone: '+05:00' });
      try {
        const row = await s.get(
          `SELECT project_name AS project, retention_days() AS days,
                  timestamptz '2024-01-15 12:00:00+00'::text AS at
           FROM projects WHERE id = current_project_id()`
        );
        console.log(`${row?.project}, keep ${row?.days} days at ${row?.at}`);
      } finally {
        await s.close();
      }
    }
  } finally {
    await db.close();
  }
}
