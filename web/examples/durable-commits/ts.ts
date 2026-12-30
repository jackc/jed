import { openDatabase } from 'jed-ts';

// With synchronous off, a commit returns once its pages are written and a later flush makes a
// run of commits durable together.
const db = await openDatabase('tracker.jed', { synchronous: 'off' });
const durable = async () => (await db.durableVersion('main')) === (await db.dataVersion('main'));
try {
  // A session that asks for "local" gets each commit back only once it is durable. TypeScript has
  // one engine thread, so each such commit runs its own flush.
  const session = await db.session({ commitDurability: 'local' });
  await session.execute('UPDATE issues SET priority = 1 WHERE id = 3');
  await session.close();
  console.log(`after a local commit, durable: ${await durable()}`);

  // Every other session keeps the default: its commit returns before the flush.
  await db.execute('UPDATE issues SET priority = 2 WHERE id = 4');
  console.log(`after a default commit, durable: ${await durable()}`);

  // Wait for a commit you know by its version, such as the one a read-only request just read.
  const seen = await db.dataVersion('main');
  const reached = await db.waitDurable('main', seen);
  console.log(`after waiting, durable: ${reached}`);
} finally {
  await db.close();
}
