//! Host aggregates naming engine aggregate kernels (spec/design/builtin-registration.md §8 item
//! 12 (a), §7 step 6c item 3; extensibility.md §4.2.5): what the corpus
//! (types/host_engine_aggregates_jed.test) cannot express — that a call computes exactly what the
//! built-in aggregate the kernel implements does (grouped, as a window aggregate, over a host type
//! of the kernel's class), with the built-in's errors, and every registration error. Mirrors
//! impl/go/engine_aggregate_test.go.

use jed::value::Value;
use jed::{
    EngineError, Environment, EnvironmentBuilder, HostAggregate, HostCast, HostFunction,
    HostIntClass, HostType, MemoryOptions, Outcome, Session, SessionOptions, SqlState, Volatility,
};

/// A builder with two int64-class host types (money, cents) and one int16-class host type (small),
/// each written `$n`.
fn kernel_types_builder() -> EnvironmentBuilder {
    let ty = |name: &str, class| {
        HostType::new_int(
            name,
            format!("test/{name}"),
            class,
            |s: &str| {
                s.trim_start_matches('$').parse::<i64>().map_err(|_| {
                    EngineError::new(SqlState::InvalidTextRepresentation, "bad amount")
                })
            },
            |v: i64| format!("${v}"),
        )
    };
    Environment::builder()
        .register_type(ty("money", HostIntClass::Int64))
        .unwrap()
        .register_type(ty("cents", HostIntClass::Int64))
        .unwrap()
        .register_type(ty("small", HostIntClass::Int16))
        .unwrap()
}

fn session(environment: Environment, stmts: &[&str]) -> Session {
    let mut db = jed::Database::create_memory(MemoryOptions {
        environment,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    for s in stmts {
        db.query_outcome(s, &[])
            .unwrap_or_else(|e| panic!("setup {s:?}: {}", e.message()));
    }
    db
}

/// A query's rows, each value rendered.
fn rows_of(db: &mut Session, sql: &str) -> Vec<Vec<String>> {
    match db
        .query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()))
    {
        Outcome::Query { rows, .. } => rows
            .iter()
            .map(|r| r.iter().map(Value::render).collect())
            .collect(),
        Outcome::Statement { .. } => panic!("expected a query result for {sql:?}"),
    }
}

/// A statement's SQLSTATE, "" when it succeeds.
fn code_of(db: &mut Session, sql: &str) -> String {
    match db.query_outcome(sql, &[]) {
        Ok(_) => String::new(),
        Err(e) => e.state().code().to_string(),
    }
}

// An aggregate naming an engine aggregate kernel computes exactly what the built-in aggregate the
// kernel implements does: grouped, as a window aggregate, with DISTINCT, FILTER and ORDER BY, over
// a host type of the kernel's class, with the built-in's errors.
#[test]
fn engine_kernel_aggregate() {
    let mut b = kernel_types_builder();
    for a in [
        HostAggregate::engine_kernel("total", vec!["i32"], "i64", "int32_sum"),
        HostAggregate::engine_kernel("total", vec!["money"], "decimal", "int64_sum"),
        HostAggregate::engine_kernel("spread", vec!["money"], "decimal", "integer_var_pop"),
        HostAggregate::engine_kernel("tally", Vec::<&str>::new(), "i64", "star_count"),
        HostAggregate::engine_kernel("tally", vec!["any"], "i64", "any_count"),
        HostAggregate::engine_kernel("least_of", vec!["anyelement"], "anyelement", "any_min"),
        HostAggregate::engine_kernel("gather", vec!["anyelement"], "anyarray", "any_array_agg"),
        HostAggregate::engine_kernel("glue", vec!["text", "text"], "text", "text_string_agg"),
        HostAggregate::engine_kernel("as_json", vec!["anyelement"], "jsonb", "any_jsonb_agg")
            .strict(false),
        HostAggregate::engine_kernel("bits", vec!["small"], "i16", "int16_bit_or"),
    ] {
        b = b
            .register_aggregate(a)
            .unwrap_or_else(|e| panic!("register: {}", e.message()));
    }
    let mut db = session(
        b.build(),
        &[
            "CREATE TABLE t (g i32, x i32, m money, mi i64, s text, sm small, si i16)",
            "INSERT INTO t VALUES (1, 10, '$5', 5, 'a', '$5', 5), (1, 2147483647, '$7', 7, 'b', '$3', 3), \
             (2, NULL, NULL, NULL, NULL, NULL, NULL), (2, -3, '$-2', -2, 'c', '$8', 8)",
        ],
    );
    let mut same = |mine: &str, builtin: &str| {
        let got = rows_of(&mut db, mine);
        let want = rows_of(&mut db, builtin);
        assert_eq!(got, want, "{mine}\n(built-in: {builtin})");
    };
    same(
        "SELECT g, total(x), tally(*), tally(x), least_of(s), gather(x ORDER BY x), \
         glue(s, ',' ORDER BY s), as_json(s ORDER BY s) FROM t GROUP BY g ORDER BY g",
        "SELECT g, sum(x), count(*), count(x), min(s), array_agg(x ORDER BY x), \
         string_agg(s, ',' ORDER BY s), jsonb_agg(s ORDER BY s) FROM t GROUP BY g ORDER BY g",
    );
    same(
        "SELECT total(m), spread(m), bits(sm) FROM t",
        "SELECT sum(mi), var_pop(mi), bit_or(si) FROM t",
    );
    // A one-row group: the first input is the whole result, and it is the carrier's value.
    same(
        "SELECT g, bits(sm), bits(sm) + 1::i16 FROM t WHERE x = 10 OR x IS NULL GROUP BY g ORDER BY g",
        "SELECT g, bit_or(si), bit_or(si) + 1::i16 FROM t WHERE x = 10 OR x IS NULL GROUP BY g ORDER BY g",
    );
    same(
        "SELECT g, x, total(x) OVER (ORDER BY x), tally(*) OVER (), least_of(x) OVER (PARTITION BY g) \
         FROM t ORDER BY g, x",
        "SELECT g, x, sum(x) OVER (ORDER BY x), count(*) OVER (), min(x) OVER (PARTITION BY g) \
         FROM t ORDER BY g, x",
    );
    same(
        "SELECT gather(DISTINCT g ORDER BY g), total(x) FILTER (WHERE g = 1) FROM t",
        "SELECT array_agg(DISTINCT g ORDER BY g), sum(x) FILTER (WHERE g = 1) FROM t",
    );
    // The kernel decides a polymorphic result: an array argument stacks one dimension deeper.
    same(
        "SELECT gather(ARRAY[x, g] ORDER BY x) FROM t",
        "SELECT array_agg(ARRAY[x, g] ORDER BY x) FROM t",
    );
    // Over a host type: the result is the kernel's over the class carrier, and kmin keeps the type.
    same(
        "SELECT least_of(m), gather(m ORDER BY m) FROM t",
        "SELECT min(m), array_agg(m ORDER BY m) FROM t",
    );
    // min's missing order is the built-in's.
    let mine = code_of(
        &mut db,
        "SELECT least_of(j) FROM (SELECT '{}'::json AS j) s",
    );
    let builtin = code_of(&mut db, "SELECT min(j) FROM (SELECT '{}'::json AS j) s");
    assert_eq!((mine.as_str(), builtin.as_str()), ("42883", "42883"));
    for (mine, builtin) in [
        (
            "SELECT gather(DISTINCT j) FROM (SELECT '{}'::json AS j) s",
            "SELECT array_agg(DISTINCT j) FROM (SELECT '{}'::json AS j) s",
        ),
        (
            "SELECT gather(DISTINCT j) OVER () FROM (SELECT '{}'::json AS j) s",
            "SELECT array_agg(DISTINCT j) OVER () FROM (SELECT '{}'::json AS j) s",
        ),
        (
            "SELECT as_json(DISTINCT j) FROM (SELECT '{}'::json AS j) s",
            "SELECT jsonb_agg(DISTINCT j) FROM (SELECT '{}'::json AS j) s",
        ),
        (
            "SELECT least_of(x ORDER BY x) OVER () FROM t",
            "SELECT min(x ORDER BY x) OVER () FROM t",
        ),
        (
            "SELECT tally(*) FILTER (WHERE x) FROM t",
            "SELECT count(*) FILTER (WHERE x) FROM t",
        ),
        (
            "SELECT total(x + 2147483647) FROM t",
            "SELECT sum(x + 2147483647) FROM t",
        ),
    ] {
        let got = code_of(&mut db, mine);
        let want = code_of(&mut db, builtin);
        assert_eq!(got, want, "{mine} (built-in {builtin})");
    }
}

// Registration errors of an aggregate naming an engine kernel.
#[test]
fn engine_kernel_aggregate_registration() {
    let a = |name: &str, args: Vec<&str>, result: &str, kernel: &str| {
        HostAggregate::engine_kernel(name, args, result, kernel)
    };
    for (agg, code, msg) in [
        (
            a("a", vec!["i32"], "i64", "int32_summ"),
            "42883",
            "engine kernel \"int32_summ\" does not exist",
        ),
        (
            a("a", vec!["anyelement"], "anyelement", "any_mode"),
            "0A000",
            "engine kernel any_mode is not offered to a registration",
        ),
        (
            a("a", vec!["i64", "i64"], "i64", "int64_add"),
            "22023",
            "is not an aggregate kernel",
        ),
        (
            a("a", vec!["i32", "i32"], "i64", "int32_sum"),
            "22023",
            "takes 1 arguments, not 2",
        ),
        (
            a("a", vec!["text"], "i64", "int32_sum"),
            "22023",
            "does not accept text as argument 1",
        ),
        (
            a("a", vec!["i32"], "decimal", "int32_sum"),
            "22023",
            "does not return decimal",
        ),
        (
            a("a", vec!["i32"], "i64", "any_min"),
            "22023",
            "does not accept i32 as argument 1",
        ),
        (
            a("a", vec!["small"], "small", "int16_bit_and"),
            "0A000",
            "cannot return host type small",
        ),
        (
            a("a", vec!["i32"], "i64", "int32_sum").cost(2),
            "22023",
            "charges its own cost",
        ),
        (
            a("a", vec!["i32"], "i64", "int32_sum").strict(true),
            "22023",
            "has strict = false",
        ),
        (
            a("a", vec!["i32"], "i64", "int32_sum").volatility(Volatility::Stable),
            "22023",
            "has volatility = immutable",
        ),
        (
            a("a", vec!["i32"], "i64", "int32_sum").initial(Value::Int(0)),
            "22023",
            "declares no step",
        ),
        (
            a("a", vec!["i32"], "i64", "int32_sum").component_id(""),
            "22023",
            "component identity",
        ),
        (
            a("abs", vec!["i32"], "i64", "int32_sum"),
            "42723",
            "a built-in function has this name",
        ),
        (
            a("a", vec!["no_type"], "i64", "int32_sum"),
            "42704",
            "unknown argument type",
        ),
    ] {
        let e = match kernel_types_builder().register_aggregate(agg) {
            Ok(_) => panic!("registered, want {code} ({msg})"),
            Err(e) => e,
        };
        assert_eq!(e.state().code(), code, "{}", e.message());
        assert!(
            e.message().contains(msg),
            "message {:?} lacks {msg:?}",
            e.message()
        );
    }
    // A restated fact is accepted.
    kernel_types_builder()
        .register_aggregate(
            a("a", vec!["i32"], "i64", "int32_sum")
                .strict(false)
                .volatility(Volatility::Immutable),
        )
        .unwrap_or_else(|e| panic!("restated facts: {}", e.message()));
    // A function, a cast or a function definition naming an aggregate kernel.
    let e = match kernel_types_builder().register_function(HostFunction::engine_kernel(
        "f",
        vec!["i32"],
        "i64",
        "int32_sum",
    )) {
        Ok(_) => panic!("registered a function naming an aggregate kernel"),
        Err(e) => e,
    };
    assert_eq!(e.state().code(), "22023", "{}", e.message());
    let e = match kernel_types_builder().register_cast(HostCast::engine_kernel(
        "money",
        "decimal",
        "int64_sum",
        jed::CastContext::Explicit,
    )) {
        Ok(_) => panic!("registered a cast naming an aggregate kernel"),
        Err(e) => e,
    };
    assert_eq!(e.state().code(), "22023", "{}", e.message());
    let mut s = session(Environment::default(), &[]);
    assert_eq!(
        code_of(
            &mut s,
            "CREATE FUNCTION f(i32) RETURNS i64 LANGUAGE internal AS 'int32_sum'"
        ),
        "42883"
    );
}

// CREATE AGGREGATE … (KERNEL = 'k') checks what HostAggregate::engine_kernel's registration
// checks, with its codes and its messages, the aggregate named "aggregate a" where the
// registration's is "host aggregate a" (the corpus, ddl/create_aggregate_kernel_jed.test, matches
// codes only); the definition computes what the registration does. Mirrors impl/go's
// TestCreateKernelAggregateMatchesRegistration.
#[test]
fn create_kernel_aggregate_matches_registration() {
    let mut db = session(kernel_types_builder().build(), &[]);
    let no_args: Vec<&str> = Vec::new();
    for (sql, args, result, kernel, code) in [
        (
            "CREATE AGGREGATE a(i32) (KERNEL = 'int32_summ')",
            vec!["i32"],
            "i64",
            "int32_summ",
            "42883",
        ),
        (
            "CREATE AGGREGATE a(anyelement) (KERNEL = 'any_mode')",
            vec!["anyelement"],
            "anyelement",
            "any_mode",
            "0A000",
        ),
        (
            "CREATE AGGREGATE a(i64, i64) (KERNEL = 'int64_add')",
            vec!["i64", "i64"],
            "i64",
            "int64_add",
            "22023",
        ),
        (
            "CREATE AGGREGATE a(i32, i32) (KERNEL = 'int32_sum')",
            vec!["i32", "i32"],
            "i64",
            "int32_sum",
            "22023",
        ),
        (
            "CREATE AGGREGATE a(text) (KERNEL = 'int32_sum')",
            vec!["text"],
            "i64",
            "int32_sum",
            "22023",
        ),
        (
            "CREATE AGGREGATE a(i32) (KERNEL = 'any_min')",
            vec!["i32"],
            "i64",
            "any_min",
            "22023",
        ),
        (
            "CREATE AGGREGATE a(*) (KERNEL = 'any_count')",
            no_args.clone(),
            "i64",
            "any_count",
            "22023",
        ),
    ] {
        let api = match kernel_types_builder()
            .register_aggregate(HostAggregate::engine_kernel("a", args, result, kernel))
        {
            Ok(_) => panic!("registered, want {code}"),
            Err(e) => e,
        };
        let def = match db.query_outcome(sql, &[]) {
            Ok(_) => panic!("{sql}: created, want {code}"),
            Err(e) => e,
        };
        assert_eq!(api.state().code(), code, "{}", api.message());
        assert_eq!(def.state().code(), code, "{}", def.message());
        assert_eq!(
            def.message(),
            api.message().replacen("host aggregate a", "aggregate a", 1),
            "{sql}"
        );
    }
    let env = kernel_types_builder()
        .register_aggregate(HostAggregate::engine_kernel(
            "api_total",
            vec!["money"],
            "decimal",
            "int64_sum",
        ))
        .unwrap()
        .build();
    let mut db = session(
        env,
        &[
            "CREATE AGGREGATE sql_total(money) (KERNEL = 'int64_sum')",
            "CREATE TABLE t (m money)",
            "INSERT INTO t VALUES ('$5'), ('$9223372036854775807'), (NULL)",
        ],
    );
    assert_eq!(
        rows_of(&mut db, "SELECT sql_total(m) FROM t"),
        rows_of(&mut db, "SELECT api_total(m) FROM t")
    );
}

// A host aggregate's argument may be a family slot (extensibility.md §4.2.5): it takes every member
// at no cost and any type that converts into the family implicitly; an engine kernel's contract
// slot must admit every member. A callback aggregate may take a family or an "any" slot.
#[test]
fn host_aggregate_family_slot() {
    let count = |name: &str, arg: &str| {
        HostAggregate::new(
            name,
            vec![arg],
            "i64",
            "i64",
            Box::new(
                |_ctx: &mut jed::HostContext<'_>, state: &Value, _: &[Value]| match state {
                    Value::Int(n) => Ok(Value::Int(n + 1)),
                    _ => Ok(Value::Int(1)),
                },
            ),
        )
        .initial(Value::Int(0))
    };
    let mut b = kernel_types_builder();
    for a in [
        HostAggregate::engine_kernel("mean", vec!["family:integer"], "decimal", "integer_avg"),
        count("countish", "family:float"),
        count("countany", "any"),
    ] {
        b = b
            .register_aggregate(a)
            .unwrap_or_else(|e| panic!("register: {}", e.message()));
    }
    let bad = kernel_types_builder().register_aggregate(HostAggregate::engine_kernel(
        "bad",
        vec!["family:float"],
        "decimal",
        "integer_avg",
    ));
    match bad {
        Ok(_) => panic!("mean over family:float registered, want 22023"),
        Err(e) => assert_eq!(e.state().code(), "22023", "{}", e.message()),
    }
    let mut db = session(
        b.build(),
        &[
            "CREATE TABLE t (a i16, b i32, c i64, f f32, d f64)",
            "INSERT INTO t VALUES (1, 10, 100, 1.5, 2.5), (2, 20, 200, NULL, 3.5), (NULL, NULL, NULL, 2.5, NULL)",
        ],
    );
    assert_eq!(
        rows_of(
            &mut db,
            "SELECT mean(a), mean(b), mean(c), countish(f), countish(d), countany(a), countany(f) FROM t"
        ),
        rows_of(
            &mut db,
            "SELECT avg(a), avg(b), avg(c), count(f), count(d), count(a), count(f) FROM t"
        )
    );
    assert_eq!(code_of(&mut db, "SELECT mean(f) FROM t"), "42883");
}
