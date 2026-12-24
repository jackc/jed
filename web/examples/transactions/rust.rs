use jed::Database;

fn main() -> jed::Result<()> {
    let db = Database::open("tracker.jed")?;

    // Empty or SELECT-only writable transactions commit without database writes or fsync.
    // update() runs a read-write transaction: it mints a session, runs the closure, commits on
    // success, and rolls back if the closure returns an error — so the two writes are atomic. view()
    // is the read-only sibling. (For an explicit block spanning calls, mint a Session and drive
    // begin/commit/rollback on it: `let mut s = db.session(SessionOptions::default());`.)
    db.update(|tx| {
        tx.execute("UPDATE issues SET priority = 2 WHERE id = 1", &[])?;
        tx.execute("INSERT INTO assignments VALUES (1, 17)", &[])?;
        Ok(())
    })?;

    Ok(())
}
