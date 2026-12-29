use jed::{Database, SessionOptions};

fn main() -> jed::Result<()> {
    let db = Database::open("tracker.jed")?;

    // Each distinct event name incurs a state charge. Only unique names reach the sort.
    // Work limits are checked at bounded checkpoints. A final batch can cross
    // a limit, but the debit stops at the first exhausted budget.
    //   max_cost          — a per-STATEMENT ceiling: one runaway query aborts 54P01.
    //   lifetime_max_cost — a per-SESSION budget: the session's cumulative cost is capped, so a
    //                       flood of cheap queries can't burn unbounded CPU. It aborts 54P02.
    let mut untrusted = db.session(SessionOptions {
        max_scalar_bytes: jed::Limit::At(8 * 1024 * 1024), // covered scalar allocations; not total heap
        max_query_memory_bytes: jed::Limit::At(64 * 1024 * 1024), // rows and scratch, including GiST edit paths (54P05)
        max_cost: jed::Limit::At(10_000),
        lifetime_max_cost: jed::Limit::At(3), // tiny, for illustration
        ..SessionOptions::default()
    })?;

    // The inner and outer SELECT each produce one row. Both meters count two units.
    untrusted.execute("SELECT v FROM (SELECT 1 AS v) d", &[])?;
    assert_eq!(untrusted.lifetime_cost(), 2);

    // The next statement reaches the budget and aborts with 54P02. Its
    // partial cost still counts, so the session is now spent.
    let denied = untrusted.execute(
        "SELECT DISTINCT event_name FROM activity ORDER BY event_name",
        &[],
    );
    assert_eq!(denied.unwrap_err().code(), "54P02");
    assert_eq!(untrusted.lifetime_cost(), 3);

    // Once spent, every further statement is rejected at admission — the session is done.
    let after = untrusted.execute("SELECT 1", &[]);
    assert_eq!(after.unwrap_err().code(), "54P02");
    untrusted.close();

    Ok(())
}
