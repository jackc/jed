//! Cross-check: the hand-written type and error constants in the Rust core must
//! match the canonical spec data tables (CLAUDE.md §5). TOML is a test-time-only
//! dependency. If the spec changes and the core doesn't (or vice versa), this fails.

use jed::costs::{CHARACTER_BYTES_PER_BLOCK, CHARACTER_CONTINUATIONS_PER_BLOCK, COSTS};
use jed::error::SqlState;
use jed::reserved_tier::builtin_tier;
use jed::sqlstate::ERRORS;
use jed::types::ScalarType;
use std::path::Path;

fn spec(rel: &str) -> String {
    let path = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../spec")
        .join(rel);
    std::fs::read_to_string(&path).unwrap_or_else(|e| panic!("read {}: {e}", path.display()))
}

#[test]
fn scalar_types_match_spec() {
    let v: toml::Value = toml::from_str(&spec("types/scalars.toml")).unwrap();
    let types = v["type"].as_array().expect("[[type]] array");

    // The storable scalar types are exactly the three integers; each maps to a
    // `ScalarType` with matching width/range/rank/encoding (CLAUDE.md §5 cross-check).
    let integers: Vec<&toml::Value> = types
        .iter()
        .filter(|t| t["family"].as_str() == Some("integer"))
        .collect();
    assert_eq!(integers.len(), 3, "three storable integer scalar types");

    for t in &integers {
        let id = t["id"].as_str().unwrap();
        let st = ScalarType::from_name(id).unwrap_or_else(|| panic!("unknown type id {id}"));
        assert_eq!(st.canonical_name(), id, "canonical name");
        assert_eq!(t["storable"].as_bool(), Some(true), "{id} storable");

        let bits = t["bits"].as_integer().unwrap();
        assert_eq!(st.width_bytes() as i64 * 8, bits, "{id} bits");
        assert_eq!(st.min(), t["min"].as_integer().unwrap(), "{id} min");
        assert_eq!(st.max(), t["max"].as_integer().unwrap(), "{id} max");
        assert_eq!(
            st.rank() as i64,
            t["rank"].as_integer().unwrap(),
            "{id} rank"
        );
        assert_eq!(
            st.width_bytes() as i64,
            t["encoding"]["width_bytes"].as_integer().unwrap(),
            "{id} encoding width"
        );

        for alias in t["aliases"].as_array().unwrap() {
            let a = alias.as_str().unwrap();
            assert_eq!(
                ScalarType::from_name(a),
                Some(st),
                "alias {a} resolves to {id}"
            );
        }
    }

    // boolean is a storable non-integer scalar (storable = true): it resolves to a column
    // `ScalarType::Bool`, canonical-names to "boolean", and its aliases resolve too. It has
    // no integer fields (bits/min/max/rank), so those accessors are not exercised here.
    let boolean = types
        .iter()
        .find(|t| t["id"].as_str() == Some("boolean"))
        .expect("boolean type present");
    assert_eq!(
        boolean["family"].as_str(),
        Some("boolean"),
        "boolean family"
    );
    assert_eq!(
        boolean["storable"].as_bool(),
        Some(true),
        "boolean is storable this slice"
    );
    let bool_ty = ScalarType::from_name("boolean").expect("boolean resolves to a ScalarType");
    assert_eq!(
        bool_ty.canonical_name(),
        "boolean",
        "boolean canonical name"
    );
    for alias in boolean["aliases"].as_array().unwrap() {
        let a = alias.as_str().unwrap();
        assert_eq!(
            ScalarType::from_name(a),
            Some(bool_ty),
            "alias {a} resolves to boolean"
        );
    }

    // text: storable, variable-width; its aliases resolve to ScalarType::Text.
    let text = types
        .iter()
        .find(|t| t["id"].as_str() == Some("text"))
        .expect("text type present");
    assert_eq!(text["storable"].as_bool(), Some(true));
    assert_eq!(ScalarType::from_name("text"), Some(ScalarType::Text));
    for alias in text["aliases"].as_array().unwrap() {
        assert_eq!(
            ScalarType::from_name(alias.as_str().unwrap()),
            Some(ScalarType::Text)
        );
    }

    // decimal: storable, the decimal family; aliases resolve; the precision/scale caps match
    // the decimal module's constants (a cross-core contract, spec/design/decimal.md §2).
    let decimal = types
        .iter()
        .find(|t| t["id"].as_str() == Some("decimal"))
        .expect("decimal type present");
    assert_eq!(
        decimal["family"].as_str(),
        Some("decimal"),
        "decimal family"
    );
    assert_eq!(
        decimal["storable"].as_bool(),
        Some(true),
        "decimal storable"
    );
    assert_eq!(ScalarType::Decimal.canonical_name(), "decimal");
    for name in ["decimal", "numeric", "dec"] {
        assert_eq!(
            ScalarType::from_name(name),
            Some(ScalarType::Decimal),
            "{name} resolves to decimal"
        );
    }
    assert_eq!(
        decimal["max_precision"].as_integer().unwrap() as u32,
        jed::decimal::MAX_PRECISION,
        "max_precision matches the decimal module"
    );
    assert_eq!(
        decimal["max_scale"].as_integer().unwrap() as u32,
        jed::decimal::MAX_SCALE,
        "max_scale matches the decimal module"
    );
    assert_eq!(
        decimal["max_int_digits"].as_integer().unwrap() as u32,
        jed::decimal::MAX_INT_DIGITS,
        "max_int_digits matches the decimal module"
    );

    // uuid: storable, the uuid family, fixed-width (the first non-integer with a width_bytes).
    // Its on-disk width (16) is a cross-core contract, so cross-check it against the spec.
    let uuid = types
        .iter()
        .find(|t| t["id"].as_str() == Some("uuid"))
        .expect("uuid type present");
    assert_eq!(uuid["family"].as_str(), Some("uuid"), "uuid family");
    assert_eq!(uuid["storable"].as_bool(), Some(true), "uuid storable");
    // uuid has no scalar member (builtin-registration.md §3.6 item 5): the name resolves to its
    // entry, which stores in bytes(16) through the class carrier.
    assert_eq!(
        ScalarType::from_name("uuid"),
        None,
        "uuid names no scalar member"
    );
    let e = jed::host_type::uuid_entry();
    assert!(
        jed::types::Type::builtin_named("uuid")
            .is_some_and(|t| t.canonical_name() == "uuid" && matches!(t, jed::types::Type::Host(_))),
        "uuid resolves to its preloaded entry"
    );
    assert_eq!(e.layout.carrier(), ScalarType::CarrierBytes);
    assert_eq!(e.layout.width as i64, 16, "uuid is bytes(16)");
    assert_eq!(
        ScalarType::CarrierBytes.width_bytes() as i64,
        uuid["encoding"]["width_bytes"].as_integer().unwrap(),
        "uuid encoding width matches the spec"
    );
}

/// Every scalar's default B-tree operator class (`btree_opclass`, spec/design/upsert.md §2) matches
/// `ScalarType::btree_opclass`; a type without the field has no class.
#[test]
fn btree_opclasses_match_spec() {
    let v: toml::Value = toml::from_str(&spec("types/scalars.toml")).unwrap();
    for t in v["type"].as_array().expect("[[type]] array") {
        let id = t["id"].as_str().unwrap();
        let want = t.get("btree_opclass").map(|o| o.as_str().unwrap());
        let Some(st) = ScalarType::from_name(id) else {
            // A built-in with no scalar member (builtin-registration.md §3.6 item 5): its column's
            // class, which an inference decoration names; one with no equality (json) has none.
            let e = jed::host_type::scalarless_builtin_named(id)
                .unwrap_or_else(|| panic!("unknown type id {id}"));
            let col = jed::types::Type::Host(jed::host_type::HostTypeRef::of_entry(e));
            let got = jed::executor::column_btree_opclass(&col);
            assert_eq!(got.as_deref(), want, "{id} btree_opclass");
            if let Some(w) = want {
                assert_eq!(
                    jed::executor::canonical_btree_opclass(w).as_deref(),
                    Some(w),
                    "{id} btree_opclass is canonical"
                );
            }
            continue;
        };
        assert_eq!(st.btree_opclass(), want, "{id} btree_opclass");
    }
}

#[test]
fn is_fixed_width_partitions_width_bytes_domain() {
    // The index tail-slot skip (executor.rs `index_bound_rows`) advances over each trailing key
    // component by `width_bytes`, which PANICS on the variable-width scalars. `detect_scan_bound`
    // must therefore exclude a variable-width tail column from the index-bound pushdown — it gates
    // on `is_fixed_width`. So `is_fixed_width` MUST be true exactly when `width_bytes` does not
    // panic; this pins the two partitions together so a newly-added type cannot drift them apart
    // (the latent gap this guards against — a panic on a multi-column index with a text/decimal/
    // bytea trailing key column under an equality on the leading column). interval's 16-byte span
    // key is constant-width (layout-classes.md §3), so it skips like the others.
    let prev = std::panic::take_hook();
    std::panic::set_hook(Box::new(|_| {})); // silence the expected width_bytes panics
    let domain: Vec<(ScalarType, bool)> = ScalarType::all()
        .into_iter()
        .map(|st| (st, std::panic::catch_unwind(|| st.width_bytes()).is_ok()))
        .collect();
    std::panic::set_hook(prev);
    for (st, width_ok) in domain {
        assert_eq!(
            st.is_fixed_width(),
            width_ok,
            "{st:?}: is_fixed_width must match whether width_bytes is defined"
        );
    }

    // The concrete partition, spelled out so the intent is legible and all 14 types are accounted
    // for (3 variable-width + 11 fixed-width).
    for st in [
        ScalarType::Text,
        ScalarType::Decimal,
        ScalarType::CarrierVarbytes,
    ] {
        assert!(!st.is_fixed_width(), "{st:?} is variable-width");
    }
    for st in [
        ScalarType::Int16,
        ScalarType::Int32,
        ScalarType::Int64,
        ScalarType::Bool,
        ScalarType::CarrierBytes,
        ScalarType::Float32,
        ScalarType::Float64,
        ScalarType::CarrierInterval,
    ] {
        assert!(st.is_fixed_width(), "{st:?} is fixed-width");
    }
}

#[test]
fn error_codes_are_registered() {
    // The generated SqlState table (codegen middle path, CLAUDE.md §5) must match the canonical
    // registry. The drift gate (`mise run verify`) pins the generated file byte-for-byte; this test
    // additionally COMPILES the generated `ERRORS` slice into the crate and asserts it matches
    // registry.toml row-for-row — a genuinely compiled-and-verified artifact (like
    // operators_match_spec). The enum is not iterable, so the cross-check walks `ERRORS`.
    let v: toml::Value = toml::from_str(&spec("errors/registry.toml")).unwrap();
    let rows = v["error"].as_array().expect("[[error]] array");
    assert_eq!(rows.len(), ERRORS.len(), "error count");

    for (row, desc) in rows.iter().zip(ERRORS.iter()) {
        assert_eq!(desc.code, row["code"].as_str().unwrap(), "code");
        assert_eq!(
            desc.name,
            row["name"].as_str().unwrap(),
            "{} name",
            desc.code
        );
        assert_eq!(
            desc.class,
            row["class"].as_str().unwrap(),
            "{} class",
            desc.code
        );
    }

    // Spot-check that the enum's code() agrees with the data — ties the type-safe enum to the
    // table (the integer-overflow code the corpus matches on by name, CLAUDE.md §8).
    assert_eq!(SqlState::NumericValueOutOfRange.code(), "22003");
    assert_eq!(SqlState::DivisionByZero.code(), "22012");
    assert_eq!(SqlState::FeatureNotSupported.code(), "0A000");
}

#[test]
fn operators_match_spec() {
    // The generated operator descriptor table (codegen middle path, CLAUDE.md §5) must
    // match the canonical catalog field-for-field. This also compiles the generated
    // table into the crate, so a malformed generation fails the build.
    let v: toml::Value = toml::from_str(&spec("functions/catalog.toml")).unwrap();
    // A row only another core has so far is not this core's (catalog.toml `cores`, a Go-first
    // step of builtin-registration.md §7 step 6c item 4).
    let ops: Vec<&toml::Value> = v["operator"]
        .as_array()
        .expect("[[operator]] array")
        .iter()
        .filter(|row| {
            row.get("cores")
                .and_then(|c| c.as_array())
                .is_none_or(|c| c.iter().any(|x| x.as_str() == Some("rust")))
        })
        .collect();
    let operators = &builtin_tier().operators;
    assert_eq!(ops.len(), operators.len(), "operator count");

    for row in ops {
        let name = row["name"].as_str().unwrap();
        let fams: Vec<&str> = row["arg_families"]
            .as_array()
            .unwrap()
            .iter()
            .map(|x| x.as_str().unwrap())
            .collect();
        // Operators are overloaded across operand families (one row per (name,
        // arg_families) — e.g. `eq` for integer and for text), so match on the full
        // signature, not the name alone: the kind (a function row may share an operator row's
        // internal name, div) and a row's exact argument types (arg_types) too.
        let kind = row["kind"].as_str().unwrap();
        let types: Vec<&str> = row
            .get("arg_types")
            .and_then(|t| t.as_array())
            .map_or_else(Vec::new, |t| {
                t.iter().map(|x| x.as_str().unwrap()).collect()
            });
        let desc = operators
            .iter()
            .find(|d| {
                d.name == name
                    && (d.kind == "function") == (kind == "function")
                    && d.arg_families == fams.as_slice()
                    && d.arg_types == types.as_slice()
            })
            .unwrap_or_else(|| panic!("generated table missing operator {name} {fams:?}"));

        assert_eq!(desc.kind, row["kind"].as_str().unwrap(), "{name} kind");
        assert_eq!(
            desc.arity as i64,
            row["arity"].as_integer().unwrap(),
            "{name} arity"
        );
        assert_eq!(
            desc.arg_resolution,
            row["arg_resolution"].as_str().unwrap(),
            "{name} arg_resolution"
        );
        assert_eq!(
            desc.result,
            row["result"].as_str().unwrap(),
            "{name} result"
        );
        assert_eq!(desc.null, row["null"].as_str().unwrap(), "{name} null");
        assert_eq!(
            desc.precedence as i64,
            row.get("precedence")
                .and_then(|p| p.as_integer())
                .unwrap_or(0),
            "{name} precedence"
        );

        let fams: Vec<&str> = row["arg_families"]
            .as_array()
            .unwrap()
            .iter()
            .map(|x| x.as_str().unwrap())
            .collect();
        assert_eq!(desc.arg_families, fams.as_slice(), "{name} arg_families");

        let errs: Vec<&str> = row["errors"]
            .as_array()
            .unwrap()
            .iter()
            .map(|x| x.as_str().unwrap())
            .collect();
        assert_eq!(desc.errors, errs.as_slice(), "{name} errors");

        // Optional named/default-argument metadata (functions.md §11); absent ⇒ empty slice.
        let str_array = |key: &str| -> Vec<String> {
            row.get(key)
                .and_then(|v| v.as_array())
                .map(|a| a.iter().map(|x| x.as_str().unwrap().to_string()).collect())
                .unwrap_or_default()
        };
        assert_eq!(
            desc.arg_names,
            str_array("arg_names").as_slice(),
            "{name} arg_names"
        );
        assert_eq!(
            desc.arg_defaults,
            str_array("arg_defaults").as_slice(),
            "{name} arg_defaults"
        );

        match row.get("symbol").and_then(|s| s.as_str()) {
            Some(sym) => assert_eq!(desc.symbol, Some(sym), "{name} symbol"),
            None => assert_eq!(desc.symbol, None, "{name} symbol absent"),
        }
    }
}

#[test]
fn aggregates_match_spec() {
    // The generated aggregate descriptor table must match the canonical catalog's
    // [[aggregate]] rows field-for-field (the codegen middle path, CLAUDE.md §5). Aggregates
    // are overloaded across operand families (one row per (name, arg_families)), like operators.
    let v: toml::Value = toml::from_str(&spec("functions/catalog.toml")).unwrap();
    let aggs = v["aggregate"].as_array().expect("[[aggregate]] array");
    let aggregates = &builtin_tier().aggregates;
    assert_eq!(aggs.len(), aggregates.len(), "aggregate count");

    for row in aggs {
        let name = row["name"].as_str().unwrap();
        let fams: Vec<&str> = row
            .get("arg_families")
            .and_then(|f| f.as_array())
            .map(|a| a.iter().map(|x| x.as_str().unwrap()).collect())
            .unwrap_or_default();
        let desc = aggregates
            .iter()
            .find(|d| d.name == name && d.arg_families == fams.as_slice())
            .unwrap_or_else(|| panic!("generated table missing aggregate {name} {fams:?}"));

        assert_eq!(row["kind"].as_str().unwrap(), "aggregate", "{name} kind");
        assert_eq!(
            desc.surface,
            row["surface"].as_str().unwrap(),
            "{name} surface"
        );
        assert_eq!(desc.arg, row["arg"].as_str().unwrap(), "{name} arg");
        assert_eq!(
            desc.result,
            row["result"].as_str().unwrap(),
            "{name} result"
        );
        assert_eq!(desc.null, row["null"].as_str().unwrap(), "{name} null");

        let errs: Vec<&str> = row["errors"]
            .as_array()
            .unwrap()
            .iter()
            .map(|x| x.as_str().unwrap())
            .collect();
        assert_eq!(desc.errors, errs.as_slice(), "{name} errors");
    }
}

#[test]
fn set_returning_match_spec() {
    // The generated set-returning descriptor table must match the canonical catalog's
    // [[set_returning]] rows field-for-field (the codegen middle path, CLAUDE.md §5). SRFs are
    // overloaded across ARITY (one row per (name, arity)) — functions.md §10.
    let v: toml::Value = toml::from_str(&spec("functions/catalog.toml")).unwrap();
    let srfs = v["set_returning"]
        .as_array()
        .expect("[[set_returning]] array");
    let set_returning = &builtin_tier().set_returning;
    assert_eq!(srfs.len(), set_returning.len(), "set_returning count");

    for row in srfs {
        let name = row["name"].as_str().unwrap();
        let arity = row["arity"].as_integer().unwrap() as u8;
        let row_fams: Vec<&str> = row["arg_families"]
            .as_array()
            .unwrap()
            .iter()
            .map(|x| x.as_str().unwrap())
            .collect();
        // Overloaded across arity and argument family (the integer and numeric generate_series).
        let desc = set_returning
            .iter()
            .find(|d| d.name == name && d.arity == arity && d.arg_families == row_fams.as_slice())
            .unwrap_or_else(|| {
                panic!("generated table missing set_returning {name}/arity-{arity}{row_fams:?}")
            });

        assert_eq!(
            row["kind"].as_str().unwrap(),
            "set_returning",
            "{name} kind"
        );
        assert_eq!(
            desc.surface,
            row["surface"].as_str().unwrap(),
            "{name} surface"
        );
        let fams: Vec<&str> = row["arg_families"]
            .as_array()
            .unwrap()
            .iter()
            .map(|x| x.as_str().unwrap())
            .collect();
        assert_eq!(desc.arg_families, fams.as_slice(), "{name} arg_families");
        assert_eq!(
            desc.arg_resolution,
            row["arg_resolution"].as_str().unwrap(),
            "{name} arg_resolution"
        );
        assert_eq!(
            desc.result,
            row["result"].as_str().unwrap(),
            "{name} result"
        );
        assert_eq!(
            desc.column,
            row["column"].as_str().unwrap(),
            "{name} column"
        );
        assert_eq!(
            desc.column_source,
            row["column_source"].as_str().unwrap(),
            "{name} column_source"
        );
        assert_eq!(desc.null, row["null"].as_str().unwrap(), "{name} null");

        let errs: Vec<&str> = row["errors"]
            .as_array()
            .unwrap()
            .iter()
            .map(|x| x.as_str().unwrap())
            .collect();
        assert_eq!(desc.errors, errs.as_slice(), "{name} errors");
    }
}

#[test]
fn cost_schedule_matches_spec() {
    // The generated cost schedule (codegen middle path, CLAUDE.md §5/§13) must match the
    // canonical schedule.toml weight-for-weight. This also compiles the generated table
    // into the crate. Cost is a cross-core contract (§8): every core reads these weights.
    let v: toml::Value = toml::from_str(&spec("cost/schedule.toml")).unwrap();
    let character = &v["character_work"];
    assert_eq!(
        CHARACTER_BYTES_PER_BLOCK,
        character["bytes_per_block"].as_integer().unwrap()
    );
    assert_eq!(
        CHARACTER_CONTINUATIONS_PER_BLOCK,
        character["continuations_per_block"].as_integer().unwrap()
    );
    let units = v["unit"].as_array().expect("[[unit]] array");

    // Every unit id maps to a field on COSTS; a new unit forces this cross-check to be
    // updated (so a core cannot silently ignore a unit the schedule adds).
    let weight = |id: &str| -> i64 {
        match id {
            "storage_row_read" => COSTS.storage_row_read,
            "statistics_value" => COSTS.statistics_value,
            "page_read" => COSTS.page_read,
            "constraint_check" => COSTS.constraint_check,
            "value_compress" => COSTS.value_compress,
            "value_decompress" => COSTS.value_decompress,
            "scalar_byte" => COSTS.scalar_byte,
            "decimal_transcend" => COSTS.decimal_transcend,
            "jsonpath_compile" => COSTS.jsonpath_compile,
            "jsonpath_step" => COSTS.jsonpath_step,
            "decimal_work" => COSTS.decimal_work,
            "row_produced" => COSTS.row_produced,
            "operator_eval" => COSTS.operator_eval,
            "aggregate_accumulate" => COSTS.aggregate_accumulate,
            "generated_row" => COSTS.generated_row,
            "cte_scan_row" => COSTS.cte_scan_row,
            "sequence_advance" => COSTS.sequence_advance,
            "gin_entry" => COSTS.gin_entry,
            "gist_descent" => COSTS.gist_descent,
            "collate" => COSTS.collate,
            "timezone" => COSTS.timezone,
            "regex_compile" => COSTS.regex_compile,
            "regex_step" => COSTS.regex_step,
            "window_result" => COSTS.window_result,
            "hash_build" => COSTS.hash_build,
            "hash_probe" => COSTS.hash_probe,
            "nested_pair" => COSTS.nested_pair,
            "window_frame_step" => COSTS.window_frame_step,
            "varlen_compare" => COSTS.varlen_compare,
            "sort_key" => COSTS.sort_key,
            "hash_key" => COSTS.hash_key,
            "row_write" => COSTS.row_write,
            "value_block" => COSTS.value_block,
            "order_work" => COSTS.order_work,
            "state_entry" => COSTS.state_entry,
            "index_fetch" => COSTS.index_fetch,
            "index_cover" => COSTS.index_cover,
            other => panic!("cost unit {other} has no COSTS field — update this cross-check"),
        }
    };

    // The weight() closure above forces this cross-check to be updated whenever a unit is
    // added (a new unit with no COSTS field panics), so we don't pin an exact count here.
    for u in units {
        let id = u["id"].as_str().unwrap();
        assert_eq!(weight(id), u["weight"].as_integer().unwrap(), "{id} weight");
    }
}

/// Every built-in scalar's layout row against scalars.toml (spec/design/layout-classes.md §3): each
/// type has exactly one row, its class and rules are the spec's, and a type's
/// `encoding.width_bytes` is its class's constant body and key width — the widths the value codec,
/// the leaf slot and the key slot read from the class. Mirrors Go's TestLayoutClassesMatchSpec.
#[test]
fn layout_classes_match_spec() {
    use crate::layout_gen::{LAYOUT_CLASSES, LayoutClass, RULE_CLASS, RULE_CUSTOM, RULE_NONE};
    let v: toml::Value = toml::from_str(&spec("types/scalars.toml")).unwrap();
    let types = v["type"].as_array().expect("[[type]] array");
    let mut seen = Vec::new();
    for t in types {
        let id = t["id"].as_str().unwrap();
        let Some(st) = ScalarType::from_name(id) else {
            // A built-in with no scalar member (builtin-registration.md §3.6 item 5): its entry
            // records its class.
            let e = jed::host_type::scalarless_builtin_named(id)
                .unwrap_or_else(|| panic!("unknown type id {id}"));
            let mut class = LAYOUT_CLASSES[e.layout.class() as usize].name.to_string();
            if e.layout.class() == LayoutClass::Bytes {
                class = format!("{class}({})", e.layout.width);
            }
            assert_eq!(Some(class.as_str()), t["class"].as_str(), "{id} class");
            continue;
        };
        seen.push(st);
        let row = st.layout();
        assert_eq!(row.id, id, "{id}: layout row");
        let mut class = LAYOUT_CLASSES[row.class as usize].name.to_string();
        if row.param != 0 {
            class = format!("{class}({})", row.param);
        }
        assert_eq!(Some(class.as_str()), t["class"].as_str(), "{id} class");
        let rule = |key: &str| match t.get(key).map(|r| r.as_str()) {
            None => RULE_CLASS,
            Some(Some("custom")) => RULE_CUSTOM,
            Some(Some("none")) => RULE_NONE,
            Some(other) => panic!("{id} {key}: unknown rule {other:?}"),
        };
        assert_eq!(
            (row.equality, row.order, row.key),
            (rule("equality"), rule("order"), rule("key")),
            "{id}: rules disagree with scalars.toml"
        );
        match t
            .get("encoding")
            .and_then(|e| e.get("width_bytes"))
            .and_then(|w| w.as_integer())
        {
            Some(w) => assert_eq!(
                (st.class_body_width() as i64, st.class_key_width() as i64),
                (w, w),
                "{id}: class widths vs width_bytes"
            ),
            // interval's body is 16 bytes but scalars.toml gives it no width_bytes (its body is
            // multi-field; encoding.md §2.10).
            None => assert!(
                st.class_body_width() == 0 || st.is_class(LayoutClass::Interval),
                "{id}: class body width {} but no width_bytes",
                st.class_body_width()
            ),
        }
    }
    for st in ScalarType::all() {
        assert!(
            seen.contains(&st),
            "{}: in the core but not scalars.toml",
            st.canonical_name()
        );
    }
}

/// The generated class table (layout_gen.rs) against spec/types/layout_classes.toml, in order: each
/// class's index, name, widths and properties.
#[test]
fn layout_class_table_matches_spec() {
    use crate::layout_gen::{LAYOUT_CLASSES, WIDTH_PARAM, WIDTH_TYPMOD, WIDTH_VARIABLE};
    let v: toml::Value = toml::from_str(&spec("types/layout_classes.toml")).unwrap();
    let classes = v["class"].as_array().expect("[[class]] array");
    assert_eq!(classes.len(), LAYOUT_CLASSES.len(), "class count");
    let width = |w: &toml::Value| match (w.as_integer(), w.as_str()) {
        (Some(n), _) => n as i32,
        (None, Some("param")) => WIDTH_PARAM,
        (None, Some("typmod")) => WIDTH_TYPMOD,
        (None, Some("variable")) => WIDTH_VARIABLE,
        other => panic!("unknown width {other:?}"),
    };
    for (i, (c, info)) in classes.iter().zip(LAYOUT_CLASSES).enumerate() {
        let id = c["id"].as_str().unwrap();
        assert_eq!(info.class as usize, i, "{id}: index");
        assert_eq!(info.name, id, "class {i} name");
        assert_eq!(info.body_width, width(&c["body_width"]), "{id} body_width");
        assert_eq!(info.key_width, width(&c["key_width"]), "{id} key_width");
        assert_eq!(
            info.key_is_body,
            c["key"].as_str() == Some("body"),
            "{id} key"
        );
        assert_eq!(
            info.equality_bytes,
            c["equality"].as_str() == Some("bytes"),
            "{id} equality"
        );
        assert_eq!(
            info.order_bytes,
            c["order"].as_str() == Some("bytes"),
            "{id} order"
        );
        assert_eq!(Some(info.integer), c["integer"].as_bool(), "{id} integer");
        assert_eq!(Some(info.numeric), c["numeric"].as_bool(), "{id} numeric");
        assert_eq!(Some(info.string), c["string"].as_bool(), "{id} string");
    }
}

/// `is_spillable` is the exact complement of `fixed_value_width` for every storable scalar column
/// (format.rs): a bytes(n) class (uuid) is fixed, never spillable. Mirrors Go's
/// TestLayoutVariableIsComplementOfFixed.
#[test]
fn layout_variable_is_complement_of_fixed() {
    use crate::catalog::ColType;
    use crate::format::{fixed_value_width, is_spillable};
    for st in ScalarType::all() {
        let ct = ColType::Scalar(st);
        let fixed = fixed_value_width(&ct).is_some();
        assert_ne!(
            fixed,
            is_spillable(&ct),
            "{}: fixed={fixed} spillable={}",
            st.canonical_name(),
            is_spillable(&ct)
        );
    }
}
