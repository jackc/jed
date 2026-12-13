namespace Jed;

internal static partial class StatementExecution
{
    private static string OperandType(Catalog catalog, string spelling)
    {
        if (spelling.Length == 0) return "";
        var type = DefinitionFunctions.Type(catalog, spelling);
        if (type is "anyelement" or "anyarray" or "anycompatible" or "anycompatiblearray" or "record") throw Errors.Unsupported("polymorphic operator or cast type");
        return type;
    }
    private static bool UsesFunction(CatalogDefinition item, CatalogFunction function)
    {
        var types = function.Parameters.Select(parameter => parameter.Type);
        return item switch
        {
            CatalogAggregate aggregate => AggregateDefinitions.Uses(aggregate, function),
            CatalogOperator op => op.Function == function.Name && types.SequenceEqual(DefinitionRegistry.OperandTypes(op)),
            CatalogCast cast => cast.Function == function.Name && types.SequenceEqual([cast.Source]),
            _ => false
        };
    }
    private static void RemoveBinding(CatalogDefinition item, List<CatalogDefinition> definitions, PendingDatabase pending, Database database,
        Meter meter, CancellationToken token, bool cascade)
    {
        bool Uses(CatalogHostDependency pin)
        {
            bool Has(string name, string[] arguments, string role) => pin.Name == name && pin.Roles.Contains(role) &&
                Enumerable.Range(0, pin.Arguments.Length).Select(pin.ArgumentName).SequenceEqual(arguments);
            return item switch
            {
                CatalogOperator op => Has(op.Function, DefinitionRegistry.OperandTypes(op), op.Symbol),
                CatalogCast cast => Has(cast.Function, [cast.Source], "::"),
                _ => false
            };
        }
        if (HostDependencies.Stored(pending.Catalog).Any(Uses))
        {
            if (cascade) throw Errors.Unsupported("cascade through a stored expression");
            throw new SqlException(SqlStates.DependentObjectsStillExist, "stored expression depends on definition");
        }
        CheckDefinitionViews(item, pending, database, meter, token, cascade, false);
        definitions.Remove(item);
        if (item is CatalogOperator dropped)
            for (var i = 0; i < definitions.Count; i++)
                if (definitions[i] is CatalogOperator other)
                    definitions[i] = other with
                    {
                        Commutator = other.Commutator == dropped.Symbol && other.Left == dropped.Right && other.Right == dropped.Left ? "" : other.Commutator,
                        Negator = other.Negator == dropped.Symbol && other.Left == dropped.Left && other.Right == dropped.Right ? "" : other.Negator
                    };
    }

    private static void DefineOperator(CatalogOperator syntax, DefinitionSyntax change, List<CatalogDefinition> definitions,
        PendingDatabase pending, Database database, Meter meter, CancellationToken token, bool cascade)
    {
        var catalog = pending.Catalog;
        var op = new CatalogOperator(syntax.Symbol, OperandType(catalog, syntax.Left), OperandType(catalog, syntax.Right),
            syntax.Function, syntax.Commutator, syntax.Negator, syntax.Restrict);
        var environment = meter.Temporal.Environment;
        var left = op.Left.Length == 0 ? SqlType.Unknown : DefinitionFunctions.Spec(catalog, op.Left).Type;
        var right = DefinitionFunctions.Spec(catalog, op.Right).Type;
        var registered = environment?.Hosts.Operators ?? [];
        var system = registered.Any(other => other.Left == left && other.Right == right && other.Symbol == op.Symbol)
            || (left == SqlType.Unknown ? op.Symbol == "-" && (right.IsNumeric() || right == SqlType.Interval)
                : HostOperatorResolve.BuiltinAccepts(op.Symbol, left, right));
        var existing = definitions.OfType<CatalogOperator>().FirstOrDefault(other => other.Key == op.Key);
        if (change.Operation == "drop")
        {
            if (existing is null)
            {
                if (system) throw new SqlException(SqlStates.DependentObjectsStillExist, "cannot drop preloaded operator");
                if (change.Optional) return;
                throw new SqlException(SqlStates.UndefinedFunction, "operator does not exist");
            }
            RemoveBinding(existing, definitions, pending, database, meter, token, cascade); return;
        }
        if (left == SqlType.Unknown ? op.Symbol != "-" && !Lexer.PrefixOperator(op.Symbol)
            : FunctionCatalog.HostPredicates.Contains(op.Symbol) || !FunctionCatalog.OverloadableOperators.Contains(op.Symbol) && !Lexer.GenericOperator(op.Symbol))
            throw Errors.Unsupported("operator cannot be overloaded");
        if (existing is not null || system) throw new SqlException(SqlStates.DuplicateFunction, "operator already exists");
        var function = DefinitionRegistry.Function(catalog, op.Function, DefinitionRegistry.OperandTypes(op), environment);
        if ((op.Negator.Length != 0 || op.Restrict != 0) && function.Result != SqlType.Boolean ||
            op.Commutator.Length != 0 && left == SqlType.Unknown || op.Negator == op.Symbol)
            throw new SqlException(SqlStates.InvalidFunctionDefinition, "invalid operator facts");
        if (registered.Any(other => other.Symbol == op.Commutator && other.Left == right && other.Right == left &&
                other.Commutator is { } partner && partner != op.Symbol))
            throw new SqlException(SqlStates.InvalidFunctionDefinition, "commutator already exists");
        for (var i = 0; i < definitions.Count; i++)
        {
            if (definitions[i] is not CatalogOperator other) continue;
            if (other.Symbol == op.Commutator && other.Left == op.Right && other.Right == op.Left)
            {
                if (other.Commutator.Length != 0 && other.Commutator != op.Symbol)
                    throw new SqlException(SqlStates.InvalidFunctionDefinition, "commutator already exists");
                definitions[i] = other with { Commutator = op.Symbol };
            }
            if (other.Symbol == op.Negator && other.Left == op.Left && other.Right == op.Right ||
                other.Negator == op.Symbol && other.Left == op.Left && other.Right == op.Right)
            {
                if (other.Negator.Length != 0 && other.Negator != op.Symbol || op.Negator.Length != 0 && op.Negator != other.Symbol)
                    throw new SqlException(SqlStates.InvalidFunctionDefinition, "negator already exists");
                definitions[i] = other with { Negator = op.Symbol };
                op = op with { Negator = other.Symbol };
            }
        }
        definitions.Add(op);
    }

    private static void DefineCast(CatalogCast syntax, DefinitionSyntax change, List<CatalogDefinition> definitions,
        PendingDatabase pending, Database database, Meter meter, CancellationToken token, bool cascade)
    {
        var catalog = pending.Catalog; var environment = meter.Temporal.Environment;
        var cast = new CatalogCast(OperandType(catalog, syntax.Source), OperandType(catalog, syntax.Target), syntax.Function, syntax.Context);
        var from = DefinitionFunctions.Spec(catalog, cast.Source).Type; var to = DefinitionFunctions.Spec(catalog, cast.Target).Type;
        var existing = definitions.OfType<CatalogCast>().FirstOrDefault(other => other.Key == cast.Key);
        var registered = environment?.Hosts.Cast(from, to);
        if (change.Operation == "drop")
        {
            if (existing is null)
            {
                if (registered is not null) throw new SqlException(SqlStates.DependentObjectsStillExist, "cannot drop preloaded cast");
                if (change.Optional) return;
                throw new SqlException(SqlStates.UndefinedObject, "cast does not exist");
            }
            RemoveBinding(existing, definitions, pending, database, meter, token, cascade); return;
        }
        if (!from.IsHost && !to.IsHost && !catalog.HasTypeName(cast.Source) && !catalog.HasTypeName(cast.Target))
            throw new SqlException(SqlStates.InsufficientPrivilege, "cast must own source or target");
        if (existing is not null || registered is not null) throw new SqlException(SqlStates.DuplicateObject, "cast already exists");
        if (definitions.OfType<CatalogFunction>().Any(item => item.Name == cast.Function && item.Returns != 0 && item.Parameters is [var p] && p.Type == cast.Source))
            throw new SqlException(SqlStates.InvalidObjectDefinition, "cast requires scalar function");
        var function = DefinitionRegistry.Function(catalog, cast.Function, change.FunctionTypes?.Select(type => OperandType(catalog, type)).ToArray(), environment);
        if (from == to || !function.Signature(cast.Function, [from]) || function.Result != to)
            throw new SqlException(SqlStates.InvalidObjectDefinition, "invalid cast function");
        definitions.Add(cast);
    }
}
