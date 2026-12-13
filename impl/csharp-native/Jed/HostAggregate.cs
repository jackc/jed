namespace Jed;

public delegate SqlValue HostAggregateStep(SqlValue state, IReadOnlyList<SqlValue> arguments);
public delegate SqlValue HostAggregateLaneStep(SqlValue state, IReadOnlyList<HostLane> arguments);
public delegate SqlValue HostAggregateFinal(SqlValue state);
public delegate SqlValue HostOrderedFinal(SqlValue state, IReadOnlyList<SqlValue> direct);
public delegate SqlValue HostCollationFinal(SqlValue state, string collation);

/// <summary>
/// A host aggregate (extensibility.md §4.2.3): PostgreSQL's CREATE AGGREGATE with a strict
/// transition function, registered in code.
/// </summary>
public sealed class HostAggregate
{
    public string Name { get; }
    public IReadOnlyList<SqlType> Arguments { get; }
    public SqlType State { get; }
    public SqlType Result { get; }
    internal HostAggregateStep? Step { get; }
    internal HostAggregateLaneStep? LaneStep { get; }
    public SqlValue? Initial { get; init; }
    public HostAggregateFinal? Final { get; init; }
    public bool Strict { get; init; } = true;
    public bool KeepsInputs { get; init; }
    public HostAggregate? Moving { get; init; }
    public HostAggregateStep? Inverse { get; init; }
    public IReadOnlyList<SqlType>? DirectArguments { get; init; }
    public HostOrderedFinal? OrderedFinal { get; init; }
    public HostCollationFinal? CollationFinal { get; init; }
    public Func<SqlType, HostAggregate>? Specialize { get; init; }
    internal HostFunction? InverseFunction { get; init; }
    internal HostFunction? Transition { get; init; }
    internal HostFunction? FinalFunction { get; init; }
    internal CatalogAggregate? Definition { get; init; }
    internal bool FinalExtra { get; init; }
    public bool OrderDependent { get; init; }
    public long Cost { get; init; } = 1;
    public string? ComponentId { get; init; }
    public HostAggregate(string name, IEnumerable<SqlType> arguments, SqlType state, SqlType result, HostAggregateStep step)
    {
        Name = name ?? throw new ArgumentNullException(nameof(name)); Arguments = arguments.ToArray(); State = state; Result = result;
        Step = step ?? throw new ArgumentNullException(nameof(step));
    }
    private HostAggregate(string name, IEnumerable<SqlType> arguments, SqlType state, SqlType result, HostAggregateLaneStep step)
    {
        Name = name ?? throw new ArgumentNullException(nameof(name)); Arguments = arguments.ToArray(); State = state; Result = result;
        LaneStep = step ?? throw new ArgumentNullException(nameof(step));
    }
    public static HostAggregate Lanes(string name, IEnumerable<SqlType> arguments, SqlType state, SqlType result, HostAggregateLaneStep step,
        string? componentId = null, SqlValue? initial = null, HostAggregateFinal? final = null, bool orderDependent = false, long cost = 1)
        => new(name, arguments, state, result, step) { ComponentId = componentId, Initial = initial, Final = final, OrderDependent = orderDependent, Cost = cost };
}

internal static class HostAggregateRegistration
{
    internal static void Validate(HostAggregate aggregate, IReadOnlyList<HostAggregate> registered, IReadOnlyList<HostType> types)
    {
        foreach (var type in aggregate.Arguments.Append(aggregate.State).Append(aggregate.Result))
            if (type.Host is { } host && !types.Any(t => t.Name == host.Name))
                throw new SqlException(SqlStates.UndefinedObject, $"type \"{host.Name}\" does not exist");
        if (aggregate.Cost < 0 || aggregate.Strict && aggregate.Arguments.Count == 0 && aggregate.Initial is null)
            throw new SqlException(SqlStates.InvalidParameterValue, $"invalid host aggregate {aggregate.Name}");
        if (aggregate.LaneStep is not null && aggregate.Arguments.Any(type => !HostLanes.HasLane(type)))
            throw new SqlException(SqlStates.InvalidParameterValue, $"host aggregate {aggregate.Name}: an argument type has no lane form");
        if (aggregate.Final is null && aggregate.OrderedFinal is null && aggregate.CollationFinal is null && aggregate.State != aggregate.Result)
            throw new SqlException(SqlStates.InvalidParameterValue, $"host aggregate {aggregate.Name}: without a final function the state type must be the result type");
        if (aggregate.Strict && aggregate.Initial is null && aggregate.Arguments[0] != aggregate.State)
            throw new SqlException(SqlStates.InvalidParameterValue, $"host aggregate {aggregate.Name}: without an initial state the first argument must be of the state type");
        if (aggregate.Initial is { } initial && (initial.IsNull || initial.Type != aggregate.State))
            throw new SqlException(SqlStates.InvalidParameterValue, $"host aggregate {aggregate.Name}: the initial state must be a non-NULL value of the state type");
        if (registered.Any(a => a.Name == aggregate.Name && a.Arguments.SequenceEqual(aggregate.Arguments)))
            throw new SqlException("42723", $"aggregate {aggregate.Name} already exists with the same argument types");
        if (!AggregateResolve.IsBuiltinPlainAggregate(aggregate.Name) && (FunctionCatalog.Facts.Any(f => f.Name == aggregate.Name)
            || FunctionCatalog.HandResolved.Contains(aggregate.Name, StringComparer.Ordinal)))
            throw new SqlException("42723", $"function {aggregate.Name} already exists");
    }
}

/// <summary>A host aggregate's fold (extensibility.md §4.2.3): strict transition, first-row adoption
/// without an initial state, a NULL state that sticks, the declared cost charged before each step.</summary>
internal static class HostAggregateExecution
{
    internal static (SqlValue State, bool Started) Begin(HostAggregate aggregate) =>
        aggregate.Initial is { } initial ? (initial, true) : (SqlValue.Null(aggregate.State), false);

    internal static (SqlValue State, bool Started) Add(HostAggregate aggregate, SqlValue state, bool started, IReadOnlyList<SqlValue> arguments, Meter meter)
    {
        if (aggregate.Strict)
        {
            foreach (var argument in arguments) if (argument.IsNull) return (state, started);
            if (!started) return (Check(aggregate.State, arguments[0]), true);
            if (state.IsNull) return (state, started);
        }
        meter.Charge(aggregate.Cost); meter.Guard();
        SqlValue next;
        try
        {
            next = aggregate.Transition is { } transition ? Invoke(transition, [state, .. arguments], meter)
                : aggregate.Step is { } step ? step(state, arguments)
                : aggregate.LaneStep!(state, arguments.Select((value, index) => HostLanes.Build(aggregate.Arguments[index], [value])).ToArray());
        }
        catch (HostLaneException error) { throw HostFunctionExecution.NormalizeError(error.Error); }
        catch (Exception error) when (error is not SqlException) { throw HostFunctionExecution.NormalizeError(error); }
        return (next.IsNull ? SqlValue.Null(aggregate.State) : Check(aggregate.State, next), true);
    }

    internal static SqlValue Remove(HostAggregate aggregate, SqlValue state, SqlValue[] arguments, Meter meter)
    {
        meter.Charge(aggregate.Cost); meter.Guard();
        var result = aggregate.InverseFunction is { } inverse ? Invoke(inverse, [state, .. arguments], meter) : aggregate.Inverse!(state, arguments);
        return result.IsNull ? SqlValue.Null(aggregate.State) : Check(aggregate.State, result);
    }
    private static SqlValue Invoke(HostFunction function, SqlValue[] values, Meter meter)
    {
        var node = new Resolved("host", function.Result, default, values.Select(Resolve.Constant).ToArray(), function.Name, HostFunction: function);
        return HostFunctionExecution.Call(node, values, meter, null);
    }
    internal static SqlValue Finish(HostAggregate aggregate, SqlValue state, Meter meter, SqlValue[]? direct = null, string? collation = null)
    {
        if (aggregate.FinalFunction is { } function)
        {
            var values = new List<SqlValue> { state }; values.AddRange(direct ?? []);
            if (aggregate.FinalExtra) values.AddRange(aggregate.Arguments.Select(type => SqlValue.Null(type)));
            if (function.Strict && values.Any(value => value.IsNull)) return SqlValue.Null(aggregate.Result);
            meter.Charge(function.Cost); meter.Guard();
            return Invoke(function, values.ToArray(), meter);
        }
        if (state.IsNull && aggregate.Strict) return SqlValue.Null(aggregate.Result);
        if (aggregate.OrderedFinal is { } ordered)
        {
            if (aggregate.Strict && direct!.Any(item => item.IsNull)) return SqlValue.Null(aggregate.Result);
            return ordered(state, direct!);
        }
        if (aggregate.CollationFinal is { } read) return read(state, collation ?? "C");
        if (aggregate.Final is not { } final) return state;
        SqlValue result;
        try { result = final(state); }
        catch (Exception error) when (error is not SqlException) { throw HostFunctionExecution.NormalizeError(error); }
        return result.IsNull ? SqlValue.Null(aggregate.Result) : Check(aggregate.Result, result);
    }

    private static SqlValue Check(SqlType type, SqlValue value)
    {
        if (type.Host is { } host) return HostValues.Check(host, value);
        if (type.IsInteger() && value.Type.IsInteger()) return Resolve.Cast(value, type);
        if (value.Type != type) throw new SqlException(SqlStates.DataException, "host aggregate returned the wrong type");
        return value;
    }
}
