//! jed's worked example of a host type extension: PostgreSQL's `inet` and `cidr` network address
//! types, with their functions, operators, casts and a GiST operator class, built only on the
//! public host-type surface (spec/design/host-types.md §11).
//!
//! Register it on an environment builder before opening a database that uses it:
//!
//! ```
//! let env = jed::hostext::inet::register(jed::Environment::builder())?.build();
//! # Ok::<(), jed::EngineError>(())
//! ```

mod addr;
mod functions;

use crate::{
    CastContext, EngineError, EnvironmentBuilder, HostCast, HostFunction, HostGistOpclass,
    HostGistOperator, HostOperator, HostType, Result, SqlState, Value, Volatility,
};
use addr::{
    FAMILY_V4, FAMILY_V6, address_ok, bitncmp, bitncommon, cidr_pton_v4, cidr_pton_v6, decode,
    mask_bytes, net_ntop, net_pton_v4,
};
use std::sync::Arc;

/// The component identity recorded for both types and every function.
pub const COMPONENT_ID: &str = "jed.example/inet";

/// The five containment/overlap operators, the functions behind them, and each one's commutator
/// (PostgreSQL's pg_operator: `<<` and `>>` commute, as do `<<=` and `>>=`; `&&` commutes with
/// itself).
const NETWORK_OPS: [(&str, &str, &str); 5] = [
    ("<<", "network_sub", ">>"),
    ("<<=", "network_subeq", ">>="),
    (">>", "network_sup", "<<"),
    (">>=", "network_supeq", "<<="),
    ("&&", "network_overlap", "&&"),
];

/// Add the `inet` and `cidr` types, their functions, casts, operators and the `inet_ops` GiST
/// operator class to `b`, under the one component [`COMPONENT_ID`]
/// ([`EnvironmentBuilder::component`]).
pub fn register(b: EnvironmentBuilder) -> Result<EnvironmentBuilder> {
    b.component(COMPONENT_ID, register_all)
}

fn register_all(mut b: EnvironmentBuilder) -> Result<EnvironmentBuilder> {
    // Both types are of PostgreSQL's network category I, and inet is its preferred type
    // (spec/design/host-types.md §2.4, §11).
    let inet = HostType::new(
        "inet",
        COMPONENT_ID,
        |text: &str| input(text, false),
        |body: &[u8]| output(body, false),
    )
    .with_category('I')
    .preferred();
    let cidr = HostType::new(
        "cidr",
        COMPONENT_ID,
        |text: &str| input(text, true),
        |body: &[u8]| output(body, true),
    )
    .with_category('I');
    // The kernels build their results from the types' handles, which resolve no type name per
    // value (spec/design/host-types.md §3 "Building a value").
    let types = functions::Types {
        inet: inet.handle(),
        cidr: cidr.handle(),
    };
    b = b.register_type(inet)?;
    b = b.register_type(cidr)?;
    for f in functions::functions(&types) {
        let id = format!("{COMPONENT_ID}/{}({})", f.name, f.args.join(","));
        let hf = HostFunction::new(f.name, f.args, f.result, f.kernel)
            .volatility(Volatility::Immutable)
            .component_id(id);
        b = b.register_function(hf)?;
    }
    for (source, target, func, ctx) in [
        ("cidr", "inet", "inet", CastContext::Implicit),
        ("inet", "cidr", "cidr", CastContext::Assignment),
        ("inet", "text", "text", CastContext::Explicit),
        ("cidr", "text", "text", CastContext::Explicit),
    ] {
        b = b.register_cast(HostCast::new(source, target, func, ctx))?;
    }
    // Each operator declares PostgreSQL's commutator for it. A commutator must be registered before
    // the operator naming it (registration then links the pair both ways), so the later of each pair
    // declares it: NETWORK_OPS lists << and <<= before >> and >>=, and && over (inet, cidr) follows
    // && over (cidr, inet), whose pair comes first; && over one type commutes with itself.
    let mut registered = std::collections::BTreeSet::new();
    for (left, right) in [
        ("inet", "inet"),
        ("cidr", "inet"),
        ("inet", "cidr"),
        ("cidr", "cidr"),
    ] {
        for (symbol, func, commutator) in NETWORK_OPS {
            let mut op = HostOperator::new(symbol, func, left, right);
            if registered.contains(&(commutator, right, left))
                || (commutator == symbol && left == right)
            {
                op = op.commutator(commutator);
            }
            b = b.register_operator(op)?;
            registered.insert((symbol, left, right));
        }
    }
    for op in [
        HostOperator::new("+", "inetpl", "inet", "i64"),
        HostOperator::new("+", "int8pl_inet", "i64", "inet").commutator("+"),
        HostOperator::new("-", "inetmi_int8", "inet", "i64"),
        HostOperator::new("-", "inetmi", "inet", "inet"),
    ] {
        b = b.register_operator(op)?;
    }
    for t in ["inet", "cidr"] {
        let mut operators = Vec::new();
        for right in ["inet", "cidr"] {
            for (symbol, _, _) in NETWORK_OPS {
                operators.push(HostGistOperator {
                    symbol: symbol.to_string(),
                    right: right.to_string(),
                });
            }
        }
        b = b.register_gist_opclass(
            t,
            HostGistOpclass {
                predicate_bounds: Vec::new(),
                ordering: Vec::new(),
                name: "inet_ops".to_string(),
                operators,
                leaf_key: Some(Arc::new(leaf_key)),
                union: Some(Arc::new(union)),
                canonical_union: true,
                consistent: Some(Arc::new(consistent)),
                // The type's own identity (builtin-registration.md §7 step 7c).
                component_id: String::new(),
                version: 0,
            },
        )?;
    }
    Ok(b)
}

// ---- input / output ---------------------------------------------------------------------------

/// `network_in`.
fn input(text: &str, is_cidr: bool) -> Result<Vec<u8>> {
    let typ = if is_cidr { "cidr" } else { "inet" };
    let src = text.as_bytes();
    let mut a = addr::Addr::default();
    let bits = if src.contains(&b':') {
        a.family = FAMILY_V6;
        cidr_pton_v6(src, &mut a.ip[..16])
    } else {
        a.family = FAMILY_V4;
        if is_cidr {
            cidr_pton_v4(src, &mut a.ip[..4])
        } else {
            net_pton_v4(src, &mut a.ip[..4])
        }
    };
    if bits < 0 || bits > a.maxbits() {
        return Err(EngineError::new(
            SqlState::InvalidTextRepresentation,
            format!("invalid input syntax for type {typ}: \"{text}\""),
        ));
    }
    if is_cidr && !address_ok(a.bytes(), bits) {
        return Err(EngineError::new(
            SqlState::InvalidTextRepresentation,
            format!("invalid cidr value: \"{text}\""),
        )
        .with_detail(Some("Value has bits set to right of mask.".to_string())));
    }
    a.bits = bits;
    Ok(a.body())
}

/// `network_out`.
fn output(body: &[u8], is_cidr: bool) -> String {
    let Some(a) = decode(body) else {
        return String::new();
    };
    let mut s = net_ntop(a.family, a.bytes(), a.bits);
    if is_cidr && !s.contains('/') {
        s.push_str(&format!("/{}", a.bits));
    }
    s
}

// ---- GiST opclass -----------------------------------------------------------------------------

// A bound is `family ‖ bits ‖ prefix`: the leading bits shared by every network under it, its bytes
// masked past bits. Family 0 (with bits 0) covers both families (host-types.md §11).

/// A row's bound: its own network.
fn leaf_key(body: &[u8]) -> Vec<u8> {
    match decode(body) {
        Some(a) => bound_of(a.family, a.bits, a.bytes()),
        None => vec![0, 0],
    }
}

fn bound_of(family: u8, bits: i32, ip: &[u8]) -> Vec<u8> {
    let n = ((bits + 7) / 8) as usize;
    let mut out = vec![family, bits as u8];
    out.extend_from_slice(&mask_bytes(&ip[..n], bits));
    out
}

/// The prefix two bounds share.
fn union(x: &[u8], y: &[u8]) -> Vec<u8> {
    if x.len() < 2 || y.len() < 2 || x[0] == 0 || y[0] == 0 || x[0] != y[0] {
        return vec![0, 0];
    }
    let n = (x[1] as i32).min(y[1] as i32);
    let n = bitncommon(&padded(&x[2..], n), &padded(&y[2..], n), n);
    bound_of(x[0], n, &padded(&x[2..], n))
}

/// `p` extended with zero bytes to hold `bits` bits.
fn padded(p: &[u8], bits: i32) -> Vec<u8> {
    let need = ((bits + 7) / 8) as usize;
    let mut out = p.to_vec();
    if out.len() < need {
        out.resize(need, 0);
    }
    out
}

/// Whether a row under `bound` could satisfy `row SYMBOL query` for any of the five operators:
/// same family, and bound and query agree on their first min(bound bits, query bits) bits.
fn consistent(bound: &[u8], _symbol: &str, query: &Value) -> bool {
    if bound.len() < 2 || bound[0] == 0 {
        return true;
    }
    let Some(q) = query.host_body().and_then(decode) else {
        return true;
    };
    if bound[0] != q.family {
        return false;
    }
    let n = (bound[1] as i32).min(q.bits);
    bitncmp(&padded(&bound[2..], n), q.bytes(), n) == 0
}
