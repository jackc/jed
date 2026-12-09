namespace Jed;

// generated-columns.md §5: a virtual generated column's binding source.
internal sealed record VirtualColumn(CatalogTable Table, int Ordinal);

internal static partial class Resolve
{
    private static readonly Catalog BuiltinTypes = new();

    // §5.1: a reference to a virtual column resolves to its generation expression over the
    // same relation instance, under the table's catalog column names, coerced to the column
    // type (§5.2) and guarded on a NULL-extendable relation (§5.3).
    internal static Resolved ExpandVirtual(BoundColumn[] columns, int slot, TemporalContext? context)
    {
        var column = columns[slot]; var info = column.Virtual!;
        var declaration = info.Table.Columns[info.Ordinal];
        var source = column.BaseSource;
        var scope = columns.Select(item => source is not null && ReferenceEquals(item.BaseSource, source)
            ? item with { Name = item.RowName ?? item.Name, Qualifier = info.Table.Name, Hidden = false, LateralForbidden = false, Virtual = null }
            : item with { Name = "\0", Qualifier = "\0", Hidden = true }).ToArray();
        Expression syntax;
        try { syntax = Parser.ParseExpression(declaration.Generated!); }
        catch (SqlException) { throw new SqlException(SqlStates.UnparsableStoredDefinition, "stored expression cannot be parsed"); }
        var resolved = Expr(Bind(BindTypes(syntax, context?.Environment is { } environment ? BuiltinTypes with { BoundEnvironment = environment } : BuiltinTypes, context), scope), declaration.Type.Type);
        if (resolved.Type != declaration.Type.Type || HasModifier(declaration.Type))
            resolved = new Resolved("assign_coerce", declaration.Type.Type, default, [resolved], Target: declaration.Type) { Collation = column.Collation };
        else if (column.Collation is not null) resolved = resolved with { Collation = column.Collation };
        if (!columns.Where(item => source is not null && ReferenceEquals(item.BaseSource, source)).Any(item => item.NullExtended) && !column.NullExtended) return resolved;
        if (NullPropagating(syntax)) return resolved;
        var sentinel = Array.FindIndex(columns, item => source is not null && ReferenceEquals(item.BaseSource, source) && item.NotNull && item.Virtual is null);
        if (sentinel < 0)
            throw new SqlException(SqlStates.FeatureNotSupported, $"cannot read virtual generated column \"{declaration.Name}\" of a relation an outer join may NULL-extend");
        var guard = columns[sentinel];
        var test = guard.Outer is { } outer ? new Resolved("outer", guard.Type, default, [], Outer: outer) : new Resolved("column", guard.Type, default, [], Slot: sentinel);
        CaptureOuter(test);
        return Expr(new Expression("case", "", [new("is_null", "", [new("bound", "", [], Binding: test)]), new("null", "", []), new("bound", "", [], Binding: resolved)]));
    }

    // §5.3 rule 1: a syntactic, conservative null-propagation test.
    private static bool NullPropagating(Expression syntax) => syntax.Op switch
    {
        "name" => true,
        "paren" or "cast" or "neg" or "pos" => syntax.Args.Length == 1 && NullPropagating(syntax.Args[0]),
        "+" or "-" or "*" or "/" or "%" or "=" or "<>" or "!=" or "<" or "<=" or ">" or ">=" => syntax.Args.Any(NullPropagating),
        _ => false
    };
}
