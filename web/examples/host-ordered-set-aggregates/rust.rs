use jed::{ArrayVal, Database, Environment, HostAggregate, OpenOptions, Value};

/// The array state's values, in the order the step appended them.
fn values(state: &Value) -> Vec<i64> {
    match state {
        Value::Array(a) => a
            .elements
            .iter()
            .filter_map(|e| match e {
                Value::Int(n) => Some(*n),
                _ => None,
            })
            .collect(),
        _ => Vec::new(),
    }
}

/// collect appends each row's value to an array state. jed feeds the step the group's rows sorted
/// by the WITHIN GROUP keys, so the array ends up in key order.
fn collect() -> jed::HostAggregateStep {
    Box::new(|_ctx, state, args| {
        let mut elements = match state {
            Value::Array(a) => a.elements.clone(),
            _ => Vec::new(),
        };
        elements.push(args[0].clone());
        Ok(Value::Array(ArrayVal::one_dim(elements)))
    })
}

fn main() -> jed::Result<()> {
    let empty = || Value::Array(ArrayVal::one_dim(Vec::new()));

    // nth_smallest(n) WITHIN GROUP (ORDER BY x): the n-th value in key order, NULL past the end.
    // n is a direct argument: evaluated once per group and passed to the final function.
    let nth = HostAggregate::ordered_set(
        "nth_smallest",
        vec!["i64"],
        vec!["i64"],
        "i64[]",
        "i64",
        collect(),
    )
    .initial(empty())
    .keeps_inputs()
    .ordered_set_final(Box::new(|_ctx, state, direct| {
        let vals = values(state);
        let Value::Int(n) = direct[0] else {
            return Ok(Value::Null);
        };
        if n < 1 || n > vals.len() as i64 {
            return Ok(Value::Null);
        }
        Ok(Value::Int(vals[n as usize - 1]))
    }));

    // below(h) WITHIN GROUP (ORDER BY x): a hypothetical-set aggregate, as rank(h) is — how many
    // values sort before the hypothetical value h. hypothetical() checks that the last direct
    // argument has the aggregated argument's type.
    let below =
        HostAggregate::ordered_set("below", vec!["i64"], vec!["i64"], "i64[]", "i64", collect())
            .initial(empty())
            .keeps_inputs()
            .hypothetical()
            .ordered_set_final(Box::new(|_ctx, state, direct| {
                let Value::Int(h) = direct[0] else {
                    return Ok(Value::Null);
                };
                let count = values(state).iter().filter(|&&v| v < h).count();
                Ok(Value::Int(count as i64))
            }));

    let env = Environment::builder()
        .register_aggregate(nth)?
        .register_aggregate(below)?
        .build();
    let db = Database::open_with_options("tracker.jed", OpenOptions {
        environment: env,
        ..Default::default()
    })?;

    for row in db.query(
        "SELECT project_id,
         nth_smallest(2) WITHIN GROUP (ORDER BY priority),
         nth_smallest(1) WITHIN GROUP (ORDER BY priority DESC),
         below(1) WITHIN GROUP (ORDER BY priority)
         FROM issues WHERE id <= 6 AND project_id <= 2 GROUP BY project_id ORDER BY project_id",
        &[],
    )? {
        let row = row?;
        // 1 2 2 1
        // 2 1 1 1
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
