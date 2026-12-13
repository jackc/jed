package org.jed;

import java.util.ArrayList;
import java.util.List;

/** Iterative recursive CTE, with a fresh working table and one continuous statement meter. */
final class RecursivePlan implements QueryPlan {
    private final List<String> names;
    private final List<SqlType> types;
    private final List<CollationDerivation> collations;
    private final QueryEnvironment scope;
    private final SqlParser.Statement step;
    private final boolean all;
    private final int baseWidth;
    private final SearchCycle searchCycle;
    /** The recursive term's bare string columns, read once as the anchor type (types.md §5). */
    private final SqlValue[] adapted;
    private QueryPlan anchor, preparedStep;
    private RowSpool working, result;
    private RowSpool.Cursor output;
    private DistinctState seen;
    private boolean started;

    RecursivePlan(SqlParser.Cte definition, QueryEnvironment scope) {
        SearchCycle.Marks marks = SearchCycle.marks(definition, scope);
        SqlParser.SetOperation union = validate(definition);
        this.scope = scope; all = union.all();
        anchor = scope.plan(union.left()); baseWidth = anchor.types().size();
        if (definition.columns().size() > baseWidth) { anchor.close(); throw new SqlException("42P10", "too many CTE aliases"); }
        List<String> names = new ArrayList<>(anchor.names());
        for (int i = 0; i < definition.columns().size(); i++) names.set(i, definition.columns().get(i));
        try { searchCycle = SearchCycle.present(definition) ? new SearchCycle(definition, names, anchor.types(), scope, marks) : null; }
        catch (RuntimeException | Error failure) { anchor.close(); throw failure; }
        this.names = searchCycle == null ? List.copyOf(names) : searchCycle.names();
        types = searchCycle == null ? anchor.types() : searchCycle.types();
        var collations = new ArrayList<>(anchor.collations());
        while (collations.size() < types.size()) collations.add(CollationDerivation.NONE);
        this.collations = List.copyOf(collations);
        adapted = new SqlValue[types.size()];
        try {
            if (!all) for (SqlType type : types) ScalarPlan.requireComparable(type);
            scope.cte(definition.name(), new CtePlan(this::workingReference, this.names, types, this.collations));
            step = searchCycle == null ? union.right() : searchCycleStep(union.right(), definition.name(), scope);
            preparedStep = scope.plan(step);
            if (preparedStep.types().size() != types.size()) throw new SqlException("42601", "recursive terms have different column counts");
            String[] literals = Engine.literalColumns(union.right()), anchorLiterals = Engine.literalColumns(union.left());
            for (int i = 0; i < types.size(); i++) {
                // An anchor's bare string beside a string-native term column is read as it first (unification), then the types must match.
                if (i < anchorLiterals.length && anchorLiterals[i] != null && !(i < literals.length && literals[i] != null) && ScalarPlan.literalContext(preparedStep.types().get(i)) != null)
                    SqlCasts.literal(anchorLiterals[i], preparedStep.types().get(i), null);
                // A bare string column of the term is read as the anchor's string-native type (types.md §5).
                if (i < literals.length && literals[i] != null && ScalarPlan.literalContext(types.get(i)) != null) { adapted[i] = SqlCasts.literal(literals[i], types.get(i), null); continue; }
                if (!collations.get(i).asColumn().equals(preparedStep.collations().get(i).asColumn())) throw new SqlException("42P21", "recursive term changes collation");
                try { if (!ScalarPlan.common(types.get(i), preparedStep.types().get(i)).equals(types.get(i))) throw SqlException.typeMismatch("recursive term widens anchor type"); }
                catch (SqlException failure) { if (failure.sqlState().equals("42846")) throw failure; throw SqlException.typeMismatch("recursive term does not preserve anchor type"); }
            }
        } catch (RuntimeException | Error failure) { close(); throw failure; }
    }
    /** PostgreSQL's checkWellFormedRecursion order (recursive-cte.md §6, §9.3). */
    private static SqlParser.SetOperation validate(SqlParser.Cte definition) {
        if (definition.body() instanceof SqlParser.QueryTail tail && tail.query() instanceof SqlParser.SetOperation set && set.kind().equals("union")) throw new SqlException("0A000", "recursive query ORDER BY/LIMIT/OFFSET");
        if (!(definition.body() instanceof SqlParser.SetOperation union) || !union.kind().equals("union")) throw invalid("recursive query \"" + definition.name() + "\" does not have the form non-recursive-term UNION [ALL] recursive-term");
        new RecursionWalk(definition.name()).query(union.left(), RecursionWalk.Context.NON_RECURSIVE, false);
        boolean searchCycle = SearchCycle.present(definition);
        if (searchCycle) {
            if (!(union.left() instanceof SqlParser.Select)) throw new SqlException("0A000", "with a SEARCH or CYCLE clause, the left side of the UNION must be a SELECT");
            if (union.right() instanceof SqlParser.SetOperation) throw new SqlException("42601", "with a SEARCH or CYCLE clause, the right side of the UNION must be a SELECT");
        }
        RecursionWalk walk = new RecursionWalk(definition.name());
        walk.query(union.right(), RecursionWalk.Context.OK, false);
        if (walk.aggregateLevel) throw invalid("aggregate functions are not allowed in a recursive query's recursive term");
        if (searchCycle && RecursionWalk.searchCycleSelect(union.right(), definition.name()) == null)
            throw new SqlException("0A000", "with a SEARCH or CYCLE clause, the recursive reference to WITH query \"" + definition.name() + "\" must be at the top level of its right-hand SELECT");
        return union;
    }
    /** Adds the SEARCH / CYCLE columns to the SELECT that reads the self-reference, inside a wrapping WITH too. */
    private SqlParser.Statement searchCycleStep(SqlParser.Statement term, String name, QueryEnvironment scope) {
        if (term instanceof SqlParser.With with) return new SqlParser.With(with.recursive(), with.ctes(), searchCycleStep(with.body(), name, scope));
        return searchCycle.recursive((SqlParser.Select)term, name, scope);
    }
    private static SqlException invalid(String message) { return new SqlException("42P19", message); }
    /** The recursive term's reference to the working table; it learns which columns the term reads. */
    interface Working { void touch(boolean[] mask); }
    private QueryPlan workingReference() {
        abstract class Reference implements QueryPlan, Working {}
        return new Reference() {
            RowSpool.Cursor cursor;
            boolean[] touched;
            MemoryAccount account; long copies;
            public void touch(boolean[] mask) { touched = mask.clone(); }
            public List<String> names() { return names; }
            public List<SqlType> types() { return types; }
            public List<CollationDerivation> collations() { return collations; }
            public Row next(CostMeter meter) {
                if (cursor == null) { copy(meter); cursor = working.cursor(); }
                List<SqlValue> values = cursor.next();
                if (values == null) return null;
                meter.charge(Costs.CTE_SCAN_ROW); meter.guard(); return new Row(names, values);
            }
            /** The term takes a copy of the working table, its read columns only (memory.md §5.1). */
            private void copy(CostMeter meter) {
                account = meter.memory();
                try (RowSpool.Cursor rows = working.cursor()) {
                    List<SqlValue> values;
                    while ((values = rows.next()) != null) {
                        long bytes = MemorySchedule.ROW;
                        for (int c = 0; c < values.size(); c++) bytes = MemoryAccount.add(bytes, touched == null || c < touched.length && touched[c] ? MemoryAccount.value(values.get(c)) : MemorySchedule.VALUE);
                        account.reserve(bytes); copies += bytes;
                    }
                }
            }
            public void close() { if (cursor != null) cursor.close(); if (copies != 0) { account.release(copies); copies = 0; } }
        };
    }
    private RowSpool evaluate(QueryPlan plan, CostMeter meter, boolean seed) {
        if (seen != null) return deduplicate(plan, meter, seed);
        RowSpool next = new RowSpool(types, 0, null, meter.memory());
        try (plan) {
            Row row;
            while ((row = plan.next(meter)) != null) {
                List<SqlValue> values = new ArrayList<>();
                meter.guard();
                for (int i = 0; i < baseWidth; i++) values.add(!seed && adapted[i] != null ? adapted[i] : SqlCasts.cast(row.get(i), types.get(i), meter));
                if (searchCycle != null) {
                    if (!seed) values.addAll(row.values().subList(baseWidth, row.values().size()));
                    List<SqlValue> generated = searchCycle.apply(values, seed, meter);
                    if (generated == null) continue;
                    values = generated;
                }
                if (seen != null) {
                    for (SqlValue value : values) meter.charge(MemoryAccount.payload(value) * Costs.HASH_KEY);
                    meter.guard(); if (!seen.add(values)) continue;
                }
                next.append(values); result.append(values);
            }
            return next;
        } catch (RuntimeException | Error failure) { next.close(); throw failure; }
    }
    /**
     * A UNION (distinct) term (memory.md §5.3 "Recursive UNION dedup drops"): its rows are taken in
     * the order the term produced them; a duplicate is released at once, and a kept row reserves its
     * dedup entry, then its result copy, and stays charged as the next working table.
     */
    private RowSpool deduplicate(QueryPlan plan, CostMeter meter, boolean seed) {
        // The term's rows are charged once its plan has closed (and released its own buffers), one at a time.
        RowSpool term = new RowSpool(types, 0, null, null), next = null;
        MemoryAccount account = meter.memory(); long held = 0;
        try {
            try (plan) {
                Row row;
                while ((row = plan.next(meter)) != null) {
                    List<SqlValue> values = new ArrayList<>();
                    meter.guard();
                    for (int i = 0; i < baseWidth; i++) values.add(!seed && adapted[i] != null ? adapted[i] : SqlCasts.cast(row.get(i), types.get(i), meter));
                    if (searchCycle != null) {
                        if (!seed) values.addAll(row.values().subList(baseWidth, row.values().size()));
                        List<SqlValue> generated = searchCycle.apply(values, seed, meter);
                        if (generated == null) continue;
                        values = generated;
                    }
                    term.append(values);
                }
            }
            try (RowSpool.Cursor cursor = term.cursor()) {
                List<SqlValue> values;
                while ((values = cursor.next()) != null) { long bytes = MemoryAccount.row(values); account.reserve(bytes); held += bytes; }
            }
            next = new RowSpool(types, 0, null, account);
            try (RowSpool.Cursor cursor = term.cursor()) {
                List<SqlValue> values;
                while ((values = cursor.next()) != null) {
                    for (SqlValue value : values) meter.charge(MemoryAccount.payload(value) * Costs.HASH_KEY);
                    meter.guard();
                    long bytes = MemoryAccount.row(values);
                    if (!seen.add(values)) { account.release(bytes); held -= bytes; continue; }
                    account.release(bytes); held -= bytes; next.append(values); result.append(values);
                }
            }
            RowSpool kept = next; next = null; return kept;
        } finally { if (held != 0) account.release(held); term.close(); if (next != null) next.close(); }
    }
    // The recursive edge contributes no estimated work. Only the seed is visible (estimator.md §7).
    @Override public PlanNode explain(boolean verbose) { return anchor.explain(verbose); }
    @Override public List<String> names() { return names; }
    @Override public List<SqlType> types() { return types; }
    @Override public List<CollationDerivation> collations() { return collations; }
    @Override public Row next(CostMeter meter) {
        if (!started) {
            started = true; result = new RowSpool(types, 0, null, meter.memory());
            if (!all) seen = new DistinctState(null, 0, meter.memory());
            QueryPlan seed = anchor; anchor = null; working = evaluate(seed, meter, true);
            while (working.size() != 0) {
                meter.guard(); QueryPlan iteration = preparedStep == null ? scope.plan(step) : preparedStep; preparedStep = null;
                RowSpool next = evaluate(iteration, meter, false); working.close(); working = next;
            }
            working.close(); working = null; if (seen != null) { seen.close(); seen = null; }
            output = result.cursor();
        }
        List<SqlValue> values = output.next(); return values == null ? null : new Row(names, values);
    }
    @Override public void close() {
        if (anchor != null) anchor.close(); if (preparedStep != null) preparedStep.close();
        if (working != null) working.close(); if (result != null) result.close();
        if (output != null) output.close(); if (seen != null) seen.close();
    }
}
