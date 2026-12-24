use std::sync::Arc;

use jed::{CommitEvent, Database};

fn main() -> jed::Result<()> {
    let db = Database::open("tracker.jed")?;

    // One hook per handle. It runs after each commit, in commit order, with no lock held, so it may
    // use the database. A commit made by another process arrives with `tables: None` (unknown).
    db.set_commit_hook(Some(Arc::new(|e: &CommitEvent| match &e.tables {
        Some(tables) => println!("{} txid {}: {tables:?}", e.database, e.txid),
        None => println!("{} txid {}: changed by another process", e.database, e.txid),
    })));

    db.execute("UPDATE issues SET priority = 2 WHERE id = 1", &[])?; // prints: main txid N: ["issues"]

    // A cheap "anything committed since?" probe: the newest visible txid of a database.
    let seen = db.data_version("main")?;
    // ... later ...
    if db.data_version("main")? != seen {
        // refresh caches
    }

    db.set_commit_hook(None); // remove the hook
    Ok(())
}
