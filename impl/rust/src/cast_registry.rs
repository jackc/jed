//! The cast registry (spec/design/layout-classes.md §13.9, §14 item 12): every environment holds one
//! entry per (source, target) pair of scalar types that has a cast. Its preloaded entries are the
//! rows of spec/types/casts.toml ([`CAST_ROWS`], generated), entered before any host registration as
//! preloaded types are; a preloaded entry's function is jed's intrinsic for the pair, built by the
//! cast resolution's per-target code. A registered entry is a host cast (host-types.md §5.2), its
//! function a registered host function. Lookups happen when a statement is resolved, never per value.

use std::collections::HashMap;
use std::sync::OnceLock;

use crate::host_type::{CastContext, HostCastEntry, HostTypeRegistry, SigType};
use crate::operators::CAST_ROWS;
use crate::types::ScalarType;

/// One entry of the cast registry: the context it applies in and, for a registered cast, the host
/// cast (`None` for a preloaded entry).
#[derive(Clone, Copy, Debug)]
pub(crate) struct CastEntry<'a> {
    pub(crate) context: CastContext,
    pub(crate) host: Option<&'a HostCastEntry>,
}

impl CastEntry<'_> {
    /// Whether this is an entry of casts.toml, whose function is jed's intrinsic for the pair.
    pub(crate) fn preloaded(&self) -> bool {
        self.host.is_none()
    }

    /// Whether the cast applies in `ctx`: an implicit cast applies in every context, an assignment
    /// cast in the assignment and explicit ones, an explicit cast in the explicit one.
    pub(crate) fn applies_in(&self, ctx: CastContext) -> bool {
        context_rank(self.context) >= context_rank(ctx)
    }
}

/// The contexts' order: explicit < assignment < implicit.
fn context_rank(c: CastContext) -> u8 {
    match c {
        CastContext::Explicit => 0,
        CastContext::Assignment => 1,
        CastContext::Implicit => 2,
    }
}

/// casts.toml as registry entries, keyed by the pair's canonical names, shared by every
/// environment's registry.
fn preloaded_casts() -> &'static HashMap<(&'static str, &'static str), CastContext> {
    static PRELOADED: OnceLock<HashMap<(&'static str, &'static str), CastContext>> =
        OnceLock::new();
    PRELOADED.get_or_init(|| {
        let mut m = HashMap::with_capacity(CAST_ROWS.len());
        for row in CAST_ROWS {
            let (Some(from), Some(to)) = (builtin_cast_name(row.from), builtin_cast_name(row.to))
            else {
                panic!(
                    "casts.toml names an unknown type: {} -> {}",
                    row.from, row.to
                );
            };
            let context = match row.context {
                "explicit" => CastContext::Explicit,
                "assignment" => CastContext::Assignment,
                "implicit" => CastContext::Implicit,
                other => panic!("casts.toml names an unknown context: {other}"),
            };
            m.insert((from, to), context);
        }
        m
    })
}

/// The canonical name of the built-in type `name` names (a scalar member's, or a scalarless
/// built-in's: builtin-registration.md §3.6 item 5), the key of its casts.toml entries.
fn builtin_cast_name(name: &str) -> Option<&'static str> {
    if let Some(s) = ScalarType::from_name(name) {
        return Some(s.canonical_name());
    }
    crate::host_type::scalarless_builtin_named(name).map(|e| e.name.as_str())
}

/// A signature type's casts.toml key: a scalar member's canonical name, or a scalarless built-in's
/// name; `None` for a host-registered type.
fn sig_cast_name(t: &SigType) -> Option<&str> {
    match t {
        SigType::Scalar(s) => Some(s.canonical_name()),
        SigType::Host(h) => crate::host_type::scalarless_builtin_named(&h.name)
            .is_some()
            .then_some(h.name.as_str()),
    }
}

/// The preloaded entry for the pair (`source`, `target`), if casts.toml lists one: the registry of
/// an environment that registers no casts.
pub(crate) fn preloaded_cast(source: &SigType, target: &SigType) -> Option<CastEntry<'static>> {
    let (Some(s), Some(t)) = (sig_cast_name(source), sig_cast_name(target)) else {
        return None;
    };
    preloaded_casts().get(&(s, t)).map(|&context| CastEntry {
        context,
        host: None,
    })
}

/// Whether `t` is a built-in type, the scalarless ones (`uuid`, `bytea`, whose signature is their
/// entry: builtin-registration.md §3.6 item 5) included.
pub(crate) fn is_builtin_cast_sig(t: &SigType) -> bool {
    sig_cast_name(t).is_some()
}

impl HostTypeRegistry {
    /// The registry's entry for the pair (`source`, `target`), if the pair has one: a registered
    /// cast, else casts.toml's entry. A registered cast never shares a pair with a preloaded one: one
    /// of its types is a host type (cast ownership, builtin-registration.md D1).
    pub(crate) fn lookup_cast(&self, source: &SigType, target: &SigType) -> Option<CastEntry<'_>> {
        if let Some(c) = self.cast(source, target) {
            return Some(CastEntry {
                context: c.context,
                host: Some(c),
            });
        }
        preloaded_cast(source, target)
    }
}
