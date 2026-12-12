use jed::{Database, EngineError, Environment, HostType, MemoryOptions, SqlState};

fn main() -> jed::Result<()> {
    // tag is text with an optional length, as varchar(n) is: tag(12) holds at most 12 characters.
    // typmod_in reads the modifier, typmod_out renders it back, and typmod_apply coerces a value to
    // it — an explicit cast cuts the text, a store into a tag(n) column raises 22001.
    let tag = HostType::new(
        "tag",
        "example.com/tag",
        |text: &str| Ok(text.as_bytes().to_vec()),
        |body: &[u8]| String::from_utf8_lossy(body).into_owned(),
    )
    .with_typmod(
        |mods: &[i64]| match mods {
            [n] if (1..=255).contains(n) => Ok(*n as i32),
            _ => Err(EngineError::new(
                SqlState::InvalidParameterValue,
                "length for type tag must be between 1 and 255",
            )),
        },
        |typmod: i32| format!("({typmod})"),
        |body: &[u8], n: i32, explicit: bool| {
            let text = String::from_utf8_lossy(body);
            let n = n as usize;
            if text.chars().count() <= n {
                return Ok(body.to_vec());
            }
            if !explicit {
                return Err(EngineError::new(
                    SqlState::StringDataRightTruncation,
                    format!("value too long for type tag({n})"),
                ));
            }
            let end = text.char_indices().nth(n).map_or(text.len(), |(i, _)| i);
            Ok(text.as_bytes()[..end].to_vec())
        },
    );
    // octets(pair) keeps two bytes, octets(quad) keeps four.
    let octets = HostType::new_codec("octets", "example.com/tag", "bytea_io").with_text_typmod(
        |mods| match mods {
            [m] if m == "pair" => Ok(2),
            [m] if m == "quad" => Ok(4),
            _ => Err(EngineError::new(SqlState::InvalidParameterValue, "expected pair or quad")),
        },
        |n| if n == 2 { "(pair)" } else { "(quad)" }.to_string(),
        |body, n, _| Ok(body[..body.len().min(n as usize)].to_vec()),
    );
    let env = Environment::builder().register_type(tag)?.register_type(octets)?.build();

    let db = Database::create_memory(MemoryOptions { environment: env, ..Default::default() })?;

    db.execute("CREATE TABLE post (id i32 PRIMARY KEY, tags tag(12)[])", &[])?;
    db.execute("INSERT INTO post VALUES (1, '{sql,embedded}')", &[])?;
    // A store checks every element against tag(12).
    let err = db
        .execute("INSERT INTO post VALUES (2, '{a-much-too-long-tag}')", &[])
        .expect_err("expected 22001");
    assert_eq!(err.state, SqlState::StringDataRightTruncation);
    // An explicit cast cuts instead, and jed_columns names the type with its modifier.
    for row in db.query(
        "SELECT 'a-much-too-long-tag'::tag(6), (SELECT type FROM jed_columns WHERE table_name = 'post' AND name = 'tags')",
        &[],
    )? {
        let row = row?;
        println!("{} {}", row[0].render(), row[1].render()); // a-much tag(12)[]
    }

    Ok(())
}
