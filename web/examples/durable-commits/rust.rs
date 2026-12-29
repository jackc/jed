use jed::{CommitDurability, Database, OpenOptions, SessionOptions, Synchronous};

fn main() -> jed::Result<()> {
    // With synchronous off, a commit returns once its pages are written and a later flush makes a
    // run of commits durable together.
    let db = Database::open_with_options(
        "tracker.jed",
        OpenOptions {
            synchronous: Synchronous::Off,
            ..OpenOptions::default()
        },
    )?;

    // A session that asks for Local gets each commit back only once it is durable. Sessions that
    // commit at the same time share one flush.
    let mut session = db.session(SessionOptions {
        commit_durability: CommitDurability::Local,
        ..SessionOptions::default()
    })?;
    session.execute("UPDATE issues SET priority = 1 WHERE id = 3", &[])?;
    let durable = db.durable_version("main")? == db.data_version("main")?;
    println!("after a local commit, durable: {durable}");

    // Every other session keeps the default: its commit returns before the flush.
    db.execute("UPDATE issues SET priority = 2 WHERE id = 4", &[])?;
    let durable = db.durable_version("main")? == db.data_version("main")?;
    println!("after a default commit, durable: {durable}");

    // Wait for a commit you know by its version, such as the one a read-only request just read.
    let seen = db.data_version("main")?;
    let reached = db.wait_durable("main", seen, None)?;
    println!("after waiting, durable: {reached}");

    db.close()
}
