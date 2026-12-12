//! The host signature matcher's shortcuts change no outcome (builtin-registration.md §7 step 6c
//! item 4, "a bare literal resolves once in the matcher"): [`resolve_matched_args`] holding a bare
//! string or integer literal unresolved until a candidate takes it. Mirrors impl/go
//! matcher_shortcuts_test.go.

use super::*;
use crate::extension::HostFunction;
use crate::parser::parse_expression;
use std::collections::{BTreeMap, HashSet};

/// The columns of the cross-check's table, by type.
const COLUMNS: &[(&str, &str)] = &[
    ("c_i16", "i16"),
    ("c_i32", "i32"),
    ("c_i64", "i64"),
    ("c_dec", "decimal"),
    ("c_f32", "f32"),
    ("c_f64", "f64"),
    ("c_bool", "boolean"),
    ("c_text", "text"),
    ("c_bpchar", "char(3)"),
    ("c_bytea", "bytea"),
    ("c_uuid", "uuid"),
    ("c_ts", "timestamp"),
    ("c_tstz", "timestamptz"),
    ("c_date", "date"),
    ("c_time", "time"),
    ("c_iv", "interval"),
    ("c_json", "json"),
    ("c_jsonb", "jsonb"),
    ("c_iarr", "i64[]"),
    ("c_i16arr", "i16[]"),
    ("c_tarr", "text[]"),
    ("c_farr", "f64[]"),
    ("c_mood", "mood"),
    ("c_moodarr", "mood[]"),
    ("c_i4r", "int4range"),
    ("c_tsr", "tsrange"),
    ("c_jp", "jsonpath"),
];

/// The argument kinds that are not columns.
const OTHERS: &[&str] = &[
    "NULL",
    "$",
    "'1'",
    "'abc'",
    "'2024-01-02'",
    "'{1}'",
    "'[1,5)'",
    "'$.a'",
    "'{\"a\": 1}'",
    "2",
    "70000",
    "5000000000",
    "2.5",
    "CAST(NULL AS text)",
    "ARRAY[1, 2]",
    "ARRAY['a']",
    "CAST(NULL AS i64[])",
    "'sad'",
    "true",
    // The kinds a set-returning function reads.
    "'[1, \"x\", null]'",
    "'{\"b\": [1, 2], \"a\": null}'",
    "'g'",
    "'i'",
    "'(.)'",
    "'$.b[*]'",
    "'{\"x\": 1}'",
];

/// The bare literal argument kinds a matcher shortcut reads.
const LITERALS: &[&str] = &[
    "'1'",
    "'abc'",
    "'2024-01-02'",
    "'{1}'",
    "'{a,b}'",
    "'[1,5)'",
    "'$.a'",
    "'{\"a\": 1}'",
    "'[1, \"x\", null]'",
    "'sad'",
    "'g'",
    "'(.)'",
    "'epoch'",
    "''",
    "2",
    "0",
    "70000",
    "5000000000",
];

/// The literals placed two at a time into a registration's argument tuple.
const PAIR_LITERALS: &[&str] = &[
    "'1'",
    "'abc'",
    "'{a}'",
    "'{\"a\": 1}'",
    "'$.a'",
    "2",
    "5000000000",
];

/// The column standing for an argument of each catalog family.
fn family_arg(fam: &str) -> &'static str {
    match fam {
        "integer" | "anyelement" | "anycompatible" | "any" => "c_i64",
        "decimal" => "c_dec",
        "float" => "c_f64",
        "boolean" => "c_bool",
        "bpchar" => "c_bpchar",
        "bytea" => "c_bytea",
        "uuid" => "c_uuid",
        "timestamp" => "c_ts",
        "timestamptz" => "c_tstz",
        "date" => "c_date",
        "time" => "c_time",
        "interval" => "c_iv",
        "json" => "c_json",
        "jsonb" => "c_jsonb",
        "jsonpath" => "c_jp",
        "anyarray" | "anycompatiblearray" => "c_iarr",
        "anyrange" => "c_i4r",
        "anyenum" => "c_mood",
        "text[]" => "c_tarr",
        _ => "c_text",
    }
}

/// Every call of a reserved scalar or set-returning function with a bare string or integer literal
/// argument — each one- and two-argument combination of the argument kinds with a literal among
/// them, and each registration's argument tuple with one or two positions replaced by literals,
/// positionally, with the VARIADIC keyword and in named notation — resolves to the same node, type,
/// parameter types, statement flags, coercion cost and error with the shortcuts as without, in the
/// default environment and with host types reaching the built-in types through implicit casts.
/// Each constant FROM-clause call also runs through two databases, comparing its EXPLAIN and
/// outcome (rows, column types, cost). It flips the shortcuts only on its own thread.
#[test]
fn matcher_shortcuts_agree() {
    shortcuts_agree_in(crate::environment::Environment::default(), &[]);
    shortcuts_agree_in(
        crate::integration_tests::host_operator_slot::operator_slot_env(),
        &[("c_amt", "amt"), ("c_dual", "dual"), ("c_twin", "twin")],
    );
}

fn shortcuts_agree_in(env: crate::environment::Environment, host_cols: &[(&str, &str)]) {
    let all: Vec<(&str, &str)> = COLUMNS.iter().chain(host_cols).copied().collect();
    let cols: Vec<String> = all.iter().map(|(c, t)| format!("{c} {t}")).collect();
    let setup = [
        "CREATE TYPE mood AS ENUM ('sad', 'ok')".to_string(),
        format!("CREATE TABLE t (id i64 PRIMARY KEY, {})", cols.join(", ")),
        "INSERT INTO t (id, c_i64, c_text, c_json, c_jsonb, c_jp, c_tarr, c_bool) VALUES (1, 2, \
         'a1b22c', '{\"k\": [1, 2]}', '{\"b\": [1, {\"c\": 2}], \"a\": \"x\"}', '$.b[*]', \
         '{a,b}', true)"
            .to_string(),
    ];
    let open = || {
        let mut db = Engine::new();
        db.set_environment(env.clone());
        for sql in &setup {
            crate::execute(&mut db, sql).unwrap_or_else(|e| panic!("{sql}: {e:?}"));
        }
        db
    };
    let (db, mut off_db, mut on_db) = (open(), open(), open());
    let tbl = db.table("t").expect("table t");
    let mut kinds: Vec<&str> = all
        .iter()
        .map(|(c, _)| *c)
        .chain(OTHERS.iter().copied())
        .collect();
    kinds.sort_unstable();
    kinds.dedup();
    let tier = crate::reserved_tier::builtin_tier();
    let (mut calls, mut ran, mut mismatches) = (0usize, 0usize, 0usize);
    let mut report = |call: &str, diff: &str| {
        mismatches += 1;
        if mismatches <= 10 || std::env::var_os("JED_HOOK_CROSSCHECK_ALL").is_some() {
            eprintln!("{call}: {diff}");
        }
    };
    for set in [false, true] {
        let regs = if set {
            tier.set_registrations()
        } else {
            tier.function_registrations()
        };
        let mut named: BTreeMap<&str, Vec<&HostFunction>> = BTreeMap::new();
        for e in regs {
            named.entry(e.name.as_str()).or_default().push(e);
        }
        for (name, entries) in &named {
            for call in shortcut_calls(name, entries, &kinds) {
                let Ok(Expr::FuncCall {
                    args, arg_names, ..
                }) = parse_expression(&call)
                else {
                    continue;
                };
                calls += 1;
                let names = arg_names.as_deref().map(Vec::as_slice);
                let diff = if set {
                    let run = |off: bool| {
                        with_shortcuts(off, || {
                            let scope = Scope::single(&db, tbl);
                            let mut params = ParamTypes::default();
                            let r = db.resolve_srf(
                                name,
                                SrcPos::NONE,
                                &args,
                                names,
                                None,
                                None,
                                Some(&scope),
                                &[],
                                &mut params,
                            );
                            outcome_of(r.map(|r| set_text(&r)), &params)
                        })
                    };
                    differ(&run(true), &run(false))
                } else {
                    let expr = parse_expression(&call).expect("parsed above");
                    let run = |off: bool| {
                        with_shortcuts(off, || {
                            let scope = Scope::single(&db, tbl);
                            let mut params = ParamTypes::default();
                            let r =
                                resolve(&scope, &expr, None, &mut AggCtx::Forbidden, &mut params);
                            outcome_of(
                                r.map(|(n, t)| format!("{} {}", t.type_name(), node_text(&n))),
                                &params,
                            )
                        })
                    };
                    differ(&run(true), &run(false))
                };
                if let Some(d) = diff {
                    report(&call, &d);
                }
                if !set || call.contains('$') {
                    continue;
                }
                // The call run: its EXPLAIN and outcome, lateral to t's one row.
                ran += 1;
                for sql in [
                    format!("SELECT * FROM t, {call} AS f"),
                    format!("EXPLAIN SELECT * FROM t, {call} AS f"),
                ] {
                    let a = with_shortcuts(true, || run_text(&mut off_db, &sql));
                    let b = with_shortcuts(false, || run_text(&mut on_db, &sql));
                    if a != b {
                        report(&sql, &format!("without {a}\nwith {b}"));
                    }
                }
            }
        }
    }
    assert_eq!(
        mismatches, 0,
        "{mismatches} differences over {calls} resolutions and {ran} runs"
    );
    eprintln!("{calls} resolutions and {ran} runs cross-checked");
}

/// The calls of `name` (its registrations `entries`) the cross-check resolves: those with a bare
/// string or integer literal argument.
fn shortcut_calls(name: &str, entries: &[&HostFunction], kinds: &[&str]) -> Vec<String> {
    let literal = |k: &str| k.starts_with('\'') || k.bytes().all(|b| b.is_ascii_digit());
    let mut combos: Vec<Vec<&str>> = Vec::new();
    for n in 1..=2 {
        for c in product(kinds, n) {
            if c.iter().any(|k| literal(k)) {
                combos.push(c);
            }
        }
    }
    let mut param_names: Option<&[String]> = None;
    for e in entries {
        if let Some(p) = &e.param_names {
            param_names = Some(p);
        }
        let row: Vec<&str> = entry_families(e).iter().map(|f| family_arg(f)).collect();
        let ndefaults = e.defaults.len();
        for p in 0..row.len() {
            for k in LITERALS {
                let mut cp = row.clone();
                cp[p] = k;
                if ndefaults > 0 && p < row.len() - ndefaults {
                    // The call omitting the defaulted trailing arguments.
                    combos.push(cp[..row.len() - ndefaults].to_vec());
                }
                combos.push(cp);
            }
            for q in p + 1..row.len() {
                for k in PAIR_LITERALS {
                    for l in PAIR_LITERALS {
                        let mut cp = row.clone();
                        cp[p] = k;
                        cp[q] = l;
                        combos.push(cp);
                    }
                }
            }
        }
        for k in PAIR_LITERALS {
            combos.push(vec![*k; row.len()]);
        }
    }
    let mut seen: HashSet<String> = HashSet::new();
    let mut out = Vec::new();
    let mut add = |call: String| {
        if seen.insert(call.clone()) {
            out.push(call);
        }
    };
    for combo in combos {
        let mut param = 0;
        let args: Vec<String> = combo
            .iter()
            .map(|a| {
                if *a == "$" {
                    param += 1;
                    format!("${param}")
                } else {
                    a.to_string()
                }
            })
            .collect();
        add(format!("{name}({})", args.join(", ")));
        if args.is_empty() {
            continue;
        }
        let mut kw = args.clone();
        let last = kw.len() - 1;
        kw[last] = format!("VARIADIC {}", kw[last]);
        add(format!("{name}({})", kw.join(", ")));
        if let Some(pn) = param_names {
            // Named notation: every argument named, and the last one named after positional ones.
            let named: Vec<String> = args
                .iter()
                .enumerate()
                .map(|(i, a)| match pn.get(i).filter(|n| !n.is_empty()) {
                    Some(n) => format!("{n} => {a}"),
                    None => format!("extra => {a}"),
                })
                .collect();
            add(format!("{name}({})", named.join(", ")));
            let mut mixed = args.clone();
            mixed[last] = named[last].clone();
            add(format!("{name}({})", mixed.join(", ")));
        }
    }
    out
}

/// Every `n`-tuple of `kinds`.
fn product<'k>(kinds: &[&'k str], n: usize) -> Vec<Vec<&'k str>> {
    let mut out: Vec<Vec<&str>> = vec![Vec::new()];
    for _ in 0..n {
        let mut next = Vec::new();
        for p in &out {
            for k in kinds {
                let mut c = p.clone();
                c.push(*k);
                next.push(c);
            }
        }
        out = next;
    }
    out
}

/// Registration `e`'s slots as catalog families: a polymorphic slot's pseudo-type, a family slot's
/// family, a `text[]` container slot `text[]`, another slot its type's family ("" for none).
fn entry_families(e: &HostFunction) -> Vec<String> {
    let v = ReservedView::decl(e);
    (0..v.arg_types.len())
        .map(|i| {
            let fam = match v.generic.map(|g| &g.slots[i]) {
                Some(sl) if sl.polymorphic() => Some(polymorphic_slot_name(sl.kind)),
                Some(sl) if sl.kind == GenSlotKind::Family => Some(sl.family),
                Some(sl) if sl.ctype.is_some() => {
                    return match &sl.ctype {
                        Some(ResolvedType::Array(e)) if **e == ResolvedType::Text => "text[]",
                        _ => "",
                    }
                    .to_string();
                }
                _ => sig_catalog_slot(&v.arg_types[i]),
            };
            fam.unwrap_or("").to_string()
        })
        .collect()
}

/// Run `f` with the matcher's shortcuts off (`off`) or on, on this thread.
fn with_shortcuts<T>(off: bool, f: impl FnOnce() -> T) -> T {
    let was = MATCHER_SHORTCUTS_OFF.with(|c| c.replace(off));
    let r = f();
    MATCHER_SHORTCUTS_OFF.with(|c| c.set(was));
    r
}

/// One resolution's outcome as text: its result (or error) and the statement's parameter types,
/// flags and coercion cost.
fn outcome_of(r: Result<String>, params: &ParamTypes) -> String {
    match r {
        Ok(s) => format!(
            "{s}\nparams {:?}\nflags {}/{}/{} cost {}",
            params.types,
            params.nonimmutable,
            params.attempt_unsafe,
            params.uncacheable,
            params.operator_cost
        ),
        Err(e) => format!("error {e:?}"),
    }
}

/// A difference between a resolution without the shortcuts (`a`) and with them (`b`).
fn differ(a: &str, b: &str) -> Option<String> {
    (a != b).then(|| format!("without {a}\nwith {b}"))
}

/// A resolved FROM-clause call as text: its relation, its arguments' nodes, its row source kind and
/// its host columns.
fn set_text(r: &HostSrfResolved) -> String {
    let (table, rargs, kind, host) = r;
    let args: Vec<String> = rargs.iter().map(node_text).collect();
    let host = host.as_ref().map(|h| {
        let cols: Vec<String> = h.cols.iter().map(ResolvedType::type_name).collect();
        format!("{cols:?} rows {}", h.rows)
    });
    format!("{table:?} [{}] {kind:?} {host:?}", args.join("; "))
}

/// A resolved node as text: EXPLAIN's rendering and each kernel-bound node's variant, down its
/// arguments, so a constant of another variant (a text for a jsonb) differs.
fn node_text(n: &RExpr) -> String {
    format!("{} {}", render_rexpr(n), node_shape(n))
}

fn node_shape(n: &RExpr) -> String {
    let mut s = format!("{:?}", std::mem::discriminant(n));
    let args = crate::executor::engine_kernel::kernel_args(n);
    if !args.is_empty() {
        let inner: Vec<String> = args.into_iter().map(node_shape).collect();
        s = format!("{s}({})", inner.join(","));
    }
    s
}

/// Run `sql` on `db` and render its outcome.
fn run_text(db: &mut Engine, sql: &str) -> String {
    match crate::execute(db, sql) {
        Ok(o) => format!("{o:?}"),
        Err(e) => format!("error {e:?}"),
    }
}
