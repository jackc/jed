namespace Jed;

/// <summary>One formal parameter of a host routine.</summary>
public sealed record HostParameter(string Type, string? Name = null, string? Default = null, bool Variadic = false);
public delegate SqlValue HostWindowKernel(HostWindow window);
public delegate IEnumerable<IReadOnlyList<SqlValue>> HostSetKernel(IReadOnlyList<SqlValue> arguments, IReadOnlyList<SqlField> columns);

/// <summary>A named window or set-returning kernel. Supplying a SQL name also
/// preloads the signature in the environment.</summary>
public sealed record HostRoutine(string Kernel, IReadOnlyList<HostParameter> Parameters, string Result)
{
    public string? Name { get; init; }
    public HostWindowKernel? Window { get; init; }
    public HostSetKernel? Set { get; init; }
    public bool FrameSensitive { get; init; }
    public IReadOnlyList<SqlField>? Columns { get; init; }
    public long Cost { get; init; } = 1;
    public long Rows { get; init; } = 1000;
    public long? NamedRows { get; init; }
    public long PrepareCost { get; init; }
    public bool Strict { get; init; } = true;
    public FunctionVolatility Volatility { get; init; } = FunctionVolatility.Immutable;
    public uint Version { get; init; }
    internal byte Kind => Window is not null ? (byte)3 : Columns is not null ? (byte)2 : (byte)1;
    internal CatalogFunction Signature() => new(Name!, Parameters.Select(p => new CatalogParameter(p.Type, p.Name, p.Default, p.Variadic)).ToArray(),
        Result, Kind, (Columns ?? []).Select(c => (c.Name, c.Type.Name())).ToArray(), Kernel, Version);
}

public sealed partial class DatabaseEnvironmentBuilder
{
    private readonly Dictionary<string, HostRoutine> routines = new(StringComparer.Ordinal);
    public DatabaseEnvironmentBuilder RegisterRoutine(HostRoutine routine)
    {
        if (!routine.Kernel.Contains('.') || (routine.Window is null) == (routine.Set is null) ||
            routine.Cost < 0 || routine.Rows < 1 || routine.FrameSensitive && routine.Window is null)
            throw new SqlException(SqlStates.InvalidParameterValue, "invalid routine declaration");
        if (kernels.ContainsKey(routine.Kernel) || !routines.TryAdd(routine.Kernel, routine with
            { Parameters = routine.Parameters.ToArray(), Columns = routine.Columns?.ToArray() }))
            throw new SqlException(SqlStates.DuplicateObject, "duplicate kernel");
        return this;
    }
}

internal sealed record RoutineCall(HostRoutine Routine, Resolved[] Arguments, SqlType Result)
{
    private static IEnumerable<(HostRoutine Routine, CatalogFunction Definition, bool Stored)> Visible(Expression call, bool window)
    {
        if (call.Context?.Environment is not { } environment) yield break;
        foreach (var registered in environment.Routines.Values)
            if (registered.Name == call.Text && (registered.Window is not null) == window)
                yield return (registered, registered.Signature(), false);
        foreach (var item in (call.Declarations?.Definitions ?? []).OfType<CatalogFunction>())
            if (item.Name == call.Text && item.Returns != 0 && (item.Returns == 3) == window)
            {
                if (!environment.Routines.TryGetValue(item.Kernel, out var registered) || registered.Version != item.Version)
                    throw new SqlException(SqlStates.CollationVersionMismatch, "stored routine kernel unavailable");
                yield return (registered with { Rows = registered.NamedRows ?? registered.Rows }, item, true);
            }
    }
    internal static bool HasWindow(Expression call) => Visible(call, true).Any();
    internal static RoutineCall? ResolveCall(Expression call, bool window)
    {
        var options = Visible(call, window).ToArray();
        if (options.Length == 0) return null;
        var catalog = call.Declarations ?? new Catalog { BoundEnvironment = call.Context?.Environment };
        if (call.Args is [{ Op: "star" }]) call = call with { Args = [] };
        foreach (var (routine, definition, stored) in options)
        {
            var parameters = definition.Parameters;
            if (call.Args.Length > parameters.Length || call.Args.Length < parameters.Count(p => p.Default is null)) continue;
            SqlType? element = null;
            for (var i = 0; i < parameters.Length; i++)
            {
                if (parameters[i].Type != "anyelement") continue;
                var syntax = call.Args.FirstOrDefault(arg => arg.Op == "named" && arg.Text == parameters[i].Name)?.Args[0] ?? call.Args.ElementAtOrDefault(i);
                if (syntax is null) break;
                element = HostGenericResolve.Operand(syntax) ?? throw Errors.Type("could not determine polymorphic argument type");
            }
            SqlType Type(string spelling) => spelling switch
            {
                "" or "record" => SqlType.Record([]), "anyelement" => element ?? SqlType.Unknown,
                _ => DefinitionFunctions.Spec(catalog, spelling).Type
            };
            var result = Type(definition.Result);
            var signature = new HostFunction(call.Text, parameters.Select(p => Type(p.Type)), result, _ => throw Errors.Unsupported("routine in scalar expression"))
            { Parameters = parameters };
            if (HostNotation.TryCall(call, [signature]) is not { } bound) continue;
            if (stored) call.Context?.DefinitionUses?.Add(definition.Key);
            return new(routine, bound.Args, result);
        }
        throw new SqlException(SqlStates.UndefinedFunction, "no matching routine " + call.Text);
    }
}
