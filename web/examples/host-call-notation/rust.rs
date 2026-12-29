use jed::{Database, Environment, HostFunction, OpenOptions, Value, Volatility};

fn main() -> jed::Result<()> {
    let env = Environment::builder()
        // label(name text, prefix text DEFAULT 'item', sep text DEFAULT ': ') -> text. A call may
        // omit the trailing arguments, or pass any of them by name: label(label_name), label(label_name, sep => '/').
        .register_function(
            HostFunction::new(
                "label",
                vec!["text", "text", "text"],
                "text",
                |_ctx, args: &[Value]| -> jed::Result<Value> {
                    let text = |v: &Value| match v {
                        Value::Text(s) => s.clone(),
                        _ => String::new(),
                    };
                    Ok(Value::Text(format!(
                        "{}{}{}",
                        text(&args[1]),
                        text(&args[2]),
                        text(&args[0])
                    )))
                },
            )
            .param_names(&["name", "prefix", "sep"])
            .defaults(vec![
                Value::Text("item".to_string()),
                Value::Text(": ".to_string()),
            ])
            .volatility(Volatility::Immutable),
        )?
        // csv(VARIADIC anyarray) -> text: one or more arguments of one type, which the kernel
        // receives as one array: csv(1, 2, 3), or csv(VARIADIC ARRAY[1, 2, 3]) to pass an array as
        // it is.
        .register_function(
            HostFunction::new(
                "csv",
                vec!["anyarray"],
                "text",
                |_ctx, args: &[Value]| -> jed::Result<Value> {
                    let Value::Array(a) = &args[0] else {
                        unreachable!("strict, and an array slot")
                    };
                    let parts: Vec<String> = a.elements.iter().map(Value::render).collect();
                    Ok(Value::Text(parts.join(",")))
                },
            )
            .variadic()
            .volatility(Volatility::Immutable),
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
        "SELECT label(label_name), label(label_name, sep => '/'),
         label(prefix => 'tag', name => label_name), csv(1, 2, 3),
         csv(VARIADIC ARRAY[label_name, 'urgent'])
         FROM labels WHERE id = 1",
        &[],
    )? {
        let row = row?;
        // item: bug item/bug tag: bug 1,2,3 bug,urgent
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
