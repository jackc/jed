//! `TRUNCATE` (spec/design/grammar.md §65): resolve every name, complete the list under CASCADE or
//! check it against foreign keys, then empty the tables. Every check precedes the first change.

use super::*;
use crate::ast::{Truncate, TruncateTarget};

/// The tables a TRUNCATE empties in one database, in name byte order.
struct TruncateSet {
    scope: String,
    tables: BTreeSet<String>,
}

impl Engine {
    /// Run a `TRUNCATE`: the row store and every index of each table become empty, its statistics go
    /// stale, and RESTART IDENTITY returns each owned sequence to its start value. Costs nothing.
    pub(crate) fn execute_truncate(&mut self, t: Truncate) -> Result<Outcome> {
        let sets = self.truncate_sets(&t)?;
        for target in &t.targets {
            self.check_truncate_references(target, &sets)?;
        }
        for set in &sets {
            for name in &set.tables {
                if self.truncate_snap(&set.scope).truncate_table(name) {
                    self.mark_estimator_mutation(Some(&set.scope), name);
                }
                if !t.restart_identity {
                    continue;
                }
                let snap = self.truncate_snap(&set.scope);
                for key in snap.sequences_owned_by(name) {
                    let mut def = snap.sequence(&key).expect("an owned sequence").clone();
                    def.last_value = def.start;
                    def.is_called = false;
                    snap.put_sequence(def);
                }
            }
        }
        Ok(Outcome::Statement {
            cost: 0,
            rows_affected: None,
        })
    }

    /// 0A000 when a table outside the list references the listed table `target`, naming the first such
    /// table by name bytes (spec/design/error-fields.md §9.2, §11.9).
    fn check_truncate_references(
        &self,
        target: &TruncateTarget,
        sets: &[TruncateSet],
    ) -> Result<()> {
        let scope = self.truncate_target(target)?;
        let set = sets
            .iter()
            .find(|set| set.scope == scope)
            .expect("truncate_sets holds every listed table");
        let referencing = self
            .snap_for_scope(&scope)
            .expect("truncate_target resolved the database")
            .foreign_key_dependents_excluding(&set.tables);
        let Some(d) = referencing.iter().find(|d| d.dropped_name == target.table) else {
            return Ok(());
        };
        Err(EngineError::new(
            SqlState::FeatureNotSupported,
            "cannot truncate a table referenced in a foreign key constraint",
        )
        .with_detail(Some(format!(
            "Table \"{}\" references \"{}\".",
            d.ref_table_name, d.dropped_name
        )))
        .hinted(&format!(
            "Truncate table \"{}\" at the same time, or use TRUNCATE ... CASCADE.",
            d.ref_table_name
        )))
    }

    /// Add DELETE on each table CASCADE adds to a TRUNCATE (session.md §5.3); the named ones are
    /// collected from the statement. A name that does not resolve is left to execution's error.
    pub(crate) fn collect_truncate_cascade_privs(&self, t: &Truncate, req: &mut PrivReq) {
        if !t.cascade {
            return;
        }
        let Ok(sets) = self.truncate_sets(t) else {
            return;
        };
        for name in sets.iter().flat_map(|set| &set.tables) {
            if !t.targets.iter().any(|target| target.table == *name) {
                req.need_table(name, Privilege::Delete);
            }
        }
    }

    /// Resolve the listed tables and, under CASCADE, add every table referencing one of them,
    /// transitively. A foreign key never crosses databases, so each database has its own closure. The
    /// sets are in order of first mention.
    fn truncate_sets(&self, t: &Truncate) -> Result<Vec<TruncateSet>> {
        let mut sets: Vec<TruncateSet> = Vec::new();
        for target in &t.targets {
            let scope = self.truncate_target(target)?;
            match sets.iter_mut().find(|set| set.scope == scope) {
                Some(set) => {
                    set.tables.insert(target.table.clone());
                }
                None => sets.push(TruncateSet {
                    scope,
                    tables: BTreeSet::from([target.table.clone()]),
                }),
            }
        }
        if t.cascade {
            for set in &mut sets {
                let snap = self
                    .snap_for_scope(&set.scope)
                    .expect("truncate_target resolved the database");
                loop {
                    let referencing = snap.foreign_key_dependents_excluding(&set.tables);
                    if referencing.is_empty() {
                        break;
                    }
                    set.tables
                        .extend(referencing.into_iter().map(|d| d.ref_table_key));
                }
            }
        }
        Ok(sets)
    }

    /// The database holding one listed table: its qualifier, else `temp` when the session has a
    /// temporary relation of that name, else `main` (temp-tables.md §3). A relation that is not a
    /// base table is 42809, a read-only attachment 25006, a missing table 42P01.
    fn truncate_target(&self, target: &TruncateTarget) -> Result<String> {
        let name = target.table.as_str();
        let not_a_table = || {
            Err(EngineError::new(
                SqlState::WrongObjectType,
                format!("\"{name}\" is not a table"),
            ))
        };
        if is_catalog_rel_name(name) {
            return not_a_table();
        }
        self.check_attachment_writable(target.db.as_deref())?;
        // A materialized view's rows live in a table of its own name, so the view is looked up first.
        let other_kind = |snap: &Snapshot| {
            snap.view(name).is_some()
                || snap.find_index(name).is_some()
                || snap.sequence(name).is_some()
        };
        let scope = match &target.db {
            Some(db) => db.clone(),
            None => {
                let temp = self.temp_read_snap();
                let temporary = temp.table(name).is_some() || other_kind(temp);
                if temporary { "temp" } else { "main" }.to_string()
            }
        };
        if self.snap_for_scope(&scope).is_some_and(other_kind) {
            return not_a_table();
        }
        self.check_table_qualifier(target.db.as_deref(), name)
            .map_err(|e| e.at_target(target.table_pos.0))?;
        if self.table_scoped(Some(&scope), name).is_none() {
            return Err(EngineError::new(
                SqlState::UndefinedTable,
                format!("table does not exist: {name}"),
            )
            .at_target(target.table_pos.0));
        }
        Ok(scope)
    }

    /// The working snapshot of a resolved database.
    fn truncate_snap(&mut self, scope: &str) -> &mut Snapshot {
        match scope {
            "temp" => self.temp_working_mut(),
            "main" => self.working_mut(),
            other => self.attach_write_snap(other),
        }
    }
}
