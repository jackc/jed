use jed::{
    Database, Environment, HostContext, HostFunction, MemoryOptions, ScalarType, Value, Volatility,
};

fn main() -> Result<(), Box<dyn std::error::Error>> {
    // A host registers its own SCALAR FUNCTIONS over the built-in types on an environment builder,
    // then hands the built Environment to create/open — it is frozen once built and shared by every
    // session of the handle. It is never written to the file (a reopening host brings its own).
    let env = Environment::builder()
        // discount(cents, pct) -> the price after a whole-percent discount. STRICT — a NULL argument
        // short-circuits to NULL before the kernel runs, so the closure never sees one — and reached by
        // an EXACT (i64, i64) signature (no implicit promotion; a built-in of the same signature would
        // win). `.cost(2)` is charged once per call and gated against a session's max_cost, so the
        // function stays inside the untrusted-query bound.
        .register_function(
            HostFunction::new(
                "discount",
                [ScalarType::Int64, ScalarType::Int64],
                ScalarType::Int64,
                |_ctx, args: &[Value]| -> jed::Result<Value> {
                    let (Value::Int(cents), Value::Int(pct)) = (&args[0], &args[1]) else {
                        unreachable!("strict + resolved (i64, i64) args")
                    };
                    Ok(Value::Int(cents - cents * pct / 100))
                },
            )
            .volatility(Volatility::Immutable) // same inputs ⇒ same output
            .cost(2)
            .traps(false) // never returns an error, so a filter on it may run early
            .preserves_equality(true) // equal inputs ⇒ equal outputs
            .component_id("com.example/discount") // a stable identity for index-backing
            .semantic_version(1), // bump when a formula change would invalidate stored index keys
        )?
        // with_tax(cents) -> cents plus 8% tax, as a BATCH kernel: it receives a whole column of rows per
        // call (args[0][i] is row i's argument) and appends one result per row to `out`. jed calls it
        // once per chunk where it already holds the rows, and one row at a time elsewhere — same rows,
        // cost, and errors either way.
        .register_function(
            HostFunction::batched(
                "with_tax",
                vec![ScalarType::Int64],
                ScalarType::Int64,
                Box::new(
                    |_ctx, args: &[Vec<Value>], out: &mut Vec<Value>| -> jed::Result<()> {
                        for v in &args[0] {
                            let Value::Int(cents) = v else {
                                unreachable!("strict + resolved i64 arg")
                            };
                            out.push(Value::Int(cents + cents * 8 / 100));
                        }
                        Ok(())
                    },
                ),
            )
            .volatility(Volatility::Immutable),
        )?
        // shout(text) -> the text upper-cased, metering its own work through the call context every
        // kernel receives first: one unit per 64 bytes against the statement's cost ceiling (54P01 past
        // it), and the result's size reserved against max_scalar_bytes (54P04) before it is built.
        .register_function(
            HostFunction::new(
                "shout",
                vec![ScalarType::Text],
                ScalarType::Text,
                |ctx: &mut HostContext<'_>, args: &[Value]| -> jed::Result<Value> {
                    let Value::Text(s) = &args[0] else {
                        unreachable!("strict + resolved text arg")
                    };
                    ctx.charge(s.len() as i64 / 64 + 1)?;
                    ctx.reserve_scalar(s.len() as i64)?;
                    Ok(Value::Text(s.to_uppercase()))
                },
            )
            .volatility(Volatility::Immutable),
        )?
        .build();

    let db = Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })?;
    db.execute_script(&std::fs::read_to_string("issue-tracker.sql")?)?;

    db.execute("CREATE TABLE issue_service (id i64 PRIMARY KEY REFERENCES issues(id), name text, price_cents i64)", &[])?;
    db.execute(
        "INSERT INTO issue_service VALUES (1, 'Review', 1250), (2, 'Audit', 400)",
        &[],
    )?;

    // Because discount is IMMUTABLE and carries a component identity, it can back a persisted index.
    // On reopen, if the environment supplies a different component/version, the index is skipped for
    // reads (a correct heap scan) and refused for writes — never a silently stale result.
    db.execute(
        "CREATE INDEX sale_price ON issue_service (discount(price_cents, 10))",
        &[],
    )?;
    // REINDEX keeps the selected discount overload if a closer match is added.
    db.execute("REINDEX INDEX sale_price", &[])?;

    // Filter at the indexed 10% discount, then quote a 15% promotion.
    let sql = "SELECT shout(name), discount(price_cents, 15) AS sale, with_tax(price_cents) AS total \
               FROM issue_service WHERE discount(price_cents, 10) <= 1200 ORDER BY id";
    for row in db.query(sql, &[])? {
        let row = row?; // a read can fail part-way; each row is a Result
        // REVIEW -> 1063 / 1350, AUDIT -> 340 / 432
        println!(
            "{} -> {} / {}",
            row[0].render(),
            row[1].render(),
            row[2].render()
        );
    }

    Ok(())
}
