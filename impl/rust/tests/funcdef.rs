//! Function definitions over named kernels (builtin-registration.md D12, step D12a) on the host-API
//! surface the corpus cannot express (CLAUDE.md §7): `register_kernel`'s own errors, the
//! allow_host_kernels envelope, and a file opened without a definition's kernel or with another
//! version of it. The SQL surface is in the corpus (ddl/create_function_jed.test,
//! types/create_function_kernels_jed.test); the entry's bytes and corruption checks are the
//! function_table.jed golden's (tests/fileformat_golden.rs).

use jed::{
    Database, Environment, Kernel, KernelSlot, MemoryOptions, Outcome, Session, SessionOptions,
    Value, Volatility,
};

const PAGE_SIZE: u32 = 4096;

fn neg_kernel(version: u32) -> Kernel {
    Kernel::new(
        "t.example/k.neg",
        vec![KernelSlot::of_type("i64")],
        KernelSlot::of_type("i64"),
        Box::new(|_ctx, args| match &args[0] {
            Value::Int(n) => Ok(Value::Int(-n)),
            _ => Ok(Value::Null),
        }),
    )
    .volatility(Volatility::Immutable)
    .traps(false)
    .version(version)
}

fn kernel_env(kernels: Vec<Kernel>) -> Environment {
    let mut b = Environment::builder();
    for k in kernels {
        b = b.register_kernel(k).expect("register kernel");
    }
    b.build()
}

fn memory_db(env: Environment) -> Database {
    Database::create_memory(MemoryOptions {
        environment: env,
        page_size: PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
}

fn run(s: &mut Session, sql: &str) {
    s.query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()));
}

fn err_code(s: &mut Session, sql: &str) -> String {
    match s.query_outcome(sql, &[]) {
        Ok(_) => panic!("{sql:?}: want an error"),
        Err(e) => e.code().to_string(),
    }
}

fn rows(s: &mut Session, sql: &str) -> Vec<Vec<Value>> {
    match s
        .query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()))
    {
        Outcome::Query { rows, .. } => rows,
        other => panic!("expected rows from {sql:?}, got {other:?}"),
    }
}

/// A kernel's name is qualified by a component (22023) and unique (42710); its slots name known
/// types and classes (42704); its result is no "any" and is polymorphic only over a polymorphic
/// argument (42P13); its cost is non-negative (22023).
#[test]
fn register_kernel_errors() {
    let id = || -> jed::HostKernel { Box::new(|_ctx, args| Ok(args[0].clone())) };
    let t = KernelSlot::of_type;
    let cases: Vec<(&str, Kernel, &str)> = vec![
        (
            "an unqualified name",
            Kernel::new("neg", vec![t("i64")], t("i64"), id()),
            "22023",
        ),
        (
            "an unknown type",
            Kernel::new("t.example/k.f", vec![t("nosuch")], t("i64"), id()),
            "42704",
        ),
        (
            "an unknown class",
            Kernel::new(
                "t.example/k.f",
                vec![KernelSlot::class("nosuch")],
                t("i64"),
                id(),
            ),
            "42704",
        ),
        (
            "an any result",
            Kernel::new("t.example/k.f", vec![t("any")], t("any"), id()),
            "42P13",
        ),
        (
            "a polymorphic result over no polymorphic argument",
            Kernel::new("t.example/k.f", vec![t("i64")], t("anyelement"), id()),
            "42P13",
        ),
        (
            "a negative cost",
            Kernel::new("t.example/k.f", vec![t("i64")], t("i64"), id()).cost(-1),
            "22023",
        ),
        (
            "a valid kernel",
            Kernel::new(
                "t.example/k.f",
                vec![KernelSlot::enum_labels(["a", "b"])],
                t("text"),
                id(),
            ),
            "",
        ),
    ];
    for (what, k, code) in cases {
        let got = match Environment::builder().register_kernel(k) {
            Ok(_) => String::new(),
            Err(e) => e.code().to_string(),
        };
        assert_eq!(got, code, "{what}");
    }
    let b = Environment::builder()
        .register_kernel(neg_kernel(0))
        .expect("the first kernel");
    match b.register_kernel(neg_kernel(1)) {
        Ok(_) => panic!("a duplicate kernel: want 42710"),
        Err(e) => assert_eq!(e.code(), "42710"),
    }
}

/// Binding a host kernel needs allow_host_kernels, which defaults to allow_ddl's value; binding
/// one of jed's kernels needs only allow_ddl; calling a defined function needs neither.
#[test]
fn allow_host_kernels() {
    let db = memory_db(kernel_env(vec![neg_kernel(0)]));
    let mut s = db
        .session(SessionOptions {
            allow_host_kernels: Some(false),
            ..Default::default()
        })
        .unwrap();
    assert!(!s.allow_host_kernels());
    assert_eq!(
        err_code(
            &mut s,
            "CREATE FUNCTION neg(i64) RETURNS i64 LANGUAGE internal AS 't.example/k.neg'"
        ),
        "42501"
    );
    run(
        &mut s,
        "CREATE FUNCTION eneg(i64) RETURNS i64 LANGUAGE internal AS 'int64_neg'",
    );
    s.set_allow_host_kernels(true);
    run(
        &mut s,
        "CREATE FUNCTION neg(i64) RETURNS i64 LANGUAGE internal AS 't.example/k.neg'",
    );
    s.set_allow_host_kernels(false);
    assert_eq!(
        rows(&mut s, "SELECT neg(4), eneg(5)"),
        vec![vec![Value::Int(-4), Value::Int(-5)]]
    );
    // Unset, it follows allow_ddl.
    let s2 = db
        .session(SessionOptions {
            allow_ddl: false,
            ..Default::default()
        })
        .unwrap();
    assert!(!s2.allow_host_kernels());
    assert!(
        db.session(SessionOptions::default())
            .unwrap()
            .allow_host_kernels()
    );
}

/// A file opens without a definition's kernel, or with another version of it; a call of that
/// function is XX002 at the call, everything else works, and the definition can be dropped. With
/// the kernel back at its version the call works again.
#[test]
fn function_kernel_missing_on_reopen() {
    let db = memory_db(kernel_env(vec![neg_kernel(1)]));
    let mut s = db.session(SessionOptions::default()).unwrap();
    run(
        &mut s,
        "CREATE FUNCTION neg(i64) RETURNS i64 LANGUAGE internal AS 't.example/k.neg'",
    );
    run(
        &mut s,
        "CREATE FUNCTION eneg(i64) RETURNS i64 LANGUAGE internal AS 'int64_neg'",
    );
    let image = db.to_image(PAGE_SIZE, 1).unwrap();
    for (what, env) in [
        ("no kernel", Environment::builder().build()),
        ("another version", kernel_env(vec![neg_kernel(2)])),
    ] {
        let reopened = Database::from_image(&image, env)
            .unwrap_or_else(|e| panic!("{what}: the file must open: {}", e.message()));
        let mut e = reopened.session(SessionOptions::default()).unwrap();
        assert_eq!(err_code(&mut e, "SELECT neg(1)"), "XX002", "{what}: call");
        assert_eq!(
            rows(&mut e, "SELECT eneg(3)"),
            vec![vec![Value::Int(-3)]],
            "{what}: engine-kernel call"
        );
        run(&mut e, "DROP FUNCTION neg");
        assert_eq!(
            err_code(&mut e, "SELECT neg(1)"),
            "42883",
            "{what}: after DROP"
        );
    }
    let reopened = Database::from_image(&image, kernel_env(vec![neg_kernel(1)])).unwrap();
    let mut e = reopened.session(SessionOptions::default()).unwrap();
    assert_eq!(rows(&mut e, "SELECT neg(7)"), vec![vec![Value::Int(-7)]]);
}
