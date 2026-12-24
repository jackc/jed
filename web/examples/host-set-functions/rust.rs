use jed::{
    Database, Environment, HostColumn, HostContext, HostFunction, HostRows, OpenOptions, Value,
    Volatility,
};

fn main() -> jed::Result<()> {
    // countdown(n) RETURNS SETOF i64: n, n-1, …, 1. The kernel returns a row stream; jed asks it for
    // one row at a time, so a LIMIT stops the counting.
    let countdown = HostFunction::set_returning(
        "countdown",
        vec!["i64"],
        "i64",
        Box::new(
            |_ctx, args: &[Value]| -> jed::Result<Option<Box<dyn HostRows>>> {
                let Value::Int(mut n) = args[0] else {
                    return Ok(None);
                };
                Ok(Some(Box::new(move |_ctx: &mut HostContext<'_>| {
                    if n <= 0 {
                        return Ok(None);
                    }
                    n -= 1;
                    Ok(Some(vec![Value::Int(n + 1)]))
                })))
            },
        ),
    )
    .volatility(Volatility::Immutable)
    .rows(10); // the planner's row estimate (PostgreSQL's ROWS)

    // words(s) RETURNS TABLE(pos i64, word text): one row per space-separated word.
    let words = HostFunction::table_returning(
        "words",
        vec!["text"],
        vec![
            HostColumn::new("pos", "i64"),
            HostColumn::new("word", "text"),
        ],
        Box::new(
            |_ctx, args: &[Value]| -> jed::Result<Option<Box<dyn HostRows>>> {
                let Value::Text(s) = &args[0] else {
                    return Ok(None);
                };
                let fields: Vec<String> = s.split_whitespace().map(str::to_string).collect();
                let mut i = 0;
                Ok(Some(Box::new(move |_ctx: &mut HostContext<'_>| {
                    if i == fields.len() {
                        return Ok(None);
                    }
                    i += 1;
                    Ok(Some(vec![
                        Value::Int(i as i64),
                        Value::Text(fields[i - 1].clone()),
                    ]))
                })))
            },
        ),
    )
    .volatility(Volatility::Immutable);

    let env = Environment::builder()
        .register_function(countdown)?
        .register_function(words)?
        .build();
    let db = Database::open_with_options("tracker.jed", OpenOptions {
        environment: env,
        ..Default::default()
    })?;

    // A set function is a FROM item; its arguments may read earlier FROM items (implicitly LATERAL).
    for row in db.query(
        "SELECT i.id, w.pos, w.word FROM issues AS i, words(i.title) AS w WHERE i.id <= 2 ORDER BY i.id, w.pos",
        &[],
    )? {
        let row = row?;
        // 1 1 Document
        // 1 2 dashboard
        // 1 3 refresh
        // 2 1 Investigate
        // 2 2 Unicode, followed by 2 3 search
        println!(
            "{} {} {}",
            row[0].render(),
            row[1].render(),
            row[2].render()
        );
    }

    // LIMIT stops the stream: the kernel is asked for three rows of a billion.
    for row in db.query("SELECT * FROM countdown(1000000000) LIMIT 3", &[])? {
        // 1000000000
        // 999999999
        // 999999998
        println!("{}", row?[0].render());
    }
    Ok(())
}
