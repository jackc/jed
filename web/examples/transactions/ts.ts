import { openDatabase } from 'jed-ts';

const db = await openDatabase('tracker.jed');
try {
  // The worker owns this transaction throughout the callback's awaits. It
  // commits on success and rolls back if the callback throws. Pass {readOnly: true} for a snapshot.
  await db.transaction(async (tx) => {
    await tx.run('UPDATE issues SET priority = 2 WHERE id = 1');
    await tx.run('INSERT INTO assignments VALUES (1, 17)');
  });

  // A batch preserves its surrounding transaction boundary. On the database
  // handle each statement autocommits; use tx.batch(...) inside transaction for an
  // atomic batch. Empty transactions do not rewrite storage or issue fsync.
} finally {
  await db.close();
}
