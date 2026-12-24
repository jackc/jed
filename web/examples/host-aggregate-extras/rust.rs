use jed::{Database, Environment, HostAggregate, MemoryOptions, Value};

fn int_of(v: &Value) -> i64 {
    match v {
        Value::Int(n) => *n,
        _ => 0,
    }
}

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let env = Environment::builder()
        // msum(i64) -> the sum, with a moving implementation for sliding window frames: when the
        // frame's start moves, jed removes each leaving row with the inverse instead of re-adding the
        // frame.
        .register_aggregate(
            HostAggregate::new(
                "msum",
                vec!["i64"],
                "i64",
                "i64",
                Box::new(|_ctx, state: &Value, args: &[Value]| -> jed::Result<Value> {
                    Ok(Value::Int(int_of(state) + int_of(&args[0])))
                }),
            )
            .moving(
                "i64",
                Box::new(|_ctx, state: &Value, args: &[Value]| -> jed::Result<Value> {
                    Ok(Value::Int(int_of(state) + int_of(&args[0])))
                }),
                Box::new(|_ctx, state: &Value, args: &[Value]| -> jed::Result<Value> {
                    Ok(Value::Int(int_of(state) - int_of(&args[0])))
                }),
            ),
        )?
        // missing(i64) -> how many rows have a NULL argument. A non-strict step sees every row,
        // NULLs included.
        .register_aggregate(
            HostAggregate::new(
                "missing",
                vec!["i64"],
                "i64",
                "i64",
                Box::new(|_ctx, state: &Value, args: &[Value]| -> jed::Result<Value> {
                    if matches!(args[0], Value::Null) {
                        return Ok(Value::Int(int_of(state) + 1));
                    }
                    Ok(state.clone())
                }),
            )
            .initial(Value::Int(0))
            .strict(false),
        )?
        // rows(*) -> the row count. An aggregate of no argument types is called with *, as
        // count(*) is.
        .register_aggregate(
            HostAggregate::new(
                "rows",
                Vec::<&str>::new(),
                "i64",
                "i64",
                Box::new(|_ctx, state: &Value, _args: &[Value]| -> jed::Result<Value> {
                    Ok(Value::Int(int_of(state) + 1))
                }),
            )
            .initial(Value::Int(0)),
        )?
        .build();

    let db = Database::create_memory(MemoryOptions { environment: env, ..Default::default() })?;
    db.execute_script(&std::fs::read_to_string("issue-tracker.sql")?)?;

    db.execute("CREATE TABLE issue_estimate (id i64 PRIMARY KEY REFERENCES issues(id), v i64)", &[])?;
    db.execute("INSERT INTO issue_estimate VALUES (1, 5), (2, NULL), (3, 7), (4, 1)", &[])?;

    let sql = "SELECT id, msum(v) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND CURRENT ROW), \
               missing(v) OVER (), rows(*) OVER () \
               FROM issue_estimate ORDER BY id";
    for row in db.query(sql, &[])? {
        let row = row?;
        // 1 5 1 4
        // 2 5 1 4
        // 3 7 1 4
        // 4 8 1 4
        println!(
            "{} {} {} {}",
            row[0].render(),
            row[1].render(),
            row[2].render(),
            row[3].render()
        );
    }

    Ok(())
}
