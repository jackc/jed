//! The host-API surface of host types of the float, decimal, interval and jsonb classes and of the
//! stored range (spec/design/builtin-registration.md §7 step 6c item 6d; host-types.md §2.1), which
//! the corpus cannot reach (CLAUDE.md §7): registration errors, value builders and readers,
//! parameter binding, a typmod over a carried class and a host function's checked result. The SQL
//! behavior is spec/conformance/suites/types/host_class_lanes_jed.test, the stored-range XX001
//! storage/malformed_host_time_value_jed.test. Mirrors impl/go/host_class_lanes_test.go. (Go's
//! missing-callback cases have no Rust form: every callback is a required argument.)

use std::sync::Arc;

use jed::value::Value;
use jed::{
    Database, Decimal, EngineError, Environment, HostClass, HostFloatClass, HostFunction,
    HostGistOpclass, HostIntClass, HostType, Interval, JsonNode, MemoryOptions, Outcome,
    SessionOptions, SqlState,
};

fn deg_in(s: &str) -> jed::Result<f64> {
    s.parse::<f64>()
        .map_err(|_| EngineError::new(SqlState::InvalidTextRepresentation, "bad deg"))
}

fn deg_out(f: f64) -> String {
    format!("{f}deg")
}

fn deg(name: &str, class: HostFloatClass) -> HostType {
    HostType::new_float(name, "test/c", class, deg_in, deg_out)
}

fn dec_in(s: &str) -> jed::Result<Decimal> {
    Ok(Decimal::from_i64(s.parse().unwrap_or_default()))
}

fn dec_out(d: &Decimal) -> String {
    d.render()
}

fn one_mod(m: &[i64]) -> jed::Result<i32> {
    Ok(m[0] as i32)
}

fn paren_out(tm: i32) -> String {
    format!("({tm})")
}

fn state_of<T>(r: jed::Result<T>) -> String {
    match r {
        Ok(_) => String::new(),
        Err(e) => e.code().to_string(),
    }
}

#[test]
fn host_class_lane_registration() {
    let b = Environment::builder();
    let cases: Vec<(HostType, &str)> = vec![
        // No session or typmod-aware input, no class rule on these classes.
        (
            deg("f2", HostFloatClass::Float64).with_session_input(|_, _| Ok(Vec::new())),
            "22023",
        ),
        (
            deg("f3", HostFloatClass::Float64).with_class_rule(|_| HostClass::Int16),
            "22023",
        ),
        (
            HostType::new_codec("f5", "c", "float64_io")
                .with_float_typmod(one_mod, paren_out, |f, _, _| Ok(f))
                .with_class_rule(|_| HostClass::Int16),
            "22023",
        ),
        // A typmod registered in another lane's form.
        (
            HostType::new_decimal("d2", "c", dec_in, dec_out).with_int_typmod(
                one_mod,
                paren_out,
                |n, _, _| Ok(n),
            ),
            "22023",
        ),
        (
            deg("f4", HostFloatClass::Float64).with_decimal_typmod(
                one_mod,
                paren_out,
                |d, _, _| Ok(d),
            ),
            "22023",
        ),
        // A stored range is an integer class's, and a codec's own is not replaced.
        (
            deg("f6", HostFloatClass::Float64).with_stored_range(|_| true),
            "22023",
        ),
        (
            HostType::new_codec("t1", "c", "time_io").with_stored_range(|_| true),
            "22023",
        ),
    ];
    for (i, (t, want)) in cases.into_iter().enumerate() {
        assert_eq!(
            state_of(b.clone().register_type(t)),
            want,
            "register_type case {i}"
        );
    }
    // The wrong-lane message names the method the class takes its typmod with.
    let err = b
        .clone()
        .register_type(
            HostType::new_decimal("d3", "c", dec_in, dec_out).with_int_typmod(
                one_mod,
                paren_out,
                |n, _, _| Ok(n),
            ),
        )
        .err()
        .expect("wrong-lane typmod registers");
    assert!(
        err.message
            .contains("a decimal class takes its typmod with with_decimal_typmod"),
        "{}",
        err.message
    );
    // An integer-class type takes a stored range.
    let b = b
        .register_type(
            HostType::new_int(
                "small",
                "c",
                HostIntClass::Int64,
                |s: &str| Ok(s.parse().unwrap_or_default()),
                |n: i64| n.to_string(),
            )
            .with_stored_range(|n| n >= 0),
        )
        .expect("stored range on an integer class");
    // Only a bytes class takes its own GiST opclass; the float classes have the scalar `=` one.
    let b = b
        .register_type(deg("deg", HostFloatClass::Float64))
        .unwrap();
    let op = HostGistOpclass {
        predicate_bounds: Vec::new(),
        ordering: Vec::new(),
        component_id: String::new(),
        version: 0,
        name: "deg_ops".to_string(),
        operators: Vec::new(),
        leaf_key: Some(Arc::new(|b: &[u8]| b.to_vec())),
        union: Some(Arc::new(|a: &[u8], _: &[u8]| a.to_vec())),
        canonical_union: false,
        consistent: Some(Arc::new(|_: &[u8], _: &str, _: &Value| true)),
    };
    assert_eq!(
        state_of(b.register_gist_opclass("deg", op)),
        "0A000",
        "register_gist_opclass on a float class"
    );
}

#[test]
fn host_class_lane_values() {
    let deg64 = deg("deg", HostFloatClass::Float64);
    let deg_h = deg64.handle();
    let amt = HostType::new_codec("amt", "test/c", "decimal_io");
    let amt_h = amt.handle();
    // rdeg(n) rounds to n decimals: a typmod over a float class.
    let rdeg =
        deg("rdeg", HostFloatClass::Float64).with_float_typmod(one_mod, paren_out, |f, tm, _| {
            let p = 10f64.powi(tm);
            Ok((f * p).round() / p)
        });
    let mut b = Environment::builder();
    for t in [
        deg64,
        deg("deg32", HostFloatClass::Float32),
        amt,
        HostType::new_codec("dur", "test/c", "interval_io"),
        HostType::new_codec("blobj", "test/c", "jsonb_io"),
        rdeg,
    ] {
        b = b.register_type(t).unwrap();
    }
    // A host function returning a deg built by its handle, and one returning a value of another
    // class's form under deg's name (22000 at the call, the kernel's checked result).
    let warm_h = deg_h.clone();
    b = b
        .register_function(HostFunction::new(
            "warm",
            vec!["deg"],
            "deg",
            Box::new(move |_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                Ok(warm_h.float_value(a[0].as_host_float().unwrap_or_default() + 10.0))
            }),
        ))
        .unwrap()
        .register_function(HostFunction::new(
            "bad_deg",
            vec!["deg"],
            "deg",
            Box::new(|_ctx: &mut jed::HostContext<'_>, _a: &[Value]| {
                Ok(Value::host_decimal("deg", Decimal::from_i64(0)))
            }),
        ))
        .unwrap();
    let db = Database::create_memory(MemoryOptions {
        environment: b.build(),
        page_size: 1024,
        ..Default::default()
    })
    .unwrap();
    let mut s = db.session(SessionOptions::default());
    s.execute(
        "CREATE TABLE t (id i32 PRIMARY KEY, f deg, g deg32, a amt, d dur, j blobj, r rdeg(1))",
        &[],
    )
    .unwrap();
    let one = Decimal::from_digits_scale(false, "150", 2);
    // A bound parameter: a value built by the type or by name, or text the input reads; a value in
    // another class's form is 22000; a value of another type 42804.
    let cases: Vec<(&str, Value, &str)> = vec![
        ("f", deg_h.float_value(21.5), ""),
        ("f", Value::host_float("deg", -3.0), ""),
        ("f", Value::Text("7.25".to_string()), ""),
        ("f", Value::host_int("deg", 1), "22000"),
        ("f", Value::host_float("deg32", 1.0), "42804"),
        ("f", Value::Float64(1.0), "42804"),
        ("g", Value::host_float("deg32", 0.1), ""),
        ("a", amt_h.decimal_value(one.clone()), ""),
        ("a", Value::host_decimal("amt", one.clone()), ""),
        ("a", Value::host_float("amt", 1.0), "22000"),
        (
            "d",
            Value::host_interval(
                "dur",
                Interval {
                    months: 0,
                    days: 2,
                    micros: 0,
                },
            ),
            "",
        ),
        ("j", Value::host_jsonb("blobj", JsonNode::Bool(true)), ""),
        ("r", Value::host_float("rdeg", 1.26), ""),
    ];
    for (i, (col, v, want)) in cases.into_iter().enumerate() {
        let sql = format!("INSERT INTO t (id, {col}) VALUES ($1, $2)");
        let got = state_of(s.execute(&sql, &[Value::Int(i as i64), v.clone()]));
        assert_eq!(got, want, "bind {i} ({col} {v:?})");
    }
    let rows = match s
        .query_outcome("SELECT f, g, a, d, j, r FROM t ORDER BY id", &[])
        .unwrap()
    {
        Outcome::Query { rows, .. } => rows,
        Outcome::Statement { .. } => panic!("expected rows"),
    };
    let mut got = Vec::new();
    for row in &rows {
        for (i, v) in row.iter().enumerate() {
            if matches!(v, Value::Null) {
                continue;
            }
            let s = match i {
                0 | 1 | 5 => v
                    .as_host_float()
                    .unwrap_or_else(|| panic!("column {i}: {v:?} is no float"))
                    .to_string(),
                2 => v
                    .as_host_decimal()
                    .unwrap_or_else(|| panic!("{v:?} is no decimal"))
                    .render(),
                3 => format!(
                    "{}d",
                    v.as_host_interval()
                        .unwrap_or_else(|| panic!("{v:?} is no interval"))
                        .days
                ),
                _ => {
                    assert_eq!(v.as_host_jsonb(), Some(&JsonNode::Bool(true)), "{v:?}");
                    "jsonb".to_string()
                }
            };
            assert!(
                v.as_host_int().is_none() && v.host_body().is_none(),
                "{v:?} answers another lane's reader"
            );
            got.push(format!(
                "{}={s}/{}",
                v.host_type_name().unwrap_or_default(),
                v.render()
            ));
        }
    }
    assert_eq!(
        got.join(" "),
        "deg=21.5/21.5deg deg=-3/-3deg deg=7.25/7.25deg deg32=0.10000000149011612/0.10000000149011612deg \
         amt=1.50/1.50 amt=1.50/1.50 dur=2d/2 days blobj=jsonb/true rdeg=1.3/1.3deg"
    );
    assert_eq!(Value::Float64(1.0).as_host_float(), None);
    assert_eq!(Value::Decimal(one).as_host_decimal(), None);
    // A host function's result built by its handle is bound to the declared type.
    let rows = match s
        .query_outcome("SELECT warm(f) FROM t WHERE id = 0", &[])
        .unwrap()
    {
        Outcome::Query { rows, .. } => rows,
        Outcome::Statement { .. } => panic!("expected rows"),
    };
    assert_eq!(rows[0][0].render(), "31.5deg");
    assert_eq!(
        state_of(s.query_outcome("SELECT bad_deg(f) FROM t WHERE id = 0", &[])),
        "22000",
        "a decimal built for deg"
    );
}
