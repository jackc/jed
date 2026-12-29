import { readFile } from 'node:fs/promises';
import { createDatabase } from 'jed-ts';

const seed = await readFile('issue-tracker.sql', 'utf8');
// Node uses a long-lived execution worker. Use openDatabase for an existing
// file or createMemoryDatabase for a transient database.
const db = await createDatabase('tracker.jed', { backend: 'typescript' });
try {
  await db.setCommitHook(({ database, txid }) => console.log(database, txid));
  await db.executeScript(seed);
  await db.setCommitHook(null);
  const version = await db.dataVersion('main');
  await db.attach('scratch');
  await db.run('CREATE TABLE scratch.versions (v i64)');
  await db.run('INSERT INTO scratch.versions VALUES ($1)', [version]);
  await db.detach('scratch');
  // A query can use a stored byte count without reading the text.
  // Check every stored value before distributing this database.
  const report = await db.integrityCheck('main', { constraints: true });
  if (!report.ok || report.skipped.length) throw new Error('Could not verify every constraint');

  // Count matching issues, keeping projects that have no open issues.
  const dashboard = `SELECT p.project_name, count(i.id) AS open_count
    FROM projects AS p
    LEFT JOIN issues AS i ON i.project_id = p.id AND i.status = 1
    GROUP BY p.id, p.project_name
    ORDER BY open_count DESC, p.id`;
  for await (const row of await db.query(dashboard)) {
    console.log(`${row.project_name}: ${row.open_count}`);
  }
} finally {
  await db.close(); // releases sessions, transactions, storage, and the worker
}
