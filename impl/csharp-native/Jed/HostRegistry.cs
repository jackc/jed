namespace Jed;

/// <summary>
/// The host types, casts, operators and GiST opclasses an environment registers
/// (host-types.md §2, §5.2, §6, §7). Immutable once built.
/// </summary>
internal sealed class HostRegistry
{
    internal static readonly HostRegistry Empty = new([], [], []);
    internal IReadOnlyList<HostType> Types { get; }
    internal IReadOnlyList<HostCast> Casts { get; }
    internal IReadOnlyList<HostOperator> Operators { get; }
    private readonly Dictionary<string, HostType> byName;
    internal HostRegistry(IEnumerable<HostType> types, IEnumerable<HostCast> casts, IEnumerable<HostOperator> operators)
    {
        Types = types.ToArray(); Casts = casts.ToArray(); Operators = operators.ToArray();
        byName = Types.ToDictionary(type => type.Name, StringComparer.Ordinal);
        foreach (var type in Types) type.Registry = this;
    }
    /// <summary>The registry reaching a pair through either side's host type.</summary>
    // The registry of the statement running on this flow (casts between two built-in types, §5.2).
    internal static readonly AsyncLocal<HostRegistry?> Current = new();
    internal static HostRegistry For(SqlType source, SqlType target) => source.Host?.Registry ?? target.Host?.Registry ?? Current.Value ?? Empty;
    internal static HostCast? Find(SqlType source, SqlType target, HostCastContext context) => For(source, target).Cast(source, target, context);
    internal bool IsEmpty => Types.Count == 0 && Casts.Count == 0 && Operators.Count == 0;
    internal HostType? Find(string name) => byName.GetValueOrDefault(name);
    // A loop, not a capturing LINQ predicate: this runs on every scalar cast (no allocation).
    internal HostCast? Cast(SqlType source, SqlType target)
    {
        for (var i = 0; i < Casts.Count; i++) if (Casts[i].Source == source && Casts[i].Target == target) return Casts[i];
        return null;
    }
    /// <summary>A registered cast usable in <paramref name="context"/> (explicit admits all three).</summary>
    internal HostCast? Cast(SqlType source, SqlType target, HostCastContext context)
        => Cast(source, target) is { } cast && cast.Context >= context ? cast : null;
    internal bool ImplicitReaches(SqlType from, SqlType to) => Cast(from, to, HostCastContext.Implicit) is not null;
}

internal static class HostRegistration
{
    internal static void ValidateType(HostType type, IReadOnlyCollection<HostType> registered)
    {
        if (type.Name.Length is 0 or > 63 || !HostType.ValidName.IsMatch(type.Name))
            throw new SqlException(SqlStates.InvalidName, $"invalid host type name \"{type.Name}\"");
        if (type.Name == "record" || ScalarCatalog.KnownNames.Contains(type.Name, StringComparer.Ordinal)
            || RangeCatalog.Facts.Any(range => range.Name == type.Name || range.Aliases.Contains(type.Name, StringComparer.Ordinal)))
            throw new SqlException(SqlStates.DuplicateObject, $"type \"{type.Name}\" already exists");
        if (registered.Any(existing => existing.Name == type.Name))
            throw new SqlException(SqlStates.DuplicateObject, $"type \"{type.Name}\" already exists");
        if (type.ComponentId.Length == 0)
            throw new SqlException(SqlStates.InvalidParameterValue, $"host type {type.Name}: component id is empty");
        if (type.Class.Kind == HostClassKind.Bytes && type.Class.Width is < 1 or > 255)
            throw new SqlException(SqlStates.InvalidParameterValue, $"host type {type.Name}: bytes width must be between 1 and 255");
        if (type.Class.Kind == HostClassKind.Bool && type.HasTypmod)
            throw new SqlException(SqlStates.InvalidParameterValue, $"host type {type.Name}: a bool class takes no type modifier");
        if (type.CategoryInvalid)
            throw new SqlException(SqlStates.InvalidParameterValue, $"host type {type.Name}: category must be one printable ASCII character");
        if ((type.CustomKey is not null || type.IsNotComparable) && type.Class.Kind != HostClassKind.Varbytes || type.CustomKey is not null && type.IsNotComparable)
            throw new SqlException(SqlStates.InvalidParameterValue, $"host type {type.Name}: a custom key or not comparable needs the varbytes class, and not both");
        if (type.TypmodFormMismatch)
            throw new SqlException(SqlStates.InvalidParameterValue, $"host type {type.Name}: the typmod apply form does not match its class");
        if (type.HasTypmod && (type.TypmodOut is null || type.TypmodApply is null && type.IntTypmodApply is null))
            throw new SqlException(SqlStates.InvalidParameterValue, $"host type {type.Name}: a typmod needs in, out and apply");
        if (type.ClassRule is not null)
        {
            if (!type.HasTypmod) throw new SqlException(SqlStates.InvalidParameterValue, $"host type {type.Name}: a class rule needs a type modifier");
            if (type.CustomKey is not null || type.IsNotComparable)
                throw new SqlException(SqlStates.InvalidParameterValue, $"host type {type.Name}: a class rule needs the class's own equality, order and key");
        }
    }

    internal static SqlType ResolveTypeName(string name, IReadOnlyCollection<HostType> registered)
    {
        name = TextEncoding.FoldName(name);
        if (registered.FirstOrDefault(type => type.Name == name) is { } host) return host.Type;
        var fact = ScalarCatalog.Facts.FirstOrDefault(f => f.Aliases.Contains(name, StringComparer.Ordinal));
        return fact?.Type ?? throw new SqlException(SqlStates.UndefinedObject, $"type \"{name}\" does not exist");
    }

    internal static HostCast Cast(SqlType source, SqlType target, string functionName, HostCastContext context,
        IReadOnlyList<HostFunction> functions, IReadOnlyCollection<HostCast> casts)
    {
        if (source == target) throw new SqlException(SqlStates.InvalidObjectDefinition, $"source and target types of a cast are the same: {source.Name()}");
        var function = functions.FirstOrDefault(f => f.Name == functionName && f.Arguments.Count == 1 && f.Arguments[0] == source && f.Result == target)
            ?? throw new SqlException(SqlStates.UndefinedFunction, $"function {functionName}({source.Name()}) returning {target.Name()} does not exist");
        var builtinPair = !source.IsHost && !target.IsHost;
        if (casts.Any(cast => cast.Source == source && cast.Target == target)
            || builtinPair && (CastCatalog.Pairs.Any(pair => pair.Item1 == source && pair.Item2 == target) || BuiltinCastExists(source, target)))
            throw new SqlException(SqlStates.DuplicateObject, $"cast from type {source.Name()} to type {target.Name()} already exists");
        if (builtinPair && context == HostCastContext.Implicit)
            throw Errors.Unsupported("an implicit cast between two built-in types is not supported");
        return new(source, target, function, context);
    }

    // A pair jed already casts (casts.toml rows are CastCatalog.Pairs; the I/O casts to and from
    // text are rows there too).
    private static bool BuiltinCastExists(SqlType source, SqlType target) => false;

    internal static HostOperator Operator(string symbol, string functionName, SqlType left, SqlType right,
        IReadOnlyList<HostFunction> functions, IReadOnlyCollection<HostOperator> operators, Func<string, SqlType, SqlType, bool> builtinAccepts)
    {
        if (!Lexes(symbol)) throw Errors.Syntax($"syntax error at or near \"{symbol}\"");
        if (!FunctionCatalog.OverloadableOperators.Contains(symbol, StringComparer.Ordinal))
            throw Errors.Unsupported($"operator {symbol} cannot be overloaded");
        var function = functions.FirstOrDefault(f => f.Name == functionName && f.Arguments.Count == 2 && f.Arguments[0] == left && f.Arguments[1] == right)
            ?? throw new SqlException(SqlStates.UndefinedFunction, $"function {functionName}({left.Name()}, {right.Name()}) does not exist");
        if (operators.Any(op => op.Symbol == symbol && op.Left == left && op.Right == right))
            throw new SqlException("42723", $"operator {symbol}({left.Name()}, {right.Name()}) already exists");
        if (builtinAccepts(symbol, left, right))
            throw new SqlException("42723", $"operator {symbol}({left.Name()}, {right.Name()}) already exists");
        return new(symbol, function, left, right);
    }

    private static readonly string[] LexedOperators =
    [
        "+", "-", "*", "/", "%", "^", "||", "@>", "<@", "&&", "<<", ">>", "&<", "&>", "-|-", "<<=", ">>=",
        "->", "->>", "#>", "#>>", "?", "?|", "?&", "#-", "@?", "@@", "=", "<>", "!=", "<", ">", "<=", ">=",
        "~", "~*", "!~", "!~*", "~~", "!~~", "~~*", "!~~*",
    ];
    private static bool Lexes(string symbol) => LexedOperators.Contains(symbol, StringComparer.Ordinal);
}
