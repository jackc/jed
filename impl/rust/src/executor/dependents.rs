//! The `2BP01` dependent-object Detail (spec/design/error-fields.md §9.11): PostgreSQL's
//! `reportDependentObjects` list of every object a refused drop would have to remove with it.
//! Mirrors impl/go dependents.go and impl/ts dependents.ts.
//!
//! The walk is depth-first from the dropped objects; the dependents of one object are ordered by
//! their description's bytes, an object reached twice is listed once (at its first place), and at
//! most [`MAX_REPORTED_DEPS`] lines are listed.

use super::snapshot::expr_text_names_sequence;
use super::*;
use crate::catalog::DomainUse;
use crate::parser::quote_identifier;

/// The most dependents a Detail lists before summarizing the rest (PostgreSQL's
/// `MAX_REPORTED_DEPS`).
const MAX_REPORTED_DEPS: usize = 100;

/// One object of the dependency graph (§9.11's description table).
#[derive(Clone, Debug)]
pub(crate) enum DepObject {
    Table(String),
    /// A view or materialized view.
    View(String),
    /// An index — a primary key or unique constraint is described as its index. `table` and
    /// `columns` (the indexed column ordinals) find the foreign keys it backs; an index listed as a
    /// dependent carries none.
    Index {
        name: String,
        table: String,
        columns: Vec<usize>,
    },
    Sequence(String),
    /// A composite type, enum, or domain.
    Type(String),
    Column {
        table: String,
        column: String,
    },
    CompositeField {
        ty: String,
        field: String,
    },
    /// A column default; `view` when the column is a view's.
    Default {
        rel: String,
        column: String,
        view: bool,
    },
    /// A table constraint (foreign key, CHECK, EXCLUDE).
    Constraint {
        name: String,
        table: String,
    },
    /// A domain's CHECK constraint.
    DomainConstraint(String),
}

/// One dependent found: the object, its description, and the description of the object it was
/// reached through.
struct Dependent {
    object: DepObject,
    desc: String,
    referenced: String,
}

impl Engine {
    /// The `2BP01` Detail for dropping `roots` (§9.11): `None` when nothing depends on them. A
    /// root's own description is never listed. Read from the catalog as it stood before the
    /// statement (an `ALTER TABLE`'s earlier actions are not seen).
    pub(crate) fn dependents_detail(&self, roots: &[DepObject]) -> Option<String> {
        let mut seen: BTreeSet<String> = roots.iter().map(|r| self.describe_dep(r)).collect();
        let mut lines: Vec<String> = Vec::new();
        // Every target is marked visited; they are walked in reverse statement order (PostgreSQL
        // reports its deletion list backwards).
        for root in roots.iter().rev() {
            self.walk_dependents(root, roots, &mut seen, &mut lines);
        }
        if lines.is_empty() {
            return None;
        }
        if lines.len() > MAX_REPORTED_DEPS {
            let rest = lines.len() - MAX_REPORTED_DEPS;
            lines.truncate(MAX_REPORTED_DEPS);
            let noun = if rest == 1 { "object" } else { "objects" };
            lines.push(format!("and {rest} other {noun} (see server log for list)"));
        }
        Some(lines.join("\n"))
    }

    /// List `object`'s dependents depth-first: each one, then (for a column, a view, or a domain)
    /// its own.
    fn walk_dependents(
        &self,
        object: &DepObject,
        roots: &[DepObject],
        seen: &mut BTreeSet<String>,
        lines: &mut Vec<String>,
    ) {
        let mut deps = self.direct_dependents(object, roots);
        deps.sort_by(|a, b| a.desc.as_bytes().cmp(b.desc.as_bytes()));
        for d in deps {
            if !seen.insert(d.desc.clone()) {
                continue;
            }
            lines.push(format!("{} depends on {}", d.desc, d.referenced));
            let walks = match &d.object {
                DepObject::Column { .. } | DepObject::View(_) => true,
                DepObject::Type(name) => self.read_snap().domain(name).is_some(),
                _ => false,
            };
            if walks {
                self.walk_dependents(&d.object, roots, seen, lines);
            }
        }
    }

    /// The description PostgreSQL's `getObjectDescription` gives `object` (§9.11): relation and
    /// type names quoted by the identifier rule, column and constraint names verbatim.
    pub(crate) fn describe_dep(&self, object: &DepObject) -> String {
        match object {
            DepObject::Table(t) => format!("table {}", quote_identifier(t)),
            DepObject::View(v) => {
                format!("{} {}", self.view_kind_word(v), quote_identifier(v))
            }
            DepObject::Index { name, .. } => format!("index {}", quote_identifier(name)),
            DepObject::Sequence(s) => format!("sequence {}", quote_identifier(s)),
            DepObject::Type(ty) => format!("type {}", quote_identifier(ty)),
            DepObject::Column { table, column } => {
                format!("column {column} of table {}", quote_identifier(table))
            }
            DepObject::CompositeField { ty, field } => {
                format!("column {field} of composite type {}", quote_identifier(ty))
            }
            DepObject::Default { rel, column, view } => format!(
                "default value for column {column} of {} {}",
                if *view {
                    self.view_kind_word(rel)
                } else {
                    "table"
                },
                quote_identifier(rel)
            ),
            DepObject::Constraint { name, table } => {
                format!("constraint {name} on table {}", quote_identifier(table))
            }
            DepObject::DomainConstraint(name) => format!("constraint {name}"),
        }
    }

    /// Every table of both domains (main, then session-temporary), each in name byte order.
    fn dep_tables(&self) -> Vec<&Table> {
        let mut out: Vec<&Table> = Vec::new();
        for snap in [self.read_snap(), self.temp_read_snap()] {
            out.extend(snap.tables_sorted());
        }
        out
    }

    /// The views (either domain) whose dependency list matches `pred`, as dependents reached
    /// through `referenced`.
    fn dep_views(
        &self,
        referenced: &str,
        pred: impl Fn(&ViewDep) -> bool,
        out: &mut Vec<Dependent>,
    ) {
        for (v, _) in self.session_views() {
            if v.deps.iter().any(&pred) {
                let object = DepObject::View(v.name.clone());
                out.push(Dependent {
                    desc: self.describe_dep(&object),
                    object,
                    referenced: referenced.to_string(),
                });
            }
        }
    }

    /// The views reading a sequence `owner` owns (all of a table's when `column` is `None`), each
    /// reached through its sequence.
    fn owned_sequence_dep_views(
        &self,
        owner: &str,
        column: Option<usize>,
        out: &mut Vec<Dependent>,
    ) {
        for snap in [self.read_snap(), self.temp_read_snap()] {
            for seq in snap.sequences_sorted() {
                let owned = seq.owned_by.as_ref().is_some_and(|o| {
                    o.table == owner && column.is_none_or(|c| usize::from(o.column) == c)
                });
                if owned {
                    let referenced = self.describe_dep(&DepObject::Sequence(seq.name.clone()));
                    let name = seq.name.clone();
                    self.dep_views(
                        &referenced,
                        |d| d.kind == ViewDepKind::Sequence && d.name == name,
                        out,
                    );
                }
            }
        }
    }

    /// The direct dependents of `object` (§9.11's "who depends on what").
    fn direct_dependents(&self, object: &DepObject, roots: &[DepObject]) -> Vec<Dependent> {
        let referenced = self.describe_dep(object);
        let mut out: Vec<Dependent> = Vec::new();
        let push = |out: &mut Vec<Dependent>, object: DepObject, referenced: &str| {
            out.push(Dependent {
                desc: self.describe_dep(&object),
                object,
                referenced: referenced.to_string(),
            });
        };
        match object {
            DepObject::Table(name) => {
                self.dep_views(
                    &referenced,
                    |d| d.kind == ViewDepKind::Table && d.name == *name,
                    &mut out,
                );
                for t in self.dep_tables() {
                    // A foreign key on a table being dropped goes with it.
                    let dropped = roots
                        .iter()
                        .any(|r| matches!(r, DepObject::Table(n) if *n == t.name));
                    if dropped {
                        continue;
                    }
                    for fk in &t.foreign_keys {
                        if fk.ref_table == *name {
                            push(
                                &mut out,
                                DepObject::Constraint {
                                    name: fk.name.clone(),
                                    table: t.name.clone(),
                                },
                                &referenced,
                            );
                        }
                    }
                }
                self.owned_sequence_dep_views(name, None, &mut out);
            }
            DepObject::View(name) => {
                self.dep_views(
                    &referenced,
                    |d| d.kind == ViewDepKind::View && d.name == *name,
                    &mut out,
                );
            }
            DepObject::Column { table, column } => {
                let Some(t) = self.table(table) else {
                    return out;
                };
                let Some(ci) = t.columns.iter().position(|c| c.name == *column) else {
                    return out;
                };
                for (j, c) in t.columns.iter().enumerate() {
                    if j != ci
                        && c.generated.as_ref().is_some_and(|g| {
                            check_referenced_columns(&g.expr, &t.columns).contains(&ci)
                        })
                    {
                        push(
                            &mut out,
                            DepObject::Column {
                                table: t.name.clone(),
                                column: c.name.clone(),
                            },
                            &referenced,
                        );
                    }
                }
                self.dep_views(
                    &referenced,
                    |d| {
                        d.kind == ViewDepKind::Table
                            && d.name == *table
                            && d.columns.contains(column)
                    },
                    &mut out,
                );
                // Foreign keys referencing the column; one declared on the column itself (a
                // self-reference using it locally) goes with it.
                for other in self.dep_tables() {
                    for fk in &other.foreign_keys {
                        let local = other.name == t.name && fk.columns.contains(&ci);
                        if fk.ref_table == t.name && fk.ref_columns.contains(&ci) && !local {
                            push(
                                &mut out,
                                DepObject::Constraint {
                                    name: fk.name.clone(),
                                    table: other.name.clone(),
                                },
                                &referenced,
                            );
                        }
                    }
                }
                // An EXCLUDE constraint whose predicate (not an element) reads the column.
                for e in &t.exclusions {
                    let predicate_reads = !e.elements.iter().any(|x| x.column == ci)
                        && t.indexes.iter().any(|i| {
                            i.name == e.index
                                && i.predicate.as_ref().is_some_and(|p| {
                                    check_referenced_columns(&p.expr, &t.columns).contains(&ci)
                                })
                        });
                    if predicate_reads {
                        push(
                            &mut out,
                            DepObject::Constraint {
                                name: e.name.clone(),
                                table: t.name.clone(),
                            },
                            &referenced,
                        );
                    }
                }
                self.owned_sequence_dep_views(&t.name, Some(ci), &mut out);
            }
            DepObject::Index { table, columns, .. } => {
                let set = sorted_unique(columns);
                for t in self.dep_tables() {
                    for fk in &t.foreign_keys {
                        if fk.ref_table == *table && sorted_unique(&fk.ref_columns) == set {
                            push(
                                &mut out,
                                DepObject::Constraint {
                                    name: fk.name.clone(),
                                    table: t.name.clone(),
                                },
                                &referenced,
                            );
                        }
                    }
                }
            }
            DepObject::Sequence(seq) => {
                for t in self.dep_tables() {
                    for c in &t.columns {
                        // An identity column's generator is its sequence itself, not a default
                        // naming it: the column requires the sequence rather than depending on it.
                        let names = c.identity.is_none()
                            && c.default_expr
                                .as_ref()
                                .is_some_and(|d| expr_text_names_sequence(&d.expr_text, seq));
                        if names {
                            push(
                                &mut out,
                                DepObject::Default {
                                    rel: t.name.clone(),
                                    column: c.name.clone(),
                                    view: false,
                                },
                                &referenced,
                            );
                        }
                    }
                }
                for (v, _) in self.session_views() {
                    for (i, d) in v.defaults.iter().enumerate() {
                        if d.as_ref()
                            .is_some_and(|d| expr_text_names_sequence(&d.expr_text, seq))
                        {
                            push(
                                &mut out,
                                DepObject::Default {
                                    rel: v.name.clone(),
                                    column: v.columns[i].clone(),
                                    view: true,
                                },
                                &referenced,
                            );
                        }
                    }
                }
                self.dep_views(
                    &referenced,
                    |d| d.kind == ViewDepKind::Sequence && d.name == *seq,
                    &mut out,
                );
            }
            DepObject::Type(ty) => {
                self.type_dependents(ty, roots, &referenced, &mut out);
            }
            DepObject::CompositeField { .. }
            | DepObject::Default { .. }
            | DepObject::Constraint { .. }
            | DepObject::DomainConstraint(_) => {}
        }
        out
    }

    /// The dependents of the type (composite, enum, or domain) `ty` (§9.11): columns and
    /// composite fields of it, domains over it, stored expressions naming it, and views reading
    /// it. A listed column's own default and generation expression, and every CHECK or index
    /// reading it, go with the column and are not listed.
    fn type_dependents(
        &self,
        ty: &str,
        roots: &[DepObject],
        referenced: &str,
        out: &mut Vec<Dependent>,
    ) {
        let is_domain = self.read_snap().domain(ty).is_some();
        let dropping = |name: &str| {
            roots
                .iter()
                .any(|r| matches!(r, DepObject::Type(n) if n == name))
        };
        let of_type = |t: &Type, domain: Option<&DomainUse>| {
            if is_domain {
                domain.is_some_and(|u| u.name == ty)
            } else {
                domain.is_none() && t.user_type_name() == Some(ty)
            }
        };
        let names = |text: &str, expr: &Expr, unparsed: bool| {
            if unparsed {
                crate::parser::text_names_identifier(text, ty)
            } else {
                super::generated::expr_names_type(expr, ty)
            }
        };
        let push = |out: &mut Vec<Dependent>, object: DepObject| {
            out.push(Dependent {
                desc: self.describe_dep(&object),
                object,
                referenced: referenced.to_string(),
            });
        };
        for t in self.dep_tables() {
            // A materialized view's own columns are never columns of a type: the view is reached
            // through the table column it reads, or as a view naming the type.
            if self.read_snap().matview(&t.name).is_some() {
                continue;
            }
            let listed: Vec<usize> = t
                .columns
                .iter()
                .enumerate()
                .filter(|(_, c)| of_type(&c.ty, c.domain.as_ref()))
                .map(|(j, _)| j)
                .collect();
            for &j in &listed {
                push(
                    out,
                    DepObject::Column {
                        table: t.name.clone(),
                        column: t.columns[j].name.clone(),
                    },
                );
            }
            for (j, c) in t.columns.iter().enumerate() {
                if listed.contains(&j) {
                    continue;
                }
                if let Some(de) = &c.default_expr
                    && names(&de.expr_text, &de.expr, de.unparsed)
                {
                    push(
                        out,
                        DepObject::Default {
                            rel: t.name.clone(),
                            column: c.name.clone(),
                            view: false,
                        },
                    );
                }
                if let Some(de) = &c.generated
                    && names(&de.expr_text, &de.expr, de.unparsed)
                {
                    push(
                        out,
                        DepObject::Column {
                            table: t.name.clone(),
                            column: c.name.clone(),
                        },
                    );
                }
            }
            let reads_listed = |e: &Expr| {
                check_referenced_columns(e, &t.columns)
                    .iter()
                    .any(|j| listed.contains(j))
            };
            for ck in &t.checks {
                if !(!ck.unparsed && reads_listed(&ck.expr))
                    && names(&ck.expr_text, &ck.expr, ck.unparsed)
                {
                    push(
                        out,
                        DepObject::Constraint {
                            name: ck.name.clone(),
                            table: t.name.clone(),
                        },
                    );
                }
            }
            for ix in &t.indexes {
                let mut exprs: Vec<&crate::catalog::IndexKeyExpr> = Vec::new();
                let mut on_listed = false;
                for k in &ix.keys {
                    match k {
                        crate::catalog::IndexKey::Column(j) => on_listed |= listed.contains(j),
                        crate::catalog::IndexKey::Expr(e) => exprs.push(e),
                    }
                }
                exprs.extend(ix.predicate.as_ref());
                on_listed |= exprs.iter().any(|e| !e.unparsed && reads_listed(&e.expr));
                if !on_listed
                    && exprs
                        .iter()
                        .any(|e| names(&e.expr_text, &e.expr, e.unparsed))
                {
                    push(
                        out,
                        DepObject::Index {
                            name: ix.name.clone(),
                            table: t.name.clone(),
                            columns: Vec::new(),
                        },
                    );
                }
            }
        }
        for ct in self.read_snap().composite_types_sorted() {
            for f in &ct.fields {
                if of_type(&f.ty, f.domain.as_ref()) {
                    push(
                        out,
                        DepObject::CompositeField {
                            ty: ct.name.clone(),
                            field: f.name.clone(),
                        },
                    );
                }
            }
        }
        for d in self.read_snap().domains_sorted() {
            if dropping(&d.name) {
                continue;
            }
            let over = if is_domain {
                d.base_domain.as_ref().is_some_and(|u| u.name == ty)
            } else {
                d.base_domain.is_none() && d.ty.user_type_name() == Some(ty)
            };
            let default_names = d
                .default
                .as_ref()
                .is_some_and(|de| names(&de.expr_text, &de.expr, de.unparsed));
            if over || default_names {
                push(out, DepObject::Type(d.name.clone()));
            }
            for ck in &d.checks {
                if names(&ck.expr_text, &ck.expr, ck.unparsed) {
                    push(out, DepObject::DomainConstraint(ck.name.clone()));
                }
            }
        }
        self.dep_views(
            referenced,
            |d| d.kind == ViewDepKind::Type && d.name == ty,
            out,
        );
    }
}
