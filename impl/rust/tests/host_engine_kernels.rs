//! Host functions naming engine kernels (spec/design/builtin-registration.md §3.2 item 5, D2, D3;
//! extensibility.md §4.2.5): what the corpus (types/host_engine_kernels_jed.test) cannot express —
//! the registration's rejections, the public enumeration, the facts a registration takes from the
//! catalog, and that the binding is the built-in's node. The binders-match-catalog check is
//! executor/engine_kernel.rs's own unit test. Mirrors impl/go/engine_kernel_test.go.

use jed::value::Value;
use jed::{
    CastContext, EngineError, Environment, EnvironmentBuilder, HostCast, HostFunction,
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

fn register(b: EnvironmentBuilder, fs: Vec<HostFunction>) -> EnvironmentBuilder {
    fs.into_iter().fold(b, |b, f| {
        let name = f.name.clone();
        b.register_function(f)
            .unwrap_or_else(|e| panic!("register {name}: {}", e.message()))
    })
}

fn register_err(f: HostFunction) -> EngineError {
    match kernel_types_builder().register_function(f) {
        Ok(_) => panic!("registered, want an error"),
        Err(e) => e,
    }
}

fn db_ext(environment: Environment, stmts: &[&str]) -> Session {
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

fn rows_of(db: &mut Session, sql: &str) -> Vec<Vec<Value>> {
    match db
        .query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()))
    {
        Outcome::Query { rows, .. } => rows,
        Outcome::Statement { .. } => panic!("expected a query result for {sql:?}"),
    }
}

/// The one value of a one-row, one-column query, rendered.
fn one_val(db: &mut Session, sql: &str) -> String {
    let rows = rows_of(db, sql);
    assert_eq!(rows.len(), 1, "{sql}");
    rows[0][0].render()
}

/// An EXPLAIN's rows, one cell per line.
fn explain_text(db: &mut Session, sql: &str) -> String {
    rows_of(db, sql)
        .iter()
        .flat_map(|r| r.iter().map(Value::render))
        .collect::<Vec<_>>()
        .join("\n")
}

fn err_of(db: &mut Session, sql: &str) -> EngineError {
    match db.query_outcome(sql, &[]) {
        Ok(_) => panic!("{sql:?}: expected an error, got success"),
        Err(e) => e,
    }
}

// engine_kernels lists the generated catalog's offered kernels (host = true), row for row, as a
// fresh copy.
#[test]
fn engine_kernels_enumeration() {
    let rows: Vec<_> = crate::kernels_gen::ENGINE_KERNEL_ROWS
        .iter()
        .filter(|k| k.host)
        .collect();
    let mut list = jed::engine_kernels();
    assert_eq!(list.len(), rows.len());
    for (info, k) in list.iter().zip(rows) {
        assert_eq!(info.name, k.name);
        assert_eq!(info.args.len(), k.args.len(), "{}", k.name);
        assert_eq!(
            info.volatility,
            crate::engine_kernel::kernel_volatility(k),
            "{}",
            k.name
        );
        assert_eq!(
            (
                info.strict,
                info.traps,
                info.preserves_equality,
                info.keeps_inputs
            ),
            (k.strict, k.traps, k.preserves_equality, k.keeps_inputs),
            "{}",
            k.name
        );
        assert_eq!(
            (info.cost, info.result_byte_cost),
            (k.cost, k.result_byte_cost)
        );
        assert_eq!(info.errors, k.errors, "{}", k.name);
        assert_eq!(info.aggregate, k.aggregate, "{}", k.name);
        let slots = info.args.iter().chain(std::iter::once(&info.result));
        let want = k.args.iter().chain(std::iter::once(&k.result));
        for (j, (s, w)) in slots.zip(want).enumerate() {
            assert_eq!(s.types, w.builtins, "{} slot {j}", k.name);
            let classes: Vec<&str> = w
                .classes
                .iter()
                .map(|c| crate::layout::class_info(*c).name)
                .collect();
            assert_eq!(s.classes, classes, "{} slot {j}", k.name);
            assert_eq!(s.polymorphic, w.polymorphic, "{} slot {j}", k.name);
        }
    }
    let by_name = |n: &str| list.iter().find(|i| i.name == n).unwrap().clone();
    let add = by_name("int64_add");
    assert_eq!(add.args[0].classes, ["int16", "int32", "int64"]);
    assert_eq!(add.args[0].types, ["i16", "i32", "i64"]);
    assert!(add.traps && !add.preserves_equality && add.strict);
    assert_eq!(add.volatility, Volatility::Immutable);
    assert_eq!(add.errors, ["22003"]);
    assert_eq!(add.cost, crate::costs::COSTS.operator_eval);
    let min = by_name("any_min");
    assert!(min.aggregate && !min.strict);
    assert_eq!(
        (
            min.args[0].polymorphic.as_str(),
            min.result.polymorphic.as_str()
        ),
        ("anyelement", "anyelement")
    );
    let upper = by_name("text_upper");
    assert!(upper.args[0].classes.is_empty());
    assert_eq!(upper.args[0].types, ["text"]);
    assert!(!upper.traps && upper.preserves_equality);
    assert_eq!(
        by_name("text_concat").result_byte_cost,
        crate::costs::COSTS.scalar_byte
    );
    // The list is a copy.
    list[0].args[0].types[0] = "mutated".to_string();
    list[0].errors[0] = "mutated".to_string();
    let again = jed::engine_kernels();
    assert_ne!(again[0].args[0].types[0], "mutated");
    assert_ne!(again[0].errors[0], "mutated");
}

// A catalog row's kernel that kernels.toml does not offer (host = false, builtin-registration.md §7
// step 6c items 1 and 3: text_substring_regex needs a pattern compiled at resolve) is 0A000 wherever
// a registration could name it — a host function, a cast, a CREATE FUNCTION definition — and
// engine_kernels does not list it; an unknown name stays 42883.
#[test]
fn engine_kernel_not_offered() {
    let k = crate::engine_kernel::engine_kernel_named("text_substring_regex")
        .expect("text_substring_regex");
    assert!(!k.host, "text_substring_regex is offered");
    assert!(
        jed::engine_kernels()
            .iter()
            .all(|i| i.name != "text_substring_regex"),
        "engine_kernels lists an unoffered kernel"
    );
    let e = register_err(HostFunction::engine_kernel(
        "pick",
        vec!["text", "text"],
        "text",
        "text_substring_regex",
    ));
    assert_eq!(e.state().code(), "0A000", "{}", e.message());
    assert!(
        e.message()
            .contains("engine kernel text_substring_regex is not offered to a registration"),
        "message {:?}",
        e.message()
    );
    let e = match kernel_types_builder().register_cast(HostCast::engine_kernel(
        "money",
        "i64",
        "text_regex_match",
        CastContext::Explicit,
    )) {
        Ok(_) => panic!("registered, want an error"),
        Err(e) => e,
    };
    assert_eq!(e.state().code(), "0A000", "{}", e.message());
    let mut s = db_ext(Environment::default(), &[]);
    let e = err_of(
        &mut s,
        "CREATE FUNCTION pick(text, text) RETURNS text LANGUAGE internal AS 'text_substring_regex'",
    );
    assert_eq!(e.state().code(), "0A000", "{}", e.message());
    let e = err_of(
        &mut s,
        "CREATE FUNCTION root(decimal) RETURNS decimal LANGUAGE internal AS 'decimal_root'",
    );
    assert_eq!(e.state().code(), "42883", "{}", e.message());
}

// A registration's argument count, argument types and result type must meet the kernel's contract
// (22023 naming the kernel and the failing slot); an unknown kernel is 42883.
#[test]
fn engine_kernel_contract() {
    for (args, result, kernel, code, message) in [
        (
            vec!["text", "money"],
            "money",
            "int64_add",
            "22023",
            "engine kernel int64_add does not accept text as argument 1 (it takes a type of class int16 or a type of class int32 or a type of class int64)",
        ),
        (
            vec!["small", "money"],
            "i32",
            "int32_add",
            "22023",
            "engine kernel int32_add does not accept money as argument 2",
        ),
        (
            vec!["small", "i64"],
            "i32",
            "int32_add",
            "22023",
            "does not accept i64 as argument 2",
        ),
        (
            vec!["money", "money"],
            "i32",
            "int64_add",
            "22023",
            "engine kernel int64_add does not return i32 (it returns a type of class int64)",
        ),
        (
            vec!["money", "money"],
            "text",
            "int64_add",
            "22023",
            "does not return text",
        ),
        (
            vec!["money"],
            "money",
            "int64_add",
            "22023",
            "engine kernel int64_add takes 2 arguments, not 1",
        ),
        (
            vec!["money", "money"],
            "i32",
            "int32_add",
            "22023",
            "does not accept money as argument 1",
        ),
        (
            vec!["money", "money", "money"],
            "money",
            "int64_add",
            "22023",
            "takes 2 arguments, not 3",
        ),
        (
            vec!["money"],
            "text",
            "text_upper",
            "22023",
            "engine kernel text_upper does not accept money as argument 1 (it takes text)",
        ),
        (
            vec!["text"],
            "money",
            "text_upper",
            "22023",
            "engine kernel text_upper does not return money (it returns text)",
        ),
        (
            vec!["text"],
            "i64",
            "text_length",
            "22023",
            "does not return i64 (it returns i32)",
        ),
        (
            vec!["money", "money"],
            "money",
            "int64_plus",
            "42883",
            "engine kernel \"int64_plus\" does not exist",
        ),
        (
            vec!["money", "money"],
            "money",
            "",
            "42883",
            "engine kernel \"\" does not exist",
        ),
    ] {
        let e = register_err(HostFunction::engine_kernel(
            "f",
            args.clone(),
            result,
            kernel,
        ));
        assert_eq!(
            e.state().code(),
            code,
            "{args:?} -> {result}: {}",
            e.message()
        );
        assert!(
            e.message().contains(message),
            "{args:?} -> {result}: message {:?}, want it to contain {message:?}",
            e.message()
        );
    }
    // Each width's class contract: an int16 kernel takes an int16-class host type and i16, not
    // i64; the same kernel serves a built-in signature and a host one.
    let b = register(
        kernel_types_builder(),
        vec![
            HostFunction::engine_kernel("s_add", vec!["small", "small"], "small", "int16_add"),
            HostFunction::engine_kernel("s_add", vec!["i16", "i16"], "i16", "int16_add"),
            HostFunction::engine_kernel("m_from", vec!["i64", "money"], "cents", "int64_add"),
            HostFunction::engine_kernel("sub3", vec!["text", "i16", "i64"], "text", "text_substr"),
        ],
    );
    let e = b
        .register_function(HostFunction::engine_kernel(
            "s_add",
            vec!["i64", "i64"],
            "i64",
            "int16_add",
        ))
        .err()
        .expect("i64 is not an int16 kernel's");
    assert_eq!(e.state(), SqlState::InvalidParameterValue);
}

// A registration takes the kernel's facts for every fact it does not declare.
#[test]
fn engine_kernel_facts_default_from_catalog() {
    let env = register(
        kernel_types_builder(),
        vec![
            HostFunction::engine_kernel("m_add", vec!["money", "money"], "money", "int64_add"),
            HostFunction::engine_kernel("shout", vec!["text"], "text", "text_upper"),
            HostFunction::engine_kernel("glue", vec!["text", "text"], "text", "text_concat"),
        ],
    )
    .build();
    for (i, name) in ["int64_add", "text_upper", "text_concat"]
        .into_iter()
        .enumerate()
    {
        let hf = env.functions().function(i);
        let k = crate::engine_kernel::engine_kernel_named(name).unwrap();
        assert!(std::ptr::eq(hf.ekernel.unwrap(), k), "{name}");
        assert_eq!(
            hf.volatility,
            crate::engine_kernel::kernel_volatility(k),
            "{name}"
        );
        assert_eq!(
            (
                hf.traps,
                hf.preserves_equality,
                hf.strict,
                hf.cost,
                hf.per_byte
            ),
            (k.traps, k.preserves_equality, k.strict, k.cost, 0),
            "{name}"
        );
    }
}

// A declared fact must equal the kernel's: one that differs, weaker or stronger, is 22023, as is
// any declared cost (builtin-registration.md D12 sub-question c).
#[test]
fn engine_kernel_declared_facts() {
    let m2 = || vec!["money", "money"];
    let add = || HostFunction::engine_kernel("f", m2(), "money", "int64_add");
    let upper = || HostFunction::engine_kernel("f", vec!["text"], "text", "text_upper");
    for (f, message) in [
        (
            add().traps(false),
            "host function f: engine kernel int64_add has traps = true; the registration declares traps = false",
        ),
        (
            add().preserves_equality(true),
            "has preserves_equality = false; the registration declares preserves_equality = true",
        ),
        (
            add().strict(false),
            "has strict = true; the registration declares strict = false",
        ),
        (
            add().volatility(Volatility::Stable),
            "host function f: engine kernel int64_add has volatility = immutable; the registration declares volatility = stable",
        ),
        (
            add().volatility(Volatility::Volatile),
            "has volatility = immutable; the registration declares volatility = volatile",
        ),
        (
            upper().traps(true),
            "engine kernel text_upper has traps = false; the registration declares traps = true",
        ),
        (
            upper().preserves_equality(false),
            "has preserves_equality = true; the registration declares preserves_equality = false",
        ),
        (
            add().keeps_inputs(true),
            "has keeps_inputs = false; the registration declares keeps_inputs = true",
        ),
        (
            HostFunction::engine_kernel("f", vec!["text", "text"], "text", "text_concat")
                .keeps_inputs(false),
            "has keeps_inputs = true; the registration declares keeps_inputs = false",
        ),
        (add().cost(1), "charges its own cost"),
        (upper().size_cost(1), "charges its own cost"),
    ] {
        let e = register_err(f);
        assert_eq!(
            e.state(),
            SqlState::InvalidParameterValue,
            "{}",
            e.message()
        );
        assert!(
            e.message().contains(message),
            "message {:?}, want it to contain {message:?}",
            e.message()
        );
    }
    // Restating the kernel's own facts is accepted, and the call is the built-in's: it folds and
    // backs an index.
    let env = register(
        kernel_types_builder(),
        vec![
            HostFunction::engine_kernel("i_add", m2(), "money", "int64_add")
                .volatility(Volatility::Immutable)
                .traps(true)
                .strict(true)
                .preserves_equality(false)
                .component_id("test/i_add"),
            HostFunction::engine_kernel("t_upper", vec!["text"], "text", "text_upper")
                .traps(false)
                .preserves_equality(true),
        ],
    )
    .build();
    let reg = env.functions();
    for (i, name) in ["int64_add", "text_upper"].into_iter().enumerate() {
        let k = crate::engine_kernel::engine_kernel_named(name).unwrap();
        let hf = reg.function(i);
        assert_eq!(
            (hf.volatility, hf.traps, hf.preserves_equality, hf.strict),
            (
                crate::engine_kernel::kernel_volatility(k),
                k.traps,
                k.preserves_equality,
                k.strict
            ),
            "{name}"
        );
    }
    let mut s = db_ext(
        env,
        &[
            "CREATE TABLE t (id i64 PRIMARY KEY, a money, s text)",
            "INSERT INTO t VALUES (1, '$2', 'x'), (2, '$3', 'y')",
        ],
    );
    let got = explain_text(
        &mut s,
        "EXPLAIN (VERBOSE, COSTS FALSE) SELECT i_add('$1', '$2')",
    );
    assert!(
        got.contains("'$3'"),
        "immutable kernel call not folded: {got}"
    );
    s.query_outcome("CREATE INDEX t_i ON t (i_add(a, a))", &[])
        .unwrap_or_else(|e| panic!("CREATE INDEX: {}", e.message()));
    assert_eq!(
        one_val(&mut s, "SELECT i_add(a, a) FROM t WHERE id = 2"),
        "$6"
    );
}

// A call binds to the built-in's own node, with the registration on its kreg; a call naming a
// callback does not.
#[test]
fn engine_kernel_binds_builtin_node() {
    use crate::executor::RExpr;
    for (kernel, args, result, kind) in [
        ("int64_add", vec!["money", "money"], "money", "arith"),
        ("int64_add", vec!["i64", "i64"], "i64", "arith"),
        ("int64_neg", vec!["money"], "money", "neg"),
        ("int64_abs", vec!["money"], "money", "scalar"),
        ("text_upper", vec!["text"], "text", "casing"),
        ("text_concat", vec!["text", "text"], "text", "scalar"),
        // Operator row kernels, offered once their rows resolve through the public path
        // (builtin-registration.md §7 step 6c item 3).
        ("float_add", vec!["f64", "f64"], "f64", "arith"),
        (
            "interval_add",
            vec!["interval", "interval"],
            "interval",
            "arith",
        ),
        ("text_like", vec!["text", "text"], "boolean", "like"),
        ("integer_eq", vec!["i64", "i64"], "boolean", "compare"),
        ("boolean_and", vec!["boolean", "boolean"], "boolean", "and"),
    ] {
        let n = args.len();
        let env = register(
            kernel_types_builder(),
            vec![HostFunction::engine_kernel("f", args, result, kernel)],
        )
        .build();
        let cols = (0..n).map(RExpr::Column).collect();
        let (node, ty) = crate::executor::host_call_node(
            env.functions(),
            0,
            "f",
            cols,
            crate::executor::HostCallRole::Named,
        );
        let got = match &node {
            RExpr::Arith { .. } => "arith",
            RExpr::Neg { .. } => "neg",
            RExpr::ScalarFunc { .. } => "scalar",
            RExpr::Casing { .. } => "casing",
            RExpr::Like { .. } => "like",
            RExpr::Compare { .. } => "compare",
            RExpr::And(..) => "and",
            _ => "other",
        };
        assert_eq!(got, kind, "{kernel}");
        let k = node.kreg().unwrap_or_else(|| panic!("{kernel}: no kreg"));
        assert_eq!((k.func, k.label.as_str()), (0, "f"), "{kernel}");
        let host = result == "money";
        assert_eq!(k.host_result.is_some(), host, "{kernel}");
        // interval has no scalar member: its type is its entry (builtin-registration.md §3.6 item
        // 5), the node computing at its class's carrier with no host result to bind.
        assert_eq!(
            matches!(ty, crate::executor::ResolvedType::Host(_)),
            host || result == "interval",
            "{kernel}"
        );
    }
}

// Overflow over a host result is the result type's own 22003; over a built-in result, the
// built-in's.
#[test]
fn engine_kernel_result_range() {
    let env = register(
        kernel_types_builder(),
        vec![
            HostFunction::engine_kernel("m_add", vec!["money", "money"], "money", "int64_add"),
            HostFunction::engine_kernel("to_cents", vec!["i64", "i64"], "cents", "int64_add"),
            HostFunction::engine_kernel("s_add", vec!["small", "small"], "small", "int16_add"),
            HostFunction::engine_kernel("s_neg", vec!["small"], "small", "int16_neg"),
            HostFunction::engine_kernel("s_abs", vec!["small"], "small", "int16_abs"),
            HostFunction::engine_kernel("i_add", vec!["i16", "i16"], "i16", "int16_add"),
        ],
    )
    .build();
    let mut s = db_ext(
        env,
        &[
            "CREATE TABLE t (id i64 PRIMARY KEY, m money, x i64, p small, q i16)",
            "INSERT INTO t VALUES (1, '$9223372036854775807', 9223372036854775807, '$32767', 32767), \
             (2, '$1', 1, '$-32768', -32768)",
        ],
    );
    for (sql, message) in [
        (
            "SELECT m_add(m, m) FROM t WHERE id = 1",
            "value out of range for type money",
        ),
        (
            "SELECT to_cents(x, x) FROM t WHERE id = 1",
            "value out of range for type cents",
        ),
        (
            "SELECT s_add(p, p) FROM t WHERE id = 1",
            "value out of range for type small",
        ),
        (
            "SELECT s_neg(p) FROM t WHERE id = 2",
            "value out of range for type small",
        ),
        (
            "SELECT s_abs(p) FROM t WHERE id = 2",
            "value out of range for type small",
        ),
        (
            "SELECT i_add(q, q) FROM t WHERE id = 1",
            "value out of range for type i16",
        ),
    ] {
        let e = err_of(&mut s, sql);
        assert_eq!(e.state(), SqlState::NumericValueOutOfRange, "{sql}");
        assert!(
            e.message().ends_with(message),
            "{sql}: {:?}, want {message:?}",
            e.message()
        );
    }
    for (sql, want) in [
        ("SELECT m_add(m, m) FROM t WHERE id = 2", "$2"),
        ("SELECT s_add(p, '$1') FROM t WHERE id = 2", "$-32767"),
        ("SELECT s_abs(s_add(p, '$1')) FROM t WHERE id = 2", "$32767"),
        ("SELECT s_neg(s_add(p, '$1')) FROM t WHERE id = 2", "$32767"),
    ] {
        assert_eq!(one_val(&mut s, sql), want, "{sql}");
    }
}

/// Kernel casts (builtin-registration.md §3.5 item 3): a function naming an engine kernel backs a
/// cast, and a cast names an integer conversion kernel directly with no function. Each runs as the
/// kernel's built-in node, on one value and element-wise, with the result type's own range error.
#[test]
fn engine_kernel_casts() {
    let mut b = register(
        kernel_types_builder(),
        vec![HostFunction::engine_kernel(
            "m_abs",
            vec!["money"],
            "cents",
            "int64_abs",
        )],
    );
    for c in [
        HostCast::new("money", "cents", "m_abs", CastContext::Explicit),
        HostCast::engine_kernel("small", "money", "int16_to_int64", CastContext::Implicit).cost(2),
        HostCast::engine_kernel("money", "small", "int64_to_int16", CastContext::Assignment),
        HostCast::engine_kernel("i32", "small", "int32_to_int16", CastContext::Explicit),
    ] {
        b = b
            .register_cast(c)
            .unwrap_or_else(|e| panic!("register cast: {}", e.message()));
    }
    let mut s = db_ext(
        b.build(),
        &[
            "CREATE TABLE t (id i64 PRIMARY KEY, m money, p small)",
            "INSERT INTO t VALUES (1, '$-5', '$7'), (2, '$40000', '$-3')",
        ],
    );
    for (sql, want) in [
        ("SELECT CAST(m AS cents) FROM t WHERE id = 1", "$5"),
        ("SELECT p::money FROM t WHERE id = 1", "$7"),
        ("SELECT CAST(12::i32 AS small)", "$12"),
        (
            "SELECT CAST('{$1,NULL,$-2}'::small[] AS money[])",
            "{$1,NULL,$-2}",
        ),
        ("SELECT count(*) FROM t WHERE m = p", "0"),
    ] {
        assert_eq!(one_val(&mut s, sql), want, "{sql}");
    }
    for (sql, message) in [
        (
            "SELECT m::small FROM t WHERE id = 2",
            "value out of range for type small",
        ),
        (
            "SELECT CAST(40000::i32 AS small)",
            "value out of range for type small",
        ),
    ] {
        let e = err_of(&mut s, sql);
        assert_eq!(e.state(), SqlState::NumericValueOutOfRange, "{sql}");
        assert!(
            e.message().ends_with(message),
            "{sql}: {:?}, want {message:?}",
            e.message()
        );
    }
    // The kernel cast's entry is no SQL-callable function.
    let _ = err_of(&mut s, r#"SELECT ""(p) FROM t"#);
}

/// A host type's registered cast into time, a built-in with no scalar member
/// (builtin-registration.md §7 step 6c item 5): the cast's function runs, and a `time(p)` target
/// then rounds its result, as the built-in cast to that modifier does (host-types.md §5.2); the
/// assignment cast stores into a `time(p)` column under the column's typmod. Mirrors impl/go
/// TestHostCastIntoTime.
#[test]
fn host_cast_into_time() {
    let b = register(
        kernel_types_builder(),
        vec![
            HostFunction::new(
                "small_time",
                vec!["small"],
                "time",
                |_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                    let n = match &a[0] {
                        Value::Host(h) => h.as_int().expect("an integer-class value"),
                        v => panic!("small_time over {v:?}"),
                    };
                    Ok(Value::Time(n * 1_000_000 + 123_456))
                },
            )
            .volatility(Volatility::Immutable),
        ],
    )
    .register_cast(HostCast::new(
        "small",
        "time",
        "small_time",
        CastContext::Assignment,
    ))
    .unwrap_or_else(|e| panic!("register cast: {}", e.message()));
    let mut s = db_ext(
        b.build(),
        &[
            "CREATE TABLE t (id i64 PRIMARY KEY, v small, w time(2))",
            "INSERT INTO t VALUES (1, '$3', NULL), (2, NULL, NULL)",
        ],
    );
    let render = |rows: Vec<Vec<Value>>| -> Vec<Vec<String>> {
        rows.into_iter()
            .map(|r| r.into_iter().map(|v| v.render()).collect())
            .collect()
    };
    let cast = render(rows_of(
        &mut s,
        "SELECT CAST(v AS time), v::time(1), v::time(0) FROM t ORDER BY id",
    ));
    assert_eq!(
        cast,
        vec![
            vec!["00:00:03.123456", "00:00:03.1", "00:00:03"],
            vec!["NULL", "NULL", "NULL"],
        ]
    );
    // The assignment cast, then the column's typmod.
    let assigned = render(rows_of(&mut s, "UPDATE t SET w = v RETURNING w"));
    assert_eq!(assigned, vec![vec!["00:00:03.12"], vec!["NULL"]]);
}

/// `register_cast`'s errors (builtin-registration.md D1, D9, §3.5): ownership (42501, before the
/// same-type check), a coercion cost on a non-implicit cast or below 1 (22023), an unknown kernel
/// (42883), a kernel whose contract does not admit the pair (22023), and a duplicate pair (42710).
#[test]
fn register_cast_errors() {
    let b = register(
        kernel_types_builder(),
        vec![HostFunction::new(
            "i_to_d",
            vec!["i32"],
            "decimal",
            |_ctx: &mut jed::HostContext<'_>, _: &[Value]| {
                Ok(Value::Decimal(jed::Decimal::from_i64(0)))
            },
        )],
    )
    .register_cast(HostCast::engine_kernel(
        "small",
        "money",
        "int16_to_int64",
        CastContext::Implicit,
    ))
    .unwrap();
    use CastContext::{Assignment, Explicit, Implicit};
    for (c, want) in [
        (HostCast::new("i32", "decimal", "i_to_d", Explicit), "42501"),
        (
            HostCast::new("boolean", "numeric", "i_to_d", Assignment),
            "42501",
        ),
        (
            HostCast::engine_kernel("i32", "i64", "int32_to_int64", Implicit),
            "42501",
        ),
        (HostCast::new("i32", "i32", "nosuch", Explicit), "42501"),
        (HostCast::new("nosuch", "money", "f", Explicit), "42704"),
        (HostCast::new("money", "money", "f", Explicit), "42P17"),
        (
            HostCast::engine_kernel("money", "small", "int64_to_int16", Explicit).cost(1),
            "22023",
        ),
        (
            HostCast::engine_kernel("small", "cents", "int16_to_int64", Implicit).cost(0),
            "22023",
        ),
        (
            HostCast::engine_kernel("small", "cents", "nosuch", Implicit),
            "42883",
        ),
        (
            HostCast::engine_kernel("money", "cents", "int16_to_int64", Implicit),
            "22023",
        ),
        (
            HostCast::engine_kernel("small", "cents", "int16_add", Implicit),
            "22023",
        ),
        (
            HostCast::engine_kernel("small", "money", "int16_to_int64", Explicit),
            "42710",
        ),
    ] {
        let got = b
            .clone()
            .register_cast(c.clone())
            .err()
            .map_or(String::new(), |e| e.code().to_string());
        assert_eq!(got, want, "{c:?}");
    }
    // The kernel cast's unnamed entry is the builder's second function.
    let env = b.build();
    let fs = &env.functions().functions;
    assert_eq!(fs.len(), 2);
    assert!(fs[1].cast_kernel && fs[1].name.is_empty());
}
