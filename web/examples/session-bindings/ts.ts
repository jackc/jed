// Run this file in Node. The database worker loads it again to call configure.
import { isMainThread } from 'node:worker_threads';
import { createMemoryDatabase } from 'jed-ts';
import { intValue, nullValue, SessionKey, type EnvironmentBuilder } from 'jed-ts/browser/worker';

const tenant = 'com.example/tenant';
const days = 'com.example/retention-days';

export function configure(builder: EnvironmentBuilder) {
  for (const [id, name, key] of [
    [tenant, 'current_tenant_id', new SessionKey<bigint>()],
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
  const db = await createMemoryDatabase({ extensionModule: import.meta.url });
  try {
    for (const bindings of [
      [{ id: tenant, data: 42n }], // first read initializes 30 days
      [
        { id: tenant, data: 7n },
        { id: days, data: 90n } // skips the initializer
      ]
    ]) {
      const s = await db.session({ bindings, timeZone: '+05:00' });
      try {
        const row = await s.get(
          "SELECT current_tenant_id() AS tenant, retention_days() AS days, timestamptz '2024-01-15 12:00:00+00'::text AS at"
        );
        console.log(`tenant ${row?.tenant}, keep ${row?.days} days at ${row?.at}`);
      } finally {
        await s.close();
      }
    }
  } finally {
    await db.close();
  }
}
