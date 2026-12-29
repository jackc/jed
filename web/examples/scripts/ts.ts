import { openDatabase, splitStatements, render } from 'jed-ts';

const db = await openDatabase('tracker.jed');
try {
  // One implicit transaction: any statement error rolls the whole script back.
  // Result rows are discarded inside the worker, leaving an O(1) summary.
  const summary = await db.executeScript(
    `CREATE TABLE watchers (
       issue_id i64 REFERENCES issues(id),
       person_id i64 REFERENCES people(id),
       PRIMARY KEY (issue_id, person_id)
     );
     INSERT INTO watchers VALUES (1, 15), (8, 17);
     CREATE INDEX watchers_by_person ON watchers (person_id);`
  );
  console.log(`ran ${summary.statementsRun} statements`);

  // To receive each statement's rows, split explicitly and choose the boundary.
  // These calls each run under autocommit; use a session for explicit SQL BEGIN.
  const sql = 'SELECT count(*) FROM watchers; SELECT issue_id FROM watchers ORDER BY issue_id';
  for (const stmt of splitStatements(sql)) {
    for await (const row of await db.queryValues(stmt.text)) console.log(row.map(render));
  }
} finally {
  await db.close();
}
