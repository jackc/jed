namespace Jed;

/// <summary>A declared parameter type, including its optional domain name.</summary>
public sealed record HostKernelType(SqlType Type, string? Domain = null, bool ElementDomain = false);

/// <summary>A named scalar kernel for CREATE FUNCTION ... LANGUAGE internal.</summary>
public sealed record HostKernel(string Name, Func<IReadOnlyList<HostKernelType>, SqlType, bool> Accepts, HostScalarKernel Invoke)
{
    public uint Version { get; init; }
    public FunctionVolatility Volatility { get; init; } = FunctionVolatility.Immutable;
    public bool Strict { get; init; } = true;
    public bool Traps { get; init; } = true;
    public bool PreservesEquality { get; init; }
    public bool KeepsInputs { get; init; }
    public long Cost { get; init; } = 1;
    internal HostFunction Bind(CatalogFunction definition, TypeSpec[] parameters, SqlType result, Lazy<DomainPlan?[]>? plans)
    {
        var slots = parameters.Select(spec => new HostKernelType(spec.Type, spec.Domain?.Name, spec.Domain?.Element == true)).ToArray();
        if (definition.Returns != 0 || !Accepts(slots, result)) throw new SqlException(SqlStates.InvalidParameterValue, "kernel signature mismatch");
        return new HostFunction(definition.Name, parameters.Select(spec => spec.Type), result, Invoke)
        {
            Strict = Strict, Traps = Traps, Volatility = Volatility, Cost = Cost,
            PreservesEquality = PreservesEquality, SemanticVersion = Version, ComponentId = Name,
            Parameters = definition.Parameters, Definition = definition, ArgumentDomains = plans
        };
    }
}

/// <summary>A polymorphic host scalar registration. Argument and result
/// spellings follow the shared function catalog's generic signature rules.</summary>
public sealed record HostGenericFunction(string Name, IReadOnlyList<string> Arguments, string Result, HostScalarKernel Kernel)
{
    public Func<bool, IReadOnlyList<SqlValue?>, HostContextKernel>? Bind { get; init; }
    public required string ComponentId { get; init; }
    public uint SemanticVersion { get; init; }
    public bool Strict { get; init; } = true;
    public bool Variadic { get; init; }
    public bool Traps { get; init; } = true;
    public FunctionVolatility Volatility { get; init; } = FunctionVolatility.Immutable;
    public long Cost { get; init; } = 1;
}

public sealed partial class DatabaseEnvironmentBuilder
{
    private readonly Dictionary<string, HostKernel> kernels = new(StringComparer.Ordinal);
    private readonly List<HostGenericFunction> genericFunctions = [];
    private readonly List<CatalogAggregate> engineAggregates = [];
    public DatabaseEnvironmentBuilder RegisterEngineAggregate(string name, string[] arguments, string kernel)
    {
        var definition = new CatalogAggregate(name, arguments.ToArray(), "", "", "", 128, kernel, null, null, null, null, null);
        if (engineAggregates.Any(item => item.Key == definition.Key)) throw new SqlException(SqlStates.DuplicateFunction, "aggregate already exists");
        _ = AggregateDefinitions.ValidateKernel(new Catalog() { BoundEnvironment = Build() }, definition);
        engineAggregates.Add(definition);
        return this;
    }
    public DatabaseEnvironmentBuilder RegisterKernel(HostKernel kernel)
    {
        if (!kernel.Name.Contains('.') || kernel.Cost < 0) throw new SqlException(SqlStates.InvalidParameterValue, "invalid named kernel");
        if (!kernels.TryAdd(kernel.Name, kernel)) throw new SqlException(SqlStates.DuplicateObject, "duplicate kernel");
        return this;
    }
    public DatabaseEnvironmentBuilder RegisterGenericFunction(HostGenericFunction function)
    {
        if (function.Arguments.Count == 0 || function.Cost < 0 || function.Name.Length == 0) throw new SqlException(SqlStates.InvalidParameterValue, "invalid generic function");
        if (genericFunctions.Any(other => other.Name == function.Name && other.Arguments.SequenceEqual(function.Arguments)))
            throw new SqlException(SqlStates.DuplicateFunction, "duplicate generic signature");
        genericFunctions.Add(function with { Arguments = function.Arguments.ToArray() });
        return this;
    }
}
