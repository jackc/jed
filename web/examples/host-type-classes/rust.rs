use jed::{Database, Environment, Error, HostIntClass, HostType, MemoryOptions, SqlState};

fn main() -> Result<(), Box<dyn std::error::Error>> {
    // cents is a non-negative amount of money written "$12.34". It claims the int64 layout class, so jed stores,
    // keys, sorts and costs it exactly like an i64, and the input and output see an i64, not bytes.
    let cents = HostType::new_int(
        "cents",
        "example.com/money",
        HostIntClass::Int64,
        |text: &str| {
            let invalid = || {
                Error::new(
                    SqlState::InvalidTextRepresentation,
                    format!("invalid cents: {text}"),
                )
            };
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
            w.checked_mul(100)
                .and_then(|c| c.checked_add(f))
                .ok_or_else(invalid)
        },
        |v: i64| format!("${}.{:02}", v / 100, v % 100),
    );
    // yesno is a "yes" or "no" answer. It claims the bool layout class, so jed stores, keys and sorts it
    // exactly like a boolean (false before true), and the input and output see a bool. It is still not a
    // boolean: WHERE wants a comparison (taxed = 'yes'), not the bare column.
    let yesno = HostType::new_bool(
        "yesno",
        "example.com/money",
        |text: &str| match text {
            "yes" => Ok(true),
            "no" => Ok(false),
            _ => Err(Error::new(
                SqlState::InvalidTextRepresentation,
                format!("invalid yesno: {text}"),
            )),
        },
        |v: bool| if v { "yes" } else { "no" }.to_string(),
    );
    // The handles build values of the types once they are registered.
    let handle = cents.handle();
    let yesno_handle = yesno.handle();
    let env = Environment::builder()
        .register_type(cents)?
        .register_type(yesno)?
        .build();

    let db = Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })?;
    db.execute_script(&std::fs::read_to_string("issue-tracker.sql")?)?;

    db.execute(
        "CREATE TABLE issue_price (issue_id i64 REFERENCES issues(id), sku text PRIMARY KEY, amount cents NOT NULL, taxed yesno NOT NULL)",
        &[],
    )?;
    db.execute("CREATE INDEX price_amount ON issue_price (amount)", &[])?;
    // Values built from the types are bound as parameters like any other.
    db.execute(
        "INSERT INTO issue_price VALUES (1, 'triage', '$4.50', 'yes'), (2, 'review', '$12.00', 'yes'), (3, 'test', $1, $2)",
        &[handle.int_value(375), yesno_handle.bool_value(false)],
    )?;

    // The comparison seeks the index as it would an i64 key; the order is numeric.
    let sql = "SELECT sku, amount, taxed FROM issue_price WHERE amount < '$10.00' ORDER BY amount";
    for row in db.query(sql, &[])? {
        let row = row?;
        let n = row[1].as_host_int().unwrap_or_default();
        let b = row[2].as_host_bool().unwrap_or_default();
        // test $3.75 (375) no (false), triage $4.50 (450) yes (true)
        println!(
            "{} {} ({n}) {} ({b})",
            row[0].render(),
            row[1].render(),
            row[2].render()
        );
    }

    // WHERE taxed alone is 42804 (a yesno is not a boolean); compare it instead.
    for row in db.query("SELECT count(*) FROM issue_price WHERE taxed = 'yes'", &[])? {
        println!("taxed: {}", row?[0].render()); // taxed: 2
    }

    Ok(())
}
