import { createDatabase, render } from 'jed-ts';

// Node uses a long-lived execution worker. For the same API with browser OPFS,
// import from 'jed-ts/browser'; path names an origin-private file there.
// createMemoryDatabase() makes a transient in-memory database on either platform.
const db = await createDatabase('people.jed', { backend: 'typescript' });
try {
  await db.execute("CREATE DOMAIN person_name AS text CHECK (VALUE <> '')");
  await db.execute('CREATE TABLE person (id i32 PRIMARY KEY, name person_name NOT NULL)');
  // Check the imported names against the domain as the JSON rows are read.
  await db.execute(`INSERT INTO person SELECT * FROM jsonb_to_recordset(
    '[{"id":1,"name":"Ada"},{"id":2,"name":"Grace"}]') AS p(id i32, name person_name)`);

  // Include the domain's CHECK in this verification of the committed rows.
  const report = await db.integrityCheck('main', { constraints: true });
  if (!report.ok || report.skipped.length) throw new Error('Could not verify every constraint');

  // Each bare operation autocommits. Delivery fetches bounded typed batches;
  // leaving the loop early closes its cursor and releases the read snapshot.
  for await (const row of await db.query('SELECT name FROM person ORDER BY id')) {
    console.log(render(row[0]));
  }
} finally {
  await db.close(); // releases sessions, transactions, storage, and the worker
}
