use jed::Database;

fn main() -> jed::Result<()> {
    let db = Database::open("tracker.jed")?;

    // A guard pins a snapshot until commit, rollback or drop.
    let mut read = db.begin(jed::AccessMode::ReadOnly)?;
    let n = read.query_row("SELECT count(*) FROM issues", (), |row| row.get::<i64>(0))?;
    println!("issues {n:?}");
    read.commit()?;

    // The closure commits both writes together. An error rolls both back.
    db.update(|tx| {
        tx.execute("UPDATE issues SET priority = 2 WHERE id = 1", &[])?;
        tx.execute("INSERT INTO assignments VALUES (1, 17)", &[])?;
        Ok(())
    })?;

    Ok(())
}
