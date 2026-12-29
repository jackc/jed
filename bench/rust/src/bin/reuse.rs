//! Compare direct queries with a session-local exact-SQL prepared statement cache.
use jed::{CreateOptions, Database, PreparedStatement, SessionOptions, Value};
use jed_bench::BoxResult;
use std::collections::VecDeque;
use std::time::Instant;

fn main() -> BoxResult<()> {
    let args: Vec<_> = std::env::args().collect();
    let [_, path, trace, mode, entries, bytes] = args.as_slice() else {
        return Err("expected database, trace, mode, entry limit and SQL byte limit".into());
    };
    let capacity: usize = entries.parse()?;
    let budget: usize = bytes.parse()?;
    if !matches!(mode.as_str(), "direct" | "auto") || capacity == 0 || budget == 0 {
        return Err("invalid mode or cache limits".into());
    }
    let text = std::fs::read_to_string(trace)?;
    let mut steps = Vec::new();
    for line in text.lines() {
        let mut fields = line.split('\t');
        let op = fields.next().unwrap();
        let arg = fields.next().ok_or("missing argument")?.parse::<i64>()?;
        let sql = fields.next().ok_or("missing SQL")?;
        if fields.next().is_some() || sql.is_empty() {
            return Err("invalid SQL field".into());
        }
        steps.push((op, arg, sql));
    }

    let db = Database::create(path, CreateOptions::default())?;
    let mut session = db
        .session(SessionOptions {
            max_cost: jed::Limit::At(std::env::var("MAX_COST")?.parse()?),
            lifetime_max_cost: jed::Limit::At(std::env::var("LIFETIME_MAX_COST")?.parse()?),
            max_query_memory_bytes: jed::Limit::At(
                std::env::var("MAX_QUERY_MEMORY_BYTES")?.parse()?,
            ),
            ..Default::default()
        })
        .unwrap();
    let mut steps = steps.into_iter().peekable();
    while let Some(("setup", _, sql)) = steps.next_if(|s| s.0 == "setup") {
        session.execute(sql, &[])?;
    }
    let mut cache: VecDeque<(&str, Box<PreparedStatement>)> = VecDeque::new();
    let (mut retained, mut hits, mut peak_entries, mut peak_bytes) = (0, 0, 0, 0);
    let mut answers = Vec::with_capacity(steps.len());
    let start = Instant::now();
    for (op, arg, sql) in steps {
        if op == "exec" {
            session.execute(sql, &[])?;
            continue;
        }
        if op != "query" {
            return Err("unexpected trace operation".into());
        }
        let params = [Value::Int(arg)];
        let mut rows = if mode == "direct" {
            session.query(sql, &params)?
        } else if sql.len() > budget {
            session.query(&session.prepare(sql)?, &params)?
        } else {
            // The least recently used entry is at the front.
            let statement = if let Some(i) = cache.iter().position(|(key, _)| *key == sql) {
                hits += 1;
                cache.remove(i).unwrap().1
            } else {
                let statement = Box::new(session.prepare(sql)?);
                while cache.len() >= capacity || retained > budget - sql.len() {
                    retained -= cache.pop_front().unwrap().0.len();
                }
                retained += sql.len();
                statement
            };
            cache.push_back((sql, statement));
            peak_entries = peak_entries.max(cache.len());
            peak_bytes = peak_bytes.max(retained);
            session.query(cache.back().unwrap().1.as_ref(), &params)?
        };
        let row = rows.next().ok_or("missing query result")??;
        let [Value::Int(value)] = &row[..] else {
            return Err("expected one integer".into());
        };
        if rows.next().transpose()?.is_some() {
            return Err("expected one result row".into());
        }
        answers.push((*value, rows.cost()));
    }
    let elapsed = start.elapsed().as_nanos();
    println!("run\t{elapsed}\t{hits}\t{peak_entries}\t{peak_bytes}");
    for (value, cost) in answers {
        println!("{value}\t{cost}");
    }
    Ok(())
}
