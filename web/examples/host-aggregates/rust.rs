use jed::{Database, Environment, HostAggregate, HostFunction, OpenOptions, Value};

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

    let db = Database::open_with_options("tracker.jed", OpenOptions { environment: env, ..Default::default() })?;

    let sql = "SELECT project_id, sum_sq(priority), tags(tags('#', id::text) ORDER BY id) FILTER (WHERE priority >= 1) \
               FROM issues WHERE id <= 6 AND project_id <= 2 GROUP BY project_id ORDER BY project_id";
    for row in db.query(sql, &[])? {
        let row = row?;
        // 1 4 [#3]
        // 2 2 [#2, #4]
        println!("{} {} {}", row[0].render(), row[1].render(), row[2].render());
    }

    Ok(())
}
