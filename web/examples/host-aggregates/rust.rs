use jed::{Database, Environment, HostAggregate, HostFunction, MemoryOptions, Value};

fn main() -> jed::Result<()> {
    let env = Environment::builder()
        // sum_sq(i64) -> the sum of squares. The state is an ordinary SQL value (here an i64) that
        // starts at the initial state 0; the step folds one row into it. A NULL argument is skipped,
        // so the step never sees one, and a group with no rows ends in the initial state.
        .register_aggregate(
            HostAggregate::new(
                "sum_sq",
                vec!["i64"],
                "i64",
                "i64",
                Box::new(|_ctx, state: &Value, args: &[Value]| -> jed::Result<Value> {
                    let (Value::Int(acc), Value::Int(x)) = (state, &args[0]) else {
                        unreachable!("an i64 state and a non-NULL i64 argument")
                    };
                    Ok(Value::Int(acc + x * x))
                }),
            )
            .initial(Value::Int(0)),
        )?
        // tags(text) -> "[a, b, …]". The state is the text joined so far; the final function turns
        // it into the result. The result depends on the order rows arrive, so the aggregate says so;
        // give it an order with ORDER BY inside the call.
        .register_aggregate(
            HostAggregate::new(
                "tags",
                vec!["text"],
                "text",
                "text",
                Box::new(|_ctx, state: &Value, args: &[Value]| -> jed::Result<Value> {
                    let (Value::Text(acc), Value::Text(x)) = (state, &args[0]) else {
                        unreachable!("a text state and a non-NULL text argument")
                    };
                    let sep = if acc.is_empty() { "" } else { ", " };
                    Ok(Value::Text(format!("{acc}{sep}{x}")))
                }),
            )
            .initial(Value::Text(String::new()))
            .final_fn(Box::new(|_ctx, state: &Value| -> jed::Result<Value> {
                let Value::Text(s) = state else { unreachable!("a non-NULL text state") };
                Ok(Value::Text(format!("[{s}]")))
            }))
            .order_dependent(),
        )?
        // tags(prefix, tag) runs once per row. The unary tags above collects the results.
        .register_function(HostFunction::engine_kernel(
            "tags",
            vec!["text", "text"],
            "text",
            "text_concat",
        ))?
        .build();

    let db = Database::create_memory(MemoryOptions { environment: env, ..Default::default() })?;

    db.execute("CREATE TABLE sale (id i32 PRIMARY KEY, region text, qty i64, tag text)", &[])?;
    db.execute(
        "INSERT INTO sale VALUES \
         (1, 'north', 3, 'gift'), (2, 'north', 4, NULL), (3, 'south', 2, 'bulk'), (4, 'south', NULL, 'gift')",
        &[],
    )?;

    let sql = "SELECT region, sum_sq(qty), tags(tags('sale-', tag) ORDER BY tag) FILTER (WHERE qty IS NOT NULL) \
               FROM sale GROUP BY region ORDER BY region";
    for row in db.query(sql, &[])? {
        let row = row?;
        // north 25 [sale-gift]
        // south 4 [sale-bulk]
        println!("{} {} {}", row[0].render(), row[1].render(), row[2].render());
    }

    Ok(())
}
