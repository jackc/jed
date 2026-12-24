use jed::{
    Database, Environment, HostContext, HostFunction, MemoryOptions, PreparedState, TypeKind,
    Value, Volatility,
};

/// Split a comma-separated word list, charging 5 units for the work.
fn split(ctx: &mut HostContext<'_>, words: &str) -> jed::Result<Vec<String>> {
    ctx.charge(5)?;
    Ok(words.split(',').map(str::to_string).collect())
}

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let env = Environment::builder()
        // type_of(anyelement) -> text: the kernel reads the type the call bound, an enum's labels
        // included.
        .register_function(
            HostFunction::new(
                "type_of",
                vec!["anyelement"],
                "text",
                Box::new(|ctx, _args: &[Value]| -> jed::Result<Value> {
                    let t = ctx.arg_type(0);
                    if t.kind() == TypeKind::Enum {
                        let labels: Vec<&str> = (0..t.num_labels()).map(|i| t.label(i)).collect();
                        return Ok(Value::Text(format!("{}{{{}}}", t.name(), labels.join(","))));
                    }
                    Ok(Value::Text(t.name().to_string()))
                }),
            )
            .strict(false)
            .volatility(Volatility::Immutable),
        )?
        // tagged(VARIADIC "any") -> text: each argument reaches the kernel as it is, of its own type.
        .register_function(
            HostFunction::new(
                "tagged",
                vec!["any"],
                "text",
                Box::new(|ctx, args: &[Value]| -> jed::Result<Value> {
                    let parts: Vec<String> = args
                        .iter()
                        .enumerate()
                        .map(|(i, a)| format!("{}::{}", a.render(), ctx.arg_type(i).name()))
                        .collect();
                    Ok(Value::Text(parts.join(" ")))
                }),
            )
            .variadic()
            .strict(false)
            .volatility(Volatility::Immutable),
        )?
        // has_word(subject, words) -> boolean: a prepare hook splits a constant word list once per
        // statement; a word list from a column is split on every call.
        .register_function(
            HostFunction::new(
                "has_word",
                vec!["text", "text"],
                "boolean",
                Box::new(|ctx, args: &[Value]| -> jed::Result<Value> {
                    let text = |v: &Value| match v {
                        Value::Text(s) => s.clone(),
                        _ => String::new(),
                    };
                    let words = match ctx.prepared().and_then(|p| p.downcast_ref::<Vec<String>>()) {
                        Some(words) => words.clone(),
                        None => split(ctx, &text(&args[1]))?,
                    };
                    let subject = text(&args[0]);
                    Ok(Value::Bool(
                        words.iter().any(|w| subject.contains(w.as_str())),
                    ))
                }),
            )
            .prepare(Box::new(|ctx| {
                // Not a constant: the kernel splits per call.
                let Some(Value::Text(list)) = ctx.const_arg(1).cloned() else {
                    return Ok(None);
                };
                Ok(Some(Box::new(split(ctx, &list)?) as PreparedState))
            }))
            .volatility(Volatility::Immutable),
        )?
        .build();

    let db = Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })?;
    db.execute_script(&std::fs::read_to_string("issue-tracker.sql")?)?;
    for sql in [
        "CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')",
        "CREATE TABLE issue_notes (id i64 PRIMARY KEY REFERENCES issues(id), body text, m mood)",
        "INSERT INTO issue_notes VALUES (1, 'fix login', 'ok'), (2, 'test passed', 'happy')",
    ] {
        db.execute(sql, &[])?;
    }
    for row in db.query(
        "SELECT type_of(m), tagged(id::i32, body, m, 2.5), has_word(body, 'fix,bug') FROM issue_notes ORDER BY id",
        &[],
    )? {
        let row = row?;
        // mood{sad,ok,happy} | 1::i32 fix login::text ok::mood 2.5::decimal | true
        // mood{sad,ok,happy} | 2::i32 test passed::text happy::mood 2.5::decimal | false
        println!("{} | {} | {}", row[0].render(), row[1].render(), row[2].render());
    }
    Ok(())
}
