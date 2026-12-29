use jed::{ArrayVal, Database, Environment, HostFunction, OpenOptions, Value, Volatility};

fn main() -> jed::Result<()> {
    let env = Environment::builder()
        // last_item(anyarray) -> anyelement: the last element of an array of any type, returned as
        // that element type (i64 for an i64[], text for a text[]). An empty array gives NULL.
        .register_function(
            HostFunction::new(
                "last_item",
                vec!["anyarray"],
                "anyelement",
                |_ctx, args: &[Value]| -> jed::Result<Value> {
                    Ok(match &args[0] {
                        Value::Array(a) => a.elements.last().cloned().unwrap_or(Value::Null),
                        _ => Value::Null,
                    })
                },
            )
            .volatility(Volatility::Immutable),
        )?
        // Start each dimension at zero, preserving the elements in row-major order.
        .register_function(
            HostFunction::new(
                "zero_based",
                vec!["anyarray"],
                "anyarray",
                |_ctx, args: &[Value]| -> jed::Result<Value> {
                    let Value::Array(a) = &args[0] else {
                        unreachable!("strict, and an array slot")
                    };
                    Ok(Value::Array(ArrayVal::try_new(
                        a.dims.clone(),
                        vec![0; a.ndim()],
                        a.elements.clone(),
                    )?))
                },
            )
            .volatility(Volatility::Immutable),
        )?
        // halve(family:integer) -> same_as_input: any integer width at no conversion cost, the
        // result of the argument's own width (an i16 column gives an i16).
        .register_function(
            HostFunction::new(
                "halve",
                vec!["family:integer"],
                "same_as_input",
                |_ctx, args: &[Value]| -> jed::Result<Value> {
                    let Value::Int(n) = args[0] else {
                        unreachable!("strict, and an integer slot")
                    };
                    Ok(Value::Int(n / 2))
                },
            )
            .volatility(Volatility::Immutable),
        )?
        // either(anycompatible, anycompatible) -> anycompatible: the arguments' common type, as
        // COALESCE unifies them. The kernel receives both converted to it (an i32 and a numeric
        // arrive as numeric).
        .register_function(
            HostFunction::new(
                "either",
                vec!["anycompatible", "anycompatible"],
                "anycompatible",
                |_ctx, args: &[Value]| -> jed::Result<Value> {
                    Ok(match &args[0] {
                        Value::Null => args[1].clone(),
                        v => v.clone(),
                    })
                },
            )
            .volatility(Volatility::Immutable)
            .strict(false),
        )?
        .build();

    let db = Database::open_with_options(
        "tracker.jed",
        OpenOptions {
            environment: env,
            ..Default::default()
        },
    )?;

    for row in db.query(
        "SELECT last_item(ARRAY(
           SELECT person_id FROM assignments WHERE issue_id = 8 ORDER BY person_id
         )),
         halve(CAST(9 AS i16)),
         either(NULL, 2.5), either(CAST(1 AS i32), 2.5),
         (zero_based(ARRAY[ARRAY[1,2], ARRAY[3,4]]))[1][0]",
        &[],
    )? {
        let row = row?;
        // 18 4 2.5 1 3
        println!(
            "{} {} {} {} {}",
            row[0].render(),
            row[1].render(),
            row[2].render(),
            row[3].render(),
            row[4].render()
        );
    }
    Ok(())
}
