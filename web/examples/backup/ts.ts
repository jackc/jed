import { openDatabase } from 'jed-ts';

const db = await openDatabase('tracker.jed');
try {
  // The database stays in use while the backup runs. The copy holds what was committed when the
  // backup began. The destination must not exist yet.
  await db.backup('tracker-backup.jed', 'page_identical');

  // The compacted form leaves out free pages, so it is the smallest file.
  await db.backup('tracker-small.jed', 'compacted');

  // A backup is an ordinary database file.
  const copy = await openDatabase('tracker-backup.jed');
  try {
    const row = await copy.get('SELECT count(*) AS issues FROM issues');
    console.log(`backed up ${row!.issues} issues`);
  } finally {
    await copy.close();
  }
} finally {
  await db.close();
}
