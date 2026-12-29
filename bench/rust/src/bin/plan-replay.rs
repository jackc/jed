//! One diagnostic variant for mise run bench:plans. All fixtures return integers.
use jed::{CreateOptions, Database, PreparedStatement, Session, SessionOptions, Value};
use jed_bench::{BoxResult, Checksum};
use std::time::{Duration, Instant};

fn run(s: &mut Session, stmt: &PreparedStatement, capture: bool) -> BoxResult<(i64, i64)> {
    let mut rows = s.query(stmt, &[])?;
    let mut sum = Checksum::new();
    let mut n = 0;
    for row in rows.by_ref() {
        let row = row?;
        n += 1;
        if capture {
            for v in row {
                let Value::Int(v) = v else {
                    return Err("expected integer results".into());
                };
                sum.int(v);
            }
            sum.end_row();
        }
    }
    if capture {
        let st = rows.stats();
        assert!(st.complete && st.actual_rows == n && st.actual_cost == rows.cost());
        println!(
            "answer\t{n}\t{}\t{}\t{}",
            sum.hex(),
            st.actual_cost,
            st.plan_choices.join("\t")
        );
        for p in st.plan {
            println!(
                "node\t{}\t{}\t{}\t{}\t{}\t{}\t{}\t{}\t{}\t{}\t{}\t{}",
                p.depth,
                p.estimated_rows,
                p.estimated_cost,
                p.actual_cost,
                p.node,
                p.detail,
                p.actual_rows.map_or(-1, |n| n as i64),
                p.input_rows.map_or(-1, |n| n as i64),
                p.rows_removed.map_or(-1, |n| n as i64),
                p.loops.map_or(-1, |n| n as i64),
                p.hash_build_rows.map_or(-1, |n| n as i64),
                p.hash_probe_rows.map_or(-1, |n| n as i64)
            );
        }
    }
    Ok((n, rows.cost()))
}

fn main() -> BoxResult<()> {
    let args: Vec<_> = std::env::args().collect();
    let target = Duration::from_millis(args[2].parse()?);
    let sql = &args[3];
    let (setup, request) = args[5..].split_at(args[4].parse()?);
    let db = if setup.is_empty() {
        Database::open(&args[1])?
    } else {
        Database::create(&args[1], CreateOptions::default())?
    };
    let max_cost = std::env::var("MAX_COST")?.parse()?;
    let lifetime_max_cost = std::env::var("LIFETIME_MAX_COST")?.parse()?;
    let max_query_memory_bytes = std::env::var("MAX_QUERY_MEMORY_BYTES")?.parse()?;
    let session = |capture_plan| {
        db.session(SessionOptions {
            capture_plan,
            max_cost: jed::Limit::At(max_cost),
            lifetime_max_cost: jed::Limit::At(lifetime_max_cost),
            max_query_memory_bytes: jed::Limit::At(max_query_memory_bytes),
            ..Default::default()
        })
        .unwrap()
    };
    let prepare = |s: &Session| {
        if request.is_empty() {
            s.prepare(sql)
        } else {
            s.prepare_with_plan(sql, request)
        }
    };
    let mut s = session(true);
    for q in setup {
        s.execute(q, &[])?;
    }
    let stmt = prepare(&s)?;
    let answer = run(&mut s, &stmt, true)?;
    drop(s);
    if target.is_zero() {
        return Ok(());
    }

    for phase in 0..8 {
        let fresh = matches!(phase % 4, 0 | 3);
        let mut s = session(false);
        let reuse = prepare(&s)?;
        assert_eq!(run(&mut s, &reuse, false)?, answer);
        let mut parse = Duration::ZERO;
        let mut count = 0;
        let start = Instant::now();
        while count == 0
            || start.elapsed() < target && (count + 2) * answer.1 < lifetime_max_cost as i64
        {
            let next;
            let stmt = if fresh {
                let t = Instant::now();
                next = prepare(&s)?;
                parse += t.elapsed();
                &next
            } else {
                &reuse
            };
            assert_eq!(run(&mut s, stmt, false)?, answer);
            count += 1;
        }
        let elapsed = start.elapsed();
        if phase >= 2 {
            println!(
                "time\t{fresh}\t{count}\t{}\t{}",
                elapsed.as_nanos(),
                parse.as_nanos()
            );
        }
    }
    Ok(())
}
