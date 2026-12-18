use jed::Database;

fn main() -> jed::Result<()> {
    let db = Database::open("app.jed")?;

    // Bind the same tuple to $1, $2, $3 for both calls. EXPLAIN leaves the table unchanged.
    let insert = "INSERT INTO account (id, name, balance) VALUES ($1, $2, $3)";
    let args = (1, "Ada", 100_i64);
    let node: Option<String> = db.query_row(&format!("EXPLAIN {insert}"), args, |row| {
        row.get_by_name("node")
    })?;
    if let Some(node) = node {
        println!("{node}"); // Insert account
    }

    // run() executes the INSERT and returns the affected-row count.
    let affected = db.run(insert, args)?;
    println!("inserted {affected} row");

    // query_row maps the FIRST row through a closure, returning Option<T> (None when nothing
    // matched). row.get::<T>(i) converts column i to a native type (FromValue); Option<T> is the
    // only target that accepts SQL NULL — a bare scalar rejects it with 22004.
    let balance: Option<i64> =
        db.query_row("SELECT balance FROM account WHERE id = $1", (1,), |row| row.get(0))?;
    println!("balance = {balance:?}");

    // A finite outer window can stop a single-use inline scan early.
    let sample = "WITH a AS (SELECT name, balance FROM account) SELECT name FROM a WHERE balance > 0 LIMIT 1";
    if let Some(name) = db.query_row(sample, (), |row| row.get::<String>(0))? {
        println!("an account with a positive balance: {name}");
    }

    // Count positive balances among the first ten accounts by id.
    let first_ten = "SELECT count(*) FROM (SELECT balance FROM account ORDER BY id LIMIT 10) a WHERE balance > 0";
    if let Some(count) = db.query_row(first_ten, (), |row| row.get::<i64>(0))? {
        println!("positive balances in the first ten accounts {count}");
    }

    // Filter the first ten accounts, then group the survivors by name.
    let grouped = "WITH sample AS (SELECT name, balance FROM account ORDER BY id LIMIT 10), positive AS (SELECT name FROM sample WHERE balance > 0) SELECT name, count(*) AS n FROM positive GROUP BY name ORDER BY name";
    for (name, count) in db.query_map(grouped, (), |r| {
        Ok((r.get::<String>(0)?, r.get::<i64>(1)?))
    })? {
        println!("{name} {count}");
    }

    // A LEFT JOIN keeps requests for unknown IDs. Count those with no match.
    let unmatched = "SELECT count(*) AS missing
FROM (VALUES ($1::i32), ($2::i32)) AS requested(id)
LEFT JOIN account AS a ON a.id = requested.id
WHERE a.id IS NULL";
    if let Some(missing) = db.query_row(unmatched, (1, 2), |row| row.get::<i64>(0))? {
        println!("missing accounts = {missing}");
    }

    // Collect one ordered column as an array and read its SQL text form.
    let positive = "SELECT ARRAY(SELECT id FROM account WHERE balance > 0 ORDER BY id)::text AS ids";
    if let Some(ids) = db.query_row(positive, (), |row| row.get::<String>(0))? {
        println!("positive balances: {ids}");
    }

    // query_map maps every row; read columns by index or by name.
    let names: Vec<String> = db.query_map("SELECT name FROM account ORDER BY id", (), |row| {
        row.get_by_name("name")
    })?;
    println!("{} account(s): {names:?}", names.len());

    Ok(())
}
