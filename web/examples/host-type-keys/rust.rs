use jed::{Database, Environment, Error, HostType, MemoryOptions, SqlState};

fn main() -> Result<(), Box<dyn std::error::Error>> {
    // email keeps an address as written but compares it case-insensitively: its key is the address
    // lowercased, so jed compares, groups, sorts and indexes by the key while each value still prints
    // as it was entered. Bump the type version if the key changes.
    let email = HostType::new(
        "email",
        "example.com/email",
        |text: &str| {
            if !text.contains('@') {
                return Err(Error::new(
                    SqlState::InvalidTextRepresentation,
                    format!("invalid email: {text}"),
                ));
            }
            Ok(text.as_bytes().to_vec())
        },
        |body: &[u8]| String::from_utf8_lossy(body).into_owned(),
    )
    .with_version(1)
    .with_key(|body: &[u8]| body.to_ascii_lowercase());
    let env = Environment::builder().register_type(email)?.build();

    let db = Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })?;
    db.execute_script(&std::fs::read_to_string("issue-tracker.sql")?)?;

    db.execute("CREATE TABLE person_email (id i64 PRIMARY KEY REFERENCES people(id), address email UNIQUE)", &[])?;
    db.execute(
        "INSERT INTO person_email VALUES (1, 'Ada@Example.com'), (2, 'grace@example.com')",
        &[],
    )?;
    // The unique index compares keys, so a second spelling of the same address is a duplicate.
    if let Err(e) = db.execute(
        "INSERT INTO person_email VALUES (3, 'ada@example.COM')",
        &[],
    ) {
        println!("{e}"); // 23505: duplicate key value violates unique constraint …
    }

    let sql = "SELECT id, address FROM person_email WHERE address = 'ADA@EXAMPLE.COM'";
    for row in db.query(sql, &[])? {
        let row = row?;
        println!("{} {}", row[0].render(), row[1].render()); // 1 Ada@Example.com
    }

    Ok(())
}
