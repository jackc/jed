package org.jed;

final class CostMeter {
    private final Session session;
    Privileges privileges() { return session.privileges(); }
    private final Cancellation cancellation;
    private final long limit;
    private final boolean detached;
    private long accrued;
    PlanMetrics writeMetrics;
    PlanNode writeSourceActual;
    long writeAffected;
    void writePhase(String phase, long before) { if (writeMetrics != null) writeMetrics.add(phase, before, this); }
    private int ceilingHit;
    private int unmetered;
    private boolean immutableInput;
    boolean immutableInput() { return immutableInput; }
    <T> T immutableInput(java.util.function.Supplier<T> action) {
        boolean saved = immutableInput; immutableInput = true;
        try { return unmetered(action); } finally { immutableInput = saved; }
    }
    private java.util.Map<String, Engine.CollationReference> collations = java.util.Map.of();
    void collations(java.util.Map<String, Engine.CollationReference> references) { collations = references; }
    java.util.Map<String, Engine.CollationReference> collations() { return collations; }
    Environment environment() { return environment; }
    HostRegistry routineRegistry;
    java.util.List<RoutineCatalog.Definition> routines = java.util.List.of();
    int routineDepth, expandedDefaults;
    <T> T unmetered(java.util.function.Supplier<T> operation) {
        unmetered++; try { return operation.get(); } finally { unmetered--; }
    }
    /** Charges the statement even inside unmetered work: an initplan's first use (cost.md "Subqueries"). */
    <T> T metered(java.util.function.Supplier<T> operation) {
        int saved = unmetered; unmetered = 0;
        try { return operation.get(); } finally { unmetered = saved; }
    }
    private final MemoryAccount memory;
    private final long scalarLimit;
    private long scalarUsed;
    private final java.util.Map<String, String> variables;
    String variable(String name) { return variables.get(SessionVariables.name(name)); }
    private final TimeZoneData.Zone zone;
    private final Environment environment;
    private Long statementTime;
    private final TransactionClock transactionClock;
    private int uuidCounter;
    private final java.util.IdentityHashMap<Object, Boolean> regexCompiles = new java.util.IdentityHashMap<>();
    void regexCompile(Object node, RegexProgram program) { if (regexCompiles.put(node, Boolean.TRUE) == null) program.chargeCompile(this); }

    /** A plan-time fold meter (planner.md §3.7): its own ceiling, never charged to the session. */
    static CostMeter folding(CostMeter base, long ceiling) { CostMeter meter = new CostMeter(base.session, base.cancellation, ceiling, true, base.transactionClock); meter.collations(base.collations); return meter; }
    /** A statement's meter: outside an explicit block the statement is its own transaction, with a new clock cell. */
    CostMeter(Session session, Cancellation cancellation) { this(session, cancellation, session.maxCost(), false, session.statementClock()); }
    private CostMeter(Session session, Cancellation cancellation, long limit, boolean detached, TransactionClock transactionClock) {
        this.transactionClock = transactionClock;
        this.session = session;
        this.cancellation = cancellation;
        this.limit = limit;
        this.detached = detached;
        this.scalarLimit = session.maxScalarBytes();
        this.memory = new MemoryAccount(session.maxQueryMemoryBytes());
        this.memory.onRejected(this::guard);
        this.memory.encrypted(session.encrypted());
        this.memory.scratchHost(session.scratchHost());
        if (session.encrypted()) this.memory.scratchEntropy(session::scratchEntropy);
        this.variables = session.variableSnapshot();
        this.zone = session.zone();
        this.environment = session.environment();
    }
    record Checkpoint(long cost, long lifetime, int ceiling, long scalar, long memory) {}
    Checkpoint checkpoint() { return new Checkpoint(accrued, session.lifetimeCost(), ceilingHit, scalarUsed, memory.used()); }
    void restore(Checkpoint saved) {
        if (memory.used() != saved.memory()) throw new IllegalStateException("discarded lane retained query memory");
        accrued = saved.cost(); session.restoreCost(saved.lifetime()); ceilingHit = saved.ceiling(); scalarUsed = saved.scalar();
    }
    CostMeter fork() { CostMeter child = new CostMeter(session, cancellation, session.maxCost(), false, transactionClock); child.routines = routines; child.statementTime = statementTime; child.collations(collations); child.pendingBytes(pendingBytes); return child; }
    TimeZoneData.Zone zone() { return zone; }
    TimeZoneData.Zone zone(String name) { return environment.zone(name); }
    TimeZoneData.Zone constructorZone(String name) { return environment.zone(name, true); }
    /**
     * The statement clock (entropy.md §1): only uuidv7 reads it. Its source read also resolves the
     * transaction clock when that is unresolved.
     */
    long statementTime() { if (statementTime == null) { long now = environment.clock(); transactionClock.resolve(now); statementTime = now; } return statementTime; }
    /**
     * The transaction clock read by now(), CURRENT_DATE, LOCALTIMESTAMP, the clock-relative date
     * literals and age(x): resolved by the transaction's first clock read. A read made for it also
     * resolves the statement clock if that is unresolved.
     */
    long transactionTime() {
        if (transactionClock.resolved()) return transactionClock.instant();
        long now = environment.clock(); if (statementTime == null) statementTime = now;
        return transactionClock.resolve(now);
    }
    /** clock_timestamp(): a fresh read every call, which resolves the transaction clock if still unresolved. */
    long clockTime() { long now = environment.clock(); transactionClock.resolve(now); return now; }
    void random(byte[] bytes) { environment.random(bytes); }
    int nextUuidCounter() { return uuidCounter++ & 4095; }
    long cost() { return accrued; }
    long speculationRows(long unit) {
        if (unit == 0) return Long.MAX_VALUE;
        long headroom = Math.min(limit > 0 ? Math.max(0, limit - accrued) : Long.MAX_VALUE, session.lifetimeMaxCost() > 0 ? Math.max(0, session.lifetimeMaxCost() - session.lifetimeCost()) : Long.MAX_VALUE);
        return headroom == Long.MAX_VALUE ? Long.MAX_VALUE : headroom / unit + 1;
    }
    private long pendingBytes;
    void pendingBytes(long value) {
        guard();
        if (value > pendingBytes) memory.reserve(value - pendingBytes);
        else if (value < pendingBytes) memory.release(pendingBytes - value);
        pendingBytes = value;
    }
    MemoryAccount memory() { return memory; }
    void charge(long units) {
        if (units < 0) throw new IllegalArgumentException("negative cost");
        if (unmetered != 0) return;
        if (detached) { accrued = saturatingAdd(accrued, units); if (accrued >= limit) ceilingHit = 1; return; }
        if (ceilingHit == 0) {
            long statementRemaining = limit > 0 ? limit - accrued : Long.MAX_VALUE;
            long lifetimeRemaining = session.lifetimeMaxCost() > 0 ? session.lifetimeMaxCost() - session.lifetimeCost() : Long.MAX_VALUE;
            boolean statement = limit > 0 && units >= statementRemaining;
            boolean lifetime = session.lifetimeMaxCost() > 0 && units >= lifetimeRemaining;
            if (statement) ceilingHit = 1;
            if (lifetime && (!statement || lifetimeRemaining < statementRemaining)) ceilingHit = 2;
        }
        accrued = saturatingAdd(accrued, units);
        session.addCost(units);
    }
    boolean ceilingReached() { return ceilingHit != 0 || limit > 0 && accrued >= limit; }
    void cancellationGuard() { if (cancellation != null && cancellation.isCancelled()) throw new SqlException("57014", "query cancelled"); }
    void guard() {
        cancellationGuard();
        if (ceilingHit == 1 || limit > 0 && accrued >= limit) throw new SqlException("54P01", "statement cost limit reached");
        if (detached) return;
        if (ceilingHit == 2 || session.lifetimeMaxCost() > 0 && session.lifetimeCost() >= session.lifetimeMaxCost()) {
            throw new SqlException("54P02", "session lifetime cost limit reached");
        }
    }
    void operation() { charge(Costs.OPERATOR_EVAL); guard(); }
    void scalarInput(long bytes) { charge(saturatingMultiply(bytes, Costs.SCALAR_BYTE)); guard(); }
    void scalarOutput(long bytes) {
        charge(saturatingMultiply(bytes, Costs.SCALAR_BYTE)); guard();
        scalarReserve(bytes);
    }
    boolean scalarReserved() { return scalarUsed != 0; }
    void scalarReserve(long bytes) {
        if (bytes < 0) throw new IllegalArgumentException("negative scalar reservation");
        if (bytes > scalarLimit - scalarUsed) throw new SqlException("54P04", "scalar memory limit reached");
        scalarUsed += bytes;
    }
    static long saturatingAdd(long a, long b) { return a > Long.MAX_VALUE - b ? Long.MAX_VALUE : a + b; }
    static long saturatingMultiply(long a, long b) { return b != 0 && a > Long.MAX_VALUE / b ? Long.MAX_VALUE : a * b; }
}
