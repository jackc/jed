namespace Jed;

internal static class DefinitionFunctions
{
    private static bool Generic(string spelling) => spelling is "anyelement" or "anyarray" or "anycompatible" or "anycompatiblearray" or "anyrange" or "anyenum" or "any";
    internal static TypeSpec Spec(Catalog catalog, string spelling)
    {
        if (Generic(spelling)) return new(SqlType.Unknown);
        var array = spelling.EndsWith("[]", StringComparison.Ordinal);
        var name = array ? spelling[..^2] : spelling;
        if (catalog.Tables.FirstOrDefault(table => table.Name == name) is { } row)
        {
            if (array) throw Errors.Unsupported("array of table row type");
            return new(SqlType.Record(row.Columns.Select(column => new SqlField(column.Name, column.Type.Type))));
        }
        return catalog.ParseType(spelling);
    }
    internal static string Type(Catalog catalog, string spelling)
    {
        if (spelling == "record" || Generic(spelling)) return spelling;
        var spec = Spec(catalog, spelling);
        if (spec.Type.Identity == "record") return spelling;
        return spec.Domain is { } domain ? domain.Name + (domain.Element ? "[]" : "") : spec.Type.Name();
    }
    internal static HostFunction Bind(Catalog catalog, CatalogFunction definition, Expression? call = null, SqlType? specialized = null)
    {
        var parameters = definition.Parameters.Select(parameter => Spec(catalog, parameter.Type)).ToArray();
        var result = Spec(catalog, definition.Result).Type;
        if (Generic(definition.Result) && !definition.Parameters.Any(parameter => Generic(parameter.Type)))
            throw new SqlException(SqlStates.InvalidFunctionDefinition, "polymorphic result needs a polymorphic argument");
        if (specialized is not null)
        {
            SqlType Slot(string spelling) => spelling is "anyarray" or "anycompatiblearray" ? SqlType.Array(specialized) : specialized;
            if (result == SqlType.Unknown) result = Slot(definition.Result);
            for (var i = 0; i < parameters.Length; i++)
                if (parameters[i].Type == SqlType.Unknown) parameters[i] = new(Slot(definition.Parameters[i].Type));
        }
        if (call is not null && parameters.Length == call.Args.Length)
        {
            for (var i = 0; i < parameters.Length; i++)
                if (parameters[i].Type == SqlType.Unknown)
                    parameters[i] = new(HostGenericResolve.Operand(call.Args[i]) ?? throw Errors.Type("could not determine polymorphic type"));
        }
        var plans = catalog.AnyDomains ? new Lazy<DomainPlan?[]>(() => parameters.Select(parameter =>
            DomainPlan.For(parameter, catalog, null)).ToArray()) : null;
        if (definition.Kernel.Contains('.'))
        {
            var environment = catalog.BoundEnvironment ?? call?.Context?.Environment;
            if (environment?.Kernels.GetValueOrDefault(definition.Kernel) is not { } host)
                throw new SqlException(SqlStates.UndefinedFunction, "unknown host kernel " + definition.Kernel);
            return host.Bind(definition, parameters, result, plans);
        }
        var kernel = EngineKernel.Find(definition.Kernel);
        if (definition.Returns != 0) throw new SqlException(SqlStates.InvalidParameterValue, "kernel requires a scalar result");
        return kernel.Bind(definition.Name, parameters.Select(parameter => parameter.Type).ToArray(), result, definition, plans);
    }
    internal static (string Arguments, string Result, string Definition) Render(CatalogFunction function)
    {
        var arguments = string.Join(", ", function.Parameters.Select(parameter =>
            (parameter.Variadic ? "VARIADIC " : "") + (parameter.Name is { } name ? TextFormat.Identifier(name) + " " : "") +
            parameter.Type + (parameter.Default is { } value ? " DEFAULT " + value : "")));
        var result = function.Returns switch
        {
            1 => "SETOF " + function.Result,
            2 => "TABLE(" + string.Join(", ", function.Columns.Select(column => TextFormat.Identifier(column.Name) + " " + column.Type)) + ")",
            _ => function.Result
        };
        var definition = "CREATE FUNCTION " + TextFormat.Identifier(function.Name) + "(" + arguments + ") RETURNS " + result +
            " LANGUAGE internal" + (function.Returns == 3 ? " WINDOW" : "") + " AS " + ExplainExpression.Quote(function.Kernel);
        return (arguments, result, definition);
    }
}

internal static partial class StatementExecution
{
    private static bool DefinitionUsesType(CatalogDefinition definition, string name)
    {
        bool Uses(string spelling) => spelling == name || spelling == name + "[]";
        return definition switch
        {
            CatalogFunction function => function.Parameters.Any(parameter => Uses(parameter.Type)) ||
                Uses(function.Result) || function.Columns.Any(column => Uses(column.Type)),
            CatalogOperator op => Uses(op.Left) || Uses(op.Right),
            CatalogCast cast => Uses(cast.Source) || Uses(cast.Target),
            CatalogAggregate aggregate => aggregate.Arguments.Any(Uses) || Uses(aggregate.State),
            _ => false
        };
    }
    private static void DropTypeDefinitions(Database database, PendingDatabase pending, string name, bool cascade, Meter meter, CancellationToken token)
    {
        var affected = pending.Catalog.Definitions.Where(item => DefinitionUsesType(item, name)).ToHashSet();
        if (affected.Count == 0) return;
        if (!cascade) throw new SqlException(SqlStates.DependentObjectsStillExist, "definition depends on type " + name);
        foreach (var function in affected.OfType<CatalogFunction>().ToArray())
            affected.UnionWith(pending.Catalog.Definitions.Where(item => UsesFunction(item, function)));
        foreach (var item in affected) CheckDefinitionViews(item, pending, database, meter, token, true, false);
        pending.Catalog = pending.Catalog with { Definitions = pending.Catalog.Definitions.Where(item => !affected.Contains(item)).ToArray() };
    }
    private static void CheckTypeDefinitions(Catalog catalog, string type)
    {
        foreach (var function in catalog.Definitions.OfType<CatalogFunction>())
        {
            if (!DefinitionUsesType(function, type) || function.Returns != 0) continue;
            try { _ = DefinitionFunctions.Bind(catalog, function); }
            catch (SqlException error) when (error.SqlState == SqlStates.InvalidParameterValue)
            { throw new SqlException(SqlStates.DependentObjectsStillExist, "type change invalidates function " + function.Name); }
        }
    }

    private static StatementResult Define(Database database, PendingDatabase pending, DefinitionSyntax change, Meter meter, CancellationToken token)
    {
        var catalog = pending.Catalog;
        var definitions = catalog.Definitions.ToList();
        foreach (var action in new[] { change }.Concat(change.More ?? []))
        {
            try
            {
                switch (action.Definition)
                {
                    case CatalogFunction function: DefineFunction(function, action, definitions, pending, database, meter, token, change.Cascade); break;
                    case CatalogOperator op: DefineOperator(op, action, definitions, pending, database, meter, token, change.Cascade); break;
                    case CatalogAggregate aggregate: DefineAggregate(aggregate, action, definitions, pending, database, meter, token, change.Cascade); break;
                    case CatalogCast cast: DefineCast(cast, action, definitions, pending, database, meter, token, change.Cascade); break;
                    default: throw Errors.Unsupported("unknown definition kind");
                }
            }
            catch (SqlException error) when (action.Optional && error.SqlState == SqlStates.UndefinedObject) { }
        }
        pending.Catalog = pending.Catalog with { Definitions = definitions.OrderBy(item => item.Group).ThenBy(item => item.Key, Utf8NameComparer.Instance).ToArray() };
        pending.Changed = true;
        return new([], []);
    }

    private static void CheckDefinitionViews(CatalogDefinition definition, PendingDatabase pending, Database database, Meter meter,
        CancellationToken token, bool cascade, bool rename)
    {
        var dependents = new HashSet<string>(StringComparer.Ordinal);
        foreach (var view in ScopedViews(pending.Catalog))
        {
            var prior = meter.Temporal.DefinitionUses;
            var used = new HashSet<string>(StringComparer.Ordinal);
            meter.Temporal.DefinitionUses = used;
            try { _ = RelationExecution.Query(ViewQuery(view), database, pending.Before, pending, pending.Catalog, meter, token); }
            finally { meter.Temporal.DefinitionUses = prior; }
            if (used.Contains(definition.Key)) dependents.Add(view.Name);
        }
        if (dependents.Count == 0) return;
        if (rename) throw Errors.Unsupported("renaming a definition used in a view");
        if (!cascade) throw new SqlException(SqlStates.DependentObjectsStillExist, "view depends on definition");
        dependents.UnionWith(DependentViews(pending.Catalog, dependents, 1));
        EditScopedViews(pending, views => views.Where(view => !dependents.Contains(view.Name)).ToArray());
    }

    private static void DefineFunction(CatalogFunction syntax, DefinitionSyntax change, List<CatalogDefinition> definitions,
        PendingDatabase pending, Database database, Meter meter, CancellationToken token, bool cascade)
    {
        var catalog = pending.Catalog;
        var parameters = syntax.Parameters.Select(parameter => parameter with { Type = DefinitionFunctions.Type(catalog, parameter.Type) }).ToArray();
        var definition = new CatalogFunction(syntax.Name, parameters, syntax.Result.Length == 0 ? "" : DefinitionFunctions.Type(catalog, syntax.Result),
            syntax.Returns, syntax.Columns.Select(column => (column.Name, DefinitionFunctions.Type(catalog, column.Type))).ToArray(), syntax.Kernel, syntax.Version);
        var existing = definitions.OfType<CatalogFunction>().Where(prior => prior.Name == syntax.Name && (!change.Signature || prior.Key == definition.Key)).ToArray();
        if (existing.Length > 1) throw new SqlException(SqlStates.AmbiguousFunction, "function name is ambiguous");
        var previous = existing.SingleOrDefault();
        static SqlException Duplicate() => new(SqlStates.DuplicateFunction, "function already exists");
        static SqlException Invalid(string message) => new(SqlStates.InvalidFunctionDefinition, message);
        bool KindConflict(string name, byte kind)
        {
            static int Group(byte value) => value == 2 ? 1 : value;
            var environment = meter.Temporal.Environment;
            return definitions.OfType<CatalogFunction>().Any(fn => fn.Name == name && Group(fn.Returns) != Group(kind)) ||
                environment?.Routines.Values.Any(routine => routine.Name == name && Group(routine.Kind) != Group(kind)) == true ||
                kind != 3 && WindowResolve.Names.Contains(name) ||
                kind is not (1 or 2) && name is "generate_series" or "unnest" or "regexp_matches" or "regexp_split_to_table" ||
                kind != 0 && (FunctionCatalog.Facts.Any(fact => fact.Name == name) || environment?.Functions.Any(fn => fn.Name == name) == true);
        }
        if (change.Operation != "create")
        {
            if (previous is null)
            {
                if (definitions.OfType<CatalogAggregate>().Any(agg => agg.Name == syntax.Name && (!change.Signature || agg.Key == definition.Key)))
                    throw new SqlException(SqlStates.WrongObjectType, "function is an aggregate");
                if (change.Optional) return;
                throw new SqlException(SqlStates.UndefinedFunction, "function does not exist");
            }
            if (change.Rename is { } rename && (KindConflict(rename, previous.Returns) || definitions.OfType<CatalogAggregate>().Any(agg => agg.Name == rename))) throw Duplicate();
            foreach (var bound in definitions.Where(item => UsesFunction(item, previous)).ToArray())
            {
                if (change.Rename is not null) throw Errors.Unsupported("renaming a referenced function");
                if (!cascade) throw new SqlException(SqlStates.DependentObjectsStillExist, "definition depends on function");
                RemoveBinding(bound, definitions, pending, database, meter, token, true);
            }
            if (HostDependencies.Stored(catalog).Any(pin => HostDependencies.Matches(previous, pin)))
            {
                if (change.Rename is not null || cascade) throw Errors.Unsupported("changing a function used by a stored expression");
                throw new SqlException(SqlStates.DependentObjectsStillExist, "stored expression depends on function");
            }
            CheckDefinitionViews(previous, pending, database, meter, token, cascade, change.Rename is not null);
            definitions.Remove(previous);
            if (change.Rename is { } name)
            {
                var renamed = new CatalogFunction(name, previous.Parameters, previous.Result, previous.Returns, previous.Columns, previous.Kernel, previous.Version);
                if (definitions.OfType<CatalogAggregate>().Any(agg => agg.Name == name)) throw Duplicate();
                if (definitions.Any(other => other.Group == renamed.Group && other.Key == renamed.Key)) throw Duplicate();
                definitions.Add(renamed);
            }
            return;
        }
        if (previous is not null)
        {
            if (!change.Replace) throw Duplicate();
            if ((previous.Returns == 3) != (definition.Returns == 3)) throw new SqlException(SqlStates.WrongObjectType, "cannot change routine kind");
            if (!previous.Columns.SequenceEqual(definition.Columns)) throw Invalid("cannot change table result");
            if (!previous.Parameters.SequenceEqual(parameters) && HostDependencies.Stored(catalog).Any(pin => HostDependencies.Matches(previous, pin)))
                throw new SqlException(SqlStates.DependentObjectsStillExist, "stored expression depends on function parameters");
            if (previous.Result != definition.Result || previous.Returns != definition.Returns ||
                previous.Parameters.Where((arg, i) => arg.Name is not null && arg.Name != parameters[i].Name ||
                    arg.Default is not null && parameters[i].Default is null || arg.Variadic != parameters[i].Variadic).Any())
                throw Invalid("cannot change function signature");
            definitions.Remove(previous);
        }
        if (KindConflict(definition.Name, definition.Returns)) throw Duplicate();
        if (definitions.OfType<CatalogAggregate>().Any(agg => agg.Name == syntax.Name) ||
            AggregateResolve.IsBuiltinPlainAggregate(syntax.Name) || meter.Temporal.Environment?.Aggregates.Any(aggregate => aggregate.Name == syntax.Name) == true)
            throw Duplicate();
        var names = new HashSet<string>(StringComparer.Ordinal);
        var seenDefault = false;
        foreach (var parameter in parameters)
        {
            if (parameter.Name is { } name && !names.Add(name)) throw Invalid("duplicate parameter name");
            if (parameter.Default is null)
            {
                if (seenDefault && !parameter.Variadic) throw Invalid("parameters following a default must have defaults");
                continue;
            }
            seenDefault = true;
            var expression = Parser.ParseExpression(parameter.Default);
            if (ExpressionNodes(expression).Any(node => node.Op == "name" || node.Query is not null)) throw Errors.Unsupported("column or subquery in function default");
            if (ExpressionNodes(expression).Any(AggregateResolve.IsAggregate)) throw new SqlException(SqlStates.GroupingError, "aggregate in function default");
            var target = catalog.ParseType(parameter.Type).Type;
            var value = Resolve.Expr(Resolve.BindTypes(expression, catalog, meter.Temporal), target);
            if (value.Type != target && value.Type != SqlType.Unknown && HostFunctionResolve.Coercion(expression, value, target) is null)
                throw Errors.Type("default does not match parameter type");
        }
        if (parameters.SkipLast(1).Any(parameter => parameter.Variadic)) throw Invalid("VARIADIC must be last");
        if (definition.Columns.Select(c => c.Name).Distinct().Count() != definition.Columns.Length) throw Invalid("duplicate result column name");
        if (definition.Returns == 1 && definition.Result != "record" && DefinitionFunctions.Spec(catalog, definition.Result).Type.Kind == SqlKind.Composite)
            throw Errors.Unsupported("set of composite");
        if (meter.Temporal.Environment?.Routines.GetValueOrDefault(definition.Kernel) is { } routine)
        {
            var expected = routine.Signature();
            if (routine.Kind != definition.Returns || routine.Result != definition.Result ||
                !parameters.Select(p => p.Type).SequenceEqual(routine.Parameters.Select(p => p.Type)) ||
                !definition.Columns.SequenceEqual(expected.Columns) ||
                change.Volatility is { } vol && routine.Volatility != vol || change.Cost is { } declared && routine.Cost != declared ||
                change.Rows is { } cardinality && (routine.Window is not null || cardinality != (routine.NamedRows ?? routine.Rows)) ||
                change.Strict is { } strictness && routine.Strict != strictness)
                throw new SqlException(SqlStates.InvalidParameterValue, "routine options disagree with kernel");
            definitions.Add(definition with { Version = routine.Version }); return;
        }
        if (definition.Returns != 0)
        {
            if (!definition.Kernel.Contains('.')) _ = EngineKernel.Find(definition.Kernel);
            if (!definition.Kernel.Contains('.') || meter.Temporal.Environment?.Kernels.ContainsKey(definition.Kernel) == true)
                throw new SqlException(SqlStates.InvalidParameterValue, "kernel requires a scalar result");
            throw new SqlException(SqlStates.UndefinedFunction, "unknown routine kernel");
        }
        if (meter.Temporal.Environment?.Kernels.GetValueOrDefault(definition.Kernel) is { } kernel)
            definition = definition with { Version = kernel.Version };
        var binding = DefinitionFunctions.Bind(catalog, definition);
        if (change.Volatility is { } volatility && volatility != binding.Volatility ||
            change.Traps is { } traps && traps != binding.Traps || change.Strict is { } strict && strict != binding.Strict ||
            change.Cost is { } cost && cost != binding.Cost || change.Rows is not null)
            throw new SqlException(SqlStates.InvalidParameterValue, "function options disagree with kernel facts");
        definitions.Add(definition);
    }
}
