namespace Jed;

internal static class AggregateDefinitions
{
    internal static (string Arguments, string Definition) Render(CatalogAggregate item)
    {
        var args = item.Direct is { } n ? (n == 0 ? "" : string.Join(", ", item.Arguments.Take(n)) + " ") + "ORDER BY " +
            string.Join(", ", item.Arguments.Skip(n)) : item.Arguments.Length == 0 ? "*" : string.Join(", ", item.Arguments);
        var options = new List<string>();
        void Function(string key, string? name) { if (!string.IsNullOrEmpty(name)) options.Add(key + " = " + TextFormat.Identifier(name)); }
        if (item.Kernel is { } kernel) options.Add("KERNEL = " + ExplainExpression.Quote(kernel));
        else
        {
            Function("SFUNC", item.Transition); options.Add("STYPE = " + item.State);
            Function("FINALFUNC", item.Final);
            if ((item.Flags & 64) != 0) options.Add("FINALFUNC_EXTRA");
            if (item.Initial is { } initial) options.Add("INITCOND = " + ExplainExpression.Quote(initial));
            Function("COMBINEFUNC", item.Combine);
            if (item.Moving is { } moving)
            {
                Function("MSFUNC", moving[0]); Function("MINVFUNC", moving[1]); options.Add("MSTYPE = " + moving[2]);
                Function("MFINALFUNC", moving[3]);
                if (item.MovingInitial is { } seed) options.Add("MINITCOND = " + ExplainExpression.Quote(seed));
            }
            if ((item.Flags & 32) != 0) options.Add("HYPOTHETICAL");
        }
        return (args, $"CREATE AGGREGATE {TextFormat.Identifier(item.Name)}({args}) ({string.Join(", ", options)})");
    }
    internal static bool Uses(CatalogAggregate item, CatalogFunction function)
    {
        var signature = function.Parameters.Select(parameter => parameter.Type);
        var step = new[] { item.State }.Concat(item.Arguments.Skip(item.Direct ?? 0));
        return item.Transition == function.Name && signature.SequenceEqual(step) ||
            item.Final == function.Name && signature.SequenceEqual(FinalArguments(item)) ||
            item.Combine == function.Name && signature.SequenceEqual([item.State, item.State]) ||
            item.Moving is { } moving && (moving[0] == function.Name || moving[1] == function.Name || moving[3] == function.Name);
    }
    private static string[] FinalArguments(CatalogAggregate item) => [item.State, .. (item.Flags & 64) != 0 ?
        item.Arguments : item.Arguments.Take(item.Direct ?? 0)];
    private static SqlException Invalid(string message) => new(SqlStates.InvalidFunctionDefinition, message);
    internal static EngineKernel ValidateKernel(Catalog catalog, CatalogAggregate item)
    {
        if (EngineCatalog.Unavailable.Contains(item.Kernel!)) throw Errors.Unsupported("unavailable engine kernel");
        var kernel = EngineKernel.Find(item.Kernel!);
        if (!kernel.Aggregate || kernel.Arguments.Length != item.Arguments.Length ||
            kernel.Arguments.Where((slot, i) => slot.Polymorphic != "" ?
                slot.Polymorphic != item.Arguments[i] : DefinitionFunctions.Spec(catalog, item.Arguments[i]) is not { Domain: null } spec || !slot.Allows(spec.Type)).Any())
            throw new SqlException(SqlStates.InvalidParameterValue, "signature does not match aggregate kernel");
        return kernel;
    }
    internal static HostAggregate Bind(Catalog catalog, CatalogAggregate item, SqlType? element = null, TemporalContext? context = null)
    {
        var direct = item.Direct ?? 0;
        if ((item.Flags & 32) != 0 && (item.Direct is null || direct < item.Arguments.Length - direct ||
            !item.Arguments.Skip(direct).SequenceEqual(item.Arguments.Skip(2 * direct - item.Arguments.Length).Take(item.Arguments.Length - direct))))
            throw Invalid("hypothetical arguments must match the aggregated types");
        if (item.Arguments.Contains("any")) throw Errors.Unsupported("any aggregate argument");
        var environment = catalog.BoundEnvironment ?? context?.Environment;
        SqlType Type(string spelling)
        {
            var slot = DefinitionFunctions.Spec(catalog, spelling).Type;
            if (slot != SqlType.Unknown || element is null) return slot;
            return spelling is "anyarray" or "anycompatiblearray" ? SqlType.Array(element) : element;
        }
        HostFunction Function(string name, string[] slots)
        {
            var generic = environment?.GenericFunctions.FirstOrDefault(fn => fn.Name == name && fn.Arguments.SequenceEqual(slots));
            if (generic is not null)
                return new(name, slots.Select(Type), Type(generic.Result), generic.Kernel)
                { Volatility = generic.Volatility, Strict = generic.Strict, ComponentId = generic.ComponentId, Cost = generic.Cost };
            var function = DefinitionRegistry.Function(catalog, name, slots, environment);
            if (element is not null && function.Definition is { } definition && function.Result == SqlType.Unknown)
                return DefinitionFunctions.Bind(catalog, definition, specialized: element);
            return function;
        }
        var arguments = item.Arguments.Skip(direct).Select(Type).ToArray();
        var state = Type(item.State);
        if (state == SqlType.Unknown && !arguments.Contains(SqlType.Unknown)) throw Invalid("polymorphic state needs a polymorphic input");
        if (arguments.Contains(SqlType.Unknown) && item.Moving is not null) throw Errors.Unsupported("moving polymorphic state");
        var step = Function(item.Transition, [item.State, .. item.Arguments.Skip(direct)]);
        if (item.Direct is not null && item.Final == "" && (item.Flags & 32) == 0 && direct > 0)
            throw Invalid("direct arguments need a final function");
        if (step.Result != state) throw Errors.Type("transition function must return state type");
        if (step.Strict && item.Initial is null && (direct >= item.Arguments.Length || item.Arguments[direct] != item.State))
            throw Invalid("strict transition without an initial value requires first argument of state type");
        var final = item.Final == "" ? null : Function(item.Final, FinalArguments(item));
        if ((item.Flags & 64) != 0 && (final is null || final.Strict)) throw Invalid("FINALFUNC_EXTRA requires a non-strict final");
        if (item.Combine is { } combine && Function(combine, [item.State, item.State]).Result != state)
            throw Errors.Type("combine function must return state type");
        HostAggregate? movingAggregate = null;
        if (item.Moving is { } moving)
        {
            string[] inputs = [moving[2], .. item.Arguments];
            var forward = Function(moving[0], inputs); var inverse = Function(moving[1], inputs);
            if (forward.Strict != inverse.Strict) throw Invalid("moving transition functions must have matching strictness");
            var movingState = Type(moving[2]);
            if (forward.Result != movingState || inverse.Result != movingState) throw Errors.Type("invalid moving state type");
            var movingFinal = moving[3] == "" ? null : Function(moving[3], [moving[2]]);
            movingAggregate = new HostAggregate(item.Name, arguments, movingState, movingFinal?.Result ?? movingState,
                (_, _) => throw Errors.Unsupported("unbound moving aggregate"))
            {
                Initial = item.MovingInitial is { } seed ? OpenInput.Parse(seed, movingState, context: context) : (SqlValue?)null,
                Transition = forward, InverseFunction = inverse, FinalFunction = movingFinal, Strict = forward.Strict,
                Cost = forward.Cost, Definition = item
            };
        }
        SqlValue? initial = state != SqlType.Unknown && item.Initial is { } literal ? OpenInput.Parse(literal, state, context: context) : (SqlValue?)null;
        return new HostAggregate(item.Name, arguments, state, final?.Result ?? state, (_, _) => throw Errors.Unsupported("unbound SQL aggregate"))
        {
            Initial = initial, Strict = step.Strict, Cost = step.Cost, Transition = step, FinalFunction = final,
            Moving = movingAggregate, DirectArguments = item.Direct is null ? null : item.Arguments.Take(direct).Select(Type).ToArray(),
            KeepsInputs = step.Definition is { } declared &&
                (environment?.Kernels.GetValueOrDefault(declared.Kernel)?.KeepsInputs ??
                 EngineCatalog.Kernels.FirstOrDefault(kernel => kernel.Name == declared.Kernel)?.KeepsInputs ?? false),
            FinalExtra = (item.Flags & 64) != 0, Definition = item, OrderDependent = true
        };
    }
}

internal static partial class StatementExecution
{
    private static void DefineAggregate(CatalogAggregate syntax, DefinitionSyntax change, List<CatalogDefinition> definitions,
        PendingDatabase pending, Database database, Meter meter, CancellationToken token, bool cascade)
    {
        var catalog = pending.Catalog; var environment = meter.Temporal.Environment;
        string Normalize(string type) => type == "" ? "" : DefinitionFunctions.Type(catalog, type);
        string[]? moving = syntax.Moving is { } m ? [m[0], m[1], Normalize(m[2]), m[3]] : null;
        var item = new CatalogAggregate(syntax.Name, syntax.Arguments.Select(Normalize).ToArray(), syntax.Transition, Normalize(syntax.State),
            syntax.Final, syntax.Flags, syntax.Kernel, syntax.Initial, moving, syntax.MovingInitial, syntax.Combine, syntax.Direct);
        var previous = definitions.OfType<CatalogAggregate>().FirstOrDefault(agg => agg.Key == item.Key);
        var preloaded = AggregateResolve.IsBuiltinPlainAggregate(item.Name) || environment?.Aggregates.Any(agg => agg.Name == item.Name) == true ||
            environment?.EngineAggregates.Any(agg => agg.Name == item.Name) == true;
        if (change.Operation == "drop")
        {
            if (previous is null)
            {
                if (preloaded) throw new SqlException(SqlStates.DependentObjectsStillExist, "cannot drop a registered aggregate");
                if (definitions.OfType<CatalogFunction>().Any(fn => fn.Key == item.Key))
                    throw new SqlException(SqlStates.WrongObjectType, "not an aggregate");
                if (change.Optional) return;
                throw new SqlException(SqlStates.UndefinedFunction, "aggregate does not exist");
            }
            CheckDefinitionViews(previous, pending, database, meter, token, cascade, false);
            definitions.Remove(previous); return;
        }
        if (previous is not null || preloaded || definitions.OfType<CatalogFunction>().Any(fn => fn.Name == item.Name) ||
            definitions.OfType<CatalogAggregate>().Any(agg => agg.Name == item.Name && (agg.Direct is null) != (item.Direct is null)) ||
            environment?.Functions.Any(fn => fn.Name == item.Name) == true || FunctionCatalog.Facts.Any(fact => fact.Name == item.Name))
            throw new SqlException(SqlStates.DuplicateFunction, "aggregate already exists");
        if (item.Kernel is null)
        {
            var aggregate = AggregateDefinitions.Bind(catalog, item, context: meter.Temporal);
            if (aggregate.Initial is { } initial)
                DomainPlan.For(DefinitionFunctions.Spec(catalog, item.State), catalog, meter.Temporal)?.Apply(initial, meter);
        }
        else _ = AggregateDefinitions.ValidateKernel(catalog, item);
        definitions.Add(item);
    }
}
