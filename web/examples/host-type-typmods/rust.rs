use jed::{Database, Environment, Error, HostType, MemoryOptions, SqlState};

fn main() -> Result<(), Box<dyn std::error::Error>> {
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
            _ => Err(Error::new(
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
                return Err(Error::new(
                    SqlState::StringDataRightTruncation,
                    format!("value too long for type tag({n})"),
                ));
            }
            let end = text.char_indices().nth(n).map_or(text.len(), |(i, _)| i);
            Ok(text.as_bytes()[..end].to_vec())
        },
    );
    // Add the field widths. octets(pair,1,quad) keeps the first seven bytes.
    let octets = HostType::new_codec("octets", "example.com/tag", "bytea_io").with_text_typmod(
        |mods| {
            let mut total = 0;
            for m in mods {
                let n = match m.as_str() {
                    "pair" => 2,
                    "quad" => 4,
                    _ => m.parse::<i32>().unwrap_or(0),
                };
                if n < 1 || n > 255 - total {
                    return Err(Error::new(
                        SqlState::InvalidParameterValue,
                        "expected positive byte widths totaling at most 255",
                    ));
                }
                total += n;
            }
            Ok(total)
        },
        |n| format!("({n})"),
        |body, n, _| Ok(body[..body.len().min(n as usize)].to_vec()),
    );
    let env = Environment::builder()
        .register_type(tag)?
        .register_type(octets)?
        .build();

    let db = Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })?;
    db.execute_script(&std::fs::read_to_string("issue-tracker.sql")?)?;

    db.execute(
        "CREATE TABLE issue_tags (id i64 PRIMARY KEY REFERENCES issues(id), tags tag(12)[])",
        &[],
    )?;
    db.execute("INSERT INTO issue_tags VALUES (1, '{sql,embedded}')", &[])?;
    // A store checks every element against tag(12).
    let err = db
        .execute(
            "INSERT INTO issue_tags VALUES (2, '{a-much-too-long-tag}')",
            &[],
        )
        .expect_err("expected 22001");
    assert_eq!(err.state(), SqlState::StringDataRightTruncation);
    // An explicit cast cuts instead, and jed_columns names the type with its modifier.
    for row in db.query(
        "SELECT 'a-much-too-long-tag'::tag(6), octets(pair,1,quad) 'abcdefgh',
            (SELECT type FROM jed_columns WHERE table_name = 'issue_tags' AND name = 'tags')",
        &[],
    )? {
        let row = row?;
        // a-much \x61626364656667 tag(12)[]
        println!(
            "{} {} {}",
            row[0].render(),
            row[1].render(),
            row[2].render()
        );
    }

    Ok(())
}
