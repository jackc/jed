namespace Jed;

// The engine's public kernel contracts come from functions/kernels.toml.
// Match the declared layout or a listed type, independently of SQL aliases.
internal sealed record EngineSlot(string[] Types, string[] Classes, string Polymorphic)
{
    internal bool Allows(SqlType type)
    {
        if (Types.Contains(type.Name(), StringComparer.Ordinal)) return true;
        var layout = type.Host?.Class.Kind.ToString().ToLowerInvariant() ?? EngineCatalog.Layouts.GetValueOrDefault(type);
        if (layout is not null && Classes.Contains(layout, StringComparer.Ordinal)) return true;
        return Polymorphic switch
        {
            "any" or "anyelement" or "anycompatible" => true,
            "anyenum" => type.Kind == SqlKind.Enum,
            "anyrange" => type.Kind == SqlKind.Range,
            "anyarray" or "anycompatiblearray" => type.Kind == SqlKind.Array,
            _ => false
        };
    }
}
internal sealed record EngineKernel(string Name, string Builtin, EngineSlot[] Arguments, EngineSlot Result,
    FunctionVolatility Volatility, bool Strict, bool Traps, bool PreservesEquality, bool Aggregate, bool Variadic, bool KeepsInputs, bool ResultBytes)
{
    internal static EngineKernel Find(string name) =>
        EngineCatalog.Kernels.FirstOrDefault(kernel => kernel.Name == name)
            ?? throw new SqlException(SqlStates.UndefinedFunction, "kernel does not exist: " + name);
    internal void Validate(SqlType[] args, SqlType result)
    {
        if (args.Length != Arguments.Length || !Result.Allows(result) || args.Where((arg, index) => !Arguments[index].Allows(arg)).Any())
            throw new SqlException(SqlStates.InvalidParameterValue, "signature does not match kernel " + Name);
    }
    internal HostFunction Bind(string name, SqlType[] args, SqlType result, CatalogFunction? definition = null, Lazy<DomainPlan?[]>? plans = null)
    {
        Validate(args, result);
        if (Aggregate) throw new SqlException(SqlStates.InvalidParameterValue, "expected scalar kernel");
        return new HostFunction(name, args, result, (HostContextKernel)((context, values) => Invoke(values, result, context.Meter)))
        {
            Volatility = Volatility, Strict = Strict, Traps = Traps, PreservesEquality = PreservesEquality,
            ChargesGrowth = ResultBytes, Cost = Costs.OperatorEval, ComponentId = Name, SemanticVersion = 0,
            Definition = definition, ArgumentDomains = plans, Parameters = definition?.Parameters, CrossCoreDeterministic = true
        };
    }
    private SqlValue Invoke(IReadOnlyList<SqlValue> args, SqlType result, Meter meter)
    {
        // Integer-class contracts operate on the carrier, including for a host
        // type whose SQL operators need not have integer semantics.
        static SqlType Carrier(string layout) => layout switch
        {
            "int16" => SqlType.I16, "int32" => SqlType.I32, "int64" => SqlType.I64,
            _ => throw Errors.Unsupported("kernel carrier " + layout)
        };
        var output = Result.Classes.Length == 0 ? result : Carrier(Result.Classes[0]);
        var values = args.Select((value, index) => value.HostInteger is { } n && Arguments[index].Classes.Length != 0
            ? SqlValue.Integer(n, Carrier(value.Type.Host!.Class.Kind.ToString().ToLowerInvariant())) : value).ToArray();
        var op = Builtin switch
        {
            "add" => "+", "sub" => "-", "mul" => "*", "div" when Name.EndsWith("_div", StringComparison.Ordinal) => "/",
            "mod" => "%", "eq" => "=", "ne" => "<>", "lt" => "<", "le" => "<=", "gt" => ">", "ge" => ">=",
            "not" or "neg" or "and" or "or" => Builtin, _ => ""
        };
        var raw = op.Length != 0 ? Evaluate.Expr(new(op, output, default, values.Select(Resolve.Constant).ToArray()), meter, entered: true)
            : Builtin == "cast" ? Resolve.Cast(values[0], output)
            : ScalarFunctions.Call(Builtin, values, output, meter);
        if (result.Host is { } host && output != result) return host.IntValue(raw.AsInteger());
        return raw.Type == output ? raw : Resolve.Cast(raw, output);
    }
}
