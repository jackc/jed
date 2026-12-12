use jed::{CreateOptions, Database};

fn main() -> jed::Result<()> {
    // Open a database. `create`/`create_memory`/`open` return a `Database` — the handle you run SQL
    // through. `create` makes a single-file database on disk; `Database::create_memory(MemoryOptions::default())`
    // makes a transient in-memory one.
    // Each bare `execute` autocommits durably (it runs on a fresh session); for a multi-statement
    // transaction use `db.update(...)` or mint a `Session`.
    let db = Database::create("people.jed", CreateOptions::default())?;

    db.execute("CREATE DOMAIN person_name AS text CHECK (VALUE <> '')", &[])?;
    db.execute("CREATE TABLE person (id i32 PRIMARY KEY, name person_name NOT NULL)", &[])?;
    // Check the imported names against the domain as the JSON rows are read.
    db.execute(
        r#"INSERT INTO person SELECT * FROM jsonb_to_recordset(
            '[{"id":1,"name":"Ada"},{"id":2,"name":"Grace"}]') AS p(id i32, name person_name)"#,
        &[],
    )?;

    // query() returns a row cursor; execute() is for statements that produce no rows. The cursor
    // yields each row as a Result, so a read that fails part-way is an error, not a short result.
    for row in db.query("SELECT name FROM person ORDER BY id", &[])? {
        let row = row?;
        println!("{}", row[0].render());
    }

    Ok(())
}
