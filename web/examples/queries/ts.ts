import { openDatabase } from 'jed-ts';

const db = await openDatabase('tracker.jed');
try {
  // Bind the same arguments to $1, $2, $3 for both calls. EXPLAIN leaves the table unchanged.
  const insert = `INSERT INTO issues
      (id, title, priority, project_id, author_id, milestone_id, status, created, updated)
    VALUES ($1, $2, $3, 1, 3, 1, 1, 20454, 20454)`;
  const args = [101, 'Fix export', 2];
  const plan = await db.get(`EXPLAIN ${insert}`, args);
  console.log(plan?.node); // Insert issues

  const { changes } = await db.run(insert, args);
  console.log(`inserted ${changes} row`);

  const row = await db.get<{ priority: bigint }>(
    'SELECT priority FROM issues WHERE id = $1',
    [101]
  );
  console.log(`priority = ${row?.priority}`);

  // LIMIT can stop a single-reader scan while the filter stays outside.
  const sample = await db.get(
    `WITH backlog AS MATERIALIZED (SELECT title, status FROM issues)
    SELECT title FROM backlog WHERE status = 1 LIMIT 1`
  );
  console.log('an open issue:', sample?.title);

  // Count open issues among the first ten by id.
  const firstTen = await db.get(
    'SELECT count(*) FROM (SELECT status FROM issues ORDER BY id LIMIT 10) a WHERE status = 1'
  );
  console.log('open issues in the first ten', firstTen?.count);

  // Group the open issues in that sample by project.
  const grouped = await db.all(
    `WITH sample AS (SELECT project_id, status FROM issues ORDER BY id LIMIT 10),
         backlog AS (SELECT project_id FROM sample WHERE status = 1)
    SELECT p.project_name, count(*) AS n
    FROM backlog JOIN projects p ON p.id = backlog.project_id
    GROUP BY p.project_name ORDER BY p.project_name`
  );
  for (const row of grouped) console.log(row.project_name, row.n);

  // A LEFT JOIN keeps requests for unknown IDs. Count those with no match.
  const unmatched = `SELECT count(*) AS missing
FROM (VALUES ($1::i64), ($2::i64)) AS requested(id)
LEFT JOIN issues AS i ON i.id = requested.id
WHERE i.id IS NULL`;
  const counts = await db.get(unmatched, [101, 102]);
  console.log(`missing issues = ${counts?.missing}`);

  // Count issues once, even if they have several comments.
  const unassigned = await db.get(`SELECT count(*) AS n FROM issues i
WHERE EXISTS (SELECT 1 FROM comments c WHERE c.issue_id = i.id)
  AND NOT EXISTS (SELECT 1 FROM assignments a WHERE a.issue_id = i.id)`);
  console.log(`unassigned issues with comments = ${unassigned?.n}`);

  // Any active blocker qualifies, regardless of how many others there are.
  const blocked = await db.get(`SELECT i.id FROM issues i
WHERE EXISTS (SELECT 1 FROM dependencies d JOIN issues b ON b.id = d.blocker_id
              WHERE d.issue_id = i.id AND b.status <> 0)
  AND NOT EXISTS (SELECT 1 FROM assignments a WHERE a.issue_id = i.id)
ORDER BY i.id LIMIT 1`);
  console.log(`first unassigned blocked issue = ${blocked?.id}`);

  // Collect one ordered column as an array and read its SQL text form.
  const ids = await db.get(
    'SELECT ARRAY(SELECT id FROM issues WHERE status = 1 ORDER BY id)::text AS ids'
  );
  console.log(`open issues: ${ids?.ids}`);

  // Preparation lives in the worker. get/all/run accept native JS parameters;
  // query streams objects. The type argument asserts the row shape without checking it.
  const session = await db.session({ maxCost: 100000n, capturePlan: true, capturePaths: true });
  try {
    const sql = 'SELECT id, title FROM issues ORDER BY id';
    const stmt = await session.prepare(sql);
    try {
      const rows = await stmt.query<{ id: bigint; title: string }>();
      for await (const issue of rows) {
        console.log(`${issue.id}: ${issue.title}`);
      }
      const { plan, planChoices, paths, complete } = rows.stats;
      if (complete) {
        // Both strategy probes and join/typed matches include intermediate join steps.
        for (const p of paths)
          console.log(p.path, p.calls, p.rows, p.materializedRows, p.decodedBytes);
        for (const op of plan)
          console.log(
            op.node,
            op.detail,
            op.estimatedRows,
            op.actualRows,
            op.estimatedCost,
            op.actualCost
          );
        if (planChoices.length) {
          const replay = await session.prepareWithPlan(sql, planChoices);
          try {
            await replay.run();
          } finally {
            await replay.close();
          }
        }
      }
    } finally {
      await stmt.close();
    }
  } finally {
    await session.close();
  }
} finally {
  await db.close();
}
