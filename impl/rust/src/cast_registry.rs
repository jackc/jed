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
            let (Some(from), Some(to)) = (
                ScalarType::from_name(row.from),
                ScalarType::from_name(row.to),
            ) else {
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
            m.insert((from.canonical_name(), to.canonical_name()), context);
        }
        m
    })
}

/// The preloaded entry for the pair (`source`, `target`), if casts.toml lists one: the registry of
/// an environment that registers no casts.
pub(crate) fn preloaded_cast(source: &SigType, target: &SigType) -> Option<CastEntry<'static>> {
    let (SigType::Scalar(s), SigType::Scalar(t)) = (source, target) else {
        return None;
    };
    preloaded_casts()
        .get(&(s.canonical_name(), t.canonical_name()))
        .map(|&context| CastEntry {
            context,
            host: None,
        })
}

/// Whether the pair (`source`, `target`) has a preloaded entry.
pub(crate) fn has_preloaded_cast(source: &SigType, target: &SigType) -> bool {
    preloaded_cast(source, target).is_some()
}

/// Whether `t` is a built-in scalar type, the preloaded ones (`uuid`, `bytea`) included: every
/// preloaded type's signature is its family scalar (host-types.md §2.2).
pub(crate) fn is_builtin_cast_sig(t: &SigType) -> bool {
    !t.is_host()
}

impl HostTypeRegistry {
    /// The registry's entry for the pair (`source`, `target`), if the pair has one: a registered
    /// cast, else casts.toml's entry. A registered cast never shares a pair with a preloaded one
    /// (registration refuses it, `42710`).
    pub(crate) fn lookup_cast(&self, source: &SigType, target: &SigType) -> Option<CastEntry<'_>> {
        if let Some(c) = self.cast(source, target) {
            return Some(CastEntry {
                context: c.context,
                host: Some(c),
            });
        }
        preloaded_cast(source, target)
    }

    /// Whether a registered cast between two built-in types targets `target`: the only case the
    /// explicit cast's probe ([`resolve_builtin_registered_cast`]) runs.
    ///
    /// [`resolve_builtin_registered_cast`]: crate::executor::resolve_builtin_registered_cast
    pub(crate) fn casts_builtin_into(&self, target: ScalarType) -> bool {
        self.builtin_cast_targets.contains(&target)
    }

    /// Whether any registered cast is between two built-in types.
    pub(crate) fn casts_between_builtins(&self) -> bool {
        !self.builtin_cast_targets.is_empty()
    }
}
