//! Function definitions (spec/design/builtin-registration.md D12, step D12a): `CREATE FUNCTION …
//! LANGUAGE internal AS 'kernel'` binds a SQL signature in a database to a kernel of the environment
//! (kernel_registry.rs). A definition is a catalog object written to the file (format.md *Function
//! entry*); its kernel is code and is not. A database's view of the host registry is the
//! environment's preloaded functions followed by its definitions, bound to their kernels
//! ([`Snapshot::func_registry`]): the preloaded tier resolves first, and a definition changes how a
//! call resolves only by a strictly cheaper match (D1, D12 item 4). Mirrors impl/go/funcdef.go.

use super::*;
use crate::ast::DefaultDef;
use crate::extension::{ExtensionRegistry, HostFunction, Kernel as Code, Volatility};
use crate::host_type::DeclaredType;
use crate::kernel_registry::{ContractSlot, KernelEntry, KernelSlotKind, kernel_component};
use crate::kernels_gen::EngineKernelRow;
use crate::layout_gen::LayoutClass;
use std::sync::{Arc, OnceLock};

/// One parameter of a function definition.
#[derive(Clone, PartialEq, Eq, Debug)]
pub(crate) struct FuncParam {
    /// The parameter's name (`""` for none).
    pub(crate) name: String,
    /// The parameter's type as the definition stores it: jed's canonical spelling of a built-in type
    /// (`i64`, `text[]`, `i32range`), a database type's name (an enum, composite, domain or table
    /// row type), or a pseudo-type (`anyelement`, `any`). A type modifier is not part of a
    /// signature.
    pub(crate) ty: String,
    pub(crate) variadic: bool,
    /// The DEFAULT expression: its text persists, and it is evaluated where a call omits the
    /// argument.
    pub(crate) default: Option<DefaultDef>,
}

/// A function definition (the catalog object).
#[derive(Clone, PartialEq, Eq, Debug)]
pub(crate) struct FuncDef {
    pub(crate) name: String,
    pub(crate) params: Vec<FuncParam>,
    /// The result type's stored spelling: the type, or the type a set is of (SETOF t, `record` for
    /// SETOF record); `""` for RETURNS TABLE, whose `columns` hold the row.
    pub(crate) result: String,
    /// A set-returning definition (RETURNS SETOF t or TABLE(…), host_srf.rs); `columns` are a
    /// RETURNS TABLE definition's columns, each a name and a type's stored spelling.
    pub(crate) set: bool,
    pub(crate) columns: Option<Vec<FuncParam>>,
    /// A window function (CREATE FUNCTION … WINDOW, host_window.rs), bound to a window kernel.
    pub(crate) window: bool,
    /// The kernel's name: `int64_add` for one of jed's, `myapp.status_label` for a host's.
    pub(crate) kernel: String,
    /// The kernel's version when the definition was created (D5): a host kernel registered at
    /// another version leaves the function uncallable.
    pub(crate) version: u32,
}

impl FuncDef {
    /// The definition's argument types, comma-separated: with the name, what makes it unique
    /// (PostgreSQL's identity arguments).
    pub(crate) fn identity(&self) -> String {
        let parts: Vec<&str> = self.params.iter().map(|p| p.ty.as_str()).collect();
        parts.join(",")
    }

    /// The definition's catalog key: `name(identity)`.
    pub(crate) fn key(&self) -> String {
        format!("{}({})", self.name, self.identity())
    }

    /// The definition as messages name it: `name(type, type)`.
    pub(crate) fn display(&self) -> String {
        let parts: Vec<&str> = self.params.iter().map(|p| p.ty.as_str()).collect();
        format!("{}({})", self.name, parts.join(", "))
    }

    /// The parameter list as CREATE FUNCTION writes it: `[VARIADIC] [name] type [DEFAULT expr]`,
    /// comma-separated.
    pub(crate) fn arguments(&self) -> String {
        let parts: Vec<String> = self
            .params
            .iter()
            .map(|p| {
                let mut b = String::new();
                if p.variadic {
                    b.push_str("VARIADIC ");
                }
                if !p.name.is_empty() {
                    b.push_str(&p.name);
                    b.push(' ');
                }
                b.push_str(&p.ty);
                if let Some(d) = &p.default {
                    b.push_str(" DEFAULT ");
                    b.push_str(&d.text);
                }
                b
            })
            .collect();
        parts.join(", ")
    }

    /// The result as CREATE FUNCTION writes it after RETURNS: the type, SETOF the type, or
    /// TABLE(name type, …).
    pub(crate) fn returns(&self) -> String {
        match &self.columns {
            Some(cols) => {
                let parts: Vec<String> = cols
                    .iter()
                    .map(|c| format!("{} {}", c.name, c.ty))
                    .collect();
                format!("TABLE({})", parts.join(", "))
            }
            None if self.set => format!("SETOF {}", self.result),
            None => self.result.clone(),
        }
    }

    /// PostgreSQL's prorettype of the definition, which OR REPLACE keeps: the result type (the type
    /// a set is of), a one-column TABLE's column type, or `record` for a wider TABLE.
    pub(crate) fn return_type(&self) -> &str {
        match &self.columns {
            Some(cols) if cols.len() == 1 => &cols[0].ty,
            Some(_) => "record",
            None => &self.result,
        }
    }

    /// The definition's kind (D10): set-returning, a window function, or scalar.
    pub(crate) fn kind(&self) -> FuncKind {
        if self.set {
            FuncKind::SetReturning
        } else if self.window {
            FuncKind::Window
        } else {
            FuncKind::Scalar
        }
    }

    /// A CREATE FUNCTION statement that recreates the definition (jed_functions' definition
    /// column, introspection.md §5.6).
    pub(crate) fn create_statement(&self) -> String {
        format!(
            "CREATE FUNCTION {}({}) RETURNS {} LANGUAGE internal{} AS '{}'",
            self.name,
            self.arguments(),
            self.returns(),
            if self.window { " WINDOW" } else { "" },
            self.kernel.replace('\'', "''")
        )
    }
}

/// The catalog key of a definition of `name` over `types`.
pub(crate) fn func_def_key(name: &str, types: &[String]) -> String {
    format!("{name}({})", types.join(","))
}

/// A stored type spelling split into its base and whether it names an array.
pub(crate) fn cut_array_suffix(t: &str) -> (&str, bool) {
    match t.strip_suffix("[]") {
        Some(b) => (b, true),
        None => (t, false),
    }
}

/// A snapshot's cached view of the host registry with its definitions (`func_registry`): shared by
/// the snapshot's clones, replaced (empty) by every catalog change (`bump_cat_gen`). The `usize` is
/// the address of the environment registry it was built over.
#[derive(Clone, Default)]
pub(crate) struct FnRegCell(Arc<OnceLock<(usize, Arc<ExtensionRegistry>)>>);

impl Snapshot {
    /// Add or replace a function definition.
    pub(crate) fn put_function(&mut self, d: FuncDef) {
        self.bump_cat_gen();
        Arc::make_mut(&mut self.functions).insert(d.key(), Arc::new(d));
    }

    /// Remove the function definition of `key`.
    pub(crate) fn remove_function(&mut self, key: &str) {
        self.bump_cat_gen();
        Arc::make_mut(&mut self.functions).remove(key);
    }

    /// The definition of `key`.
    pub(crate) fn function_def(&self, key: &str) -> Option<&Arc<FuncDef>> {
        self.functions.get(key)
    }

    /// Every function definition in ascending key byte order (CLAUDE.md §8).
    pub(crate) fn functions_sorted(&self) -> Vec<&Arc<FuncDef>> {
        self.functions.values().collect()
    }

    /// How many function definitions the snapshot holds.
    pub(crate) fn function_count(&self) -> usize {
        self.functions.len()
    }

    /// The definitions of `name`, in key order.
    pub(crate) fn functions_named(&self, name: &str) -> Vec<&Arc<FuncDef>> {
        self.functions.values().filter(|d| d.name == name).collect()
    }

    /// The definitions whose signature names type `name` (or an array of it).
    pub(crate) fn functions_naming_type(&self, name: &str) -> Vec<&Arc<FuncDef>> {
        let names = |t: &str| cut_array_suffix(t).0 == name;
        self.functions
            .values()
            .filter(|d| {
                names(&d.result)
                    || d.params.iter().any(|p| names(&p.ty))
                    || d.columns.iter().flatten().any(|c| names(&c.ty))
            })
            .collect()
    }

    /// The definitions naming table `name`'s row type: those naming the name, when no type or
    /// domain of the name shadows the table (`func_type_spelling`'s order).
    pub(crate) fn table_row_type_functions(&self, name: &str) -> Vec<&Arc<FuncDef>> {
        if self.table(name).is_none()
            || self.domain(name).is_some()
            || self.user_type(name).is_some()
        {
            return Vec::new();
        }
        self.functions_naming_type(name)
    }

    /// The stored spelling of a declared type: the canonical name of a built-in type, a database
    /// type's own name, or a pseudo-type's; arrays take one `[]` whatever their declared
    /// dimensions, as PostgreSQL's do. A modifier is dropped, as PostgreSQL drops it from a
    /// signature. An unknown name is 42704.
    pub(crate) fn func_type_spelling(&self, name: &str, array: bool) -> Result<String> {
        let mut name = name;
        let mut array = array;
        while let Some(b) = name.strip_suffix("[]") {
            name = b;
            array = true;
        }
        if is_polymorphic_type_name(name) {
            if array {
                return Err(EngineError::new(
                    SqlState::UndefinedObject,
                    format!("type {name}[] does not exist"),
                ));
            }
            return Ok(name.to_string());
        }
        let suffix = if array { "[]" } else { "" };
        if self.domain(name).is_some() {
            return Ok(format!("{name}{suffix}"));
        }
        if let Some(st) = ScalarType::from_name(name) {
            return Ok(format!("{}{suffix}", resolved_type_of(st).type_name()));
        }
        if let Some(e) = crate::host_type::scalarless_builtin_named(name) {
            return Ok(format!("{}{suffix}", e.name));
        }
        if crate::range::range_by_name(name).is_some() {
            return Ok(format!("{name}{suffix}"));
        }
        if self.user_type(name).is_some() {
            return Ok(format!("{name}{suffix}"));
        }
        if self.table(name).is_some() {
            // A table's row type (D12 item 1), a composite of the table's columns.
            if array {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    format!(
                        "an array of table {name}'s row type in a function signature is not supported"
                    ),
                ));
            }
            return Ok(name.to_string());
        }
        Err(EngineError::new(
            SqlState::UndefinedObject,
            format!("type {name} does not exist"),
        ))
    }

    /// Resolve a stored spelling against the database (42704 for a type that no longer exists).
    pub(crate) fn func_type(&self, text: &str) -> Result<FuncBoundType> {
        let mut out = FuncBoundType {
            text: text.to_string(),
            pseudo: None,
            rt: ResolvedType::Null,
            domain: None,
            domain_array: false,
            table: None,
            dt: None,
            set: false,
            record: false,
            columns: None,
        };
        if let Some(k) = polymorphic_slot_kind(text) {
            out.pseudo = Some(k);
            return Ok(out);
        }
        let (base, array) = cut_array_suffix(text);
        let missing = || {
            EngineError::new(
                SqlState::UndefinedObject,
                format!("type {base} does not exist"),
            )
        };
        let mut dt = if let Some(d) = self.domain(base) {
            out.domain = Some(base.to_string());
            out.domain_array = array;
            d.ty.clone()
        } else if let Some(t) = Type::builtin_named(base) {
            t
        } else if let Some(r) = crate::range::range_by_name(base) {
            Type::Range(Box::new(Type::Scalar(crate::range::element_scalar(r))))
        } else if let Some(ut) = self.user_type(base) {
            ut
        } else if let Some(t) = self.table(base).filter(|_| !array) {
            out.table = Some(base.to_string());
            table_row_type(t)
        } else {
            return Err(missing());
        };
        if array {
            dt = Type::Array(Box::new(dt));
        }
        out.rt = resolved_type_of_snap(&dt, self);
        out.dt = Some(dt);
        Ok(out)
    }

    /// A definition's types: its arguments' and its result's.
    pub(crate) fn bound_signature(
        &self,
        d: &FuncDef,
    ) -> Result<(Vec<FuncBoundType>, FuncBoundType)> {
        let mut args = Vec::with_capacity(d.params.len());
        for p in &d.params {
            args.push(self.func_type(&p.ty)?);
        }
        if let Some(cols) = &d.columns {
            let mut res = FuncBoundType::set_of("");
            let mut bound = Vec::with_capacity(cols.len());
            for c in cols {
                bound.push((c.name.clone(), self.func_type(&c.ty)?));
            }
            res.columns = Some(bound);
            return Ok((args, res));
        }
        if d.set && d.result == "record" {
            let mut res = FuncBoundType::set_of("record");
            res.record = true;
            return Ok((args, res));
        }
        let mut res = self.func_type(&d.result)?;
        res.set = d.set;
        Ok((args, res))
    }

    /// Definition `d`'s registry entry in this database: bound to its kernel, or unavailable (a call
    /// fails with XX002) when the environment lacks the kernel or registers another version. `None`
    /// when its types no longer resolve.
    pub(crate) fn bind_func_def(
        &self,
        reg: &ExtensionRegistry,
        d: &Arc<FuncDef>,
    ) -> Option<HostFunction> {
        let (args, result) = self.bound_signature(d).ok()?;
        let k = lookup_kernel(reg, &d.kernel);
        let reason = match &k {
            FuncKernel::Missing => Some(format!("kernel {} is not registered", d.kernel)),
            k if k.version() != d.version => Some(format!(
                "the database was written with kernel {} version {}, but version {} is registered",
                d.kernel,
                d.version,
                k.version()
            )),
            k if k.check_contract(&d.name, &args, &result, d.window).is_err() => Some(format!(
                "the registered kernel {} no longer accepts its signature",
                d.kernel
            )),
            _ => None,
        };
        match func_entry_of(reg, d, &args, &result, &k, reason.clone()) {
            Ok(e) => Some(e),
            Err(err) if reason.is_none() => {
                func_entry_of(reg, d, &args, &result, &k, Some(err.message.clone())).ok()
            }
            Err(_) => None,
        }
    }

    /// The database's view of the host registry `base`: `base` itself when it has no definitions,
    /// else `base`'s preloaded functions followed by its function definitions in key order (ids
    /// from `base.file_base`), then its operator, aggregate and cast definitions bound after the
    /// preloaded ones ([`Snapshot::bind_definitions`]), built once per catalog generation.
    pub(crate) fn func_registry<'a>(
        &'a self,
        base: &'a Arc<ExtensionRegistry>,
    ) -> &'a ExtensionRegistry {
        if !self.has_definitions() {
            return base;
        }
        let key = Arc::as_ptr(base) as usize;
        let (k, r) = self.fn_reg.0.get_or_init(|| {
            let defs: Vec<HostFunction> = self
                .functions
                .values()
                .filter_map(|d| self.bind_func_def(base, d))
                .collect();
            let mut r = base.with_definitions(defs);
            // The operators, aggregates and casts follow, bound to the functions above
            // (opdef.rs).
            self.bind_definitions(&mut r);
            (key, Arc::new(r))
        });
        if *k == key { r } else { base }
    }
}

/// The row type of table `t`: an anonymous record of its columns, by name and type, as a whole-row
/// reference of `t` is typed (composite.md §10.4).
pub(crate) fn table_row_type(t: &Table) -> Type {
    Type::Record(
        t.columns
            .iter()
            .map(|c| (c.name.to_string(), c.ty.clone()))
            .collect(),
    )
}

/// [`resolved_type_of_col`] against a snapshot's type catalog.
fn resolved_type_of_snap(ty: &Type, snap: &Snapshot) -> ResolvedType {
    match ty {
        Type::Scalar(s) => resolved_type_of(*s),
        Type::Composite(r) => match snap.composite_type(&r.name) {
            Some(def) => ResolvedType::Composite(Box::new(CompositeRType {
                name: Some(def.name.clone()),
                fields: def
                    .fields
                    .iter()
                    .map(|f| (f.name.clone(), resolved_type_of_snap(&f.ty, snap)))
                    .collect(),
            })),
            None => ResolvedType::Null,
        },
        Type::Array(elem) => ResolvedType::Array(Box::new(resolved_type_of_snap(elem, snap))),
        Type::Range(elem) => ResolvedType::Range(Box::new(resolved_type_of_snap(elem, snap))),
        Type::Enum(r) => match snap.enum_type(&r.name) {
            Some(e) => ResolvedType::Enum(e.clone()),
            None => ResolvedType::Null,
        },
        Type::Host(h) => ResolvedType::Host(h.entry_or_placeholder()),
        Type::Record(fields) => ResolvedType::Composite(Box::new(CompositeRType {
            name: None,
            fields: fields
                .iter()
                .map(|(name, ty)| (name.clone(), resolved_type_of_snap(ty, snap)))
                .collect(),
        })),
    }
}

// ---- types --------------------------------------------------------------------------------------

/// One type of a definition's signature, resolved against the database.
#[derive(Clone)]
pub(crate) struct FuncBoundType {
    /// The stored spelling ([`FuncParam::ty`]).
    pub(crate) text: String,
    /// A polymorphic pseudo-type or `"any"`: its slot kind.
    pub(crate) pseudo: Option<GenSlotKind>,
    /// A concrete type (a domain's erased base).
    pub(crate) rt: ResolvedType,
    /// The domain the type names (or, with `domain_array`, the element domain of the array it
    /// names).
    pub(crate) domain: Option<String>,
    pub(crate) domain_array: bool,
    /// The table whose row type the type names (D12 item 1).
    pub(crate) table: Option<String>,
    /// The declared type (a domain's base, an array's element type wrapped), for a concrete type.
    pub(crate) dt: Option<Type>,
    /// A set-returning definition's result (host_srf.rs): of the type above (SETOF t), of record
    /// (SETOF record; `record`), or of the named columns (RETURNS TABLE; `columns`).
    pub(crate) set: bool,
    pub(crate) record: bool,
    pub(crate) columns: Option<Vec<(String, FuncBoundType)>>,
}

impl FuncBoundType {
    /// A set-returning result with no one type (SETOF record, RETURNS TABLE), spelled `text`.
    fn set_of(text: &str) -> FuncBoundType {
        FuncBoundType {
            text: text.to_string(),
            pseudo: None,
            rt: ResolvedType::Null,
            domain: None,
            domain_array: false,
            table: None,
            dt: None,
            set: true,
            record: false,
            columns: None,
        }
    }

    /// A set-returning result's output shape.
    pub(crate) fn set_form(&self) -> HostSetForm {
        if self.columns.is_some() {
            HostSetForm::Table
        } else if self.record {
            HostSetForm::Record
        } else {
            HostSetForm::SetOf
        }
    }

    /// A RETURNS TABLE result's columns as an anonymous composite.
    pub(crate) fn row(&self) -> ResolvedType {
        ResolvedType::Composite(Box::new(CompositeRType {
            name: None,
            fields: self
                .columns
                .iter()
                .flatten()
                .map(|(n, c)| (n.clone(), c.rt.clone()))
                .collect(),
        }))
    }

    /// The layout class of a concrete scalar or host type.
    fn class(&self) -> Option<LayoutClass> {
        if self.pseudo.is_some() {
            return None;
        }
        if let ResolvedType::Host(e) = &self.rt {
            return Some(e.class());
        }
        resolved_to_scalar(&self.rt).map(|st| st.layout().class)
    }

    /// The type as a host signature slot: a pseudo-type's slot, one scalar or host type, or a
    /// container or database type (exact, matched by type equality).
    pub(crate) fn slot(&self) -> GenSlot {
        if let Some(k) = self.pseudo {
            return GenSlot::of_kind(k);
        }
        if let Some(sig) = sig_of_resolved(&self.rt) {
            return GenSlot::exact(sig);
        }
        GenSlot {
            ctype: Some(self.rt.clone()),
            ..GenSlot::of_kind(GenSlotKind::Exact)
        }
    }
}

/// The type a contract's exact slot names.
fn contract_type(hosts: &crate::host_type::HostTypeRegistry, sl: &GenSlot) -> ResolvedType {
    match &sl.ctype {
        Some(t) => t.clone(),
        None => hosts_resolved(hosts, &sl.sig),
    }
}

/// Whether a contract type slot admits a definition's type: an exact slot the same type; a family
/// slot a member; a polymorphic slot the same pseudo-type or a concrete type it could bind; "any"
/// every type.
fn slot_admits_bound(
    hosts: &crate::host_type::HostTypeRegistry,
    sl: &GenSlot,
    t: &FuncBoundType,
) -> bool {
    if sl.kind == GenSlotKind::Any {
        return true;
    }
    if let Some(k) = t.pseudo {
        return sl.kind == k;
    }
    match sl.kind {
        GenSlotKind::Exact => t.rt == contract_type(hosts, sl),
        GenSlotKind::Family => family_matches(sl.family, &t.rt),
        GenSlotKind::AnyElement | GenSlotKind::AnyCompatible => true,
        GenSlotKind::AnyArray | GenSlotKind::AnyCompatibleArray => {
            matches!(t.rt, ResolvedType::Array(_))
        }
        GenSlotKind::AnyRange => matches!(t.rt, ResolvedType::Range(_)),
        GenSlotKind::AnyEnum => matches!(t.rt, ResolvedType::Enum(_)),
        GenSlotKind::Any => true,
    }
}

impl ContractSlot {
    /// Whether a definition's bound type `t` meets the slot (builtin-registration.md D12 item 2): a
    /// domain meets a slot its base meets, unless the slot is a domain shape.
    pub(crate) fn admits(
        &self,
        hosts: &crate::host_type::HostTypeRegistry,
        t: &FuncBoundType,
    ) -> bool {
        match self.kind {
            KernelSlotKind::Type => slot_admits_bound(hosts, &self.slot, t),
            KernelSlotKind::Class => t.class() == Some(self.class),
            KernelSlotKind::Enum => {
                if t.pseudo.is_some() {
                    return false;
                }
                let ResolvedType::Enum(e) = &t.rt else {
                    return false;
                };
                let labels = e.labels();
                labels.len() == self.labels.len()
                    && labels.iter().zip(&self.labels).all(|(l, w)| &l.label == w)
            }
            KernelSlotKind::Composite => {
                if t.pseudo.is_some() {
                    return false;
                }
                let ResolvedType::Composite(c) = &t.rt else {
                    return false;
                };
                if (c.name.is_none() && t.table.is_none()) || c.fields.len() != self.fields.len() {
                    return false;
                }
                c.fields
                    .iter()
                    .zip(&self.fields)
                    .all(|((n, ty), (wn, ws))| n == wn && *ty == contract_type(hosts, ws))
            }
            KernelSlotKind::Domain => {
                t.domain.is_some()
                    && !t.domain_array
                    && t.pseudo.is_none()
                    && t.rt == contract_type(hosts, &self.slot)
            }
        }
    }
}

// ---- binding a definition to its kernel ---------------------------------------------------------

/// The kernel a definition names: one of jed's engine kernels or a registered host kernel.
pub(crate) enum FuncKernel {
    Engine(&'static EngineKernelRow),
    Host(Arc<KernelEntry>),
    /// The environment has no kernel of the name.
    Missing,
}

/// The kernel `name`: an unqualified name is jed's (kernels.toml, a kernel offered to a
/// registration), a qualified one a host's (`register_kernel`).
pub(crate) fn lookup_kernel(reg: &ExtensionRegistry, name: &str) -> FuncKernel {
    if kernel_component(name).is_empty() {
        return match crate::engine_kernel::engine_kernel_named(name) {
            // An aggregate kernel is no function's (PostgreSQL has no internal function of an
            // aggregate's name): a definition naming one finds no function.
            Some(k) if k.host && !k.aggregate => FuncKernel::Engine(k),
            _ => FuncKernel::Missing,
        };
    }
    match reg.kernel(name) {
        Some(k) => FuncKernel::Host(Arc::clone(k)),
        None => FuncKernel::Missing,
    }
}

/// A kernel's facts: volatility, strictness, whether it traps, whether it preserves equality, and
/// its cost.
pub(crate) struct KernelFacts {
    pub(crate) volatility: Volatility,
    pub(crate) strict: bool,
    pub(crate) traps: bool,
    pub(crate) preserves_equality: bool,
    pub(crate) keeps_inputs: bool,
    pub(crate) cost: i64,
}

impl FuncKernel {
    /// The kernel's version (an engine kernel's is 0).
    pub(crate) fn version(&self) -> u32 {
        match self {
            FuncKernel::Host(h) => h.version,
            _ => 0,
        }
    }

    /// The kernel's name.
    fn name(&self) -> &str {
        match self {
            FuncKernel::Engine(k) => k.name,
            FuncKernel::Host(h) => &h.name,
            FuncKernel::Missing => "",
        }
    }

    /// The kernel's facts.
    pub(crate) fn facts(&self) -> KernelFacts {
        match self {
            FuncKernel::Engine(k) => KernelFacts {
                volatility: crate::engine_kernel::kernel_volatility(k),
                strict: k.strict,
                traps: k.traps,
                preserves_equality: k.preserves_equality,
                keeps_inputs: k.keeps_inputs,
                cost: k.cost,
            },
            FuncKernel::Host(h) => KernelFacts {
                volatility: h.volatility,
                strict: h.strict,
                traps: h.traps,
                preserves_equality: h.preserves_equality,
                keeps_inputs: h.keeps_inputs,
                cost: h.cost,
            },
            FuncKernel::Missing => KernelFacts {
                volatility: Volatility::Volatile,
                strict: false,
                traps: true,
                preserves_equality: false,
                keeps_inputs: false,
                cost: 1,
            },
        }
    }

    /// Check a definition's bound types against the kernel's contract (22023). `hosts` resolves a
    /// host kernel's contract types.
    pub(crate) fn check_contract_in(
        &self,
        hosts: &crate::host_type::HostTypeRegistry,
        name: &str,
        args: &[FuncBoundType],
        result: &FuncBoundType,
        window: bool,
    ) -> Result<()> {
        let kname = self.name().to_string();
        let fail = |detail: String| {
            EngineError::new(
                SqlState::InvalidParameterValue,
                format!("function {name}: kernel {kname} {detail}"),
            )
        };
        let (kset, kwin) = match self {
            FuncKernel::Host(h) => (h.is_set(), h.is_window()),
            _ => (false, false),
        };
        // A set-returning definition binds a set-returning kernel, and only it (host_srf.rs).
        if result.set != kset {
            return Err(fail(if kset {
                "returns a set: the definition is RETURNS SETOF or RETURNS TABLE".to_string()
            } else {
                "does not return a set".to_string()
            }));
        }
        // A window definition binds a window kernel, and only it (host_window.rs).
        if window != kwin {
            return Err(fail(if kwin {
                "is a window kernel: the definition is WINDOW".to_string()
            } else {
                "is not a window kernel".to_string()
            }));
        }
        match self {
            FuncKernel::Engine(k) => {
                if args.len() != k.args.len() {
                    return Err(fail(format!(
                        "takes {} arguments, not {}",
                        k.args.len(),
                        args.len()
                    )));
                }
                let sig_of = |t: &FuncBoundType| {
                    if t.pseudo.is_some() {
                        None
                    } else {
                        sig_of_resolved(&t.rt)
                    }
                };
                for (i, t) in args.iter().enumerate() {
                    let ok =
                        sig_of(t).is_some_and(|s| crate::engine_kernel::admits(&k.args[i], &s));
                    if !ok {
                        return Err(fail(format!(
                            "does not accept {} as argument {} (it takes {})",
                            t.text,
                            i + 1,
                            crate::engine_kernel::describe(&k.args[i])
                        )));
                    }
                }
                let ok =
                    sig_of(result).is_some_and(|s| crate::engine_kernel::admits(&k.result, &s));
                if !ok {
                    return Err(fail(format!(
                        "does not return {} (it returns {})",
                        result.text,
                        crate::engine_kernel::describe(&k.result)
                    )));
                }
                Ok(())
            }
            FuncKernel::Host(h) => {
                if args.len() != h.args.len() {
                    return Err(fail(format!(
                        "takes {} arguments, not {}",
                        h.args.len(),
                        args.len()
                    )));
                }
                for (i, t) in args.iter().enumerate() {
                    if !h.args[i].admits(hosts, t) {
                        return Err(fail(format!(
                            "does not accept {} as argument {} (it takes {})",
                            t.text,
                            i + 1,
                            h.args[i].describe()
                        )));
                    }
                }
                if result.set {
                    return check_set_result(hosts, h, result, &fail);
                }
                if !h.result.admits(hosts, result) {
                    return Err(fail(format!(
                        "does not return {} (it returns {})",
                        result.text,
                        h.result.describe()
                    )));
                }
                Ok(())
            }
            FuncKernel::Missing => Ok(()),
        }
    }

    /// [`check_contract_in`](Self::check_contract_in) over the environment's host types.
    pub(crate) fn check_contract(
        &self,
        name: &str,
        args: &[FuncBoundType],
        result: &FuncBoundType,
        window: bool,
    ) -> Result<()> {
        // Host contract types were resolved against the environment's registry at registration;
        // the definition's bound types carry their entries, compared by name.
        let empty = crate::host_type::HostTypeRegistry::default();
        self.check_contract_in(&empty, name, args, result, window)
    }
}

/// Check a set-returning definition's output against its kernel's: SETOF t a type the kernel's
/// result admits, SETOF record a record kernel, TABLE(…) a composite kernel result with exactly
/// those column names and types.
fn check_set_result(
    hosts: &crate::host_type::HostTypeRegistry,
    h: &KernelEntry,
    result: &FuncBoundType,
    fail: &dyn Fn(String) -> EngineError,
) -> Result<()> {
    let composite = h.result.kind == KernelSlotKind::Composite;
    let kernel_says = || {
        if h.set_record {
            return "SETOF record".to_string();
        }
        if composite {
            let parts: Vec<String> = h
                .result
                .fields
                .iter()
                .map(|(n, sl)| format!("{n} {}", sl.name()))
                .collect();
            return format!("TABLE({})", parts.join(", "));
        }
        format!("SETOF {}", h.result.describe())
    };
    match result.set_form() {
        HostSetForm::Record => {
            if h.set_record {
                return Ok(());
            }
            Err(fail(format!(
                "does not return SETOF record (it returns {})",
                kernel_says()
            )))
        }
        HostSetForm::Table => {
            let cols = result.columns.as_deref().unwrap_or(&[]);
            let ok = !h.set_record
                && composite
                && h.result.fields.len() == cols.len()
                && cols
                    .iter()
                    .zip(&h.result.fields)
                    .all(|((n, c), (fname, fslot))| {
                        c.pseudo.is_none() && fname == n && c.rt == contract_type(hosts, fslot)
                    });
            if ok {
                return Ok(());
            }
            let parts: Vec<String> = cols
                .iter()
                .map(|(n, c)| format!("{n} {}", c.text))
                .collect();
            Err(fail(format!(
                "does not return TABLE({}) (it returns {})",
                parts.join(", "),
                kernel_says()
            )))
        }
        HostSetForm::SetOf => {
            if h.set_record || composite || !h.result.admits(hosts, result) {
                return Err(fail(format!(
                    "does not return SETOF {} (it returns {})",
                    result.text,
                    kernel_says()
                )));
            }
            Ok(())
        }
    }
}

/// Build the host registry entry of definition `d` over its bound types and kernel `k`
/// (unavailable, with `reason`, when its kernel cannot run). It fails (42P13, 22023) for a
/// signature the registry's call machinery cannot take, which CREATE FUNCTION reports.
pub(crate) fn func_entry_of(
    reg: &ExtensionRegistry,
    d: &Arc<FuncDef>,
    args: &[FuncBoundType],
    result: &FuncBoundType,
    k: &FuncKernel,
    reason: Option<String>,
) -> Result<HostFunction> {
    let slots: Vec<GenSlot> = args.iter().map(FuncBoundType::slot).collect();
    let mut generic = slots.iter().any(|s| !s.concrete_scalar());
    let rule = if result.set && result.set_form() != HostSetForm::SetOf {
        // No one result type (host_srf.rs).
        GenResultRule::Fixed(GenSlot::exact(no_sig()))
    } else if result.pseudo.is_some() {
        parse_host_result(
            &reg.hosts,
            &d.name,
            &DeclaredType::Named(result.text.clone()),
            &slots,
        )?
    } else {
        GenResultRule::Fixed(result.slot())
    };
    let fixed_scalar = match &rule {
        GenResultRule::Fixed(sl) if sl.concrete_scalar() => Some(sl.sig.clone()),
        _ => None,
    };
    generic = generic || fixed_scalar.is_none();
    let arg_types: Vec<SigType> = slots
        .iter()
        .map(|sl| {
            if sl.concrete_scalar() {
                sl.sig.clone()
            } else {
                no_sig()
            }
        })
        .collect();
    let result_sig = fixed_scalar.unwrap_or_else(no_sig);
    let code = match (&reason, k) {
        (Some(why), _) => {
            let msg = format!("function {} cannot be called: {why}", d.display());
            let unavailable =
                move || EngineError::new(SqlState::CollationVersionMismatch, msg.clone());
            if result.set {
                Code::Set(Arc::new(move |_ctx, _args| Err(unavailable())))
            } else if d.window {
                Code::Window(Arc::new(move |_w| Err(unavailable())))
            } else {
                Code::Row(Arc::new(move |_ctx, _args| Err(unavailable())))
            }
        }
        (None, FuncKernel::Engine(row)) => Code::Engine(row.name.to_string()),
        (None, FuncKernel::Host(h)) => h.code.share(),
        (None, FuncKernel::Missing) => unreachable!("a missing kernel has a reason"),
    };
    let mut f = HostFunction::for_definition(&d.name, code);
    f.arg_types = arg_types;
    f.result = result_sig;
    if result.set {
        let form = result.set_form();
        f.set = Some(Box::new(HostSetInfo {
            form,
            rows: crate::estimator_constants::DEFAULT_SRF_ROWS,
            row: (form == HostSetForm::Table).then(|| result.row()),
        }));
    }
    if d.window {
        f.window = Some(HostWindowInfo {
            frame_sensitive: false,
        });
    }
    if generic {
        f.generic = Some(Box::new(GenericSig {
            slots: slots.clone(),
            rule,
            aggregate_kernel: None,
        }));
    }
    match (&reason, k) {
        (Some(why), _) => {
            f.unavailable = Some(why.clone());
            f.volatility = Volatility::Volatile;
            f.traps = true;
            f.cost = 1;
            f.strict = false;
        }
        (None, FuncKernel::Engine(row)) => {
            if generic {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    format!(
                        "function {}: an engine kernel takes concrete scalar argument and result types",
                        d.name
                    ),
                ));
            }
            let facts = k.facts();
            f.volatility = facts.volatility;
            f.strict = facts.strict;
            f.traps = facts.traps;
            f.preserves_equality = facts.preserves_equality;
            f.keeps_inputs = facts.keeps_inputs;
            f.cost = facts.cost;
            f.ekernel = Some(*row);
        }
        (None, FuncKernel::Host(h)) => {
            let facts = k.facts();
            f.volatility = facts.volatility;
            f.strict = facts.strict;
            f.traps = facts.traps;
            f.preserves_equality = facts.preserves_equality;
            f.keeps_inputs = facts.keeps_inputs;
            f.cost = facts.cost;
            f.per_byte = h.per_byte;
            f.prepare = h.prepare.clone();
            f.component_id = Some(h.component.clone());
            f.semantic_version = h.version;
            if let Some(set) = &mut f.set {
                set.rows = h.rows;
            }
            if let Some(w) = &mut f.window {
                w.frame_sensitive = h.frame_sensitive;
            }
            if matches!(h.code, Code::Lane(_)) {
                if generic {
                    return Err(EngineError::new(
                        SqlState::InvalidParameterValue,
                        format!(
                            "function {}: kernel {} is a lane kernel, which takes concrete scalar argument and result types",
                            d.name, h.name
                        ),
                    ));
                }
                f.lane = Some(reg.lane_sig(&d.name, &f.arg_types, &f.result)?);
            }
        }
        (None, FuncKernel::Missing) => unreachable!("a missing kernel has a reason"),
    }
    // The call notation: parameter names, VARIADIC, and the defaults, whose count the call forms
    // read (`defaults` holds placeholders; `default_exprs` the expressions a call inserts).
    if d.params.iter().any(|p| !p.name.is_empty()) {
        f.param_names = Some(d.params.iter().map(|p| p.name.clone()).collect());
    }
    f.variadic = d.params.last().is_some_and(|p| p.variadic);
    resolve_call_notation(&reg.hosts, &mut f)?;
    if let Some(first) = d.params.iter().position(|p| p.default.is_some()) {
        for p in &d.params[first..] {
            f.defaults.push(Value::Null);
            f.default_exprs.push(
                p.default
                    .clone()
                    .expect("parameters after a default have defaults"),
            );
        }
    }
    if f.generic.is_none() {
        let args: Vec<ResolvedType> = f
            .arg_types
            .iter()
            .map(|t| hosts_resolved(&reg.hosts, t))
            .collect();
        let res = set_static_result(&f).unwrap_or_else(|| hosts_resolved(&reg.hosts, &f.result));
        f.static_types = Some(Arc::new(HostCallTypes::of(&args, &res)));
    }
    f.def_result_entry = reg.result_entry(&f.result);
    f.def = Some(Arc::clone(d));
    Ok(f)
}

// ---- calls --------------------------------------------------------------------------------------

/// Wrap each argument `out[p]` of a definition's domain-typed parameter `p` in the coercion to that
/// domain (or, for an array of a domain, to each element's domain): the argument is converted to
/// the domain's base, and the domain's NOT NULL and CHECKs applied, as PostgreSQL's coercion of a
/// function argument to a domain parameter does (a literal 0 into posint is 23514). A domain-typed
/// result is not checked: PostgreSQL does not check what an internal function returns. A `None`
/// `out[p]` is skipped.
pub(crate) fn coerce_domain_args(
    scope: &Scope,
    f: &HostFunction,
    out: &mut [Option<RExpr>],
    params: &mut ParamTypes,
) -> Result<()> {
    let Some(def) = &f.def else {
        return Ok(());
    };
    let snap = scope.catalog.read_snap();
    for (p, slot) in out.iter_mut().enumerate() {
        if slot.is_none() || p >= def.params.len() {
            continue;
        }
        let (base, array) = cut_array_suffix(&def.params[p].ty);
        let Some(d) = snap.domain(base) else {
            continue;
        };
        let du = crate::catalog::DomainUse {
            name: base.to_string(),
            element: array,
        };
        let Some(plan) =
            scope
                .catalog
                .domain_plan(&Type::Scalar(ScalarType::Text), Some(&du), params)?
        else {
            continue;
        };
        let ty = if array {
            Type::Array(Box::new(d.ty.clone()))
        } else {
            d.ty.clone()
        };
        let tm = Typmod {
            decimal: d.decimal,
            varchar_len: d.varchar_len,
            temporal: d.temporal,
            host: crate::host_type::host_typmod_of(&d.ty),
        };
        let ct = snap.resolve_col_type(&ty);
        let inner = slot.take().expect("checked above");
        *slot = Some(RExpr::DomainCoerce {
            inner: Box::new(inner),
            plan: Arc::new(plan),
            label: None,
            base: Some(Box::new((ct, tm))),
        });
    }
    Ok(())
}

/// [`coerce_domain_args`] over a call whose every argument is present.
pub(crate) fn coerce_domain_arg_list(
    scope: &Scope,
    f: &HostFunction,
    args: Vec<RExpr>,
    params: &mut ParamTypes,
) -> Result<Vec<RExpr>> {
    if f.def.is_none() || f.variadic_any {
        return Ok(args);
    }
    let mut out: Vec<Option<RExpr>> = args.into_iter().map(Some).collect();
    coerce_domain_args(scope, f, &mut out, params)?;
    Ok(out
        .into_iter()
        .map(|a| a.expect("every argument present"))
        .collect())
}

/// Resolve definition `f`'s DEFAULT for parameter `p` where a call omits it: the expression
/// converted to the parameter's type, in a scope of its own (no column is visible), into the
/// calling statement's params (a volatile or stable default makes the call so).
pub(crate) fn resolve_func_default(
    scope: &Scope,
    f: &HostFunction,
    p: usize,
    def: &DefaultDef,
    params: &mut ParamTypes,
) -> Result<RExpr> {
    let fdef = f.def.as_ref().expect("a definition's entry");
    let cast = Expr::Cast {
        inner: Box::new(def.expr.clone()),
        type_name: fdef.params[p].ty.clone(),
        type_mod: None,
        pos: SrcPos::NONE,
        cast_pos: SrcPos::NONE,
        type_pos: SrcPos::NONE,
        noop: Default::default(),
    };
    let s = Scope::empty(scope.catalog);
    let (r, _) = resolve(&s, &cast, None, &mut AggCtx::Forbidden, params)?;
    Ok(r)
}

impl Engine {
    /// The handle's host registry as statements resolve against it: the environment's, followed by
    /// the main database's function definitions (D1's tiers, executor/funcdef.rs).
    pub(crate) fn host_registry(&self) -> &ExtensionRegistry {
        self.read_snap()
            .func_registry(self.session.env.functions_arc())
    }

    /// Generate the rows of the `jed_functions` catalog relation (introspection.md §5.6): one row per
    /// function definition of the qualified database, in catalog key order (name, then the argument
    /// types' spellings). `definition` is a CREATE FUNCTION statement that recreates the definition
    /// (its facts are its kernel's, so it restates none).
    pub(crate) fn jed_functions_rows(&self, srf: &SrfPlan, meter: &mut Meter) -> Result<Vec<Row>> {
        let Some(snap) = self.snap_for_scope(&srf.introspect_scope) else {
            return Err(EngineError::new(
                SqlState::UndefinedTable,
                format!("database \"{}\" is not attached", srf.introspect_scope),
            ));
        };
        let mut out: Vec<Row> = Vec::new();
        for d in snap.functions_sorted() {
            meter.checkpoint()?;
            meter.charge(COSTS.generated_row);
            out.push(vec![
                Value::Text(d.name.clone()),
                Value::Text(d.arguments()),
                Value::Text(d.returns()),
                Value::Text(d.kernel.clone()),
                Value::Text(d.create_statement()),
            ]);
        }
        Ok(out)
    }
}

impl RExpr {
    /// Whether this call node calls a function definition of the database (whose persisted uses
    /// name the definition and never record a host dependency).
    pub(crate) fn file_def_call(&self) -> bool {
        if let RExpr::HostFunc { def: Some(_), .. } = self {
            return true;
        }
        self.kreg().is_some_and(|k| k.def)
    }

    /// A host call node's function: the definition's entry the node carries, else `reg`'s `id`.
    pub(crate) fn host_entry<'a>(&'a self, reg: &'a ExtensionRegistry) -> &'a HostFunction {
        match self {
            RExpr::HostFunc { def: Some(d), .. } => d,
            RExpr::HostFunc { id, .. } => reg.function(*id),
            _ => unreachable!("a host call node"),
        }
    }
}

/// Whether a resolved expression calls a database's function definition anywhere.
pub(crate) fn rexpr_calls_func_def(node: &RExpr) -> bool {
    node.file_def_call()
        || estimator_expression_children(node)
            .into_iter()
            .any(rexpr_calls_func_def)
}

/// Whether a resolved expression calls a database's function definition bound to a host kernel
/// (not an engine kernel's built-in node).
pub(crate) fn rexpr_calls_host_def(node: &RExpr) -> bool {
    matches!(node, RExpr::HostFunc { def: Some(_), .. })
        || estimator_expression_children(node)
            .into_iter()
            .any(rexpr_calls_host_def)
}
