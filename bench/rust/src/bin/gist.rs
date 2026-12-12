//! The shared driver supplies the SQL, checks the images and compares timings.
use jed::{Database, Locking, MemoryOptions, OpenOptions};
use std::time::Instant;

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let args: Vec<_> = std::env::args().collect();
    let path = &args[1];
    let rounds: usize = args[2].parse()?;
    let (probe, unrelated, edit, verify) = (&args[3], &args[4], &args[5], &args[6]);
    let (insert, delete) = (&args[7], &args[8]);
    let (ordered_insert, ordered_check) = (&args[9], &args[10]);
    let second = format!("{path}.mutations");
    let third = format!("{path}.ordered");
    let mut options = MemoryOptions::default();
    if args[11] == "layouts" {
        options.environment = jed::hostext::layouts::register(jed::Environment::builder())?.build();
    }
    let environment = options.environment.clone();
    let seed = Database::create_memory(options)?;
    for sql in &args[12..] {
        seed.execute(sql, &[])?;
    }
    let image = seed.serialize("main")?;
    seed.close()?;
    let open = |path: &str| {
        Database::open_with_options(
            path,
            OpenOptions {
                environment: environment.clone(),
                locking: Locking::None,
                skip_fsync: true,
                ..Default::default()
            },
        )
    };
    for _ in 0..rounds {
        std::fs::write(path, &image)?;
        let start = Instant::now();
        let db = open(path)?;
        let opened = start.elapsed();
        let mut result = Vec::new();
        for row in db.query(probe, &[])? {
            result.push(row?[0].render());
        }
        let elapsed = start.elapsed();
        let start = Instant::now();
        db.execute(unrelated, &[])?;
        let write = start.elapsed();
        db.close()?;
        let start = Instant::now();
        let db = open(path)?;
        let reopen = start.elapsed();
        let start = Instant::now();
        db.execute(edit, &[])?;
        let update = start.elapsed();
        db.close()?;
        let db = open(path)?;
        for row in db.query(verify, &[])? {
            result.push(row?[0].render());
        }
        db.close()?;
        std::fs::write(&second, &image)?;
        let commit = |target: &str, sql: &str| -> jed::Result<u128> {
            let db = open(target)?;
            let start = Instant::now();
            db.execute(sql, &[])?;
            let duration = start.elapsed().as_nanos();
            db.close()?;
            Ok(duration)
        };
        let added = commit(&second, insert)?;
        let deleted = commit(&second, delete)?;
        let db = open(&second)?;
        for row in db.query(probe, &[])? {
            result.push(row?[0].render());
        }
        db.close()?;
        std::fs::write(&third, &image)?;
        let ordered = commit(&third, ordered_insert)?;
        let db = open(&third)?;
        for row in db.query(ordered_check, &[])? {
            result.push(row?[0].render());
        }
        db.close()?;
        println!(
            "{} {} {} {} {} {} {} {} {}",
            opened.as_nanos(),
            elapsed.as_nanos(),
            write.as_nanos(),
            reopen.as_nanos(),
            update.as_nanos(),
            added,
            deleted,
            ordered,
            result.join(",")
        );
    }
    Ok(())
}
