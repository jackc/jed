use jed::{Database, EngineError, Environment, HostIntClass, HostType, MemoryOptions, SqlState};

fn main() -> jed::Result<()> {
    // cents is a non-negative amount of money written "$12.34". It claims the int64 layout class, so jed stores,
    // keys, sorts and costs it exactly like an i64, and the input and output see an i64, not bytes.
    let cents = HostType::new_int(
        "cents",
        "example.com/money",
        HostIntClass::Int64,
        |text: &str| {
            let invalid = || EngineError::new(SqlState::InvalidTextRepresentation, format!("invalid cents: {text}"));
            let (whole, frac) = text
                .strip_prefix('$')
                .and_then(|s| s.split_once('.'))
                .ok_or_else(invalid)?;
            let digits = |s: &str| !s.is_empty() && s.bytes().all(|c| c.is_ascii_digit());
            if frac.len() != 2 || !digits(whole) || !digits(frac) {
                return Err(invalid());
            }
            let w: i64 = whole.parse().map_err(|_| invalid())?;
            let f: i64 = frac.parse().map_err(|_| invalid())?;
            w.checked_mul(100).and_then(|c| c.checked_add(f)).ok_or_else(invalid)
        },
        |v: i64| format!("${}.{:02}", v / 100, v % 100),
    );
    // The handle builds values of the type once it is registered.
    let handle = cents.handle();
    let env = Environment::builder().register_type(cents)?.build();

    let db = Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })?;

    db.execute("CREATE TABLE price (sku text PRIMARY KEY, amount cents NOT NULL)", &[])?;
    db.execute("CREATE INDEX price_amount ON price (amount)", &[])?;
    // A value built from the type is bound as a parameter like any other.
    db.execute(
        "INSERT INTO price VALUES ('tea', '$4.50'), ('cake', '$12.00'), ('jam', $1)",
        &[handle.int_value(375)],
    )?;

    // The comparison seeks the index as it would an i64 key; the order is numeric.
    let sql = "SELECT sku, amount FROM price WHERE amount < '$10.00' ORDER BY amount";
    for row in db.query(sql, &[])? {
        let row = row?;
        let n = row[1].as_host_int().unwrap_or_default();
        // jam $3.75 (375), tea $4.50 (450)
        println!("{} {} ({n})", row[0].render(), row[1].render());
    }

    Ok(())
}
