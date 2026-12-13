namespace Jed;

internal static class DefinitionFunctions
{
    internal static string Type(Catalog catalog, string spelling)
    {
        if (spelling is "record" or "anyelement" or "anyarray" or "anycompatible" or "anycompatiblearray") return spelling;
        var spec = catalog.ParseType(spelling);
        return spec.Domain is { } domain ? domain.Name + (domain.Element ? "[]" : "") : spec.Type.Name();
    }
    internal static HostFunction Bind(Catalog catalog, CatalogFunction definition)
    {
        var args = definition.Parameters.Select(parameter => catalog.ParseType(parameter.Type).Type).ToArray();
        var result = catalog.ParseType(definition.Result).Type;
        var kernel = EngineKernel.Find(definition.Kernel);
        if (definition.Returns != 0) throw new SqlException(SqlStates.InvalidParameterValue, "kernel requires a scalar result");
        var plans = catalog.AnyDomains ? new Lazy<DomainPlan?[]>(() => definition.Parameters.Select(parameter =>
            DomainPlan.For(catalog.ParseType(parameter.Type), catalog, null)).ToArray()) : null;
        return kernel.Bind(definition.Name, args, result, definition, plans);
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
        if (change.Operation != "create")
        {
            if (previous is null)
            {
                if (change.Optional) return;
                throw new SqlException(SqlStates.UndefinedFunction, "function does not exist");
            }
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
                if (definitions.Any(other => other.Group == renamed.Group && other.Key == renamed.Key)) throw Duplicate();
                definitions.Add(renamed);
            }
            return;
        }
        if (previous is not null)
        {
            if (!change.Replace) throw Duplicate();
            if (previous.Result != definition.Result || previous.Returns != definition.Returns ||
                previous.Parameters.Where((arg, i) => arg.Name is not null && arg.Name != parameters[i].Name ||
                    arg.Default is not null && parameters[i].Default is null || arg.Variadic != parameters[i].Variadic).Any())
                throw Invalid("cannot change function signature");
            if (!previous.Parameters.SequenceEqual(parameters) && HostDependencies.Stored(catalog).Any(pin => HostDependencies.Matches(previous, pin)))
                throw new SqlException(SqlStates.DependentObjectsStillExist, "stored expression depends on function parameters");
            definitions.Remove(previous);
        }
        if (AggregateResolve.IsBuiltinPlainAggregate(syntax.Name) || meter.Temporal.Environment?.Aggregates.Any(aggregate => aggregate.Name == syntax.Name) == true ||
            meter.Temporal.Environment?.Functions.Any(function => function.Name == definition.Name &&
                function.Arguments.Select(type => type.Name()).SequenceEqual(parameters.Select(parameter => parameter.Type))) == true)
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
        var binding = DefinitionFunctions.Bind(catalog, definition);
        if (change.Volatility is { } volatility && volatility != binding.Volatility ||
            change.Traps is { } traps && traps != binding.Traps || change.Strict is { } strict && strict != binding.Strict ||
            change.Cost is { } cost && cost != binding.Cost || change.Rows is not null)
            throw new SqlException(SqlStates.InvalidParameterValue, "function options disagree with kernel facts");
        definitions.Add(definition);
    }
}
