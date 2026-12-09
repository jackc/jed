namespace Jed;

public delegate SqlValue HostAggregateStep(SqlValue state, IReadOnlyList<SqlValue> arguments);
public delegate SqlValue HostAggregateLaneStep(SqlValue state, IReadOnlyList<HostLane> arguments);
public delegate SqlValue HostAggregateFinal(SqlValue state);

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
        if (aggregate.Cost < 0 || aggregate.Arguments.Count == 0)
            throw new SqlException(SqlStates.InvalidParameterValue, $"invalid host aggregate {aggregate.Name}");
        if (aggregate.LaneStep is not null && aggregate.Arguments.Any(type => !HostLanes.HasLane(type)))
            throw new SqlException(SqlStates.InvalidParameterValue, $"host aggregate {aggregate.Name}: an argument type has no lane form");
        if (aggregate.Final is null && aggregate.State != aggregate.Result)
            throw new SqlException(SqlStates.InvalidParameterValue, $"host aggregate {aggregate.Name}: without a final function the state type must be the result type");
        if (aggregate.Initial is null && aggregate.Arguments[0] != aggregate.State)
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
