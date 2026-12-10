//! Typed kernels, prepare hooks and VARIADIC "any" (builtin-registration.md §3.2 items 3–4, §3.1
//! item 4; extensibility.md §4.2.8): what the corpus (types/host_typed_kernels_jed.test) cannot
//! express — the registration's rejections, the `TypeInfo` surface itself, a prepare hook's run
//! count, constants and refused context methods, and the kernel call's allocation. Mirrors
//! impl/go/host_typed_kernel_test.go.

use std::alloc::{GlobalAlloc, Layout, System};
use std::cell::Cell;
use std::sync::{Arc, Mutex};

use jed::value::Value;
use jed::{
    CastContext, EngineError, Environment, EnvironmentBuilder, HostCast, HostContext, HostFunction,
    HostKernel, HostType, MemoryOptions, Outcome, PreparedState, Session, SessionOptions, SqlState,
    TypeInfo, TypeKind, Volatility,
};

// ---- allocation counting (TypedKernelCallAllocatesNothing) ----------------------------------------

/// The system allocator, counting the allocations made on each thread, so a test can see what one
/// statement allocates while the other tests of this binary run on their own threads.
struct Counting;

thread_local! {
    static ALLOCS: Cell<u64> = const { Cell::new(0) };
}

unsafe impl GlobalAlloc for Counting {
    unsafe fn alloc(&self, layout: Layout) -> *mut u8 {
        let _ = ALLOCS.try_with(|c| c.set(c.get() + 1));
        // SAFETY: forwarded unchanged to the system allocator.
        unsafe { System.alloc(layout) }
    }
    unsafe fn dealloc(&self, ptr: *mut u8, layout: Layout) {
        // SAFETY: forwarded unchanged to the system allocator.
        unsafe { System.dealloc(ptr, layout) }
    }
    unsafe fn realloc(&self, ptr: *mut u8, layout: Layout, new_size: usize) -> *mut u8 {
        let _ = ALLOCS.try_with(|c| c.set(c.get() + 1));
        // SAFETY: forwarded unchanged to the system allocator.
        unsafe { System.realloc(ptr, layout, new_size) }
    }
}

#[global_allocator]
static GLOBAL: Counting = Counting;

fn allocs() -> u64 {
    ALLOCS.with(Cell::get)
}

// ---- helpers ---------------------------------------------------------------------------------------

fn db_ext(environment: Environment, setup: &[&str]) -> Session {
    session_of(&database(environment), SessionOptions::default(), setup)
}

fn database(environment: Environment) -> jed::Database {
    jed::Database::create_memory(MemoryOptions {
        environment,
        ..Default::default()
    })
    .unwrap()
}

fn session_of(db: &jed::Database, opts: SessionOptions, setup: &[&str]) -> Session {
    let mut s = db.session(opts);
    for sql in setup {
        s.query_outcome(sql, &[])
            .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message));
    }
    s
}

fn env_with(fs: Vec<HostFunction>) -> Environment {
    fs.into_iter()
        .fold(Environment::builder(), |b, f| {
            b.register_function(f)
                .unwrap_or_else(|e| panic!("register: {}", e.message))
        })
        .build()
}

/// The rows of a query over `params`, rendered, and its cost.
fn query(s: &mut Session, sql: &str, params: &[Value]) -> jed::Result<(Vec<Vec<String>>, i64)> {
    match s.query_outcome(sql, params)? {
        Outcome::Query { rows, cost, .. } => Ok((
            rows.iter()
                .map(|r| r.iter().map(Value::render).collect())
                .collect(),
            cost,
        )),
        Outcome::Statement { .. } => panic!("expected a query result for {sql:?}"),
    }
}

fn one_val(s: &mut Session, sql: &str) -> String {
    let (rows, _) = query(s, sql, &[]).unwrap_or_else(|e| panic!("{sql:?}: {}", e.message));
    assert_eq!(rows.len(), 1, "{sql}");
    rows[0][0].clone()
}

fn want_code(r: jed::Result<EnvironmentBuilder>, code: &str, message: &str) {
    match r {
        Ok(_) => panic!("registered, want {code}"),
        Err(e) => {
            assert_eq!(e.state.code(), code, "{}", e.message);
            assert!(
                e.message.contains(message),
                "message {:?}, want it to contain {message:?}",
                e.message
            );
        }
    }
}

fn want_err<T>(r: jed::Result<T>, code: &str) {
    match r {
        Ok(_) => panic!("succeeded, want {code}"),
        Err(e) => assert_eq!(e.state.code(), code, "{}", e.message),
    }
}

/// Each argument's type name, joined by ',', then "->" and the result type's.
fn type_names(ctx: &HostContext<'_>) -> String {
    let parts: Vec<&str> = (0..ctx.num_args())
        .map(|i| ctx.arg_type(i).name())
        .collect();
    format!("{}->{}", parts.join(","), ctx.result_type().name())
}

fn type_kernel() -> HostKernel {
    Box::new(|ctx, _a| Ok(Value::Text(type_names(ctx))))
}

fn no_prepare() -> jed::HostPrepare {
    Box::new(|_ctx| Ok(None))
}

// ---- registration ----------------------------------------------------------------------------------

#[test]
fn typed_kernel_registration_errors() {
    let cases: Vec<(HostFunction, &str, &str)> = vec![
        (
            HostFunction::new("f", vec!["any"], "any", type_kernel()),
            "42P13",
            "\"any\"",
        ),
        (
            HostFunction::new("f", vec!["any"], "same_as_input", type_kernel()).variadic(),
            "42P13",
            "VARIADIC",
        ),
        (
            HostFunction::new("f", vec!["any"], "text", type_kernel())
                .defaults(vec![Value::Int(1)]),
            "0A000",
            "any",
        ),
        (
            HostFunction::engine_kernel("f", vec!["i64", "i64"], "i64", "int64_add")
                .prepare(no_prepare()),
            "22023",
            "prepare",
        ),
    ];
    for (f, code, message) in cases {
        want_code(Environment::builder().register_function(f), code, message);
    }
    // "any" is a pseudo-type's name, which no host type may take.
    let any = HostType::new(
        "any",
        "test/any",
        |t: &str| Ok(t.as_bytes().to_vec()),
        |b: &[u8]| String::from_utf8_lossy(b).into_owned(),
    );
    want_code(Environment::builder().register_type(any), "42710", "any");
    // A registered cast's function runs per value with no call to prepare.
    let money = HostType::new_int(
        "money",
        "test/money",
        jed::HostIntClass::Int64,
        |t: &str| {
            t.parse::<i64>()
                .map_err(|_| EngineError::new(SqlState::InvalidTextRepresentation, "bad amount"))
        },
        |v: i64| v.to_string(),
    );
    let b = Environment::builder()
        .register_type(money)
        .unwrap()
        .register_function(
            HostFunction::new("to_text", vec!["money"], "text", type_kernel())
                .prepare(no_prepare()),
        )
        .unwrap();
    want_code(
        b.register_cast(HostCast::new(
            "money",
            "text",
            "to_text",
            CastContext::Explicit,
        )),
        "0A000",
        "prepare hook",
    );
}

// ---- TypeInfo --------------------------------------------------------------------------------------

/// A rendering of every part of a `TypeInfo`, recursively.
fn render_info(t: TypeInfo<'_>) -> String {
    let mut s = format!("{:?}:{}", t.kind(), t.name());
    if !t.component_id().is_empty() {
        s += &format!("@{}", t.component_id());
    }
    if t.elem().kind() != TypeKind::Unknown {
        s += &format!("<{}>", render_info(t.elem()));
    }
    if t.num_fields() > 0 {
        let fields: Vec<String> = (0..t.num_fields())
            .map(|i| format!("{} {}", t.field_name(i), render_info(t.field_type(i))))
            .collect();
        s += &format!("({})", fields.join(", "));
    }
    if t.num_labels() > 0 {
        let labels: Vec<&str> = (0..t.num_labels()).map(|i| t.label(i)).collect();
        s += &format!("{{{}}}", labels.join(","));
    }
    s
}

/// The TypeInfo surface: kinds, names, containers and component identities, as a kernel reads them.
#[test]
fn type_info_describes_call_types() {
    let got = Arc::new(Mutex::new(String::new()));
    let g = got.clone();
    let capture: HostKernel = Box::new(move |ctx, _a| {
        *g.lock().unwrap() = render_info(ctx.arg_type(0));
        Ok(Value::Text(String::new()))
    });
    let mut s = db_ext(
        env_with(vec![
            HostFunction::new("cap", vec!["anyelement"], "text", capture).strict(false),
        ]),
        &[
            "CREATE TYPE mood AS ENUM ('sad', 'ok')",
            "CREATE TYPE pt AS (x i32, tags text[])",
        ],
    );
    for (sql, want) in [
        (
            "SELECT cap(ROW(1, ARRAY['a'])::pt)",
            "Composite:pt(x Scalar:i32, tags Array:text[]<Scalar:text>)",
        ),
        ("SELECT cap('ok'::mood)", "Enum:mood{sad,ok}"),
        ("SELECT cap(i64range(1, 2))", "Range:i64range<Scalar:i64>"),
        ("SELECT cap('x'::text)", "Scalar:text"),
        // A preloaded type is jed's own: no component identity (extensibility.md §4.2.8).
        (
            "SELECT cap('00000000-0000-0000-0000-000000000000'::uuid)",
            "Scalar:uuid",
        ),
        ("SELECT cap('\\x01'::bytea)", "Scalar:bytea"),
    ] {
        one_val(&mut s, sql);
        assert_eq!(*got.lock().unwrap(), want, "{sql}");
    }
    // The default TypeInfo describes no type.
    let zero = TypeInfo::default();
    assert_eq!(zero.kind(), TypeKind::Unknown);
    assert_eq!(zero.name(), "unknown");
    assert_eq!(zero.elem().kind(), TypeKind::Unknown);
    assert_eq!((zero.num_fields(), zero.num_labels()), (0, 0));
    // A concrete function's types are its declared ones.
    let mut s2 = db_ext(
        env_with(vec![HostFunction::new(
            "ty",
            vec!["i32", "text[]"],
            "text",
            type_kernel(),
        )]),
        &[],
    );
    assert_eq!(
        one_val(&mut s2, "SELECT ty(1, ARRAY['a'])"),
        "i32,text[]->text"
    );
    let mut s3 = db_ext(
        env_with(vec![HostFunction::new(
            "ty2",
            vec!["i32"],
            "text",
            type_kernel(),
        )]),
        &[],
    );
    assert_eq!(one_val(&mut s3, "SELECT ty2(1)"), "i32->text");
}

// ---- VARIADIC "any" --------------------------------------------------------------------------------

/// A VARIADIC "any" kernel receives each spread argument as its own, of its own type, and the
/// VARIADIC keyword's array as one argument with `variadic` reporting it.
#[test]
fn variadic_any_kernel_arguments() {
    let variadic = Arc::new(Mutex::new(false));
    let v = variadic.clone();
    let k = move || -> HostKernel {
        let v = v.clone();
        Box::new(move |ctx, args| {
            *v.lock().unwrap() = ctx.variadic();
            assert_eq!(args.len(), ctx.num_args(), "kernel arguments vs num_args");
            Ok(Value::Text(type_names(ctx)))
        })
    };
    let mut s = db_ext(
        env_with(vec![
            HostFunction::new("va", vec!["i64", "any"], "text", k())
                .variadic()
                .strict(false),
            HostFunction::new("one", vec!["any", "i64"], "text", k()).strict(false),
        ]),
        &[],
    );
    for (sql, want) in [
        (
            "SELECT va(1, 'x', 2.5, true, NULL::i16)",
            "i64,text,decimal,boolean,i16->text",
        ),
        ("SELECT va(1, 2)", "i64,i64->text"),
        ("SELECT va(1, VARIADIC ARRAY[1.5])", "i64,decimal[]->text"),
        // A non-variadic "any" slot, before a concrete one.
        ("SELECT one(ARRAY[true], 3)", "boolean[],i64->text"),
    ] {
        assert_eq!(one_val(&mut s, sql), want, "{sql}");
        assert_eq!(
            *variadic.lock().unwrap(),
            sql.contains("VARIADIC"),
            "{sql}: variadic"
        );
    }
    // A typed bind parameter keeps its type; an untyped one stays undetermined.
    let (rows, _) = query(&mut s, "SELECT va(1, $1::i32)", &[Value::Int(4)]).unwrap();
    assert_eq!(rows[0][0], "i64,i32->text");
    want_err(query(&mut s, "SELECT va(1, $1)", &[Value::Int(4)]), "42P18");
    // same_as_input returns a non-variadic "any" argument's own type.
    let mut s2 = db_ext(
        env_with(vec![HostFunction::new(
            "echo",
            vec!["any"],
            "same_as_input",
            Box::new(|_ctx, a| Ok(a[0].clone())),
        )]),
        &[],
    );
    assert_eq!(one_val(&mut s2, "SELECT echo(ARRAY[2, 3])"), "{2,3}");
}

// ---- prepare hooks ---------------------------------------------------------------------------------

/// A prepare hook runs once per statement execution — never shared through the plan cache, so a
/// prepared statement runs it on every execution — with the call's constant arguments, a column or
/// bind parameter absent.
#[test]
fn prepare_hook_runs_once_per_execution() {
    let runs = Arc::new(Mutex::new(0));
    let r = runs.clone();
    let prep: jed::HostPrepare = Box::new(move |ctx| {
        *r.lock().unwrap() += 1;
        let consts: Vec<String> = (0..ctx.num_args())
            .map(|i| match ctx.const_arg(i) {
                Some(v) => v.render(),
                None => "?".to_string(),
            })
            .collect();
        Ok(Some(Box::new(consts.join("/")) as PreparedState))
    });
    let kernel: HostKernel = Box::new(|ctx, _a| {
        assert!(
            ctx.const_arg(0).is_none(),
            "const_arg reported a constant in a kernel call"
        );
        let state = ctx
            .prepared()
            .and_then(|p| p.downcast_ref::<String>())
            .expect("a prepared state");
        Ok(Value::Text(state.clone()))
    });
    let mut s = db_ext(
        env_with(vec![
            HostFunction::new("pf", vec!["text", "i32", "i64"], "text", kernel)
                .defaults(vec![Value::Int(9)])
                .prepare(prep),
        ]),
        &[
            "CREATE TABLE t (id i32 PRIMARY KEY)",
            "INSERT INTO t VALUES (1), (2), (3)",
        ],
    );
    let (rows, _) = query(&mut s, "SELECT pf('a'::text, id) FROM t", &[]).unwrap();
    assert_eq!(*runs.lock().unwrap(), 1);
    assert_eq!(rows.len(), 3);
    assert_eq!(rows[2][0], "a/?/9");
    // The constant is converted to the parameter's type: an i64 literal into the i32 slot.
    let (rows, _) = query(&mut s, "SELECT pf($1, 7)", &[Value::Text("p".into())]).unwrap();
    assert_eq!(rows[0][0], "?/7/9");
    assert_eq!(*runs.lock().unwrap(), 2);
    let p = s.prepare("SELECT pf('b', id) FROM t WHERE id = 1").unwrap();
    let before = *runs.lock().unwrap();
    for _ in 0..2 {
        for row in s.query_prepared(&p, &[]).unwrap() {
            row.unwrap();
        }
    }
    assert!(
        *runs.lock().unwrap() - before >= 2,
        "a prepared statement's two executions ran the prepare {} times",
        *runs.lock().unwrap() - before
    );
}

/// A prepare hook's error is raised where execution first reaches the call, and its charge reaches
/// the statement there: once, however many rows the call sees, and not at all when no row does.
#[test]
fn prepare_hook_charge_and_error() {
    let prep: jed::HostPrepare = Box::new(|ctx| {
        let Some(v) = ctx.const_arg(0).cloned() else {
            return Ok(None);
        };
        ctx.charge(50)?;
        if v.render() == "bad" {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                "bad constant",
            ));
        }
        Ok(None)
    });
    let kernel = || -> HostKernel { Box::new(|_ctx, _a| Ok(Value::Bool(true))) };
    let db = database(env_with(vec![
        HostFunction::new("pc", vec!["text", "i32"], "boolean", kernel()).prepare(prep),
        HostFunction::new("pn", vec!["text", "i32"], "boolean", kernel()),
    ]));
    let mut s = session_of(
        &db,
        SessionOptions::default(),
        &[
            "CREATE TABLE t (id i32 PRIMARY KEY)",
            "INSERT INTO t VALUES (1), (2), (3)",
        ],
    );
    let mut cost = |sql: &str| query(&mut s, sql, &[]).unwrap().1;
    let base = cost("SELECT pn('k', id) FROM t");
    assert_eq!(cost("SELECT pc('k', id) FROM t"), base + 50);
    let none = cost("SELECT pc('bad', id) FROM t WHERE id > 5");
    assert!(
        none < base + 50,
        "a call no row reaches charged its prepare: {none}"
    );
    want_err(query(&mut s, "SELECT pc('bad', id) FROM t", &[]), "22023");
    // The charge trips the statement's ceiling where it reaches the statement.
    let mut limited = session_of(
        &db,
        SessionOptions {
            max_cost: 20,
            ..Default::default()
        },
        &[],
    );
    want_err(
        query(&mut limited, "SELECT pc('k', id) FROM t", &[]),
        "54P01",
    );
}

/// A prepare hook reads types, constants, the collation and the time zone; reserving memory,
/// reading the transaction time or drawing entropy would happen at resolve, and is refused (0A000)
/// as the call's error.
#[test]
fn prepare_hook_refused_context_methods() {
    type Use = fn(&mut HostContext<'_>) -> jed::Result<()>;
    let uses: [(&str, Use); 3] = [
        ("reserve", |ctx| ctx.reserve_scalar(8)),
        ("clock", |ctx| ctx.transaction_time().map(|_| ())),
        ("random", |ctx| ctx.random_fill(&mut [0u8; 4])),
    ];
    for (name, use_ctx) in uses {
        let prep: jed::HostPrepare = Box::new(move |ctx| {
            let _ = use_ctx(ctx);
            Ok(None)
        });
        let mut s = db_ext(
            env_with(vec![
                HostFunction::new(
                    "rf",
                    vec!["i64"],
                    "boolean",
                    Box::new(|_ctx, _a| Ok(Value::Bool(true))),
                )
                .volatility(Volatility::Volatile)
                .prepare(prep),
            ]),
            &[],
        );
        match query(&mut s, "SELECT rf(1)", &[]) {
            Ok(_) => panic!("{name}: succeeded, want 0A000"),
            Err(e) => {
                assert_eq!(e.state.code(), "0A000", "{name}: {}", e.message);
                assert!(e.message.contains("prepare hook"), "{name}: {}", e.message);
            }
        }
    }
}

// ---- allocation ------------------------------------------------------------------------------------

/// Reading the call's types and prepared state adds no allocation to a kernel call: one call of a
/// kernel that reads them, through the context the evaluation builds, allocates nothing (Go's
/// TestTypedKernelCallAllocatesNothing).
#[test]
fn typed_kernel_call_allocates_nothing() {
    use jed::executor::{HostCallInfo, HostCallView, HostPrepared};
    use std::sync::atomic::AtomicBool;
    let env = env_with(vec![
        HostFunction::new(
            "ak",
            vec!["i64"],
            "i64",
            Box::new(|ctx, a| {
                assert!(
                    ctx.arg_type(0).name() == "i64"
                        && ctx.result_type().kind() == TypeKind::Scalar
                        && ctx
                            .prepared()
                            .and_then(|p| p.downcast_ref::<&str>())
                            .is_some_and(|s| *s == "s"),
                    "unexpected call description"
                );
                Ok(a[0].clone())
            }),
        )
        .volatility(Volatility::Immutable),
    ]);
    let hf = env.functions().function(0);
    let info = HostCallInfo {
        types: hf
            .static_types
            .clone()
            .expect("a concrete function's types"),
        variadic: false,
        prep: Some(Arc::new(HostPrepared {
            state: Some(Arc::new("s")),
            err: None,
            units: 0,
            charged: AtomicBool::new(true),
        })),
    };
    let mut m = jed::cost::Meter::new();
    let mut args = [Value::Int(7)];
    let mut call = || {
        let view = HostCallView::of(hf, Some(&info));
        let mut ctx = HostContext::for_func(hf, None, None, Some(&mut m), None, view);
        hf.call_one(&mut ctx, &mut args, &hf.arg_types).unwrap();
    };
    call();
    let before = allocs();
    for _ in 0..200 {
        call();
    }
    assert_eq!(allocs() - before, 0, "typed kernel calls allocated");
}
