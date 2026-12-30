use jed::{Database, SessionOptions};

fn main() -> jed::Result<()> {
    let db = Database::open("tracker.jed")?;

    // Bind the same tuple to $1, $2, $3 for both calls. EXPLAIN leaves the table unchanged.
    let insert = "INSERT INTO issues
          (id, title, priority, project_id, author_id, milestone_id, status, created, updated)
        VALUES ($1, $2, $3, 1, 3, 1, 1, 20454, 20454)";
    let args = (101_i64, "Fix export", 2_i64);
    let node: Option<String> =
        db.query_row(&format!("EXPLAIN {insert}"), args, |row| row.get("node"))?;
    if let Some(node) = node {
        println!("{node}"); // Insert issues
    }

    // execute() runs the INSERT and returns the affected-row count.
    let affected = db.execute(insert, args)?;
    println!("inserted {affected} row");

    // query_row maps the FIRST row through a closure, returning Option<T> (None when nothing
    // matched). row.get::<T>(i) converts column i to a native type (FromValue); Option<T> is the
    // only target that accepts SQL NULL — a bare scalar rejects it with 22004.
    let priority: Option<i64> = db.query_row(
        "SELECT priority FROM issues WHERE id = $1",
        (101_i64,),
        |row| row.get(0),
    )?;
    println!("priority = {priority:?}");

    // LIMIT can stop a single-reader scan while the filter stays outside.
    let sample = "WITH backlog AS MATERIALIZED (SELECT title, status FROM issues)
        SELECT title FROM backlog WHERE status = 1 LIMIT 1";
    if let Some(name) = db.query_row(sample, (), |row| row.get::<String>(0))? {
        println!("an open issue: {name}");
    }

    // Count open issues among the first ten by id.
    let first_ten =
        "SELECT count(*) FROM (SELECT status FROM issues ORDER BY id LIMIT 10) a WHERE status = 1";
    if let Some(count) = db.query_row(first_ten, (), |row| row.get::<i64>(0))? {
        println!("open issues in the first ten {count}");
    }

    // Group the open issues in that sample by project.
    let grouped = "WITH sample AS (SELECT project_id, status FROM issues ORDER BY id LIMIT 10),
             backlog AS (SELECT project_id FROM sample WHERE status = 1)
        SELECT p.project_name, count(*) AS n
        FROM backlog JOIN projects p ON p.id = backlog.project_id
        GROUP BY p.project_name ORDER BY p.project_name";
    for (name, count) in
        db.query_map(grouped, (), |r| Ok((r.get::<String>(0)?, r.get::<i64>(1)?)))?
    {
        println!("{name} {count}");
    }

    // A LEFT JOIN keeps requests for unknown IDs. Count those with no match.
    let unmatched = "SELECT count(*) AS missing
FROM (VALUES ($1::i64), ($2::i64)) AS requested(id)
LEFT JOIN issues AS i ON i.id = requested.id
WHERE i.id IS NULL";
    if let Some(missing) = db.query_row(unmatched, (101_i64, 102_i64), |row| row.get::<i64>(0))? {
        println!("missing issues = {missing}");
    }

    // Count issues once, even if they have several comments.
    let unassigned = "SELECT count(*) FROM issues i
WHERE EXISTS (SELECT 1 FROM comments c WHERE c.issue_id = i.id)
  AND NOT EXISTS (SELECT 1 FROM assignments a WHERE a.issue_id = i.id)";
    if let Some(n) = db.query_row(unassigned, (), |row| row.get::<i64>(0))? {
        println!("unassigned issues with comments = {n}");
    }

    // Any active blocker qualifies, regardless of how many others there are.
    let blocked = "SELECT i.id FROM issues i
WHERE EXISTS (SELECT 1 FROM dependencies d JOIN issues b ON b.id = d.blocker_id
              WHERE d.issue_id = i.id AND b.status <> 0)
  AND NOT EXISTS (SELECT 1 FROM assignments a WHERE a.issue_id = i.id)
ORDER BY i.id LIMIT 1";
    if let Some(id) = db.query_row(blocked, (), |row| row.get::<i64>(0))? {
        println!("first unassigned blocked issue = {id}");
    }

    // Collect one ordered column as an array and read its SQL text form.
    let backlog = "SELECT ARRAY(SELECT id FROM issues WHERE status = 1 ORDER BY id)::text AS ids";
    if let Some(ids) = db.query_row(backlog, (), |row| row.get::<String>(0))? {
        println!("open issues: {ids}");
    }

    // Stream typed rows from a prepared statement with native parameters.
    let by_project = db.prepare("SELECT title FROM issues WHERE project_id = $1 ORDER BY id")?;
    for row in db.query(&by_project, (1_i64,))? {
        println!("{}", row?.get::<String>("title")?);
    }

    // query_map collects every mapped result.
    let names: Vec<String> = db.query_map("SELECT title FROM issues ORDER BY id", (), |row| {
        row.get("title")
    })?;
    println!("{} issue(s): {names:?}", names.len());

    let mut session = db.session(SessionOptions {
        max_cost: jed::Limit::At(100_000),
        capture_plan: true,
        capture_paths: true,
        ..SessionOptions::default()
    })?;
    let sql = "SELECT count(*) FROM issues";
    let mut rows = session.query(sql, &[])?;
    // Stream raw values when the output positions are already known.
    for row in rows.values() {
        println!("{:?}", row?);
    }
    let stats = rows.stats();
    if stats.complete {
        // Both strategy probes and join/typed matches include intermediate join steps.
        for p in stats.paths {
            println!(
                "{} {} {:?} {:?} {:?}",
                p.path, p.calls, p.rows, p.materialized_rows, p.decoded_bytes
            );
        }
        for op in stats.plan {
            println!(
                "{} {} {} {:?} {} {}",
                op.node,
                op.detail,
                op.estimated_rows,
                op.actual_rows,
                op.estimated_cost,
                op.actual_cost
            );
        }
        // Replay the same access path with ordinary cost limits.
        let replay = session.prepare_with_plan(sql, stats.plan_choices)?;
        session.execute(&replay, &[])?;
    }

    Ok(())
}
