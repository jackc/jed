//! Typed kernels (spec/design/builtin-registration.md §3.2 item 3; extensibility.md §4.2.8): a host
//! kernel reads its call's resolved static argument and result types through its context
//! ([`HostContext::arg_type`](crate::HostContext::arg_type),
//! [`result_type`](crate::HostContext::result_type)), as PostgreSQL's `get_fn_expr_argtype` and
//! `get_call_result_type` read a call's. A call's types are described once, when the call is
//! resolved — a concrete function's when it is registered, shared by every call — and the call node
//! points at the description, so a kernel call reads them without allocating. Mirrors impl/go
//! host_typeinfo.go.

use super::*;
use std::any::Any;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};

/// The kind of type a [`TypeInfo`] describes.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum TypeKind {
    /// The zero [`TypeInfo`]'s kind, and an argument whose type no context decided.
    Unknown,
    /// A scalar type: one of jed's own (`i64`, `text`, `uuid`, `inet`) or one a host registered;
    /// [`TypeInfo::component_id`] tells them apart.
    Scalar,
    /// An array type; [`TypeInfo::elem`] is its element type.
    Array,
    /// A range type; [`TypeInfo::elem`] is its subtype.
    Range,
    /// A composite (row) type: a table's row type, a `CREATE TYPE … AS (…)` type, or an anonymous
    /// `ROW(…)` (named `record`); [`TypeInfo::num_fields`], [`TypeInfo::field_name`] and
    /// [`TypeInfo::field_type`] read its fields.
    Composite,
    /// An enum type; [`TypeInfo::num_labels`] and [`TypeInfo::label`] read its labels in
    /// declaration order.
    Enum,
}

/// Describes one resolved SQL type, as a call's argument or result: its name, its kind and, for a
/// container, what it contains. A domain is described as its base type, which is how every resolver
/// sees a domain value. A type modifier (`numeric(10,2)`, `varchar(5)`) is not part of it, as it is
/// not part of PostgreSQL's `get_fn_expr_argtype`.
///
/// A `TypeInfo` is a read-only view of the call's description: its methods allocate nothing. The
/// default `TypeInfo` describes no type: its kind is [`TypeKind::Unknown`] and its name `unknown`.
#[derive(Clone, Copy, Default)]
pub struct TypeInfo<'a> {
    d: Option<&'a TypeDesc>,
}

/// A [`TypeInfo`]'s description, built from a resolved type when the call is resolved (or the
/// function registered), never per call.
#[derive(Clone, Debug)]
pub(crate) struct TypeDesc {
    kind: TypeKind,
    name: String,
    component_id: String,
    elem: Option<Box<TypeDesc>>,
    field_names: Vec<String>,
    field_types: Vec<TypeDesc>,
    labels: Vec<String>,
}

impl<'a> TypeInfo<'a> {
    /// The type's kind.
    pub fn kind(&self) -> TypeKind {
        self.d.map_or(TypeKind::Unknown, |d| d.kind)
    }

    /// The type's name as jed spells it: a scalar's canonical name (`i64`, `text`, `boolean`,
    /// `uuid`, a host type's registered name), `T[]` for an array of `T`, a range type's name
    /// (`i64range`), an enum's or a named composite's name, `record` for an anonymous `ROW(…)`, and
    /// `unknown` for the default `TypeInfo`.
    pub fn name(&self) -> &'a str {
        self.d.map_or("unknown", |d| d.name.as_str())
    }

    /// The component identity of the registration that defined a scalar type: the identity a host
    /// type was registered with, and `""` for jed's own types (the reserved component). `""` for
    /// every other kind.
    pub fn component_id(&self) -> &'a str {
        self.d.map_or("", |d| d.component_id.as_str())
    }

    /// An array's element type or a range's subtype; the default `TypeInfo` for any other kind.
    pub fn elem(&self) -> TypeInfo<'a> {
        TypeInfo {
            d: self.d.and_then(|d| d.elem.as_deref()),
        }
    }

    /// A composite type's field count; 0 for any other kind.
    pub fn num_fields(&self) -> usize {
        self.d.map_or(0, |d| d.field_names.len())
    }

    /// The name of a composite type's field `i` (0-based, in declaration order). Panics when `i` is
    /// out of range, as an index expression does.
    pub fn field_name(&self, i: usize) -> &'a str {
        &self.desc().field_names[i]
    }

    /// The type of a composite type's field `i` (0-based). Panics when `i` is out of range.
    pub fn field_type(&self, i: usize) -> TypeInfo<'a> {
        TypeInfo {
            d: Some(&self.desc().field_types[i]),
        }
    }

    /// An enum type's label count; 0 for any other kind.
    pub fn num_labels(&self) -> usize {
        self.d.map_or(0, |d| d.labels.len())
    }

    /// An enum type's label `i` (0-based, in declaration order). Panics when `i` is out of range.
    pub fn label(&self, i: usize) -> &'a str {
        &self.desc().labels[i]
    }

    fn desc(&self) -> &'a TypeDesc {
        self.d
            .expect("jed: TypeInfo: the default TypeInfo describes no type")
    }

    pub(crate) fn of(d: &'a TypeDesc) -> TypeInfo<'a> {
        TypeInfo { d: Some(d) }
    }
}

impl std::fmt::Debug for TypeInfo<'_> {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "TypeInfo({:?} {})", self.kind(), self.name())
    }
}

/// `t`'s description (at resolve or registration, never per call).
pub(crate) fn describe_type(t: &ResolvedType) -> TypeDesc {
    let mut d = TypeDesc {
        kind: TypeKind::Scalar,
        name: t.type_name(),
        component_id: String::new(),
        elem: None,
        field_names: Vec::new(),
        field_types: Vec::new(),
        labels: Vec::new(),
    };
    match t {
        ResolvedType::Null => d.kind = TypeKind::Unknown,
        // A host type's registered identity; "" for jed's own preloaded types (uuid, bytea, …),
        // the reserved component (extensibility.md §4.2.8).
        ResolvedType::Host(h) if !h.preloaded() => d.component_id = h.component_id.clone(),
        ResolvedType::Array(e) => {
            d.kind = TypeKind::Array;
            d.elem = Some(Box::new(describe_type(e)));
        }
        ResolvedType::Range(e) => {
            d.kind = TypeKind::Range;
            d.elem = Some(Box::new(describe_type(e)));
        }
        ResolvedType::Composite(c) => {
            d.kind = TypeKind::Composite;
            for (name, ft) in &c.fields {
                d.field_names.push(name.clone());
                d.field_types.push(describe_type(ft));
            }
        }
        ResolvedType::Enum(e) => {
            d.kind = TypeKind::Enum;
            d.labels = e.labels().iter().map(|l| l.label.clone()).collect();
        }
        _ => {}
    }
    d
}

/// A call's argument types (one per argument the kernel receives) and result type, as its kernel's
/// context reads them. A concrete function's is built at registration and shared by every call of
/// it ([`HostFunction`](crate::HostFunction)'s `static_types`); a generic call's at resolve.
#[derive(Debug)]
pub(crate) struct HostCallTypes {
    pub(crate) args: Vec<TypeDesc>,
    pub(crate) result: TypeDesc,
}

impl HostCallTypes {
    /// The description of a call whose kernel arguments are of types `args` and whose result is of
    /// type `result`.
    pub(crate) fn of(args: &[ResolvedType], result: &ResolvedType) -> HostCallTypes {
        HostCallTypes {
            args: args.iter().map(describe_type).collect(),
            result: describe_type(result),
        }
    }
}

/// What a host call gives its kernel's context beyond the registration, on its call node
/// ([`RExpr::HostFunc`]'s `info`): the call's types (a generic call's own, or a concrete function's
/// shared ones), whether the VARIADIC keyword passed the variadic parameter as an array, and the
/// call's prepared state (executor/host_prepare.rs). A concrete call with none of these has no
/// `info`: its context reads the function's shared types.
#[derive(Clone, Debug)]
pub(crate) struct HostCallInfo {
    pub(crate) types: Arc<HostCallTypes>,
    pub(crate) variadic: bool,
    pub(crate) prep: Option<Arc<HostPrepared>>,
}

/// One call's prepare outcome, kept on its call node (shared by every copy of the node): the state,
/// or the hook's error, the units the hook charged, and whether they were charged to the statement
/// yet (the one-shot flag of the first evaluation, as a precompiled regex's `compile_charged`).
pub(crate) struct HostPrepared {
    pub(crate) state: Option<Arc<dyn Any + Send + Sync>>,
    pub(crate) err: Option<EngineError>,
    pub(crate) units: i64,
    pub(crate) charged: AtomicBool,
}

impl std::fmt::Debug for HostPrepared {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("HostPrepared")
            .field("err", &self.err)
            .field("units", &self.units)
            .finish()
    }
}

impl HostPrepared {
    /// Charge the call's prepare to the statement's meter at the call's first evaluation, guard,
    /// and return the prepare's error (every evaluation of a call whose prepare failed fails with
    /// it).
    pub(crate) fn settle(&self, m: &mut Meter) -> Result<()> {
        if !self.charged.swap(true, Ordering::Relaxed) {
            m.charge(self.units);
            m.guard()?;
        }
        match &self.err {
            Some(e) => Err(e.clone()),
            None => Ok(()),
        }
    }

    /// Whether the prepare has been charged (fold restores it when the fold is not taken).
    pub(crate) fn charged(&self) -> bool {
        self.charged.load(Ordering::Relaxed)
    }

    pub(crate) fn set_charged(&self, charged: bool) {
        self.charged.store(charged, Ordering::Relaxed);
    }
}

/// The view of a call a kernel's context reads: its types, its VARIADIC-keyword flag and its
/// prepared state — the call node's `info`, or the function's shared types for a call without one.
#[derive(Clone, Copy, Default)]
pub(crate) struct HostCallView<'a> {
    pub(crate) types: Option<&'a HostCallTypes>,
    pub(crate) variadic: bool,
    pub(crate) prepared: Option<&'a (dyn Any + Send + Sync)>,
}

impl<'a> HostCallView<'a> {
    /// The view of a call of `f` whose node carries `info`.
    pub(crate) fn of(
        f: &'a crate::extension::HostFunction,
        info: Option<&'a HostCallInfo>,
    ) -> HostCallView<'a> {
        match info {
            Some(i) => HostCallView {
                types: Some(&i.types),
                variadic: i.variadic,
                prepared: i.prep.as_ref().and_then(|p| p.state.as_deref()),
            },
            None => HostCallView {
                types: f.static_types.as_deref(),
                variadic: false,
                prepared: None,
            },
        }
    }
}
