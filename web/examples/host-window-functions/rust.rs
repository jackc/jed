use jed::{Database, Environment, HostFunction, MemoryOptions, Value, Volatility, WindowSeek};

fn main() -> jed::Result<()> {
    // prev(value, n DEFAULT 1): the value n rows before the current one in its partition, NULL
    // before the first row (PostgreSQL's lag). The kernel runs once per row and reads the partition
    // through its window accessor.
    let prev = HostFunction::window(
        "prev",
        vec!["anyelement", "i64"],
        "anyelement",
        Box::new(|w| {
            let Value::Int(n) = w.arg_current(1)? else {
                return Ok(Value::Null);
            };
            Ok(w.arg_in_partition(0, -n, WindowSeek::Current)?
                .unwrap_or(Value::Null))
        }),
    )
    .volatility(Volatility::Immutable)
    .param_names(&["value", "n"])
    .defaults(vec![Value::Int(1)]);

    // spread(x): the largest minus the smallest value in the current row's frame. Declared
    // frame-sensitive, it may read its frame; arg_in_frame counts only the rows EXCLUDE keeps.
    let spread = HostFunction::window(
        "spread",
        vec!["i64"],
        "i64",
        Box::new(|w| {
            let mut range: Option<(i64, i64)> = None;
            let mut i = 0;
            while let Some(v) = w.arg_in_frame(0, i, WindowSeek::Head)? {
                i += 1;
                let Value::Int(x) = v else {
                    continue;
                };
                range = Some(match range {
                    None => (x, x),
                    Some((lo, hi)) => (lo.min(x), hi.max(x)),
                });
            }
            Ok(range.map_or(Value::Null, |(lo, hi)| Value::Int(hi - lo)))
        }),
    )
    .volatility(Volatility::Immutable)
    .frame_sensitive(true);

    let env = Environment::builder()
        .register_function(prev)?
        .register_function(spread)?
        .build();
    let db = Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })?;
    for sql in [
        "CREATE TABLE readings (id i64 PRIMARY KEY, sensor text, v i64)",
        "INSERT INTO readings VALUES (1, 'a', 10), (2, 'a', 14), (3, 'a', 11), (4, 'b', 7), (5, 'b', 9)",
    ] {
        db.execute(sql, &[])?;
    }

    // A window function is called with OVER, as row_number or lag is.
    for row in db.query(
        "SELECT id, prev(v) OVER w, spread(v) OVER (w ROWS 1 PRECEDING)
         FROM readings WINDOW w AS (PARTITION BY sensor ORDER BY id) ORDER BY id",
        &[],
    )? {
        let row = row?;
        // 1 NULL 0
        // 2 10 4
        // 3 14 3
        // 4 NULL 0
        // 5 7 2
        println!(
            "{} {} {}",
            row[0].render(),
            row[1].render(),
            row[2].render()
        );
    }
    Ok(())
}
