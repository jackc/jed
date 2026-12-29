use jed::{Database, Locking, OpenOptions, SessionOptions, tooling};
use std::fmt::Write;
use std::sync::atomic::Ordering;
use std::time::Instant;

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let args: Vec<_> = std::env::args().collect();
    let db = Database::open_with_options(
        &args[1],
        OpenOptions {
            cache_bytes: jed::Limit::At(64 << 20),
            locking: Locking::None,
            ..Default::default()
        },
    )?;
    let mut session = db.session(SessionOptions::default())?;
    session.set_max_cost(jed::Limit::At(args[3].parse()?))?;
    session.set_max_query_memory_bytes(jed::Limit::At(args[4].parse()?))?;
    for line in std::fs::read_to_string(&args[2])?.lines() {
        let fields: Vec<_> = line.split('\t').collect();
        let name = fields[0];
        session.set_work_mem(jed::Limit::At(fields[1].parse()?))?;
        let warm: usize = fields[2].parse()?;
        let iterations: usize = fields[3].parse()?;
        let stmt = session.prepare(fields[4])?;
        let mut answer = String::new();
        let mut samples = Vec::new();
        let mut stats = None;
        for i in 0..=warm + iterations {
            let validate = i == warm + iterations;
            tooling::reset_query_memory_peak();
            let mut count = 0;
            let start = Instant::now();
            let mut rows = session.query(&stmt, &[])?;
            for row in rows.by_ref() {
                let row = row?;
                count += 1;
                if validate {
                    for value in row {
                        let s = value.render();
                        write!(answer, "{}:{s}", s.len())?;
                    }
                    answer.push('|');
                }
            }
            let elapsed = start.elapsed().as_nanos();
            if i >= warm && !validate {
                samples.push(elapsed.to_string());
            }
            let current = (count, rows.cost(), tooling::query_memory_peak());
            assert_eq!(*stats.get_or_insert(current), current, "{name}");
        }
        let (count, cost, peak) = stats.unwrap();
        assert_eq!(tooling::QUERY_MEMORY_UNDERFLOWS.load(Ordering::Relaxed), 0);
        println!(
            "{name}\t{count}\t{cost}\t{peak}\t{}\t{answer}",
            samples.join(",")
        );
    }
    Ok(())
}
