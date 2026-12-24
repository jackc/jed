use jed::{Database, Environment, Kernel, KernelSlot, MemoryOptions, Value, Volatility};

fn main() -> Result<(), Box<dyn std::error::Error>> {
    // myapp.status_label: a kernel over an enum with exactly these labels. SQL binds it to a
    // database's enum type with CREATE FUNCTION; an enum with other labels is refused (22023).
    let label = Kernel::new(
        "myapp.status_label",
        vec![KernelSlot::enum_labels(["new", "paid", "shipped"])],
        KernelSlot::of_type("text"),
        Box::new(|_ctx, args| Ok(Value::Text(format!("order is {}", args[0].render())))),
    )
    .volatility(Volatility::Immutable)
    .traps(false)
    .version(1);
    let env = Environment::builder().register_kernel(label)?.build();

    let db = Database::create_memory(MemoryOptions { environment: env, ..Default::default() })?;
    db.execute_script(&std::fs::read_to_string("issue-tracker.sql")?)?;
    for sql in [
        // A migration creates the type and the functions over it; both are stored in the file.
        "CREATE TYPE order_status AS ENUM ('new', 'paid', 'shipped')",
        "CREATE FUNCTION status_label(order_status) RETURNS text LANGUAGE internal AS 'myapp.status_label' IMMUTABLE",
        // One of jed's own kernels, with a defaulted parameter.
        // Choose the default before using bump in a stored expression such as an index.
        "CREATE FUNCTION bump(n i64, by i64 DEFAULT 1) RETURNS i64 LANGUAGE internal AS 'int64_add'",
        "CREATE FUNCTION bump(n i32, by i32 DEFAULT 1) RETURNS i32 LANGUAGE internal AS 'int32_add'",
        "CREATE TABLE issue_orders (id i64 PRIMARY KEY REFERENCES issues(id), status order_status)",
        // The view calls bump(i64, i64), so dropping the i32 overload is safe.
        "CREATE VIEW order_bumps AS SELECT id, bump(id) AS next_id, status FROM issue_orders",
        "DROP FUNCTION bump(i32, i32)",
        "INSERT INTO issue_orders VALUES (1, 'paid'), (2, 'new')",
    ] {
        db.execute(sql, &[])?;
    }
    for row in db.query(
        "SELECT next_id, bump(id, by => 10), status_label(status) FROM order_bumps ORDER BY id",
        &[],
    )? {
        let row = row?;
        // 2 | 11 | order is paid
        // 3 | 12 | order is new
        println!("{} | {} | {}", row[0].render(), row[1].render(), row[2].render());
    }
    Ok(())
}
