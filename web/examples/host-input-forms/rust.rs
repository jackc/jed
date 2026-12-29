use jed::{
    Database, Environment, Error, HostContext, HostIntClass, HostType, MemoryOptions,
    SessionOptions, SqlState,
};

fn read_int(text: &str) -> jed::Result<i64> {
    text.parse().map_err(|_| {
        Error::new(
            SqlState::InvalidTextRepresentation,
            format!("invalid input syntax: \"{text}\""),
        )
    })
}

fn main() -> Result<(), Box<dyn std::error::Error>> {
    // ticks counts seconds; its typmod is a unit, so ticks(60) holds whole minutes. typmod_apply cuts
    // a value to the unit, and the typmod input reads text under the typmod as a count of units:
    // '5'::ticks(60) is 300 seconds, where the input followed by typmod_apply would give 0.
    let ticks = HostType::new_int(
        "ticks",
        "example.com/ticks",
        HostIntClass::Int64,
        read_int,
        |v| format!("{v}s"),
    )
    .with_int_typmod(
        |mods: &[i64]| match mods {
            [n] if (1..=86400).contains(n) => Ok(*n as i32),
            _ => Err(Error::new(
                SqlState::InvalidParameterValue,
                "unit for type ticks must be between 1 and 86400",
            )),
        },
        |unit: i32| format!("({unit})"),
        |v: i64, unit: i32, _explicit: bool| Ok(v - v % i64::from(unit)),
    )
    .with_int_typmod_input(|text: &str, unit: i32| {
        read_int(text)?.checked_mul(i64::from(unit)).ok_or_else(|| {
            Error::new(
                SqlState::NumericValueOutOfRange,
                "value out of range for type ticks",
            )
        })
    });

    // stamp is seconds since the epoch. Its input reads the session: 'N local' is a wall clock in the
    // session time zone and 'now' the transaction clock, so the input is STABLE, as timestamptz's is.
    // The constructor's input is never called once a session input replaces it.
    let stamp = HostType::new_int(
        "stamp",
        "example.com/stamp",
        HostIntClass::Int64,
        read_int,
        |v| format!("@{v}"),
    )
    .with_int_session_input(|ctx: &mut HostContext<'_>, text: &str| {
        if text == "now" {
            return Ok(ctx.transaction_time()? / 1_000_000);
        }
        let (num, local) = match text.strip_suffix(" local") {
            Some(num) => (num, true),
            None => (text, false),
        };
        let n = read_int(num)?;
        if !local {
            return Ok(n);
        }
        let offset = ctx.time_zone_offset(n * 1_000_000)?;
        Ok(n - i64::from(offset))
    });

    let env = Environment::builder()
        .register_type(ticks)?
        .register_type(stamp)?
        .build();
    let db = Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })?;
    db.execute_script(&std::fs::read_to_string("issue-tracker.sql")?)?;

    db.execute(
        "CREATE TABLE issue_reminder (id i64 PRIMARY KEY REFERENCES issues(id), every ticks(60))",
        &[],
    )?;
    // A store of text reads it under the column's typmod; a ticks value takes typmod_apply.
    db.execute(
        "INSERT INTO issue_reminder VALUES (1, '5'), (2, '125'::ticks)",
        &[],
    )?;
    for row in db.query("SELECT every FROM issue_reminder ORDER BY id", &[])? {
        println!("{}", row?[0].render()); // 300s, 120s
    }

    // The same prepared literal reads the wall clock in each session time zone.
    let mut s = db.session(SessionOptions::default())?;
    let stmt = s.prepare("SELECT '0 local'::stamp")?;
    for zone in ["UTC", "-02:00"] {
        s.set_time_zone(zone)?;
        for row in s.query(&stmt, &[])? {
            println!("{zone} {}", row?[0].render()); // UTC @0, -02:00 @-7200
        }
    }

    // A STABLE input cannot back an index expression (42P17), as timestamptz's cannot.
    db.execute(
        "CREATE TABLE ev (id i64 PRIMARY KEY REFERENCES issues(id), at stamp, t text)",
        &[],
    )?;
    let err = db
        .execute("CREATE INDEX ev_t ON ev ((t::stamp))", &[])
        .expect_err("expected 42P17");
    println!("{} {}", err.code(), err.message());

    Ok(())
}
