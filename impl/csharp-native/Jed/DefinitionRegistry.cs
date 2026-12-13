using System.Runtime.CompilerServices;

namespace Jed;

// The immutable environment is shared by databases. Build an overlay per
// catalog snapshot so rollback and reopen select their own operator and cast
// definitions without modifying any host type or registration.
internal static class DefinitionRegistry
{
    private static readonly ConditionalWeakTable<Catalog, HostRegistry> Registries = new();
    internal static HostRegistry Registry(Catalog? catalog, DatabaseEnvironment? environment)
    {
        var registered = environment?.Hosts ?? HostRegistry.Empty;
        if (catalog is null || !catalog.Definitions.Any(definition => definition is CatalogOperator or CatalogCast)) return registered;
        return Registries.GetValue(catalog, owner =>
        {
            var operators = registered.Operators.ToList(); var casts = registered.Casts.ToList();
            foreach (var item in owner.Definitions)
            {
                if (item is CatalogOperator op)
                {
                    var function = Function(owner, op.Function, OperandTypes(op), environment);
                    var left = op.Left.Length == 0 ? SqlType.Unknown : DefinitionFunctions.Spec(owner, op.Left).Type;
                    operators.Add(new(op.Symbol, function, left, DefinitionFunctions.Spec(owner, op.Right).Type, op.Commutator.Length == 0 ? null : op.Commutator,
                        op.Restrict switch { 1 => HostSelectivity.Match, 2 => HostSelectivity.Matching, _ => HostSelectivity.Opaque }));
                }
                if (item is CatalogCast cast)
                {
                    if (DefinitionFunctions.Spec(owner, cast.Source).Domain is not null ||
                        DefinitionFunctions.Spec(owner, cast.Target).Domain is not null) continue;
                    var function = Function(owner, cast.Function, [cast.Source], environment);
                    casts.Add(new(DefinitionFunctions.Spec(owner, cast.Source).Type, DefinitionFunctions.Spec(owner, cast.Target).Type, function, (HostCastContext)cast.Context));
                }
            }
            return new(registered.Types, casts, operators, overlay: true);
        });
    }
    internal static string[] OperandTypes(CatalogOperator op) => op.Left.Length == 0 ? [op.Right] : [op.Left, op.Right];
    internal static HostFunction Function(Catalog catalog, string name, string[]? arguments, DatabaseEnvironment? environment)
    {
        bool Signature(IEnumerable<string> types) => arguments is null || arguments.SequenceEqual(types);
        var functions = catalog.Definitions.OfType<CatalogFunction>()
            .Where(item => item.Name == name && item.Returns == 0 && Signature(item.Parameters.Select(parameter => parameter.Type)))
            .Select(item => DefinitionFunctions.Bind(catalog, item))
            .Concat((environment?.Functions ?? []).Where(item => item.Name == name && Signature(item.Arguments.Select(type => type.Name())))).ToArray();
        if (functions.Length > 1) throw new SqlException(SqlStates.AmbiguousFunction, "function name is ambiguous");
        return functions.SingleOrDefault() ?? throw new SqlException(SqlStates.UndefinedFunction, "function does not exist: " + name);
    }

    internal static string Restrict(byte selectivity) => selectivity switch { 1 => "match", 2 => "matching", _ => "opaque" };
    internal static string Render(CatalogOperator op) =>
        "CREATE OPERATOR " + op.Symbol + " (FUNCTION = " + TextFormat.Identifier(op.Function) +
        (op.Left.Length == 0 ? "" : ", LEFTARG = " + op.Left) + ", RIGHTARG = " + op.Right +
        (op.Commutator.Length == 0 ? "" : ", COMMUTATOR = " + op.Commutator) +
        (op.Negator.Length == 0 ? "" : ", NEGATOR = " + op.Negator) +
        (op.Restrict == 0 ? "" : ", RESTRICT = " + Restrict(op.Restrict)) + ")";
    internal static string Render(CatalogCast cast) =>
        "CREATE CAST (" + cast.Source + " AS " + cast.Target + ") WITH FUNCTION " + TextFormat.Identifier(cast.Function) +
        "(" + cast.Source + ")" + (cast.Context == 0 ? "" : cast.Context == 1 ? " AS ASSIGNMENT" : " AS IMPLICIT");
}
