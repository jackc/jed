//! jed's test extension for component order (spec/design/builtin-registration.md D1, §8 item 10;
//! host-types.md §11.2): two components, [`EARLY`] then [`LATE`], that overload the same names, so
//! the corpus can show how resolution ranks candidates across components — the cheapest candidate
//! of all wins, a cost tie goes to the earlier component, and a call with unknown-typed arguments is
//! decided by the earliest component that has a candidate. It has no PostgreSQL counterpart.
//!
//! ```
//! let env = jed::hostext::tiers::register(jed::Environment::builder())?.build();
//! # Ok::<(), jed::EngineError>(())
//! ```

use crate::{EnvironmentBuilder, HostFunction, HostOperator, Result, Value, Volatility};

/// The earlier of the two components, registered first.
pub const EARLY: &str = "jed.example/tiers-early";
/// The later of the two components.
pub const LATE: &str = "jed.example/tiers-late";

/// A function returning `tag` whatever its arguments, NULL ones included (non-strict), so a call
/// shows which overload it resolved to.
fn tagged(name: &str, args: &[&str], tag: &'static str) -> HostFunction {
    HostFunction::new(
        name,
        args.to_vec(),
        "text",
        Box::new(move |_, _| Ok(Value::Text(tag.to_string()))),
    )
    .volatility(Volatility::Immutable)
    .strict(false)
}

/// Add, in the component [`EARLY`]:
///
/// - `tier_pick(i64)`, `tier_exact(i64)`, `tier_amb(i32)`, `tier_amb(i64)`, `tier_tie(i32, i64)`
///   and `tier_lr(i32, i64)`, each → `text` returning `"early <its argument types>"`
///   (comma-separated), and
/// - the operator `<~>` (i32, i64) via `tier_lr`;
///
/// then, in the component [`LATE`]:
///
/// - `tier_pick(text)`, `tier_exact(i32)`, `tier_amb(text)`, `tier_tie(i64, i32)` and
///   `tier_rl(i64, i32)`, each → `text` returning `"late <its argument types>"`, and
/// - the operator `<~>` (i64, i32) via `tier_rl`.
///
/// Every function is immutable and non-strict, with cost 1.
pub fn register(b: EnvironmentBuilder) -> Result<EnvironmentBuilder> {
    let b = b.component(EARLY, |mut b| {
        for f in [
            tagged("tier_pick", &["i64"], "early i64"),
            tagged("tier_exact", &["i64"], "early i64"),
            tagged("tier_amb", &["i32"], "early i32"),
            tagged("tier_amb", &["i64"], "early i64"),
            tagged("tier_tie", &["i32", "i64"], "early i32,i64"),
            tagged("tier_lr", &["i32", "i64"], "early i32,i64"),
        ] {
            b = b.register_function(f)?;
        }
        b.register_operator(HostOperator::new("<~>", "tier_lr", "i32", "i64"))
    })?;
    b.component(LATE, |mut b| {
        for f in [
            tagged("tier_pick", &["text"], "late text"),
            tagged("tier_exact", &["i32"], "late i32"),
            tagged("tier_amb", &["text"], "late text"),
            tagged("tier_tie", &["i64", "i32"], "late i64,i32"),
            tagged("tier_rl", &["i64", "i32"], "late i64,i32"),
        ] {
            b = b.register_function(f)?;
        }
        b.register_operator(HostOperator::new("<~>", "tier_rl", "i64", "i32"))
    })
}
