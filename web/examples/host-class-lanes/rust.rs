use jed::{Database, Environment, Error, HostFloatClass, HostType, MemoryOptions, SqlState};

fn main() -> Result<(), Box<dyn std::error::Error>> {
    // celsius is a float64-class type with its own text form: '21.5C' or '21.5'. It is stored,
    // keyed, ordered and estimated as an f64, but it is not f64: no float operator applies to it.
    let celsius = HostType::new_float(
        "celsius",
        "example.com/units",
        HostFloatClass::Float64,
        |text: &str| {
            text.strip_suffix('C')
                .unwrap_or(text)
                .parse::<f64>()
                .map_err(|_| {
                    Error::new(
                        SqlState::InvalidTextRepresentation,
                        format!("invalid input syntax for type celsius: \"{text}\""),
                    )
                })
        },
        |v: f64| format!("{v}C"),
    );
    let celsius_type = celsius.handle();
    // money2 takes numeric's input, output and (p,s) typmod from the decimal_io codec, and lapse
    // interval's from interval_io (its typmod is a precision: lapse(1)).
    let money2 = HostType::new_codec("money2", "example.com/units", "decimal_io");
    let lapse = HostType::new_codec("lapse", "example.com/units", "interval_io");

    let env = Environment::builder()
        .register_type(celsius)?
        .register_type(money2)?
        .register_type(lapse)?
        .build();
    let db = Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })?;
    db.execute_script(&std::fs::read_to_string("issue-tracker.sql")?)?;

    db.execute(
        "CREATE TABLE issue_conditions (issue_id i64 REFERENCES issues(id), temp celsius PRIMARY KEY, price money2(8,2), took lapse(1))",
        &[],
    )?;
    db.execute(
        "CREATE INDEX reading_price ON issue_conditions (price)",
        &[],
    )?;
    db.execute(
        "INSERT INTO issue_conditions VALUES (1, '21.5C', '19.994', '1 hour 2.37 seconds'), (2, '-40', '3', '90 seconds')",
        &[],
    )?;
    // A parameter bound as a host value: the float is the class's form.
    for row in db.query(
        "SELECT temp, price, took FROM issue_conditions WHERE temp > $1 ORDER BY temp",
        &[celsius_type.float_value(-50.0)],
    )? {
        let row = row?;
        let temp = row[0].as_host_float().unwrap_or_default();
        println!("{temp} {} {}", row[1].render(), row[2].render()); // -40 3.00 00:01:30, then 21.5 19.99 01:00:02.4
    }
    Ok(())
}
