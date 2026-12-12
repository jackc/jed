//! Component order (spec/design/builtin-registration.md D1, §8 item 10): a host registration's
//! precedence is its extension-level component's place (`EnvironmentBuilder::component`), set by the
//! component's first registration. Host-API surface, so unit tests (CLAUDE.md §7); the corpus's
//! tiers extension shows the same rules from SQL (types/host_component_order_jed.test). These mirror
//! the Go/TS component-order tests one-for-one.

use jed::value::Value;
use jed::{
    CastContext, Database, EngineError, Environment, EnvironmentBuilder, HostAggregate, HostCast,
    HostFunction, HostIntClass, HostOperator, HostType, MemoryOptions, Outcome, Result, ScalarType,
    Session, SessionOptions, SqlState,
};

/// The value kind a kernel received.
fn kind(v: &Value) -> &'static str {
    match v {
        Value::Int(_) => "int",
        Value::Decimal(_) => "decimal",
        Value::Float64(_) => "f64",
        _ => "other",
    }
}

/// `name(arg_types) -> text`, returning `tag:` and the kinds of the values it received.
fn probe(name: &str, arg_types: &[&str], tag: &'static str) -> HostFunction {
    HostFunction::new(
        name,
        arg_types.to_vec(),
        ScalarType::Text,
        Box::new(
            move |_ctx: &mut jed::HostContext<'_>, args: &[Value]| -> jed::Result<Value> {
                let kinds: Vec<&str> = args.iter().map(kind).collect();
                Ok(Value::Text(format!("{tag}:{}", kinds.join(","))))
            },
        ),
    )
}

/// `name(ty) -> text`, returning `tag` (strict).
fn pick(name: &str, ty: &str, tag: &'static str) -> HostFunction {
    HostFunction::new(
        name,
        vec![ty],
        ScalarType::Text,
        Box::new(move |_ctx: &mut jed::HostContext<'_>, _: &[Value]| Ok(Value::Text(tag.into()))),
    )
}

type Step = Box<dyn FnOnce(EnvironmentBuilder) -> Result<EnvironmentBuilder>>;

/// Registers `fs`, in order, in component `comp` (`""` for the default component).
fn fns(comp: &'static str, fs: Vec<HostFunction>) -> Step {
    Box::new(move |b: EnvironmentBuilder| {
        let reg = move |mut b: EnvironmentBuilder| {
            for f in fs {
                b = b.register_function(f)?;
            }
            Ok(b)
        };
        if comp.is_empty() {
            reg(b)
        } else {
            b.component(comp, reg)
        }
    })
}

/// Runs `steps` in order on a new builder.
fn build(steps: Vec<Step>) -> Environment {
    let mut b = Environment::builder();
    for step in steps {
        b = step(b).unwrap_or_else(|e| panic!("register: {}", e.message));
    }
    b.build()
}

fn db(environment: Environment) -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default());
    for s in [
        "CREATE TABLE c (id i32 PRIMARY KEY, s i16, i i32, b i64, r f32)",
        "INSERT INTO c VALUES (1, 2, 3, 4, 0.5)",
    ] {
        db.query_outcome(s, &[])
            .unwrap_or_else(|e| panic!("setup {s:?}: {}", e.message));
    }
    db
}

fn one_p(db: &mut Session, sql: &str, params: &[Value]) -> Value {
    match db
        .query_outcome(sql, params)
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message))
    {
        Outcome::Query { rows, .. } => {
            assert_eq!(rows.len(), 1, "{sql:?} expected exactly one row");
            rows.into_iter().next().unwrap().into_iter().last().unwrap()
        }
        Outcome::Statement { .. } => panic!("expected a query result for {sql:?}"),
    }
}

fn one(db: &mut Session, sql: &str) -> Value {
    one_p(db, sql, &[])
}

fn text(s: &str) -> Value {
    Value::Text(s.into())
}

fn err_code(db: &mut Session, sql: &str, params: &[Value]) -> String {
    match db.query_outcome(sql, params) {
        Ok(_) => panic!("{sql:?}: expected an error, got Ok"),
        Err(e) => e.code().to_string(),
    }
}

fn code<T>(r: Result<T>) -> String {
    match r {
        Ok(_) => "no error".to_string(),
        Err(e) => e.code().to_string(),
    }
}

/// (i16, i16) scores 3 against both f(i32, i64) and f(i64, i32). Within one component that is 42725
/// (coercion_tied_hosts_are_ambiguous); across two, the earlier component wins (D1 item 2).
#[test]
fn component_coercion_tie_goes_to_the_earlier_component() {
    let a = || probe("f", &["i32", "i64"], "a");
    let b = || probe("f", &["i64", "i32"], "b");
    const Q: &str = "SELECT f(s, s) FROM c WHERE id = 1";
    let mut s = db(build(vec![
        fns("test/a", vec![a()]),
        fns("test/b", vec![b()]),
    ]));
    assert_eq!(one(&mut s, Q), text("a:int,int"));
    let mut s = db(build(vec![
        fns("test/b", vec![b()]),
        fns("test/a", vec![a()]),
    ]));
    assert_eq!(one(&mut s, Q), text("b:int,int"));
    // One component: ambiguous, as PostgreSQL's one schema is.
    let mut s = db(build(vec![fns("test/a", vec![a(), b()])]));
    assert_eq!(err_code(&mut s, Q, &[]), "42725");
    // A component's place is its first registration, of any function: test/b registered first,
    // and entering it again later keeps that place.
    let mut s = db(build(vec![
        fns("test/b", vec![pick("other", "i64", "x")]),
        fns("test/a", vec![a()]),
        fns("test/b", vec![b()]),
    ]));
    assert_eq!(one(&mut s, Q), text("b:int,int"));
    // The default component is placed the same way.
    let d = || probe("f", &["i64", "i32"], "d");
    let mut s = db(build(vec![fns("", vec![d()]), fns("test/a", vec![a()])]));
    assert_eq!(one(&mut s, Q), text("d:int,int"));
    let mut s = db(build(vec![fns("test/a", vec![a()]), fns("", vec![d()])]));
    assert_eq!(one(&mut s, Q), text("a:int,int"));
    // A strictly cheaper match in a later component still wins (D1 item 6).
    let mut s = db(build(vec![
        fns("test/a", vec![a()]),
        fns("test/c", vec![probe("f", &["i32", "i32"], "c")]),
    ]));
    assert_eq!(one(&mut s, Q), text("c:int,int"));
    // The function's own component identity is not its component: two functions of one component
    // with different identities stay ambiguous.
    let mut s = db(build(vec![fns(
        "test/a",
        vec![a().component_id("x/1"), b().component_id("x/2")],
    )]));
    assert_eq!(err_code(&mut s, Q, &[]), "42725");
}

/// The earliest component with a candidate decides a call with unknown arguments alone, 42725
/// included (D1 item 3).
#[test]
fn component_decides_an_unknown_argument() {
    // One overload per component: the earlier decides (two in one component are 42725,
    // unknown_argument_ambiguous_among_host_overloads).
    let mut s = db(build(vec![
        fns("test/a", vec![pick("pick", "i32", "i32")]),
        fns("test/b", vec![pick("pick", "i64", "i64")]),
    ]));
    assert_eq!(one(&mut s, "SELECT pick(NULL)"), Value::Null);
    assert_eq!(
        one_p(&mut s, "SELECT pick($1)", &[Value::Int(1)]),
        text("i32")
    );
    assert_eq!(
        err_code(&mut s, "SELECT pick($1)", &[Value::Int(3_000_000_000)]),
        "22003"
    );
    // A later text overload does not capture an earlier component's call with an unknown argument,
    // though PostgreSQL's preference for the string category would pick it among both. A bare
    // string literal is text first (functions.md §9.1), so pick('5') is an exact match of the later
    // pick(text), as beside a built-in.
    let mut s = db(build(vec![
        fns("test/a", vec![pick("pick", "i64", "i64")]),
        fns("test/b", vec![pick("pick", "text", "text")]),
    ]));
    assert_eq!(
        one_p(&mut s, "SELECT pick($1)", &[Value::Int(5)]),
        text("i64")
    );
    assert_eq!(one(&mut s, "SELECT pick(NULL)"), Value::Null);
    assert_eq!(one(&mut s, "SELECT pick('5')"), text("text"));
    // In one component the string category's preference picks pick(text) for an unknown argument.
    let mut s = db(build(vec![fns(
        "test/a",
        vec![pick("pick", "i64", "i64"), pick("pick", "text", "text")],
    )]));
    assert_eq!(
        one_p(&mut s, "SELECT pick($1)", &[Value::Text("5".into())]),
        text("text")
    );
    // The earlier component's tie is 42725 even though the later one's text overload would be
    // preferred among all three.
    let mut s = db(build(vec![
        fns(
            "test/a",
            vec![pick("pick", "i32", "i32"), pick("pick", "i64", "i64")],
        ),
        fns("test/b", vec![pick("pick", "text", "text")]),
    ]));
    assert_eq!(err_code(&mut s, "SELECT pick(NULL)", &[]), "42725");
}

/// `to_builder` keeps each component's place.
#[test]
fn component_order_survives_to_builder() {
    let env = build(vec![fns("test/a", vec![probe("f", &["i32", "i64"], "a")])]);
    let b = fns("test/b", vec![probe("f", &["i64", "i32"], "b")])(env.to_builder()).unwrap();
    let mut s = db(b.build());
    assert_eq!(
        one(&mut s, "SELECT f(s, s) FROM c WHERE id = 1"),
        text("a:int,int")
    );
}

/// The aggregates are tiered the same way.
#[test]
fn component_aggregate_tie_goes_to_the_earlier_component() {
    let agg = |args: &[&str], tag: &'static str| {
        HostAggregate::new(
            "pickagg",
            args.to_vec(),
            "text",
            "text",
            Box::new(
                move |_ctx: &mut jed::HostContext<'_>, _state: &Value, _args: &[Value]| {
                    Ok(Value::Text(tag.into()))
                },
            ),
        )
        .initial(Value::Text(String::new()))
    };
    for (first, second) in [("a", "b"), ("b", "a")] {
        let mut b = Environment::builder();
        for k in [first, second] {
            let a = if k == "a" {
                agg(&["i32", "i64"], "a")
            } else {
                agg(&["i64", "i32"], "b")
            };
            b = b
                .component(&format!("test/{k}"), |b| b.register_aggregate(a))
                .unwrap();
        }
        let mut s = Database::create_memory(MemoryOptions {
            environment: b.build(),
            ..Default::default()
        })
        .unwrap()
        .session(SessionOptions::default());
        for q in [
            "CREATE TABLE c (id i32 PRIMARY KEY, s i16)",
            "INSERT INTO c VALUES (1, 2)",
        ] {
            s.query_outcome(q, &[]).unwrap();
        }
        assert_eq!(one(&mut s, "SELECT pickagg(s, s) FROM c"), text(first));
    }
}

/// An operator's tier is the component that registered the operator, not its function's.
#[test]
fn component_operator_tier_is_the_operators() {
    let op = |f: &'static str, l: &'static str, r: &'static str| -> Step {
        Box::new(move |b: EnvironmentBuilder| {
            b.register_operator(HostOperator::new("<#>", f, l, r))
        })
    };
    let probes = || {
        vec![
            probe("op_a", &["i32", "i64"], "a"),
            probe("op_b", &["i64", "i32"], "b"),
        ]
    };
    // Both functions in the default component, registered a then b; the operators in test/b
    // first, then test/a.
    let op_b = op("op_b", "i64", "i32");
    let op_a = op("op_a", "i32", "i64");
    let mut s = db(build(vec![
        fns("", probes()),
        Box::new(move |b: EnvironmentBuilder| b.component("test/b", op_b)),
        Box::new(move |b: EnvironmentBuilder| b.component("test/a", op_a)),
    ]));
    assert_eq!(
        one(&mut s, "SELECT s <#> s FROM c WHERE id = 1"),
        text("b:int,int")
    );
    // Unknown operands: the earliest component with a candidate decides.
    assert_eq!(
        one_p(&mut s, "SELECT $1 <#> $2", &[Value::Int(1), Value::Int(2)]),
        text("b:int,int")
    );
    // One component: ambiguous.
    let op_a = op("op_a", "i32", "i64");
    let op_b = op("op_b", "i64", "i32");
    let mut s = db(build(vec![
        fns("", probes()),
        Box::new(move |b: EnvironmentBuilder| b.component("test/a", |b| op_b(op_a(b)?))),
    ]));
    assert_eq!(
        err_code(&mut s, "SELECT s <#> s FROM c WHERE id = 1", &[]),
        "42725"
    );
}

/// The scope's validation, nesting and error handling.
#[test]
fn component_scope() {
    let mut called = false;
    let r = Environment::builder().component("", |b| {
        called = true;
        Ok(b)
    });
    assert_eq!(code(r), "22023");
    assert!(!called, "component(\"\") ran its function");
    // The register function's error is returned.
    let r = Environment::builder().component("test/a", |_| {
        Err(EngineError::new(SqlState::DataException, "boom"))
    });
    assert_eq!(code(r), "22000");
    // A nested scope holds its own registrations and restores the outer one. A scope that registers
    // nothing (test/empty) is not placed.
    let env = Environment::builder()
        .component("test/empty", Ok)
        .unwrap()
        .component("test/outer", |b| {
            b.register_function(pick("n1", "i64", "outer"))?
                .component("test/inner", |b| {
                    b.register_function(pick("n2", "i64", "inner"))
                })?
                .register_function(pick("n3", "i64", "outer"))
        })
        .unwrap()
        .build();
    let reg = env.functions();
    let order = &reg.hosts.component_order;
    assert_eq!(order, &["test/outer".to_string(), "test/inner".to_string()]);
    assert!(
        reg.hosts.scope.is_empty(),
        "scope after build: {:?}",
        reg.hosts.scope
    );
    let comp_of = |name: &str| {
        let f = reg.functions.iter().find(|f| f.name == name).unwrap();
        order[f.component].as_str()
    };
    assert_eq!(comp_of("n1"), "test/outer");
    assert_eq!(comp_of("n2"), "test/inner");
    assert_eq!(comp_of("n3"), "test/outer");
}

/// A cast is registered by the component that registered its source or target type (D1 item 5),
/// so one extension cannot add a cast over another's type.
#[test]
fn component_owns_its_types_casts() {
    let money = HostType::new_int(
        "money",
        "test/money",
        HostIntClass::Int64,
        |s: &str| {
            s.parse::<i64>()
                .map_err(|_| EngineError::new(SqlState::InvalidTextRepresentation, "bad money"))
        },
        |v: i64| v.to_string(),
    );
    let h = money.handle();
    let b = Environment::builder()
        .component("test/a", |b| {
            b.register_type(money)?.register_function(HostFunction::new(
                "money",
                vec!["i64"],
                "money",
                Box::new(move |_ctx: &mut jed::HostContext<'_>, args: &[Value]| {
                    let Value::Int(n) = args[0] else {
                        unreachable!("strict i64")
                    };
                    Ok(h.int_value(n))
                }),
            ))
        })
        .unwrap();
    let cast = || HostCast::new("i64", "money", "money", CastContext::Assignment);
    // Another component, and the default one, do not own money.
    assert_eq!(
        code(b.clone().component("test/b", |b| b.register_cast(cast()))),
        "42501"
    );
    assert_eq!(code(b.clone().register_cast(cast())), "42501");
    // Its own component does, entered again.
    b.component("test/a", |b| b.register_cast(cast())).unwrap();
}

/// The inet extension registers under its own component, so a registration outside it, or in
/// another component, cannot add a cast or GiST opclass over its types (D1 item 5): 42501, checked
/// before the pair's or type's duplicate.
#[test]
fn component_inet_owns_its_types() {
    let b = jed::hostext::inet::register(Environment::builder()).unwrap();
    let cast = || HostCast::new("inet", "text", "text", CastContext::Explicit);
    assert_eq!(code(b.clone().register_cast(cast())), "42501");
    assert_eq!(
        code(b.clone().component("other", |b| b.register_cast(cast()))),
        "42501"
    );
    assert_eq!(
        code(b.clone().register_gist_opclass(
            "cidr",
            jed::HostGistOpclass {
                predicate_bounds: Vec::new(),
                ordering: Vec::new(),
                component_id: String::new(),
                version: 0,
                name: "x".into(),
                operators: Vec::new(),
                leaf_key: None,
                union: None,
                canonical_union: false,
                consistent: None,
            }
        )),
        "42501"
    );
    // inet's own component, entered again, owns them: the pair's duplicate check applies.
    assert_eq!(
        code(b.component(jed::hostext::inet::COMPONENT_ID, |b| {
            b.register_cast(cast())
        })),
        "42710"
    );
}
