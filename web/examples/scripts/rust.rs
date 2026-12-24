use jed::{split_statements, Database};

fn main() -> jed::Result<()> {
    let db = Database::open("tracker.jed")?;

    // execute_script runs a whole migration as ONE implicit transaction: split it into statements,
    // run each in order, and commit all-or-nothing (any error rolls the lot back). It DISCARDS
    // result rows — you get back only an O(1) summary (statements run, rows affected, cost), so a
    // huge import never buffers results.
    let summary = db.execute_script(
        "CREATE TABLE watchers (
           issue_id i64 REFERENCES issues(id),
           person_id i64 REFERENCES people(id),
           PRIMARY KEY (issue_id, person_id)
         );
         INSERT INTO watchers VALUES (1, 15), (8, 17);
         CREATE INDEX watchers_by_person ON watchers (person_id);",
    )?;
    println!("ran {} statements", summary.statements_run);

    // split_statements is the library-level primitive (no Database needed). When you DO want each
    // statement's rows, loop it yourself and run the spans through the normal path — the host owns
    // the policy (one transaction or autocommit, drain rows or drop them).
    for stmt in split_statements("SELECT count(*) FROM watchers; SELECT issue_id FROM watchers ORDER BY issue_id") {
        for row in db.query(stmt.text(), &[])? {
            println!("{}", row?[0].render());
        }
    }

    Ok(())
}
