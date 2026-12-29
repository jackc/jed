use jed::{
    Database, Environment, Error, HostFunction, Lane, LaneError, LaneOut, MemoryOptions,
    ScalarType, SqlState, Volatility,
};

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let env = Environment::builder()
        // line_total(price_cents, qty) -> the line's total, as a LANE kernel: each argument arrives
        // as a typed column for the whole batch (args[0].as_i64() holds every row's i64,
        // args[1].as_i32() every row's i32), and the kernel writes row i's result into out[i] — a
        // plain loop over slices, with no Value per row. A NULL argument never reaches it (the
        // row's result is NULL).
        .register_function(
            HostFunction::lanes(
                "line_total",
                vec![ScalarType::Int64, ScalarType::Int32],
                ScalarType::Int64,
                Box::new(|_ctx, args: &[Lane<'_>], out: &mut LaneOut<'_>| {
                    let (prices, qtys, out) = (args[0].as_i64(), args[1].as_i32(), out.as_i64());
                    for (i, (&price, &qty)) in prices.iter().zip(qtys).enumerate() {
                        let Some(total) = price.checked_mul(i64::from(qty)) else {
                            // Fail at this row: the rows before it stand, and the statement fails
                            // here, as a one-row call would.
                            return Err(LaneError::new(
                                i,
                                Error::new(
                                    SqlState::NumericValueOutOfRange,
                                    "line_total out of range",
                                ),
                            ));
                        };
                        out[i] = total;
                    }
                    Ok(())
                }),
            )
            .volatility(Volatility::Immutable), // jed can batch calls, so avoid relying on invocation counts
        )?
        // shout(text) -> the text with ASCII letters raised. A text lane is one byte blob holding
        // every row back to back (row(i) slices out row i); a text result is one byte vector per
        // row, handed in empty.
        .register_function(
            HostFunction::lanes(
                "shout",
                vec![ScalarType::Text],
                ScalarType::Text,
                Box::new(|_ctx, args: &[Lane<'_>], out: &mut LaneOut<'_>| {
                    for (i, row) in out.as_var().iter_mut().enumerate() {
                        row.extend(args[0].row(i).iter().map(u8::to_ascii_uppercase));
                    }
                    Ok(())
                }),
            )
            .volatility(Volatility::Immutable),
        )?
        .build();

    let db = Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })?;
    db.execute_script(&std::fs::read_to_string("issue-tracker.sql")?)?;

    db.execute("CREATE TABLE issue_expense (id i64 PRIMARY KEY REFERENCES issues(id), item text, price_cents i64, qty i32)", &[])?;
    db.execute(
        "INSERT INTO issue_expense VALUES (1, 'review', 1250, 2), (2, 'audit', 400, 5), (3, 'scan', 150, NULL)",
        &[],
    )?;

    let sql = "SELECT shout(item), line_total(price_cents, qty) FROM issue_expense ORDER BY id";
    for row in db.query(sql, &[])? {
        let row = row?; // a read can fail part-way; each row is a Result
        // REVIEW 2500, AUDIT 2000, SCAN NULL
        println!("{} {}", row[0].render(), row[1].render());
    }

    Ok(())
}
