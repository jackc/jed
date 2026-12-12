//! The catalog: table and column definitions (CLAUDE.md §4 strict static types).

use std::collections::HashMap;
use std::sync::Arc;

use crate::ast::Expr;
pub use crate::enum_type::{EnumLabel, EnumType};
use crate::types::{DecimalTypmod, ScalarType, TemporalTypmod, Type};
use crate::value::Value;

/// A column definition: name, declared type, nullability, primary-key flag, default.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct Column {
    pub name: String,
    /// The column's declared type — a built-in scalar or a user-defined composite
    /// (spec/design/composite.md). The open `Type` wrapper (CLAUDE.md §4): scalar-only call sites
    /// read `ty.scalar()`; the value codec / resolver branch on `Type::Composite`.
    pub ty: Type,
    /// The `numeric(p,s)` type modifier for a decimal column, or `None` for a non-decimal
    /// column OR an unconstrained `numeric` (spec/design/decimal.md §2). A constrained
    /// decimal column coerces stored values to this precision/scale.
    pub decimal: Option<DecimalTypmod>,
    /// The `varchar(n)` max-length type modifier for a `text` column, or `None` for a
    /// non-text column OR an unbounded `text` (spec/design/types.md §15). `n` is counted in
    /// code points; an over-length assignment traps `22001`. Persisted as a `u32` in the
    /// column entry's typmod slot when `type_code == 4` (format_version 22).
    pub varchar_len: Option<u32>,
    /// The `timestamp(p)` / `timestamptz(p)` precision or the interval qualifier and precision
    /// (spec/design/timestamp.md §8, interval.md §6.1), or `None` for any other column OR an
    /// unmodified timestamp/interval. A stored value is rounded/cut to it. Persisted in the column
    /// entry's typmod slot when `type_code` is 9, 10, or 11 (format_version 43).
    pub temporal: Option<TemporalTypmod>,
    pub primary_key: bool,
    /// A PRIMARY KEY column is implicitly NOT NULL.
    pub not_null: bool,
    /// The column's **constant** `DEFAULT` value, pre-evaluated and type-coerced at CREATE
    /// TABLE, or `None` if it has no default or an *expression* default (`default_expr`).
    /// `Some(Value::Null)` is an explicit `DEFAULT NULL`. Applied for an omitted column or a
    /// `DEFAULT` keyword at INSERT (spec/design/constraints.md §2).
    pub default: Option<Value>,
    /// The column's **expression** `DEFAULT` (a non-constant default like `uuidv7()` or
    /// `1 + 1`), or `None` if it has no default or a *constant* default (`default`). Mutually
    /// exclusive with `default`. Stored as expression text (re-rendered verbatim at every
    /// commit, like a `CHECK` — spec/fileformat/format.md) plus the parsed expression the write
    /// paths resolve and evaluate per row (spec/design/constraints.md §2).
    pub default_expr: Option<DefaultExpr>,
    /// Whether the column is a `GENERATED { ALWAYS | BY DEFAULT } AS IDENTITY` column, and which
    /// kind (spec/design/sequences.md §13). `None` is a non-identity column. An identity column
    /// also carries `not_null` + a `default_expr` (`nextval` of its owned sequence); the kind gates
    /// whether an explicit INSERT/UPDATE value is accepted (`428C9`). Persisted as two column flag
    /// bits (format_version 15: bit 4 `is_identity`, bit 5 `identity_always`).
    pub identity: Option<IdentityKind>,
    /// The column's **generation expression** when it is a stored generated column
    /// (`GENERATED ALWAYS AS (expr) STORED` — spec/design/generated-columns.md), else `None`. A
    /// generated column has no `default` / `default_expr` and is never an identity column: the
    /// expression lives here so no default-applying path can mistake it for a default. It resolves
    /// against the table's own columns and is computed per row after the base row is built
    /// (§3.1). Persisted through the expression-default text slot with column flag bit 7
    /// `is_generated` (format_version 55, §9).
    pub generated: Option<DefaultExpr>,
    /// Whether the generated column is **virtual** (`GENERATED ALWAYS AS (expr) [VIRTUAL]` —
    /// generated-columns.md §5): never stored (its row slot is always NULL), every reference resolves
    /// to its expression. Meaningful only with `generated`. Persisted as column flag bit 0
    /// `generated_virtual` (format_version 62).
    pub generated_virtual: bool,
    /// The column's **effective** collation — `None` is `C` (byte / code-point order, the unchanged
    /// fast path), `Some(name)` a loaded non-`C` collation (spec/design/collation.md §1). Frozen at
    /// CREATE TABLE: an explicit `COLLATE "name"` clause, else the per-database default collation as
    /// of creation (PG-matching — a column's collation is fixed at creation, never re-derived). Only
    /// a `text` column may carry one. A column reference's *implicit* collation in the derivation
    /// (`42P22`); persisted as column flag bit 6 + a trailing name (format_version 17).
    pub collation: Option<String>,
    /// Marks a SYNTHETIC relation's text column (a derived table / CTE / writable-CTE RETURNING
    /// output — spec/design/collation.md §1 "Derived relations") whose body output derived NO
    /// collation (a literal, a non-propagating expression, a VALUES / set-operation column): it takes
    /// a neighbour's collation, where a catalog column (`false`) is implicitly `collation` (`C` if
    /// `None`). A body output's implicit or explicit collation rides `collation` instead. Never
    /// persisted.
    pub no_collation: bool,
    /// Marks a SYNTHETIC relation's text column whose body output settled to NO determinable
    /// collation (a UNION ALL / VALUES column over conflicting implicit collations, or an
    /// indeterminate body expression — spec/design/collation.md §1): it yields to any neighbour's
    /// collation, but consuming it alone (a bare ORDER BY) is 42P22. Never persisted.
    pub collation_conflict: bool,
    /// The domain the column was declared with (spec/design/domain.md §2): `ty` and the typmod
    /// fields are then the domain's erased base, and this records the domain use whose constraints
    /// every assignment checks. `None` for a column of a non-domain type.
    pub domain: Option<DomainUse>,
}

/// A **domain use** at a declaration site (spec/design/domain.md §2): the column, composite field,
/// or domain base was declared `name` (`element == false`) or `name[]` (`element == true`).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct DomainUse {
    pub name: String,
    pub element: bool,
}

impl DomainUse {
    /// The declared type text — the domain's name, `[]` appended for an element use.
    pub fn type_text(&self) -> String {
        if self.element {
            format!("{}[]", self.name)
        } else {
            self.name.clone()
        }
    }
}

/// One `CHECK` of a domain (spec/design/domain.md §1): its name, persisted text, the parsed
/// expression (resolved against a one-column `value` scope when applied), and whether it was added
/// `NOT VALID`.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct DomainCheck {
    pub name: String,
    pub expr_text: String,
    pub expr: Expr,
    /// Stored text this binary's parser rejects (unparsable-definitions.md): applying is `XX003`.
    pub unparsed: bool,
    pub not_valid: bool,
    /// The check's persisted host-function dependencies (builtin-registration.md §7 step 7a,
    /// `format_version` 84; a table `CHECK`'s rule, extensibility.md §7.1.2), verified whenever the
    /// check is compiled to be applied.
    pub host_deps: Vec<HostFuncDep>,
}

/// A **domain** (spec/design/domain.md): a named base type plus constraints. `ty` and the typmod
/// fields are the **erased** base (the innermost non-domain type); `base_domain` records the
/// declared base when it is itself a domain or an array of one.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct DomainType {
    pub name: String,
    pub ty: Type,
    pub decimal: Option<DecimalTypmod>,
    pub varchar_len: Option<u32>,
    pub temporal: Option<TemporalTypmod>,
    pub base_domain: Option<DomainUse>,
    /// The domain's collation (its own `COLLATE`, else its base domain's at CREATE); `Some("C")` is
    /// an explicit `C`. `None`: no collation of its own (a column takes the database default).
    pub collation: Option<String>,
    /// The `NOT NULL` constraint's name, when the domain is `NOT NULL`.
    pub not_null: Option<String>,
    pub default: Option<DefaultExpr>,
    /// The checks in ascending byte order of the name.
    pub checks: Vec<DomainCheck>,
}

impl DomainType {
    /// Whether `name` is taken by one of this domain's constraints (its checks or its NOT NULL).
    pub fn has_constraint(&self, name: &str) -> bool {
        self.not_null.as_deref() == Some(name) || self.checks.iter().any(|c| c.name == name)
    }
}

impl Column {
    /// The column's `DEFAULT` as canonical SQL text (introspection.md §5 `column_default`): an
    /// expression default's persisted expression text verbatim, or a constant default's stored
    /// value as a SQL literal ([`Value::sql_literal`]). `None` for no default and for `DEFAULT
    /// NULL` (PostgreSQL stores no default for it).
    pub fn default_text(&self) -> Option<String> {
        if let Some(de) = &self.default_expr {
            return Some(de.expr_text.clone());
        }
        match &self.default {
            None | Some(Value::Null) => None,
            Some(v) => Some(v.sql_literal()),
        }
    }

    /// The column's declared type as canonical SQL text (introspection.md §5, the `jed_columns.type`
    /// text): the typmod applied at the leaf (`varchar(10)`, `decimal(8,2)`, `varchar(5)[]`), a
    /// composite's name, a range's canonical id. It re-parses to the same declared type, so a tool
    /// (the CLI's dump) can write it back into `CREATE TABLE`.
    pub fn type_text(&self) -> String {
        if let Some(d) = &self.domain {
            return d.type_text();
        }
        catalog_type_text(
            &self.ty,
            self.decimal.as_ref(),
            self.varchar_len,
            self.temporal,
        )
    }
}

/// Render a column's declared type in the CANONICAL introspection form (introspection.md §5): the
/// scalar's canonical name with its typmod applied at the leaf (`varchar(10)`, `decimal(8,2)`), a
/// composite's name as created, a range's canonical id (`i32range`, `numrange`, …), and `[]`
/// appended for an array (the typmod applies to the element: `varchar(5)[]`). This text is a
/// compatibility surface the moment it ships — pinned by the corpus.
pub(crate) fn catalog_type_text(
    ty: &Type,
    dec: Option<&DecimalTypmod>,
    vlen: Option<u32>,
    temporal: Option<TemporalTypmod>,
) -> String {
    match ty {
        Type::Array(elem) => format!("{}[]", catalog_type_text(elem, dec, vlen, temporal)),
        // `timestamp(3)`, `timestamptz(0)`, `interval day to second(3)`, `interval(2)` — the
        // canonical name with PostgreSQL's format_type modifier spelling.
        Type::Scalar(s) if temporal.is_some() => {
            format!(
                "{}{}",
                s.canonical_name(),
                temporal_typmod_text(temporal.unwrap())
            )
        }
        Type::Scalar(ScalarType::Text) if vlen.is_some() => {
            format!("varchar({})", vlen.unwrap())
        }
        // `bpchar(3)` — the canonical id with its length (bpchar.md §9); unbounded is `bpchar`.
        Type::Scalar(ScalarType::Bpchar) if vlen.is_some() => {
            format!("bpchar({})", vlen.unwrap())
        }
        Type::Scalar(ScalarType::Decimal) if dec.is_some() => {
            let d = dec.unwrap();
            format!("decimal({},{})", d.precision, d.scale)
        }
        // A built-in with no scalar member's precision (`time(3)`), as its scalar's rendered.
        Type::Host(h) if temporal.is_some() => format!(
            "{}{}",
            crate::host_type::host_ref_name(h),
            temporal_typmod_text(temporal.unwrap())
        ),
        // A host use's typmod renders by typmod_out (`bounded(3)`, host-types.md §2.5).
        Type::Host(h) => crate::host_type::host_ref_name(h),
        // The scalar / composite / range canonical rendering is shared with error messages
        // (types.rs): composite → its name as created, range → the ranges.toml id.
        _ => ty.canonical_name(),
    }
}

/// A timestamp / interval typmod as SQL text after the type name (PostgreSQL's
/// `timestamptypmodout` / `intervaltypmodout`): `(3)`, ` day to second(3)`, ` year`.
pub(crate) fn temporal_typmod_text(tm: TemporalTypmod) -> String {
    let prec = tm.precision.map_or(String::new(), |p| format!("({p})"));
    match crate::interval::qualifier(tm.fields) {
        Some(q) => format!(" {}{prec}", q.name),
        None => prec,
    }
}

/// The kind of an IDENTITY column (spec/design/sequences.md §13). `Always` (`GENERATED ALWAYS`)
/// rejects an explicit INSERT/UPDATE value (`428C9`) unless overridden; `ByDefault` (`GENERATED BY
/// DEFAULT`) accepts one, behaving like `serial`. Persisted as flag bit 5 `identity_always`
/// (set ⇒ `Always`, clear ⇒ `ByDefault`), meaningful only with bit 4 `is_identity`.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum IdentityKind {
    Always,
    ByDefault,
}

/// A column's **expression** `DEFAULT` (spec/design/constraints.md §2): its persisted
/// expression text — written back verbatim at every commit so the catalog bytes are stable
/// (spec/fileformat/format.md "Check-expression text") — and the parsed expression the write
/// paths resolve (against an empty scope, no columns) and evaluate per inserted row. Modeled on
/// `CheckConstraint`.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct DefaultExpr {
    pub expr_text: String,
    pub expr: Expr,
    /// Stored text this binary's parser rejects (spec/design/unparsable-definitions.md): `expr` is a
    /// placeholder, `expr_text` is kept verbatim, and applying the default is `XX003`.
    pub unparsed: bool,
    /// A stored generated column's persisted host-function dependencies (builtin-registration.md
    /// §7 step 7a, `format_version` 84): the v31 list, sorted as an index's, verified whenever a
    /// write computes the column. Always empty for a default (extensibility.md §7.1.1 records
    /// nothing for one) and for a virtual column.
    pub host_deps: Vec<HostFuncDep>,
}

/// One `CHECK` constraint: its (resolved, unique-per-table) name, its persisted expression
/// text — written back verbatim at every commit so the catalog bytes are stable
/// (spec/fileformat/format.md "Check-expression text") — and the parsed expression the
/// write paths resolve and evaluate per candidate row (spec/design/constraints.md §4).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct CheckConstraint {
    pub name: String,
    pub expr_text: String,
    pub expr: Expr,
    /// Stored text this binary's parser rejects (spec/design/unparsable-definitions.md §3.2): `expr`
    /// is a placeholder, `expr_text` is kept verbatim, and evaluating the check is `XX003`.
    pub unparsed: bool,
    /// The persisted **host-function** dependencies of the check expression
    /// (spec/design/extensibility.md §7.1.2, `format_version` 35): one per distinct host signature it
    /// calls, sorted by `(name, arg-type codes)`. Verified whenever the check is resolved for
    /// evaluation — a mismatched registration is `XX002`. Empty for a check that calls no host
    /// function.
    pub host_deps: Vec<HostFuncDep>,
}

/// The KIND of a secondary index (spec/design/gin.md): an ordered B-tree (the default) or a
/// GIN inverted index. Persisted as the v12 per-index `index_kind` byte
/// (spec/fileformat/format.md).
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum IndexKind {
    /// An ordered B-tree over the key-column tuple — the original (and default) index.
    Btree = 0,
    /// A GIN inverted index: one entry per term extracted from the (array) column
    /// (spec/design/gin.md §4). This slice: a single integer-element array column (`array_ops`).
    Gin = 1,
    /// A GiST index — a bounding-predicate R-tree (spec/design/gist.md). GX1: the `range_ops`
    /// opclass over a single `range` column. The in-memory store holds one leaf-key entry per row
    /// (`encode_range_body(bound) ‖ storage_key`, gist.rs); the on-disk form is the persisted
    /// R-tree (page types 5/6, `format_version` 20 — GX1b). Never `unique`.
    Gist = 2,
}

/// A **host-function dependency** persisted with an index whose key/predicate expression calls a
/// host scalar function (spec/design/extensibility.md §8.1, `format_version` 31, delivery step 4).
/// One entry per *distinct* host-function signature the index's expressions reference; it is the
/// **resolved dependency** the file records so a reopening binary can detect that the registry now
/// supplies a *different* implementation (a mismatch makes the index unusable — skipped for reads,
/// refused for writes — never a silent stale-key read). Sorted by `(name, arg_types)` when stored so
/// hash-map/registration order never leaks (CLAUDE.md §8).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct HostFuncDep {
    /// The exact SQL function name — the correlation key to a re-resolved `HostFunc` node.
    pub name: String,
    /// The exact scalar argument signature — with `name`, identifies which overload this dependency
    /// pins.
    /// A host-type argument is persisted with its type's identity (host-types.md §8).
    pub arg_types: Vec<crate::host_type::SigType>,
    /// A generic function's signature (format_version 85, builtin-registration.md §7 step 7b): per
    /// argument, `""` where `arg_types` names the slot's type, else the slot's spelling
    /// (`family:integer`, `anyelement`, `i64[]`) with `arg_types` the placeholder. Empty for a
    /// concrete signature.
    pub arg_spellings: Vec<String>,
    /// The declared result type at CREATE INDEX (recorded for completeness / introspection).
    pub result: crate::host_type::SigType,
    /// A generic function's result rule or container result (`promoted`, `same_as_input`,
    /// `anyelement`, `text[]`) with `result` the placeholder; `""` when `result` names the type.
    pub result_spelling: String,
    /// The host's stable component identity (`HostFunction::component_id`) at CREATE INDEX. Required
    /// for an index-backing function; a reopen whose registry supplies a different `component_id` for
    /// this signature makes the index unusable.
    pub component_id: String,
    /// The host's semantic version at CREATE INDEX. A reopen whose registry bumped it forces a
    /// rebuild (the index is unusable meanwhile), never a silent stale-key read.
    pub semantic_version: u32,
}

/// One GiST key column's host opclass dependency (builtin-registration.md §7 step 7c, D5): a host
/// opclass is a registration outside the reserved component, so an index over it records which
/// routines built its bounds.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct HostOpclassDep {
    /// The keyed column's host type (a type reference, no typmod).
    pub ty: crate::host_type::SigType,
    /// The opclass's name; `component_id` and `version` its identity at CREATE INDEX or REINDEX.
    pub opclass: String,
    pub component_id: String,
    pub version: u32,
}

/// One index key element (spec/design/indexes.md §1): a bare column (by ordinal into the
/// table's columns) or an **expression** over the table's columns (`lower(email)`), carrying
/// its persisted canonical text and the re-parsed (unresolved) AST — the write/plan paths
/// re-resolve it against the table per statement, exactly as a CHECK is re-resolved.
/// B-tree and GiST indexes can carry expressions.
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum IndexKey {
    Column(usize),
    Expr(IndexKeyExpr),
}

/// An index expression key's persisted text + parsed AST (modeled on `CheckConstraint`).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct IndexKeyExpr {
    pub expr_text: String,
    pub expr: Expr,
    /// GiST keys keep the bound codec available at open, before any SQL resolution (v90).
    pub gist_type: Option<Box<Type>>,
    /// Stored text this binary's parser rejects (spec/design/unparsable-definitions.md §3.4): `expr`
    /// is a placeholder and `expr_text` is kept verbatim. The index is skipped by reads and refuses
    /// writes.
    pub unparsed: bool,
}

impl IndexKey {
    /// The type used to encode and compare this GiST component.
    pub(crate) fn gist_type<'a>(&'a self, columns: &'a [Column]) -> &'a Type {
        match self {
            Self::Column(ci) => &columns[*ci].ty,
            Self::Expr(e) => e
                .gist_type
                .as_deref()
                .expect("a GiST expression has a stored result type"),
        }
    }
}

impl IndexDef {
    /// GiST dependencies are in host-key order. Include the skipped native keys
    /// here so two occurrences of one column can select different classes.
    pub(crate) fn gist_key_names<'a>(
        &'a self,
        columns: &'a [Column],
    ) -> impl Iterator<Item = Option<&'a str>> {
        let mut deps = self.opclass_deps.iter();
        self.keys.iter().map(move |key| {
            if self.kind == IndexKind::Gist
                && matches!(key.gist_type(columns), Type::Host(h) if h.layout.gist)
            {
                return deps.next().map(|d| d.opclass.as_str());
            }
            None
        })
    }

    /// The persisted expression texts of the index — its expression keys and partial predicate.
    pub fn stored_texts(&self) -> Vec<&str> {
        let mut out: Vec<&str> = self
            .keys
            .iter()
            .filter_map(|k| match k {
                IndexKey::Expr(e) => Some(e.expr_text.as_str()),
                IndexKey::Column(_) => None,
            })
            .collect();
        if let Some(p) = &self.predicate {
            out.push(p.expr_text.as_str());
        }
        out
    }
}

impl IndexKey {
    /// The column ordinal if this is a plain column key, else `None` (an expression key).
    pub fn as_column(&self) -> Option<usize> {
        match self {
            IndexKey::Column(c) => Some(*c),
            IndexKey::Expr(_) => None,
        }
    }
}

/// Timezone data consulted by a persisted expression (index-dependencies.md, format 32).
#[derive(Clone, PartialEq, Eq, Debug, PartialOrd, Ord)]
pub struct TimeZoneDep {
    pub name: String,
    pub version: String,
    pub checksum: u32,
}

#[derive(Clone, PartialEq, Eq, Debug, Default)]
pub struct TimeZoneDeps {
    pub dynamic: bool,
    pub zones: Vec<TimeZoneDep>,
}

/// One secondary index of a table (spec/design/indexes.md): its (relation-namespace) name
/// and its key elements in index-key order (columns and/or expressions, duplicates allowed —
/// PG). The index's B-tree lives in the snapshot's index-store map, keyed by the exact
/// name. A `unique` index enforces uniqueness over its key tuple (NULLS DISTINCT —
/// spec/design/indexes.md §8); it is what backs a `UNIQUE` constraint
/// (spec/design/constraints.md §5). Only an ordered B-tree can be `unique`.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct IndexDef {
    pub name: String,
    pub keys: Vec<IndexKey>,
    pub unique: bool,
    /// Marks the unique index that backs a `UNIQUE` constraint (`CREATE TABLE … UNIQUE`, `ALTER
    /// TABLE … ADD UNIQUE` — spec/design/constraints.md §5) rather than a bare `CREATE UNIQUE
    /// INDEX` (`format_version` 50, `index_flags` bit5). Only a constraint index is a constraint:
    /// `DROP INDEX` refuses it (2BP01) and `ALTER TABLE … DROP CONSTRAINT`, `ON CONFLICT ON
    /// CONSTRAINT` and `jed_constraints` see only it. Always `unique` and B-tree.
    pub constraint: bool,
    pub kind: IndexKind,
    /// A **partial** index's `WHERE predicate` (spec/design/indexes.md §9): only rows whose
    /// predicate is TRUE are indexed / constrained. `None` for an ordinary (full) index. Carries
    /// the persisted canonical text + the re-parsed (unresolved) AST — re-resolved against the
    /// table per statement, like an expression key ([`IndexKeyExpr`]). B-tree and GiST indexes
    /// can carry a partial predicate.
    pub predicate: Option<IndexKeyExpr>,
    /// Persisted **host-function dependencies** (spec/design/extensibility.md §8.1, `format_version`
    /// 31): one entry per distinct host scalar function this index's key/predicate expressions call,
    /// each pinning the component identity + semantic version the index was built against. Empty for
    /// the overwhelmingly common index with no host-function key (byte-identical to v30 then). On
    /// reopen the per-statement re-resolution ([`resolve_index_with_params`](crate::executor::Engine))
    /// compares each against the current registry; a mismatch makes the index unusable. Sorted by
    /// `(name, arg_types)`.
    pub host_deps: Vec<HostFuncDep>,
    pub timezone_deps: TimeZoneDeps,
    /// A GiST index's host opclass dependencies (`format_version` 86, builtin-registration.md §7
    /// step 7c): one per key column whose type's own opclass it keys, in key order, pinning the
    /// opclass's name, component identity and version. Empty for every other index. A reopen whose
    /// registry supplies another makes the index unusable until REINDEX.
    pub opclass_deps: Vec<HostOpclassDep>,
    /// Per-key-element sort order (spec/design/indexes.md §11, `format_version` 46), parallel to
    /// `keys`. **Empty** when every element is the default `ASC NULLS LAST` — the overwhelmingly
    /// common index, written with no option bytes (byte-identical to v45); otherwise exactly
    /// `keys.len()` entries. B-tree only (GIN/GiST reject `ASC`/`DESC`/`NULLS`). Read through
    /// [`IndexDef::key_order`].
    pub orders: Vec<crate::encoding::KeyOrder>,
}

impl IndexDef {
    /// Whether this index backs a `UNIQUE` constraint (and so is one).
    pub fn is_unique_constraint(&self) -> bool {
        self.unique && self.constraint
    }

    /// Key element `i`'s sort order (`ASC NULLS LAST` when the index carries no options).
    pub fn key_order(&self, i: usize) -> crate::encoding::KeyOrder {
        self.orders.get(i).copied().unwrap_or_default()
    }

    /// Normalize a per-element order list to the canonical form: empty when all are default.
    pub fn canonical_orders(
        orders: Vec<crate::encoding::KeyOrder>,
    ) -> Vec<crate::encoding::KeyOrder> {
        if orders.iter().all(|o| o.is_default()) {
            Vec::new()
        } else {
            orders
        }
    }

    /// Whether every key element is a plain column (no expression key) — the common case, and
    /// the GIN invariant. Lets column-only code paths fast-check.
    pub fn all_columns(&self) -> bool {
        self.keys.iter().all(|k| matches!(k, IndexKey::Column(_)))
    }

    /// The key elements' column ordinals if every element is a plain column, else `None` (the
    /// index has at least one expression key). The many column-only consumers — the GIN
    /// entry builders, FK-target matching, introspection — use this; an expression key makes the
    /// index ineligible for those (an FK cannot target an expression index, etc.).
    pub fn column_ordinals(&self) -> Option<Vec<usize>> {
        self.keys.iter().map(IndexKey::as_column).collect()
    }
}

/// The persisted referential action for a foreign key's `ON DELETE` / `ON UPDATE`
/// (spec/design/constraints.md §6.6). `NoAction` and `Restrict` are identical in jed (there are no
/// deferrable constraints); write actions generate ordinary DML through the action closure. The
/// v30 action byte assigns each variant a stable three-bit code (format.md).
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum FkAction {
    NoAction,
    Restrict,
    Cascade,
    SetNull,
    SetDefault,
}

/// One resolved `FOREIGN KEY` constraint of a table (spec/design/constraints.md §6): its
/// (per-table constraint-namespace) name, the referencing column ordinals into **this** table in
/// list order, the referenced (parent) table name, the referenced column ordinals into the
/// **parent** in list order (same length as `columns`), the match type (`match_full`: `MATCH FULL`
/// rejects a partly-NULL referencing tuple, `MATCH SIMPLE` exempts it — §6.3), and the referential
/// actions. An FK owns no
/// B-tree; enforcement probes the parent's PK store or a unique index (§6.4). Held in ascending
/// name byte order on the table (the catalog's on-disk order and the child-side evaluation
/// order — §6.9).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct ForeignKeyConstraint {
    pub name: String,
    pub columns: Vec<usize>,
    pub ref_table: String,
    pub ref_columns: Vec<usize>,
    pub match_full: bool,
    pub on_delete: FkAction,
    pub on_update: FkAction,
}

/// One element's operator in an `EXCLUDE` constraint (spec/design/gist.md §7) — the `WITH` operator
/// of a `(column WITH op)` pair. `Overlaps` is `&&` (a range column, `range_ops`); `Equal` is `=` (a
/// fixed-width keyable scalar, the in-core `btree_gist`). Both are **symmetric**, the property an
/// exclusion operator must have. Persisted as the v21 per-element strategy byte (format.md).
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum ExclusionOp {
    /// `&&` — range overlap.
    Overlaps,
    /// `=` — scalar equality.
    Equal,
    /// An operator of a host type's own GiST opclass (builtin-registration.md §7 step 7d): a
    /// registered host operator that is its own commutator, or the type's `=` when the opclass lists
    /// it; on-disk code 2, then the symbol and the right operand's type (the column's own, as
    /// PostgreSQL resolves an exclusion operator over (type, type)).
    Host {
        symbol: String,
        right: crate::host_type::SigType,
    },
}

/// One `(column, operator)` element of an `EXCLUDE` constraint — a member column ordinal into the
/// owning table and its `WITH` operator. The element order matches the backing GiST index's column
/// order (spec/design/gist.md §7/§8).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct ExclusionElement {
    pub column: usize,
    pub op: ExclusionOp,
}

impl ExclusionElement {
    /// The element's `WITH` operator as written.
    pub fn symbol(&self) -> &str {
        match &self.op {
            ExclusionOp::Overlaps => "&&",
            ExclusionOp::Equal => "=",
            ExclusionOp::Host { symbol, .. } => symbol,
        }
    }

    /// Whether the element's operator is a host opclass's (§7 step 7d).
    pub fn is_host(&self) -> bool {
        matches!(self.op, ExclusionOp::Host { .. })
    }
}

/// One `EXCLUDE` constraint (spec/design/gist.md §7): its (relation-namespace) name, the backing
/// **GiST** index that enforces it (by name — the constraint *is* its index, the UNIQUE-is-its-index
/// model generalized from a single implicit `=` to an explicit operator list), and the
/// `(column, operator)` element vector the conjunction probe needs. Held in ascending
/// name byte order on the table (the catalog's on-disk order). The NULL rule (§7) is enforced
/// at probe time: a row with a NULL in any excluded column never conflicts.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct ExclusionConstraint {
    pub name: String,
    /// The backing GiST index's name (equal to `name` for a GX3 constraint — it owns the index).
    pub index: String,
    pub elements: Vec<ExclusionElement>,
}

/// A user-defined **composite (row) type** (spec/design/composite.md): a named, ordered list of
/// typed fields, living in the database's type catalog (a database-level object, not per-table).
/// Created by `CREATE TYPE name AS (field type, …)`, referenced by name from a column's `Type`.
/// Recursive — a field's `ty` may itself be `Type::Composite` (a nested composite, persisted
/// by name; spec/fileformat/format.md *Composite-type entry*).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct CompositeType {
    /// The exact type name (grammar.md §3); looked up byte-exactly.
    pub name: String,
    /// The fields in declaration order (≥ 1).
    pub fields: Vec<CompositeField>,
}

/// One field of a composite type: its name, type, and declared nullability.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct CompositeField {
    pub name: String,
    pub ty: Type,
    /// The decimal `numeric(p,s)` typmod when `ty` is `decimal`, else `None` (mirrors `Column`).
    pub decimal: Option<DecimalTypmod>,
    /// The `varchar(n)` max-length typmod when `ty` is `text`, else `None` (mirrors `Column`,
    /// spec/design/types.md §15).
    pub varchar_len: Option<u32>,
    /// The timestamp precision / interval qualifier typmod (mirrors `Column`).
    pub temporal: Option<TemporalTypmod>,
    /// Whether the field was declared `NOT NULL`.
    pub not_null: bool,
    /// The domain the field was declared with (spec/design/domain.md §2), else `None`.
    pub domain: Option<DomainUse>,
}

/// A **sequence** (spec/design/sequences.md): a named, persisted, monotonic i64 generator —
/// the third database-level catalog-object kind (after tables and composite types). The
/// definition fields (`increment`/`min_value`/`max_value`/`start`/`cache`/`cycle`) are immutable;
/// `last_value` + `is_called` are the mutable counter state a `nextval` advances. The whole struct
/// lives in the snapshot catalog, so the counter is transactional by construction (sequences.md §5).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct SequenceDef {
    /// The exact sequence name (grammar.md §3); looked up byte-exactly.
    pub name: String,
    /// The step per `nextval` (non-zero). Positive = ascending, negative = descending.
    pub increment: i64,
    /// The inclusive lower bound.
    pub min_value: i64,
    /// The inclusive upper bound.
    pub max_value: i64,
    /// The first value `nextval` returns (on a fresh sequence, `last_value == start`).
    pub start: i64,
    /// The PostgreSQL `CACHE` size — stored for fidelity but behaves as 1 (sequences.md §7).
    pub cache: i64,
    /// Whether `nextval` wraps at a bound (`CYCLE`) instead of raising `2200H`.
    pub cycle: bool,
    /// The mutable counter: the most recent value produced (or `start` before the first call).
    pub last_value: i64,
    /// Whether `nextval` has been called: `false` ⇒ the next call returns `last_value` (= `start`)
    /// without incrementing; `true` ⇒ it adds `increment` (PostgreSQL's `is_called`).
    pub is_called: bool,
    /// The `OWNED BY` link for a sequence created by a `serial` column (spec/design/sequences.md
    /// §12) — `Some` records the owning table + column ordinal, `None` for a plain `CREATE
    /// SEQUENCE`. Persisted (format_version 13, the `has_owner` flag bit): it drives `DROP TABLE`
    /// auto-drop and the `DROP SEQUENCE` 2BP01. A plain `DEFAULT nextval('s')` creates **no** owner
    /// link (PG — sequences.md §10 decision 4).
    pub owned_by: Option<SeqOwner>,
}

/// A view (spec/design/views.md §3): a named, persisted query, the fifth database-level catalog
/// object. It has no storage of its own. The definition is the canonical token text of its body
/// after `*` freezing and `RENAME` rewrites; reading the view plans it again as the equivalent
/// derived table (§4). Output types are never stored — planning derives them.
#[derive(Clone, Debug)]
pub struct ViewDef {
    /// The exact view name (grammar.md §3).
    pub name: String,
    /// The output column names, in order (the column list applied over the body's names).
    pub columns: Vec<String>,
    /// The stored canonical definition (format.md *Check-expression text*).
    pub definition: String,
    /// The tables and views the body reads, in ascending name byte order (§6).
    pub deps: Vec<ViewDep>,
    /// The parsed definition — parsed at create and at load, never persisted. Shared, so a
    /// snapshot clone stays cheap. `None` when the stored definition does not parse in this binary
    /// (spec/design/unparsable-definitions.md §3.1): every use of the view is `XX003`, and
    /// `definition` is written back verbatim.
    pub body: Option<std::sync::Arc<crate::ast::QueryExpr>>,
    /// The body's nesting depth (spec/design/views.md §4.1), from the same parse as `body`.
    pub depth: usize,
    /// The view's check option, if any (spec/design/views.md §15.6).
    pub check_option: Option<crate::ast::CheckOption>,
    /// Each output column's default (spec/design/views.md §16.1), index-aligned with `columns`:
    /// the canonical text, parsed (`unparsed` when this binary cannot parse it).
    pub defaults: Vec<Option<DefaultExpr>>,
    /// The `security_barrier` option (views.md §16.2): no outer predicate is pushed into the body.
    pub security_barrier: bool,
    /// The `security_invoker` option (views.md §16.2): the body's relations are checked against
    /// the session that reads or writes through the view.
    pub security_invoker: bool,
    /// A materialized view (spec/design/materialized-views.md §5): the view half of a relation whose
    /// rows live in the same-named table (the table half).
    pub materialized: bool,
    /// Whether a materialized view is populated (§4); always `false` for a plain view.
    pub populated: bool,
}

/// What a view dependency names (format.md *View entry* `dep_kind`).
#[derive(Clone, Copy, PartialEq, Eq, Debug, PartialOrd, Ord)]
pub enum ViewDepKind {
    Table,
    View,
    /// A sequence the body names in a constant `nextval` / `currval` / `setval` argument (§6, v48).
    Sequence,
    /// A composite type the body names or outputs (§6, v48).
    Type,
}

/// One persisted view dependency (spec/design/views.md §6): a table with the exact set of its
/// columns the body references (ascending byte order), or a view (no columns).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct ViewDep {
    pub kind: ViewDepKind,
    pub name: String,
    pub columns: Vec<String>,
}

/// The `OWNED BY` reference of a `serial`-created sequence (spec/design/sequences.md §12): the
/// owning table (original case) and the owning column's 0-based ordinal. Persisted on the sequence
/// catalog entry (format.md *Sequence entry*, v13).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct SeqOwner {
    pub table: String,
    pub column: u16,
}

/// A sequence's value data type (`AS smallint | integer | bigint`, spec/design/sequences.md §14).
/// Its **only** effect is on the bounds: it sets the default + validated MINVALUE/MAXVALUE. The
/// counter is always an `i64`, and the type is not persisted (it is reducible to the bounds), so this
/// is a parse/build-time concept only.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum SeqDataType {
    SmallInt,
    Integer,
    BigInt,
}

impl SeqDataType {
    /// The inclusive value range `[T_min, T_max]` of the type (the natural `i16`/`i32`/`i64` range).
    pub fn range(self) -> (i64, i64) {
        match self {
            SeqDataType::SmallInt => (i16::MIN as i64, i16::MAX as i64),
            SeqDataType::Integer => (i32::MIN as i64, i32::MAX as i64),
            SeqDataType::BigInt => (i64::MIN, i64::MAX),
        }
    }

    /// The PostgreSQL type name used in error messages (`smallint` / `integer` / `bigint`).
    pub fn pg_name(self) -> &'static str {
        match self {
            SeqDataType::SmallInt => "smallint",
            SeqDataType::Integer => "integer",
            SeqDataType::BigInt => "bigint",
        }
    }

    /// The type defaults for an ascending (`increment > 0`) vs descending sequence, before any
    /// explicit MIN/MAX/START override (PostgreSQL `init_params`): ascending ⇒ `[1, T_max]`,
    /// start = MIN; descending ⇒ `[T_min, -1]`, start = MAX.
    pub fn default_bounds(self, increment: i64) -> (i64, i64) {
        let (lo, hi) = self.range();
        if increment < 0 { (lo, -1) } else { (1, hi) }
    }

    /// Resolve an `AS <name>` type to a sequence data type, or `None` if the name is not an integer
    /// type (caller raises `22023` "sequence type must be smallint, integer, or bigint").
    pub fn from_type_name(name: &str) -> Option<SeqDataType> {
        Self::for_scalar(ScalarType::from_name(name)?)
    }

    /// The sequence data type matching a column's integer scalar (`serial`/identity auto-wiring): an
    /// `i16`/`i32`/`i64` column maps to `smallint`/`integer`/`bigint`; any other scalar → `None`.
    pub fn for_scalar(s: ScalarType) -> Option<SeqDataType> {
        match s {
            ScalarType::Int16 => Some(SeqDataType::SmallInt),
            ScalarType::Int32 => Some(SeqDataType::Integer),
            ScalarType::Int64 => Some(SeqDataType::BigInt),
            _ => None,
        }
    }
}

/// A table definition.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct Table {
    pub name: String,
    pub columns: Vec<Column>,
    /// The primary-key member column ordinals in **key order** (which may differ from
    /// declaration order — constraints.md §3; the v5 catalog persists this list). Empty =
    /// no primary key (synthetic rowid keys). The per-column `primary_key` flag is derived
    /// membership convenience; this list is the authority for order.
    pub pk: Vec<usize>,
    /// The table's CHECK constraints in **evaluation order** — ascending byte order of the
    /// exact name (spec/design/constraints.md §4.4); the on-disk catalog stores them in
    /// this same order. Empty for an unchecked table.
    pub checks: Vec<CheckConstraint>,
    /// The table's secondary indexes in **ascending name byte order** (the catalog's
    /// on-disk order and the planner's tie-break order — spec/design/indexes.md §5/§6).
    pub indexes: Vec<IndexDef>,
    /// The table's FOREIGN KEY constraints in **ascending name byte order** (the catalog's
    /// on-disk order and the child-side evaluation order — spec/design/constraints.md §6.9).
    /// Empty for a table with none.
    pub foreign_keys: Vec<ForeignKeyConstraint>,
    /// The table's `EXCLUDE` constraints in **ascending name byte order** (the catalog's
    /// on-disk order — spec/design/gist.md §7/§8). Each is backed by a GiST index in `indexes`.
    /// Empty for a table with none.
    pub exclusions: Vec<ExclusionConstraint>,
    /// A temporary table's end-of-transaction action (spec/design/temp-tables.md §5.1). Always
    /// [`OnCommit::PreserveRows`] for a persistent or attached table; never serialized (temp catalog
    /// entries never reach a file).
    pub on_commit: OnCommit,
    /// Marks the synthetic one-column relation of a scalar set-returning function in FROM
    /// (spec/design/functions.md §10): its label is also a whole-row reference to its one column
    /// (PostgreSQL's `makeWholeRowVar` for a scalar function). Never set on a catalog table; never
    /// serialized.
    pub scalar_func: bool,
}

/// What a commit does to a temporary table (spec/design/temp-tables.md §5.1): keep it (the default),
/// empty it, or drop it.
#[derive(Clone, Copy, PartialEq, Eq, Debug, Default)]
pub enum OnCommit {
    #[default]
    PreserveRows,
    DeleteRows,
    Drop,
}

/// A fully-resolved storage/codec column type (spec/design/composite.md §4): a scalar, or a
/// composite resolved to the codec/coercion tree of its fields. Built **once** from a catalog
/// `Type` against the snapshot's composite-type definitions ([`resolve_col_type`]) and held by the
/// `TableStore`, so the value codec and store-coercion never re-walk the type catalog on every row.
/// Recursive — a composite field may itself be composite. The codec reads only the scalar / field
/// structure; the field `typmod` / `not_null` are consulted by store-coercion (executor).
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum ColType {
    Scalar(ScalarType),
    /// A composite type's resolved fields, in declaration order. `name` is the (original-case)
    /// type name, used in store-coercion error messages.
    Composite {
        name: String,
        fields: Vec<ColField>,
    },
    /// An array's resolved element type (spec/design/array.md §3). Structural — the element type
    /// is carried inline, recursively; v1 element types are scalars (composite/nested-array
    /// elements are deferred). The codec reads the element structure; store-coercion coerces each
    /// element to it.
    Array(Box<ColType>),
    /// A range's resolved element type (spec/design/ranges.md §3). Structural like array — the
    /// element is carried inline, but is always one of the six scalar subtypes (`i32`/`i64`/
    /// `decimal`/`timestamp`/`timestamptz`/`date`), never composite/array/nested-range. The codec
    /// reads the element scalar for the bound bodies; the descriptor (discreteness) is re-derived
    /// from the element via `range::range_for_element`.
    Range(Box<ColType>),
    /// A **table column** declared `numeric(p,s)` with `p ≤ 38` (spec/fileformat/format.md v51/v61,
    /// spec/design/decimal.md §6a): a `decimal` whose leaf slot is the value's unscaled integer in
    /// `width` (2, 4, 8, or 16) bytes, read at display scale `max(scale, 0)`, instead of the
    /// variable-width decimal codec. It is a `decimal` everywhere but the leaf slot — [`ColType::scalar`] answers
    /// `Decimal`, and keys, comparison, coercion, and rendering are the scalar's. Built only by
    /// [`store_col_type`] for a top-level column; a decimal field, element, or range bound is
    /// always `Scalar(Decimal)`.
    FixedDecimal {
        width: u8,
        scale: i16,
    },
    /// An enum type's resolved label table (spec/design/enum.md §3): the codec maps a stored sort
    /// key to its shared label entry through it. Rebuilt for every table that uses the type when
    /// `ALTER TYPE … ADD VALUE` changes it.
    Enum(Arc<EnumType>),
    /// A use of a host type (spec/design/host-types.md §8): its entry and the layout the use stores
    /// in (its class's carrier scalar and width) — the codec, leaf regions, keys and statistics treat
    /// the value as that class's built-in type, and the decode entry points wrap each value in a host
    /// value of the entry (its registered form). A class rule may make the use's class differ from
    /// the entry's (layout-classes.md §13.7 7i): every byte rule reads the use's.
    Host(crate::host_type::HostUse),
}

/// The database's enum types by exact name (spec/design/enum.md).
pub type EnumMap = HashMap<String, Arc<EnumType>>;

/// The resolved **stored** type of a table column: [`resolve_col_type`] of its declared type,
/// except that a `numeric(p,s)` column whose typmod gives it a stored width is
/// [`ColType::FixedDecimal`]. The width is the decimal entry's rule from typmod to width
/// (`HostTypeEntry::width_of_typmod`, layout-classes.md §13.7 7h item 2), read here once per
/// column, never per value. This is the type a table's store and leaf codec hold; a type resolved
/// for a cast, an element, or a field goes through [`resolve_col_type`], which never yields the
/// fixed form.
///
/// A `decimal`-class host type naming `decimal_io` (its directory entry's flags bit 7,
/// `HostLayout::dec_pack`; builtin-registration.md §7 step 7f) takes the same slot by the same rule
/// over its packed typmod, so a host column declared `money2(8,2)` stores as `numeric(8,2)` does
/// (`HostUse::slot`). Its values stay host values: the slot's encoders read the carried decimal and
/// its decoders wrap the decimal in the column's type.
pub fn store_col_type(
    col: &Column,
    types: &HashMap<String, CompositeType>,
    enums: &EnumMap,
) -> ColType {
    if let (Type::Scalar(s @ ScalarType::Decimal), Some(tm)) = (&col.ty, col.decimal)
        && let Some(rule) =
            crate::host_type::preloaded_of_scalar(*s).and_then(|e| e.width_of_typmod)
    {
        let width = rule(crate::executor::Typmod::of_column(col));
        if width != 0 {
            return ColType::FixedDecimal {
                width,
                scale: tm.scale,
            };
        }
    }
    if let Type::Host(h) = &col.ty
        && h.layout.dec_pack
        && let Some(tm) = h.typmod
        && let Some((Some(d), _, _)) = (crate::format::type_directory::DECIMAL_TYPMOD.unpack)(tm)
    {
        let width = crate::host_type::decimal_width_of_typmod(crate::executor::Typmod {
            decimal: Some(d),
            ..crate::executor::Typmod::NONE
        });
        if width != 0 {
            let mut u = crate::host_type::HostUse::of_ref(h);
            u.slot = Some(crate::host_type::DecSlot {
                width,
                scale: d.scale,
            });
            return ColType::Host(u);
        }
    }
    resolve_col_type(&col.ty, types, enums)
}

/// One resolved field of a [`ColType::Composite`] — its name, recursively-resolved type, the
/// decimal typmod (when the field is `decimal`), and declared nullability (mirrors `CompositeField`,
/// but with the type fully resolved for the codec/coercion path).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct ColField {
    pub name: String,
    pub ty: ColType,
    pub typmod: Option<DecimalTypmod>,
    /// The `varchar(n)` max-length typmod when `ty` is `text` (spec/design/types.md §15).
    pub varchar_len: Option<u32>,
    /// The timestamp precision / interval qualifier typmod (mirrors `Column`).
    pub temporal: Option<TemporalTypmod>,
    /// A host field's typmod (spec/design/host-types.md §2.5): its catalog type's
    /// `HostTypeRef::typmod`.
    pub host_typmod: Option<i32>,
    pub not_null: bool,
}

/// Resolve a catalog [`Type`] into a self-contained [`ColType`] against the database's composite
/// definitions (keyed by exact name, the `Snapshot.types` map). A composite reference is
/// looked up by exact name and recursively resolved; the lookup is guaranteed to succeed
/// because `validate_composite_types` (the two-pass load / `CREATE TYPE` gate) proved every
/// reference exists and the graph is acyclic before any store is built (spec/design/composite.md §3).
pub fn resolve_col_type(
    ty: &Type,
    types: &HashMap<String, CompositeType>,
    enums: &EnumMap,
) -> ColType {
    match ty {
        Type::Scalar(s) => ColType::of_scalar(*s),
        Type::Host(h) => ColType::Host(crate::host_type::HostUse::of_ref(h)),
        Type::Enum(r) => ColType::Enum(Arc::clone(
            enums
                .get(&r.name)
                .expect("enum type reference resolved at load / CREATE TABLE"),
        )),
        Type::Composite(r) => {
            let def = types
                .get(&r.name)
                .expect("composite type reference resolved by validate_composite_types");
            ColType::Composite {
                name: def.name.clone(),
                fields: def
                    .fields
                    .iter()
                    .map(|f| ColField {
                        name: f.name.clone(),
                        ty: resolve_col_type(&f.ty, types, enums),
                        typmod: f.decimal,
                        varchar_len: f.varchar_len,
                        temporal: f.temporal,
                        host_typmod: crate::host_type::host_typmod_of(&f.ty),
                        not_null: f.not_null,
                    })
                    .collect(),
            }
        }
        Type::Array(elem) => ColType::Array(Box::new(resolve_col_type(elem, types, enums))),
        // A range column (spec/design/ranges.md §3): structural like array, the element resolved
        // inline. The element is always one of the six scalar subtypes, so the recursion bottoms
        // out at `ColType::Scalar` immediately.
        Type::Range(elem) => ColType::Range(Box::new(resolve_col_type(elem, types, enums))),
        // An anonymous record (a derived relation's synthetic column, composite.md §1) resolves to
        // the composite shape it carries inline — the same codec, comparison, and rendering as a
        // named composite, under PostgreSQL's display name `record`.
        Type::Record(fields) => ColType::Composite {
            name: "record".to_string(),
            fields: fields
                .iter()
                .map(|(name, ty)| ColField {
                    name: name.clone(),
                    ty: resolve_col_type(ty, types, enums),
                    typmod: None,
                    varchar_len: None,
                    temporal: None,
                    host_typmod: None,
                    not_null: false,
                })
                .collect(),
        },
    }
}

/// The self-describing value type of every decimal ([`ColType::value_type`]).
static DECIMAL_VALUE: ColType = ColType::Scalar(ScalarType::Decimal);

impl ColType {
    /// The `ColType` of scalar `s` (a scalar member, or a class carrier: a raw use of its class).
    pub(crate) fn of_scalar(s: ScalarType) -> ColType {
        ColType::Scalar(s)
    }

    /// The type of this column's values **outside a leaf slot** — the self-describing value codec
    /// a statistics entry, a catalog constant, or an overflow payload uses
    /// (spec/fileformat/format.md "Fixed-width column slot": the fixed form is the leaf slot only).
    /// A [`ColType::FixedDecimal`] column's values are plain decimals there, and a host column's
    /// with a slot (`HostUse::slot`, v89) take the type's variable-width codec; every other type is
    /// itself.
    pub fn value_type(&self) -> std::borrow::Cow<'_, ColType> {
        match self {
            ColType::FixedDecimal { .. } => std::borrow::Cow::Borrowed(&DECIMAL_VALUE),
            ColType::Host(u) if u.slot.is_some() => {
                let mut u = u.clone();
                u.slot = None;
                std::borrow::Cow::Owned(ColType::Host(u))
            }
            other => std::borrow::Cow::Borrowed(other),
        }
    }

    /// The inner scalar type (the `Scalar` arm). A container/composite reaches a scalar-only path
    /// only after the caller branches on the arm — the resolved-type mirror of [`Type::scalar`].
    pub fn scalar(&self) -> ScalarType {
        match self {
            ColType::Scalar(s) => *s,
            ColType::FixedDecimal { .. } => ScalarType::Decimal,
            ColType::Composite { name, .. } => unreachable!(
                "composite type {name} used where a scalar was expected (spec/design/composite.md)"
            ),
            ColType::Array(_) => {
                unreachable!("array type used where a scalar was expected (spec/design/array.md)")
            }
            ColType::Range(_) => {
                unreachable!("range type used where a scalar was expected (spec/design/ranges.md)")
            }
            ColType::Enum(e) => unreachable!(
                "enum type {} used where a scalar was expected (spec/design/enum.md)",
                e.name
            ),
            // A host type takes every byte rule of its use's class's carrier scalar (i16/i32/i64,
            // uuid for bytes(n) — its width read from the use —, bytea for varbytes;
            // spec/design/host-types.md §8).
            ColType::Host(e) => e.carrier(),
        }
    }

    /// Whether this resolved type mentions the enum type `name`, at any depth (a column, an array
    /// element, a composite field) — the stores `ALTER TYPE … ADD VALUE` must rebuild.
    pub fn mentions_enum(&self, name: &str) -> bool {
        match self {
            ColType::Enum(e) => e.name == name,
            ColType::Array(e) | ColType::Range(e) => e.mentions_enum(name),
            ColType::Composite { fields, .. } => fields.iter().any(|f| f.ty.mentions_enum(name)),
            ColType::Scalar(_) | ColType::FixedDecimal { .. } | ColType::Host(_) => false,
        }
    }

    /// Whether this resolved type is **key-encodable** (spec/design/encoding.md §2.15,
    /// spec/design/composite.md §6): every scalar, every `range`, and every scalar-element `array`
    /// is keyable; a `composite` is keyable **iff every field is** (recursive). The one non-keyable
    /// inner type is an **array whose element is itself a composite** — the array key admits only
    /// scalar elements (§2.14), so an `array`-of-`composite` (whether a column or a composite field)
    /// stays a deferred `0A000` key even now that the bare `composite` container is keyable. The
    /// recursion terminates: the composite type graph is proven acyclic and depth-bounded
    /// (`MAX_COMPOSITE_DEPTH`) at `CREATE TYPE` (spec/design/composite.md §3).
    pub fn keyable(&self) -> bool {
        match self {
            // A scalar is keyable unless it is `jsonpath` or the jsonb class's carrier (non-keyable,
            // §2.13).
            ColType::Scalar(s) => s.is_keyable(),
            ColType::FixedDecimal { .. } => true,
            // An enum keys by its label's sort key (`enum-sortkey-terminated`, encoding.md §2.17).
            ColType::Enum(_) => true,
            // A host type keys by its class or its custom key; a non-comparable one has no key
            // (host-types.md §2.3), nor yet does the jsonb class.
            ColType::Host(h) => h.entry.keyable(),
            // A range's element is always a keyable range subtype (spec/design/ranges.md §2).
            ColType::Range(_) => true,
            // A scalar-element array is keyable (`float` included); an array-of-composite is not
            // (the array key admits only scalar elements, §2.14).
            ColType::Array(elem) => match &**elem {
                ColType::Scalar(s) => s.is_keyable(),
                ColType::Enum(_) => true,
                ColType::Host(h) => h.entry.keyable(),
                _ => false,
            },
            ColType::Composite { fields, .. } => fields.iter().all(|f| f.ty.keyable()),
        }
    }
}

impl Table {
    /// Index of the named column (exact name, grammar.md §3), if present.
    pub fn column_index(&self, name: &str) -> Option<usize> {
        self.columns.iter().position(|c| c.name == name)
    }

    /// The primary-key member columns' indices in KEY order (the explicit `pk` list — the
    /// v5 catalog persists key order independent of declaration order). Empty = the table
    /// has no primary key (synthetic rowid keys).
    pub fn pk_indices(&self) -> &[usize] {
        &self.pk
    }

    /// The primary-key column's index iff the key is SINGLE-column. Callers that genuinely require
    /// one member (notably OR/IN interval sets) use this helper; tuple bounds iterate `pk_indices`.
    pub fn primary_key_index(&self) -> Option<usize> {
        match self.pk.as_slice() {
            [i] => Some(*i),
            _ => None,
        }
    }
}

// --- Stored definitions this binary cannot parse (spec/design/unparsable-definitions.md) ---------
// The catalog load keeps a view, CHECK, expression DEFAULT, or expression/partial index whose stored
// text the parser rejects, marked unparsed with its text verbatim. Only a statement that needs the
// parsed form fails, with XX003, before it reads or writes a row.

pub(crate) fn unparsable_error(detail: String) -> crate::error::EngineError {
    crate::error::EngineError::new(
        crate::sqlstate::SqlState::UnparsableStoredDefinition,
        format!("stored definition does not parse in this version of jed: {detail}"),
    )
}

pub(crate) fn unparsable_view_error(name: &str) -> crate::error::EngineError {
    unparsable_error(format!("view \"{name}\""))
}

pub(crate) fn unparsable_check_error(table: &str, check: &str) -> crate::error::EngineError {
    unparsable_error(format!("check constraint \"{check}\" of table \"{table}\""))
}

pub(crate) fn unparsable_default_error(table: &str, column: &str) -> crate::error::EngineError {
    unparsable_error(format!(
        "default of column \"{column}\" of table \"{table}\""
    ))
}

pub(crate) fn unparsable_generated_error(table: &str, column: &str) -> crate::error::EngineError {
    unparsable_error(format!(
        "generation expression of column \"{column}\" of table \"{table}\""
    ))
}

pub(crate) fn unparsable_index_error(table: &str, index: &str) -> crate::error::EngineError {
    unparsable_error(format!("index \"{index}\" of table \"{table}\""))
}

/// Whether `e` is `XX003`. View re-validation reports a dependent that fails to plan as the generic
/// `0A000`; an unparsed view reached while planning it passes through instead, so the error names the
/// view that needs a newer jed.
pub(crate) fn is_unparsable_error(e: &crate::error::EngineError) -> bool {
    e.code() == crate::sqlstate::SqlState::UnparsableStoredDefinition.code()
}

impl IndexDef {
    /// Whether an expression key or the predicate did not parse (§3.4).
    pub fn unparsed(&self) -> bool {
        self.keys
            .iter()
            .any(|k| matches!(k, IndexKey::Expr(e) if e.unparsed))
            || self.predicate.as_ref().is_some_and(|p| p.unparsed)
    }
}

impl Table {
    /// `XX003` for the first unparsed check (name order), expression default (column order, when
    /// `defaults`), or index (catalog order). The ALTER TABLE actions that analyze or rewrite every
    /// stored expression of a table call it before they change anything (§3.2–§3.4); DROP COLUMN
    /// passes `defaults = false`, since a default cannot reference a column.
    pub(crate) fn unparsed_error(&self, defaults: bool) -> crate::error::Result<()> {
        if let Some(c) = self.checks.iter().find(|c| c.unparsed) {
            return Err(unparsable_check_error(&self.name, &c.name));
        }
        // A generation expression names the columns it depends on, so every caller needs it parsed.
        if let Some(col) = self
            .columns
            .iter()
            .find(|c| c.generated.as_ref().is_some_and(|g| g.unparsed))
        {
            return Err(unparsable_generated_error(&self.name, &col.name));
        }
        if defaults {
            for col in &self.columns {
                if col.default_expr.as_ref().is_some_and(|d| d.unparsed) {
                    return Err(unparsable_default_error(&self.name, &col.name));
                }
            }
        }
        if let Some(ix) = self.indexes.iter().find(|ix| ix.unparsed()) {
            return Err(unparsable_index_error(&self.name, &ix.name));
        }
        Ok(())
    }
}
