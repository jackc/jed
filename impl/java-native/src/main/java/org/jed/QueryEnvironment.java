package org.jed;

import java.util.ArrayList;
import java.util.IdentityHashMap;
import java.util.List;

/** Statement snapshot, lexical outer scopes, and once-only uncorrelated subquery folds. */
final class QueryEnvironment implements AutoCloseable {
    Engine.Snapshot readRoot;
    ScalarPlan.Expression mergeAction;
    interface Planner { QueryPlan resolve(SqlParser.Statement statement, QueryEnvironment environment); }
    /**
     * An uncorrelated subquery (an initplan): it runs at most once per statement, on its first use
     * (grammar.md §26, cost.md §3 "Subqueries"). A key-bound source runs when its block is set up
     * ({@link #initialize}). A discarded lane attempt forgets the runs it made (cost.md §6.1).
     */
    private static final class Init {
        QueryPlan plan;
        final java.util.function.Supplier<QueryPlan> factory;
        final List<Init> ran;
        final boolean exists;
        final SqlType type;
        final boolean membership;
        boolean array;
        final CollationDerivation collation;
        boolean keyBound;
        boolean attemptSafe = true;
        SqlValue value;
        RowSpool rows;
        boolean done;
        private boolean evaluating;
        /** The body's estimate, kept once the plan has run (estimator.md §9.3: a marked body counts once). */
        Long estimate;
        Init(QueryPlan plan, java.util.function.Supplier<QueryPlan> factory, List<Init> ran, boolean exists, SqlType type, boolean membership) { this.plan = plan; this.factory = factory; this.ran = ran; this.exists = exists; this.type = type; this.membership = membership; this.collation = exists ? CollationDerivation.NONE : plan.collations().getFirst().asColumn(); }
        void evaluate(CostMeter meter) {
            // A body's block may reach the same fold through another body's initializers while it runs.
            if (done || evaluating) return;
            if (plan == null) plan = factory.get();
            RowSpool collected = null;
            QueryPlan source = plan;
            if (estimate == null) try { estimate = source.explain(false).cost(); } catch (SqlException unsupported) { /* no estimate */ }
            evaluating = true;
            try {
                collected = meter.metered(() -> collect(source, meter));
                if (!membership) value = array ? consumeArray(collected, type, source.types().getFirst()) : consume(collected, exists, type);
                rows = collected; collected = null; done = true; ran.add(this);
            }
            finally { evaluating = false; if (collected != null) collected.close(); source.close(); plan = null; }
        }
        void reset() { if (rows != null) rows.close(); rows = null; value = null; done = false; }
    }
    private static final class Shared {
        final List<CtePlan> ctes = new ArrayList<>();
        final IdentityHashMap<SqlParser.Star, List<List<String>>> recursiveStars = new IdentityHashMap<>();
        CostMeter meter;
        Sequences sequences;
        java.util.Map<String, SqlType> namedTypes = java.util.Map.of();
        int domainDepth;
        final IdentityHashMap<SqlParser.Expr, Init> bySyntax = new IdentityHashMap<>();
        final List<Init> ordered = new ArrayList<>();
        final List<Init> ran = new ArrayList<>();
        final IdentityHashMap<SqlParser.Expr, Boolean> keySources = new IdentityHashMap<>();
        boolean explainProbe;
        boolean estimateCapture;
        final IdentityHashMap<SqlParser.Expr, SqlParser.Expr> estimateOrigins = new IdentityHashMap<>();
        final IdentityHashMap<SqlParser.Expr, Long> dynamicEstimates = new IdentityHashMap<>();
        final IdentityHashMap<SqlParser.Expr, Boolean> dynamicOnce = new IdentityHashMap<>();
        final IdentityHashMap<SqlParser.Expr, Long> membershipSizes = new IdentityHashMap<>();
    }
    /**
     * A folded IN list's value count as the conjunct order first saw it (planner.md §3.0): a body
     * re-planned per run (a LATERAL body per outer row) keeps its first planning's order.
     */
    long plannedMembershipSize(SqlParser.Expr expression) {
        Long known = shared.membershipSizes.get(expression);
        if (known == null) { RowSpool folded = foldedMembership(expression); known = folded == null ? 0L : folded.size(); shared.membershipSizes.put(expression, known); }
        return known;
    }
    private static final class Initializers {
        final List<Init> ordered = new ArrayList<>();
        int initialized;
        boolean initializing;
    }
    private Initializers initializers = new Initializers();
    // RETURNING resolves with the statement, but its folds execute after mutation inputs.
    QueryEnvironment deferred() { QueryEnvironment child = fork(); child.initializers = new Initializers(); return child; }
    private void register(SqlParser.Expr syntax, Init init) { shared.bySyntax.put(syntax, init); shared.ordered.add(init); initializers.ordered.add(init); }
    // A view is late-bound. Trace the current overload only while planning
    // its own body. A nested view creates a fresh viewScope (views.md §6.3).
    java.util.Set<String> selectedFunctions;
    private java.util.Map<String, Engine.ViewDependency> viewDependencies;
    private IdentityHashMap<SqlParser.Expr, String> viewStars;
    private java.util.Map<String, java.util.Set<Integer>> viewColumnReferences;
    private List<String> viewStack = List.of();
    private boolean runtimeBody;
    private boolean estimateOnly;
    QueryEnvironment estimateOnly() { QueryEnvironment child = fork(); child.estimateOnly = true; return child; }
    void estimateOrigin(SqlParser.Expr original, SqlParser.Expr resolved) { if (estimateOnly && original != resolved) shared.estimateOrigins.put(original, resolved); }
    QueryEnvironment runtimeBody() { QueryEnvironment child = fork(); child.runtimeBody = true; return child; }
    /** A derived, view, LATERAL or CTE body: its uncorrelated subqueries fold once per statement, run when the body's block is set up (cost.md §3). */
    QueryEnvironment body() { QueryEnvironment child = fork(); child.initializers = new Initializers(); return child; }
    /** A re-planned body reuses the statement's fold; its block setup still binds a key set from it. */
    private void attach(Init init) { if (!initializers.ordered.contains(init)) initializers.ordered.add(init); }
    private boolean shapeOnly;
    boolean shapeOnly() { return shapeOnly; }
    QueryEnvironment shape() { QueryEnvironment child = fork(); child.shapeOnly = true; return child; }
    QueryEnvironment execution() { QueryEnvironment child = fork(); child.shapeOnly = false; return child; }
    QueryEnvironment viewScope(String name) {
        if (viewStack.contains(name)) throw new SqlException("42P17", "recursive view definition: " + name);
        if (viewStack.size() >= 256) throw new SqlException("54001", "view nesting limit reached");
        QueryEnvironment scope = new QueryEnvironment(planner, new SqlValue[0], null, shared);
        scope.initializers = initializers; scope.viewStack = new ArrayList<>(viewStack); scope.shapeOnly = shapeOnly; scope.estimateOnly = estimateOnly; scope.readRoot = readRoot;
        if (!name.isEmpty()) scope.viewStack.add(name);
        return scope;
    }
    QueryEnvironment captureView() {
        QueryEnvironment scope = viewScope(""); scope.viewDependencies = new java.util.TreeMap<>(); scope.viewStars = new IdentityHashMap<>(); scope.viewColumnReferences = new java.util.HashMap<>(); return scope;
    }
    List<Engine.ViewDependency> viewDependencies() {
        return viewDependencies == null ? List.of() : viewDependencies.values().stream().sorted((a, b) -> {
            int order = java.util.Arrays.compareUnsigned(SqlText.encode(a.name()), SqlText.encode(b.name()));
            return order == 0 ? Integer.compare(a.kind(), b.kind()) : order;
        }).toList();
    }
    java.util.Map<SqlParser.Expr, String> viewStars() { return viewStars == null ? java.util.Map.of() : viewStars; }
    boolean freezableStars() { return viewStars == null || viewStars.values().stream().noneMatch(java.util.Objects::isNull); }
    void hideRecursiveStar(SqlParser.Star star, String qualifier, List<String> columns) {
        shared.recursiveStars.put(star, columns.stream().map(name -> List.of(qualifier, name)).toList());
    }
    boolean starVisible(SqlParser.Star star, ScalarPlan.Binding binding) {
        for (List<String> hidden : shared.recursiveStars.getOrDefault(star, List.of()))
            if (binding.qualifier().equals(List.of(hidden.getFirst())) && binding.name().equals(hidden.getLast())) return false;
        return true;
    }
    void captureStars(List<SqlParser.Item> items, List<ScalarPlan.Binding> bindings) {
        if (viewStars == null) return;
        for (SqlParser.Item item : items) if (item.expression() instanceof SqlParser.Star star) {
            List<String> columns = new ArrayList<>();
            for (ScalarPlan.Binding binding : bindings) if (starVisible(star, binding) && (star.qualifier().isEmpty() ? !binding.qualifiedOnly() : star.qualifier().equals(binding.qualifier()))) {
                List<String> parts = new ArrayList<>(binding.qualifier()); parts.add(binding.name());
                columns.add(parts.stream().map(part -> "\"" + part.replace("\"", "\"\"") + "\"").collect(java.util.stream.Collectors.joining(" . ")));
            }
            viewStars.put(star, new java.util.HashSet<>(columns).size() == columns.size() ? String.join(" , ", columns) : null);
        }
    }
    void viewTable(Engine.Table table) { viewTable(table, new boolean[table.columns().size()]); }
    void viewTable(Engine.Table table, boolean[] touched) {
        if (viewDependencies == null) return;
        // A read of a materialized view's table half depends on the view (materialized-views.md §5).
        if (readRoot != null) {
            Engine.Snapshot main = readRoot.domain("main"), temp = readRoot.domains().get("temp");
            Engine.View matview = Matviews.of(main, table.name());
            if (matview != null && (temp == null || temp.tables().get(table.name()) != table)) { viewReference(matview); return; }
        }
        Engine.ViewDependency previous = viewDependencies.get("0:" + table.name());
        java.util.Set<String> columns = new java.util.TreeSet<>((a, b) -> java.util.Arrays.compareUnsigned(SqlText.encode(a), SqlText.encode(b)));
        if (previous != null) columns.addAll(previous.columns());
        for (int i = 0; i < touched.length; i++) if (touched[i]) columns.add(table.columns().get(i).name());
        viewDependencies.put("0:" + table.name(), new Engine.ViewDependency(0, table.name(), new ArrayList<>(columns)));
    }
    void viewColumns(Engine.View view, boolean[] touched) {
        if (viewColumnReferences == null) return;
        java.util.Set<Integer> columns = viewColumnReferences.computeIfAbsent(view.name(), ignored -> new java.util.HashSet<>());
        for (int i = 0; i < touched.length; i++) if (touched[i]) columns.add(i);
    }
    boolean viewColumnAtOrAbove(String name, int ordinal) { return viewColumnReferences != null && viewColumnReferences.getOrDefault(name, java.util.Set.of()).stream().anyMatch(column -> column >= ordinal); }
    void viewReference(Engine.View view) {
        if (viewDependencies != null) viewDependencies.put("1:" + view.name(), new Engine.ViewDependency(1, view.name(), List.of()));
    }
    void sequences(Sequences state) { shared.sequences = state; }
    Sequences sequences() { return shared.sequences; }
    void viewSequence(String name) {
        if (viewDependencies != null) viewDependencies.put("2:" + name, new Engine.ViewDependency(2, name, List.of()));
    }
    private final Planner planner;
    private final SqlValue[] args;
    /** A bound parameter's value in a custom plan, or null. */
    SqlValue argument(int index) { return args != null && index >= 1 && index <= args.length ? args[index - 1] : null; }
    boolean contradiction(SqlParser.Expr expression) { return Contradictions.proven(expression, args); }
    private final ScalarPlan.Resolver outer;
    private final Shared shared;
    private final java.util.Map<String, CtePlan> relations = new java.util.HashMap<>();
    boolean correlated;
    private QueryEnvironment correlationParent;
    QueryEnvironment(Planner planner, SqlValue[] args) { this(planner, args, null, new Shared()); }
    QueryEnvironment(Planner planner, SqlValue[] args, CostMeter meter) { this(planner, args); shared.meter = meter; }
    void namedTypes(java.util.Map<String, SqlType> types) { shared.namedTypes = java.util.Map.copyOf(types); }
    SqlType namedType(String name) { SqlType type = shared.namedTypes.get(name); if (type != null && viewDependencies != null) viewDependencies.put("3:" + name, new Engine.ViewDependency(3, name, List.of())); return type; }
    /** A user-defined type definition by name, recording no view dependency (domain.md §3). */
    SqlType typeDefinition(String name) { return shared.namedTypes.get(name); }
    int domainDepth() { return shared.domainDepth; }
    void domainDepth(int delta) { shared.domainDepth += delta; }
    CostMeter meter() { return shared.meter; }
    void meter(CostMeter meter) { shared.meter = meter; }
    /** A registered host type by name (host-types.md §2: after the built-ins, before the database's own types), or null. */
    HostType hostType(String name) { return shared.meter == null || shared.meter.environment() == null ? null : shared.meter.environment().hostType(name); }
    boolean estimateCapture() { return shared.estimateCapture; }
    void estimateCapture(boolean value) { shared.estimateCapture = value; }
    boolean explainProbe() { return shared.explainProbe; }
    void explainProbe(boolean value) { shared.explainProbe = value; }
    private QueryEnvironment(Planner planner, SqlValue[] args, ScalarPlan.Resolver outer, Shared shared) {
        this.planner = planner; this.args = args; this.outer = outer; this.shared = shared;
    }
    QueryEnvironment fork() { QueryEnvironment fork = child(outer); fork.correlationParent = this; return fork; }
    void markCorrelated() { correlated = true; if (correlationParent != null) correlationParent.markCorrelated(); }
    QueryEnvironment child(ScalarPlan.Resolver scope) {
        QueryEnvironment child = new QueryEnvironment(planner, args, scope, shared); child.initializers = initializers; child.relations.putAll(relations); child.selectedFunctions = selectedFunctions; child.viewDependencies = viewDependencies; child.viewStars = viewStars; child.viewColumnReferences = viewColumnReferences; child.viewStack = viewStack; child.shapeOnly = shapeOnly; child.runtimeBody = runtimeBody; child.estimateOnly = estimateOnly; child.readRoot = readRoot; return child;
    }
    private ScalarPlan.Resolver lateralPrefix, lateralBase;
    ScalarPlan.Resolver lateralPrefix() { return lateralPrefix; }
    QueryEnvironment childLateral(ScalarPlan.Resolver scope) {
        QueryEnvironment result = child(scope); result.lateralPrefix = scope;
        result.lateralBase = lateralPrefix == null ? outer : lateralBase; return result;
    }
    QueryEnvironment lateralFence() {
        if (lateralPrefix == null) return this;
        QueryEnvironment result = child(lateralBase); result.lateralPrefix = lateralPrefix; result.lateralBase = lateralBase; return result;
    }
    QueryEnvironment lexical() { return fork(); }
    QueryPlan plan(SqlParser.Statement statement) { return planner.resolve(statement, this); }
    CtePlan cte(String name) { return relations.get(name); }
    void cte(String name, CtePlan plan) { relations.put(name, plan); shared.ctes.add(plan); }
    ScalarPlan.Resolver resolver(List<ScalarPlan.Binding> bindings, ScalarPlan.Frame frame) {
        return new ScalarPlan.Resolver(args, bindings, frame, this, outer);
    }
    ScalarPlan.Resolver resolver() { return resolver(List.of(), new ScalarPlan.Frame()); }
    long hiddenEstimate(SqlParser.Expr expression) { return hiddenEstimate(expression, 1); }
    long hiddenEstimate(SqlParser.Expr expression, long invocations) {
        return hiddenEstimate(expression, invocations, new IdentityHashMap<>(), false);
    }
    long hiddenStageEstimate(SqlParser.Expr expression, long invocations) { return hiddenEstimate(expression, invocations, new IdentityHashMap<>(), true); }
    private long hiddenEstimate(SqlParser.Expr expression, long invocations, IdentityHashMap<Init, Boolean> seen, boolean outputStage) {
        if (expression == null || outputStage && (expression instanceof SqlParser.Window || expression instanceof SqlParser.Call call && AggregatePlan.aggregateCall(call))) return 0;
        SqlParser.Expr resolved = expression;
        while (shared.estimateOrigins.containsKey(resolved)) resolved = shared.estimateOrigins.get(resolved);
        Init init = shared.bySyntax.get(expression);
        if (init == null) init = shared.bySyntax.get(resolved);
        if (init != null) return seen.put(init, Boolean.TRUE) != null ? 0 : init.plan != null ? init.plan.explain(false).cost() : init.estimate != null ? init.estimate : 0;
        long cost = PlanEstimate.mul(shared.dynamicEstimates.getOrDefault(resolved, 0L), shared.dynamicOnce.containsKey(resolved) ? 1 : invocations);
        for (SqlParser.Expr child : DefaultExpression.children(expression)) cost = PlanEstimate.add(cost, hiddenEstimate(child, invocations, seen, outputStage));
        return cost;
    }
    ScalarPlan.Expression subquery(SqlParser.Expr syntax, SqlParser.Statement statement, boolean exists, ScalarPlan.Resolver scope) {
        return subquery(syntax, statement, exists, scope, -1);
    }
    private ScalarPlan.Expression subquery(SqlParser.Expr syntax, SqlParser.Statement statement, boolean exists, ScalarPlan.Resolver scope, int rowWidth) {
        Init cached = runtimeBody || estimateOnly ? null : shared.bySyntax.get(syntax);
        if (cached != null) return new ScalarPlan.Expression(cached.type, meter -> { cached.evaluate(meter); return cached.value; }, true, cached.collation);
        QueryEnvironment child = child(scope);
        QueryPlan plan = packed(planner.resolve(statement, child), rowWidth);
        if (!exists && plan.types().size() != 1) { plan.close(); throw new SqlException("42601", "scalar subquery must have one column"); }
        boolean array = syntax instanceof SqlParser.ArrayConstructor;
        SqlType element = exists ? SqlType.BOOLEAN : plan.types().getFirst();
        SqlType type = array && element.kind() != SqlType.Kind.ARRAY ? SqlType.array(element == SqlType.UNKNOWN ? SqlType.TEXT : element) : element;
        CollationDerivation collation = exists ? CollationDerivation.NONE : plan.collations().getFirst().asColumn();
        if (!estimateOnly && !runtimeBody && !child.correlated) {
            Init init = new Init(plan, () -> packed(planner.resolve(statement, child(scope)), rowWidth), shared.ran, exists, type, false);
            init.array = array;
            init.attemptSafe = attemptSafe(statement);
            register(syntax, init);
            return new ScalarPlan.Expression(type, meter -> { init.evaluate(meter); return init.value; }, true, collation);
        }
        if (shared.explainProbe || shared.estimateCapture) { shared.dynamicEstimates.put(syntax, plan.explain(false).cost()); if (!child.correlated) shared.dynamicOnce.put(syntax, Boolean.TRUE); }
        plan.close();
        return new ScalarPlan.Expression(type, meter -> {
            try (QueryPlan execution = packed(planner.resolve(statement, child(scope)), rowWidth); RowSpool rows = collect(execution, meter)) {
                SqlValue result = array ? consumeArray(rows, type, element) : consume(rows, exists, type);
                meter.charge(Costs.OPERATOR_EVAL);
                return result;
            }
        }, false, collation);
    }
    ScalarPlan.Expression rowComparison(SqlParser.Binary syntax, ScalarPlan.Resolver scope) {
        SqlParser.RowConstructor row = (SqlParser.RowConstructor)syntax.left();
        SqlParser.Subquery query = (SqlParser.Subquery)syntax.right();
        ScalarPlan.Expression right = subquery(query, query.query(), false, scope, row.values().size());
        ScalarPlan.Expression left = scope.resolve(CompositeExpressions.comparisonNulls(row, right.type()), null);
        ScalarPlan.compatible(left.type(), right.type());
        return new ScalarPlan.Expression(SqlType.BOOLEAN, meter -> {
            meter.operation(); SqlValue a = left.run(meter), b = right.run(meter);
            return a.isNull() || b.isNull() ? SqlValue.nullValue(SqlType.BOOLEAN) : CompositeValues.sqlCompare(syntax.op(), a, b, meter);
        });
    }
    private static QueryPlan packed(QueryPlan plan, int width) {
        if (width < 0) return plan;
        if (plan.types().size() != width) { plan.close(); throw new SqlException("42601", "row subquery column count mismatch"); }
        List<SqlType.Field> fields = new ArrayList<>();
        for (int i = 0; i < width; i++) fields.add(new SqlType.Field("f" + (i + 1), plan.types().get(i)));
        SqlType type = SqlType.record(fields);
        return new QueryPlan() {
            public List<String> names() { return List.of("row"); }
            public List<SqlType> types() { return List.of(type); }
            public Row next(CostMeter meter) { Row row = plan.next(meter); return row == null ? null : new Row(names(), List.of(SqlValue.ofComposite(type, row.values()))); }
            public void close() { plan.close(); }
        };
    }
    ScalarPlan.Expression membership(SqlParser.In syntax, ScalarPlan.Resolver scope) {
        Init init = runtimeBody || estimateOnly ? null : shared.bySyntax.get(syntax);
        QueryEnvironment child = child(scope);
        int rowWidth = syntax.subject() instanceof SqlParser.RowConstructor row ? row.values().size() : -1;
        QueryPlan plan = init == null ? packed(planner.resolve(syntax.query(), child), rowWidth) : null;
        if (plan != null && plan.types().size() != 1) { plan.close(); throw new SqlException("42601", "IN subquery must have one column"); }
        SqlType element = init == null ? plan.types().getFirst() : init.type;
        ScalarPlan.Expression subject = scope.resolve(rowWidth >= 0 ? CompositeExpressions.comparisonNulls(syntax.subject(), element) : syntax.subject(), rowWidth >= 0 ? null : element);
        HostRegistry.Cast rowCast = null;
        if (subject.type().containsHost() || element.containsHost()) {
            HostCasts.Rows reconciled = HostCasts.rows(subject, element, scope); subject = reconciled.subject(); rowCast = reconciled.rowCast();
        }
        ScalarPlan.compatible(subject.type(), rowCast == null ? element : HostCasts.base(subject.type()));
        final HostRegistry.Cast converting = rowCast;
        final ScalarPlan.Expression probe = subject;
        CollationDerivation.comparison(subject.collation(), init == null ? plan.collations().getFirst().asColumn() : init.collation).require();
        if (init != null || !estimateOnly && !runtimeBody && !child.correlated) {
            if (init == null) {
                init = new Init(plan, () -> packed(planner.resolve(syntax.query(), child(scope)), rowWidth), shared.ran, false, element, true);
                init.attemptSafe = attemptSafe(syntax.query());
                init.keyBound = shared.keySources.containsKey(syntax) && !syntax.negated() && rowWidth < 0 && bareColumn(syntax.subject()) && pointCapable(subject.type(), element);
                register(syntax, init);
            } else attach(init);
            Init folded = init;
            return new ScalarPlan.Expression(SqlType.BOOLEAN, meter -> {
                folded.evaluate(meter);
                return member(folded.rows, probe, syntax.negated(), false, meter, converting);
            });
        }
        if (shared.explainProbe || shared.estimateCapture) { shared.dynamicEstimates.put(syntax, plan.explain(false).cost()); if (!child.correlated) shared.dynamicOnce.put(syntax, Boolean.TRUE); }
        plan.close();
        return new ScalarPlan.Expression(SqlType.BOOLEAN, meter -> {
            meter.operation();
            try (QueryPlan execution = packed(planner.resolve(syntax.query(), child(scope)), rowWidth); RowSpool rows = collect(execution, meter)) {
                return member(rows, probe, syntax.negated(), true, meter, converting);
            }
        });
    }
    ScalarPlan.Expression quantified(SqlParser.Quantified syntax, ScalarPlan.Resolver scope) {
        Init init = runtimeBody || estimateOnly ? null : shared.bySyntax.get(syntax);
        QueryEnvironment child = child(scope);
        int rowWidth = syntax.subject() instanceof SqlParser.RowConstructor row ? row.values().size() : -1;
        QueryPlan plan = init == null ? packed(planner.resolve(syntax.query(), child), rowWidth) : null;
        if (plan != null && plan.types().size() != 1) { plan.close(); throw new SqlException("42601", "quantified subquery must have one column"); }
        SqlType element = init == null ? plan.types().getFirst() : init.type;
        ScalarPlan.Expression subject;
        HostRegistry.Cast rowCast = null;
        try {
            subject = scope.resolve(rowWidth >= 0 ? CompositeExpressions.comparisonNulls(syntax.subject(), element) : syntax.subject(), rowWidth >= 0 ? null : element);
            if (subject.type().containsHost() || element.containsHost()) { HostCasts.Rows reconciled = HostCasts.rows(subject, element, scope); subject = reconciled.subject(); rowCast = reconciled.rowCast(); }
            ScalarPlan.compatible(subject.type(), rowCast == null ? element : HostCasts.base(subject.type()));
        }
        catch (SqlException error) { if (plan != null) plan.close(); if (error.sqlState().equals("42804")) throw new SqlException("42883", "quantified comparison element types are incompatible"); throw error; }
        String collationName = CollationDerivation.comparison(subject.collation(), init == null ? plan.collations().getFirst().asColumn() : init.collation).require();
        Collation collation = meter().environment().collation(collationName);
        final HostRegistry.Cast converting = rowCast; final ScalarPlan.Expression probe = subject;
        if (init != null || !estimateOnly && !runtimeBody && !child.correlated) {
            if (init == null) {
                init = new Init(plan, () -> packed(planner.resolve(syntax.query(), child(scope)), rowWidth), shared.ran, false, element, true);
                init.attemptSafe = attemptSafe(syntax.query());
                init.keyBound = shared.keySources.containsKey(syntax) && syntax.operator().equals("=") && !syntax.quantifier().equals("all") && rowWidth < 0 && bareColumn(syntax.subject()) && pointCapable(subject.type(), element);
                register(syntax, init);
            } else attach(init);
            Init folded = init;
            return new ScalarPlan.Expression(SqlType.BOOLEAN, meter -> {
                folded.evaluate(meter); meter.operation();
                return quantify(folded.rows, probe.run(meter), syntax, meter, collation, converting);
            });
        }
        if (shared.explainProbe || shared.estimateCapture) { shared.dynamicEstimates.put(syntax, plan.explain(false).cost()); if (!child.correlated) shared.dynamicOnce.put(syntax, Boolean.TRUE); }
        plan.close();
        return new ScalarPlan.Expression(SqlType.BOOLEAN, meter -> {
            meter.operation(); SqlValue left = probe.run(meter);
            try (QueryPlan execution = packed(planner.resolve(syntax.query(), child(scope)), rowWidth); RowSpool rows = collect(execution, meter)) {
                return quantify(rows, left, syntax, meter, collation, converting);
            }
        });
    }
    private static SqlValue quantify(RowSpool rows, SqlValue left, SqlParser.Quantified syntax, CostMeter meter, Collation collation, HostRegistry.Cast convert) {
        boolean all = syntax.quantifier().equals("all"), unknown = false;
        try (RowSpool.Cursor cursor = rows.cursor()) {
            List<SqlValue> row;
            while ((row = cursor.next()) != null) {
                meter.operation(); SqlValue right = row.getFirst();
                if (convert != null && !right.isNull()) right = HostCasts.apply(convert, right, HostCasts.base(left.type()), false, meter);
                if (left.isNull() || right.isNull()) { unknown = true; continue; }
                if (left.type().kind() == SqlType.Kind.RECORD) {
                    SqlValue result = CompositeValues.sqlCompare(syntax.operator(), left, right, meter);
                    if (result.isNull()) unknown = true;
                    else if (result.asBoolean() != all) return result;
                    continue;
                }
                int c = List.of("=", "!=", "<>").contains(syntax.operator()) ? ScalarPlan.compare(left, right, meter) : CollationDerivation.compare(left, right, meter, collation);
                boolean match = switch (syntax.operator()) { case "=" -> c == 0; case "!=", "<>" -> c != 0; case "<" -> c < 0; case "<=" -> c <= 0; case ">" -> c > 0; case ">=" -> c >= 0; default -> throw new AssertionError(syntax.operator()); };
                if (match != all) return SqlValue.ofBoolean(match);
            }
        }
        return unknown ? SqlValue.nullValue(SqlType.BOOLEAN) : SqlValue.ofBoolean(all);
    }
    private static RowSpool collect(QueryPlan plan, CostMeter meter) {
        RowSpool rows = new RowSpool(plan.types(), 0, null, meter.memory());
        try { Row row; while ((row = plan.next(meter)) != null) rows.append(row.values()); return rows; }
        catch (RuntimeException | Error failure) { rows.close(); throw failure; }
    }
    private static SqlValue member(RowSpool rows, ScalarPlan.Expression subject, boolean negated, boolean correlated, CostMeter meter) { return member(rows, subject, negated, correlated, meter, null); }
    private static SqlValue member(RowSpool rows, ScalarPlan.Expression subject, boolean negated, boolean correlated, CostMeter meter, HostRegistry.Cast convert) {
        if (!correlated) meter.operation();
        SqlValue left = subject.run(meter);
        boolean unknown = false, match = false;
        try (RowSpool.Cursor cursor = rows.cursor()) {
            List<SqlValue> row;
            while ((row = cursor.next()) != null) {
                meter.operation(); SqlValue right = row.getFirst();
                if (convert != null && !right.isNull()) right = HostCasts.apply(convert, right, HostCasts.base(left.type()), false, meter);
                if (left.isNull() || right.isNull()) unknown = true;
                else if (left.type().kind() == SqlType.Kind.RECORD) {
                    SqlValue equal = CompositeValues.sqlCompare("=", left, right, meter);
                    if (equal.isNull()) unknown = true; else if (equal.asBoolean()) match = true;
                } else if (ScalarPlan.compare(left, right, left.type().kind() == SqlType.Kind.HOST ? null : meter) == 0) match = true;
            }
        }
        return match ? SqlValue.ofBoolean(!negated) : unknown ? SqlValue.nullValue(SqlType.BOOLEAN) : SqlValue.ofBoolean(negated);
    }
    boolean hasPlanInit(SqlParser.Expr syntax) { return hasInit(syntax) || shared.explainProbe && shared.dynamicOnce.containsKey(syntax); }
    boolean hasInit(SqlParser.Expr syntax) { return !runtimeBody && shared.bySyntax.containsKey(syntax); }
    RowSpool foldedMembership(SqlParser.Expr syntax) {
        Init init = runtimeBody || estimateOnly ? null : shared.bySyntax.get(syntax);
        return init != null && init.membership ? init.rows : null;
    }
    /** Runs the key-bound sources registered so far (grammar.md §26); every other initplan waits for its first use. */
    void initialize(CostMeter meter) {
        if (initializers.initializing) return;
        initializers.initializing = true;
        try {
            while (initializers.initialized < initializers.ordered.size()) { Init init = initializers.ordered.get(initializers.initialized++); if (init.keyBound) init.evaluate(meter); }
        } finally { initializers.initializing = false; }
    }
    /** Marks the IN / = ANY subqueries a WHERE or ON filter reaches from its root through AND / OR alone. */
    void keySources(SqlParser.Expr filter) {
        ArrayList<SqlParser.Expr> stack = new ArrayList<>();
        if (filter != null) stack.add(filter);
        while (!stack.isEmpty()) {
            SqlParser.Expr expression = stack.removeLast();
            if (expression instanceof SqlParser.Binary binary && (binary.op().equalsIgnoreCase("and") || binary.op().equalsIgnoreCase("or"))) { stack.add(binary.right()); stack.add(binary.left()); }
            else if (expression instanceof SqlParser.In in && in.query() != null || expression instanceof SqlParser.Quantified quantified && quantified.query() != null) shared.keySources.put(expression, Boolean.TRUE);
        }
    }
    void keySources(List<SqlParser.From> from) {
        ArrayList<SqlParser.From> stack = new ArrayList<>(from);
        while (!stack.isEmpty()) if (stack.removeLast() instanceof SqlParser.Join join) { keySources(join.on()); stack.add(join.left()); stack.add(join.right()); }
    }
    private static boolean bareColumn(SqlParser.Expr subject) {
        while (subject instanceof SqlParser.Collate collate) subject = collate.value();
        return subject instanceof SqlParser.Name || subject instanceof SqlParser.ColumnSlot;
    }
    /** Values that could be the column's key points (memory.md §5.4 "Folded membership lists"). */
    static boolean pointCapable(SqlType subject, SqlType element) {
        boolean numeric = (subject.isInteger() || subject.kind() == SqlType.Kind.DECIMAL) && (element.isInteger() || element.kind() == SqlType.Kind.DECIMAL);
        if (numeric || subject.isFloat() && element.isFloat()) return true;
        return subject.kind() == element.kind() && !java.util.Set.of(SqlType.Kind.ARRAY, SqlType.Kind.COMPOSITE, SqlType.Kind.RANGE, SqlType.Kind.UNKNOWN, SqlType.Kind.RECORD).contains(subject.kind());
    }
    /** Starts a lane attempt's record of the initplans it runs; {@link #discardAttempt} forgets them. */
    int attemptMark() { return shared.ran.size(); }
    void discardAttempt(int mark) { while (shared.ran.size() > mark) shared.ran.removeLast().reset(); }
    /** Whether a discarded attempt may have run this initplan: its body calls nothing volatile, host or regex (cost.md §6.1). */
    boolean initAttemptSafe(SqlParser.Expr syntax) { Init init = runtimeBody ? null : shared.bySyntax.get(syntax); return init != null && init.attemptSafe; }
    SqlType initType(SqlParser.Expr syntax) { Init init = runtimeBody || estimateOnly ? null : shared.bySyntax.get(syntax); return init == null ? null : init.type; }
    private static boolean attemptSafe(Object node) {
        ArrayList<Object> stack = new ArrayList<>(); stack.add(node);
        while (!stack.isEmpty()) {
            Object current = stack.removeLast();
            if (current == null) continue;
            if (current instanceof List<?> list) { stack.addAll(list); continue; }
            if (current instanceof SqlParser.Call call) {
                String name = call.name().toLowerCase(java.util.Locale.ROOT);
                if (name.startsWith("regexp") || name.contains("similar")) return false;
                boolean found = false;
                for (FunctionCatalog.Fact fact : FunctionCatalog.FACTS) if (fact.name().equals(name)) { found = true; if (fact.volatility().equals("volatile")) return false; }
                if (!found && !AggregatePlan.aggregateCall(call) && !java.util.Set.of("coalesce", "nullif", "greatest", "least").contains(name)) return false;
            }
            if (current instanceof SqlParser.Binary binary && java.util.Set.of("~", "~*", "!~", "!~*", "similar to", "not similar to").contains(binary.op().toLowerCase(java.util.Locale.ROOT))) return false;
            if (current instanceof Record record) {
                for (java.lang.reflect.RecordComponent component : record.getClass().getRecordComponents()) {
                    try { Object value = component.getAccessor().invoke(record); if (value instanceof Record || value instanceof List<?>) stack.add(value); }
                    catch (ReflectiveOperationException failure) { throw new IllegalStateException(failure); }
                }
            }
        }
        return true;
    }

    QueryPlan wrap(QueryPlan plan) {
        return new QueryPlan() {
            private long initializerCost;
            public void requireAnalyze() { plan.requireAnalyze(); }
            public PlanNode actualPlan(boolean verbose) { PlanNode node = plan.actualPlan(verbose); return node.finish(node.detail(), initializerCost, node.lane()); }
            public List<String> names() { return plan.names(); }
            public List<SqlType> types() { return plan.types(); }
            public List<SqlType> declaredTypes() { return plan.declaredTypes(); }
            public List<CollationDerivation> collations() { return plan.collations(); }
            public PlanNode explain(boolean verbose) { return plan.explain(verbose); }
            public void collect(RowSpool target, CostMeter meter) { long before = meter.cost(); initialize(meter); initializerCost = PlanEstimate.add(initializerCost, meter.cost() - before); plan.collect(target, meter); }
            public Row next(CostMeter meter) { long before = meter.cost(); initialize(meter); initializerCost = PlanEstimate.add(initializerCost, meter.cost() - before); return plan.next(meter); }
            public void close() { plan.close(); }
        };
    }
    /** ARRAY(query) uses the ordinary subquery spool and first-use policy (grammar.md §26). */
    private static SqlValue consumeArray(RowSpool rows, SqlType type, SqlType input) {
        if (rows.size() == 0) return SqlValue.ofArray(type, SqlArray.empty());
        List<SqlValue> values = new ArrayList<>();
        SqlArray first = null;
        try (RowSpool.Cursor cursor = rows.cursor()) {
            List<SqlValue> row;
            while ((row = cursor.next()) != null) {
                SqlValue item = row.getFirst();
                if (input.kind() != SqlType.Kind.ARRAY) {
                    values.add(item.isNull() ? SqlValue.nullValue(type.element()) : item);
                    continue;
                }
                if (item.isNull()) throw new SqlException("22004", "cannot accumulate null arrays");
                SqlArray part = item.asArray();
                if (part.dimensions() == 0) throw new SqlException("2202E", "cannot accumulate empty arrays");
                if (first == null) {
                    if (part.dimensions() >= 6) throw new SqlException("54000", "too many array dimensions");
                    first = part;
                } else if (!java.util.Arrays.equals(first.dims(), part.dims()) || !java.util.Arrays.equals(first.lowerBounds(), part.lowerBounds())) {
                    throw new SqlException("2202E", "cannot accumulate arrays of different dimensionality");
                }
                values.addAll(part.elements());
            }
        }
        if (first == null) return SqlValue.ofArray(type, SqlArray.vector(values));
        int[] dims = new int[first.dimensions() + 1], lower = new int[dims.length];
        dims[0] = Math.toIntExact(rows.size()); lower[0] = 1;
        System.arraycopy(first.dims(), 0, dims, 1, first.dimensions());
        System.arraycopy(first.lowerBounds(), 0, lower, 1, first.dimensions());
        return SqlValue.ofArray(type, new SqlArray(dims, lower, values));
    }
    private static SqlValue consume(RowSpool rows, boolean exists, SqlType type) {
        if (exists) return SqlValue.ofBoolean(rows.size() != 0);
        if (rows.size() == 0) return SqlValue.nullValue(type);
        if (rows.size() > 1) throw new SqlException("21000", "scalar subquery returned more than one row");
        try (RowSpool.Cursor cursor = rows.cursor()) { return cursor.next().getFirst(); }
    }
    @Override public void close() {
        for (Init init : shared.ordered) { if (init.plan != null) { init.plan.close(); init.plan = null; } if (init.rows != null) init.rows.close(); }
        for (CtePlan cte : shared.ctes) cte.close();
    }
}
