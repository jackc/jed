namespace Jed;

public enum SqlKind { Unknown, I16, I32, I64, Boolean, Text, Decimal, Bytea, Uuid, Timestamp, Timestamptz, Interval, F32, F64, Date, Json, Jsonb, Jsonpath, Array, Range, Composite, Bpchar, Time, Enum }

public sealed record SqlField(string Name, SqlType Type, bool NotNull = false, int? Precision = null, int? Scale = null, int? Length = null, byte IntervalFields = 0)
{
    // domain.md §2: a field declared with a domain records its use; its type is the erased base.
    internal DomainUse? Domain { get; init; }
    // host-types.md §2.5: a host-type field's type modifier.
    internal int? Typmod { get; init; }
    internal TypeSpec Spec => new(Type, Precision, Scale, Length, IntervalFields) { Typmod = Typmod };
}
// domain.md §2: a declaration site's domain use — Direct(d) for `d`, Element(d) for `d[]`.
internal sealed record DomainUse(string Name, bool Element);

/// <summary>A resolved SQL type; recursive types retain their element or catalog identity.</summary>
public sealed record SqlType
{
    public SqlKind Kind { get; }
    public SqlType? Element { get; }
    public string? Identity { get; }
    public IReadOnlyList<SqlField> Fields { get; }
    internal int CompositeDepth { get; }
    // enum.md §3: the label table of an enum type. Not part of type identity:
    // ADD VALUE rebinds the table without changing the type.
    internal EnumDefinition? EnumLabels { get; private init; }
    // host-types.md §2: a host-registered type. Its Kind is its layout class's carrier (varbytes
    // as bytea, int* as the integer of that width, bool as boolean, bytes(n) as uuid's fixed
    // bytes), so every byte rule follows the class; its Identity is its name.
    internal HostType? Host { get; private init; }
    internal static SqlType HostOf(HostType host) => new(host.Class.Carrier, identity: host.Name) { Host = host };
    // A WHERE / CHECK / ON / logical operand: boolean or unknown, never a bool-class host type.
    internal bool IsBooleanContext() => Kind is SqlKind.Boolean or SqlKind.Unknown && Host is null;
    internal bool IsHost => Host is not null;
    private SqlType(SqlKind kind, SqlType? element = null, string? identity = null, IEnumerable<SqlField>? fields = null)
    {
        Kind = kind; Element = element; Identity = identity; Fields = System.Array.AsReadOnly(fields?.ToArray() ?? []);
        CompositeDepth = kind == SqlKind.Array ? element!.CompositeDepth : kind == SqlKind.Composite ? 1 + Fields.Select(field => field.Type.CompositeDepth).DefaultIfEmpty().Max() : 0;
        if (CompositeDepth > 32) throw new SqlException(SqlStates.StatementTooComplex, "composite nesting exceeds 32");
    }

    public static readonly SqlType Unknown = new(SqlKind.Unknown);
    public static readonly SqlType I16 = new(SqlKind.I16);
    public static readonly SqlType I32 = new(SqlKind.I32);
    public static readonly SqlType I64 = new(SqlKind.I64);
    public static readonly SqlType Boolean = new(SqlKind.Boolean);
    public static readonly SqlType Text = new(SqlKind.Text);
    public static readonly SqlType Decimal = new(SqlKind.Decimal);
    public static readonly SqlType Bytea = new(SqlKind.Bytea);
    public static readonly SqlType Uuid = new(SqlKind.Uuid);
    public static readonly SqlType Timestamp = new(SqlKind.Timestamp);
    public static readonly SqlType Timestamptz = new(SqlKind.Timestamptz);
    public static readonly SqlType Interval = new(SqlKind.Interval);
    public static readonly SqlType F32 = new(SqlKind.F32);
    public static readonly SqlType F64 = new(SqlKind.F64);
    public static readonly SqlType Date = new(SqlKind.Date);
    public static readonly SqlType Json = new(SqlKind.Json);
    public static readonly SqlType Jsonb = new(SqlKind.Jsonb);
    public static readonly SqlType Jsonpath = new(SqlKind.Jsonpath);
    public static readonly SqlType Bpchar = new(SqlKind.Bpchar);
    public static readonly SqlType Time = new(SqlKind.Time);

    public static SqlType Array(SqlType element) => new(SqlKind.Array, element.Kind == SqlKind.Array ? element.Element : element);
    public static SqlType Range(SqlType element)
    {
        var fact = RangeCatalog.Facts.FirstOrDefault(f => f.Element == element) ?? throw Errors.Type("type has no range");
        return new(SqlKind.Range, element, fact.Name);
    }
    internal static SqlType Range(SqlType element, string identity) => new(SqlKind.Range, element, identity);
    public static SqlType Composite(string identity, IEnumerable<SqlField>? fields = null) => new(SqlKind.Composite, identity: identity, fields: fields);
    internal static SqlType Enum(EnumDefinition definition) => new(SqlKind.Enum, identity: definition.Name) { EnumLabels = definition };
    public static SqlType Record(IEnumerable<SqlField> fields) => new(SqlKind.Composite, identity: "record", fields: fields);
    public bool Equals(SqlType? other)
    {
        if (ReferenceEquals(this, other)) return true;
        if (other is null || Kind != other.Kind || Element != other.Element || Identity != other.Identity) return false;
        if (Kind != SqlKind.Composite || Identity != "record") return true;
        return Fields.Count == other.Fields.Count && Fields.Select(f => f.Type).SequenceEqual(other.Fields.Select(f => f.Type));
    }
    public override int GetHashCode()
    {
        unchecked
        {
            var hash = (uint)Kind + 2166136261u;
            if (Element is not null) hash = (hash ^ (uint)Element.GetHashCode()) * 16777619u;
            if (Identity is not null) foreach (var character in Identity) hash = (hash ^ character) * 16777619u;
            if (Kind == SqlKind.Composite && Identity == "record") foreach (var field in Fields) hash = (hash ^ (uint)field.Type.GetHashCode()) * 16777619u;
            return (int)hash;
        }
    }
    public override string ToString() => this.Name();
}

internal sealed record ScalarFact(SqlType Type, string Name, string Family, long Min, long Max, int Rank, string[] Aliases, char Category = 'U', bool Preferred = false);
internal sealed record RangeFact(string Name, SqlType Element, string[] Aliases, bool Discrete);
internal sealed record TypeSpec(SqlType Type, int? Precision = null, int? Scale = null, int? Length = null, byte IntervalFields = 0)
{
    // host-types.md §2.5: a host type's typmod (what typmod_in returned), on the type or its array element.
    internal int? Typmod { get; init; }
    internal HostGistOpclass? SelectedGist { get; init; }
    internal HostGistOpclass? Gist => SelectedGist ?? Type.Host?.GistOpclass;
    internal DomainUse? Domain { get; init; }
    // A cast target's compiled domain check plan (domain.md §3), bound with the catalog.
    internal DomainPlan? Plan { get; init; }
}

public static class SqlTypes
{
    public static string Name(this SqlType type) => type.Kind switch
    {
        SqlKind.Unknown => "unknown",
        SqlKind.Array => type.Element!.Name() + "[]",
        SqlKind.Range or SqlKind.Composite or SqlKind.Enum => type.Identity!,
        _ when type.Host is not null => type.Identity!,
        _ => Fact(type).Name
    };
    // Derive the hot lookup from the canonical catalog once. Value construction
    // and comparisons must not scan and allocate a capturing predicate per cell.
    private static readonly ScalarFact?[] ScalarFacts = BuildScalarFacts();
    private static ScalarFact?[] BuildScalarFacts()
    {
        var facts = new ScalarFact?[Enum.GetValues<SqlKind>().Length];
        foreach (var fact in ScalarCatalog.Facts) facts[(int)fact.Type.Kind] = fact;
        return facts;
    }
    internal static ScalarFact Fact(SqlType type) => type.Host is { } host ? HostFact(type, host)
        : ScalarFacts[(int)type.Kind] ?? throw new InvalidOperationException("type has no scalar fact");
    private static readonly System.Runtime.CompilerServices.ConditionalWeakTable<HostType, ScalarFact> HostFacts = new();
    // A host type is a family of its own (its name: no built-in family shares a host type's name).
    private static ScalarFact HostFact(SqlType type, HostType host) => HostFacts.GetValue(host, h =>
        new(type, h.Name, h.Name, h.Class.Range.Min, h.Class.Range.Max, 0, [], h.Category, h.IsPreferred));

    internal static bool IsInteger(this SqlType type) => type.Kind is SqlKind.I16 or SqlKind.I32 or SqlKind.I64 && type.Host is null;
    internal static bool IsFloat(this SqlType type) => type.Kind is SqlKind.F32 or SqlKind.F64 && !type.IsHost;
    internal static bool IsNumeric(this SqlType type) => type.IsInteger() || type.IsFloat() || type == SqlType.Decimal;
    internal static SqlType Parse(string name, Func<string, SqlType?>? namedType = null, Func<string, TypeSpec?>? domain = null) => ParseSpec(name, namedType, domain).Type;
    internal static TypeSpec ParseSpec(string name, Func<string, SqlType?>? namedType = null, Func<string, TypeSpec?>? domain = null, Func<string, HostType?>? host = null)
    {
        if (name.StartsWith("interval", StringComparison.Ordinal) && name.EndsWith("[]", StringComparison.Ordinal))
        {
            var element = ParseSpec(name[..^2]);
            return new(SqlType.Array(element.Type), element.Precision, IntervalFields: element.IntervalFields);
        }
        if (name == "interval" || name.StartsWith("interval ", StringComparison.Ordinal) || name.StartsWith("interval(", StringComparison.Ordinal))
        {
            var tail = name[8..].Trim();
            var precisionAt = tail.IndexOf('('); int? precision = null;
            if (precisionAt >= 0)
            {
                if (!tail.EndsWith(')') || !int.TryParse(tail.AsSpan(precisionAt + 1, tail.Length - precisionAt - 2), System.Globalization.NumberStyles.AllowLeadingSign, System.Globalization.CultureInfo.InvariantCulture, out var parsed)) throw Errors.Syntax("invalid interval precision");
                if (parsed < 0) throw new SqlException(SqlStates.InvalidParameterValue, "negative interval precision");
                precision = Math.Min(parsed, 6); tail = tail[..precisionAt].Trim();
            }
            byte fields = 0;
            if (tail.Length != 0)
            {
                var qualifier = DatetimeUnits.Qualifiers.FirstOrDefault(q => q.Name == tail);
                if (qualifier.Code == 0 || precision is not null && qualifier.Least != "second") throw Errors.Syntax("invalid interval qualifier");
                fields = qualifier.Code;
            }
            return new(SqlType.Interval, Precision: precision, IntervalFields: fields);
        }
        if (name.EndsWith("[]", StringComparison.Ordinal))
        {
            var elementName = name[..^2];
            var elementOpen = elementName.IndexOf('(');
            if (domain?.Invoke(elementOpen < 0 ? elementName : elementName[..elementOpen]) is { } elementDomain)
            {
                if (elementOpen >= 0) throw Errors.Syntax($"type modifier is not allowed for type \"{elementName[..elementOpen]}\"");
                if (elementDomain.Type.Kind == SqlKind.Array) throw Errors.Unsupported("array of a domain over an array");
                return elementDomain with { Type = SqlType.Array(elementDomain.Type), Domain = new(elementName, true), Plan = null };
            }
            // array.md §13: an element typmod rides the array's spec.
            var element = ParseSpec(elementName, namedType, domain, host);
            if (element.Domain is not null || element.Type.Kind is SqlKind.Array) return new(SqlType.Array(element.Type));
            if (element.Type.IsHost) return new(SqlType.Array(element.Type)) { Typmod = element.Typmod };
            if (elementOpen >= 0 && element.Type.Kind is SqlKind.Composite or SqlKind.Enum or SqlKind.Range) throw Errors.Unsupported("type modifier on this array element");
            return new(SqlType.Array(element.Type), element.Precision, element.Scale, element.Length, element.IntervalFields);
        }
        var open = name.IndexOf('(');
        var baseName = open < 0 ? name : name[..open];
        var range = RangeCatalog.Facts.FirstOrDefault(f => f.Name == baseName || f.Aliases.Contains(baseName, StringComparer.Ordinal));
        if (range is not null)
        {
            if (open >= 0) throw Errors.Syntax("range type does not take a modifier");
            return new(SqlType.Range(range.Element));
        }
        if (baseName == "record" && open >= 0) throw Errors.Syntax("record does not take a modifier");
        var fact = ScalarCatalog.Facts.FirstOrDefault(f => f.Aliases.Contains(baseName, StringComparer.Ordinal));
        if (fact is null && host?.Invoke(baseName) is { } hostType)
        {
            if (open < 0) return new(hostType.Type);
            if (!hostType.HasTypmod) throw new SqlException(SqlStates.FeatureNotSupported, $"a type modifier is not supported for type {baseName}");
            var parts = name[(open + 1)..^1].Split(',');
            if (parts.Length > 2) throw Errors.Syntax("syntax error at or near \",\"");
            var mods = new long[parts.Length];
            for (var i = 0; i < parts.Length; i++)
            {
                var part = parts[i].Trim();
                if (long.TryParse(part, System.Globalization.NumberStyles.AllowLeadingSign, System.Globalization.CultureInfo.InvariantCulture, out mods[i]))
                    parts[i] = mods[i].ToString(System.Globalization.CultureInfo.InvariantCulture);
                else if (part.Length > 0 && (char.IsAsciiDigit(part[0]) || part[0] is '-' or '+'))
                    throw Errors.Overflow();
                else if (hostType.TextTypmodIn is null) throw Errors.Syntax("syntax error in type modifier");
                else if (part.StartsWith('"')) parts[i] = part.EndsWith('"') && part.Length >= 2 ?
                    part[1..^1].Replace("\"\"", "\"") : throw new SqlException(SqlStates.InvalidParameterValue, "invalid text modifier");
            }
            if (hostType.TextTypmodIn is { } read)
            {
                var typmod = read(parts);
                if (typmod < 0) throw new SqlException(SqlStates.InvalidParameterValue, "negative typmod");
                return new(hostType.Type) { Typmod = typmod };
            }
            return new(hostType.Type) { Typmod = HostTypmods.In(hostType, mods) };
        }
        if (fact is null)
        {
            if (domain?.Invoke(baseName) is { } domainBase)
            {
                if (open >= 0) throw Errors.Syntax($"type modifier is not allowed for type \"{baseName}\"");
                return domainBase with { Domain = new(baseName, false), Plan = null };
            }
            var composite = namedType?.Invoke(baseName);
            if (composite is null) throw new SqlException(SqlStates.UndefinedObject, $"type does not exist: {baseName}");
            if (open >= 0) throw composite.Kind == SqlKind.Enum ? Errors.Unsupported("type modifier on an enum") : Errors.Syntax("composite type does not take a modifier");
            return new(composite);
        }
        if (open < 0) return new(fact.Type);
        var args = name[(open + 1)..^1].Split(',');
        var values = new int[args.Length];
        for (var i = 0; i < args.Length; i++)
            if (args[i].Length > 0 && !char.IsAsciiDigit(args[i][0]) && args[i][0] is not ('+' or '-')) throw Errors.Syntax("expected type modifier integer");
            else if (args[i].TrimStart().StartsWith('+')) throw Errors.Syntax("syntax error at or near \"+\"");
            else if (!int.TryParse(args[i], System.Globalization.NumberStyles.AllowLeadingSign, System.Globalization.CultureInfo.InvariantCulture, out values[i]))
                throw new SqlException(SqlStates.InvalidParameterValue, "invalid type modifier");
        if (fact.Type == SqlType.Decimal && values.Length is 1 or 2)
        {
            var precision = values[0]; var scale = values.Length == 2 ? values[1] : 0;
            if (precision is < 1 or > 1000 || scale is < -1000 or > 1000)
                throw new SqlException(SqlStates.InvalidParameterValue, "invalid decimal precision or scale");
            return new(fact.Type, precision, scale);
        }
        if (fact.Type == SqlType.Bpchar)
        {
            if (values.Length != 1) throw Errors.Syntax("bpchar takes one length modifier");
            if (values[0] < 1) throw new SqlException(SqlStates.InvalidParameterValue, "length for type char must be at least 1");
            if (values[0] > 10485760) throw new SqlException(SqlStates.InvalidParameterValue, "length for type char cannot exceed 10485760");
            return new(fact.Type, Length: values[0]);
        }
        if (fact.Type == SqlType.Text && values.Length == 1 && baseName != "text")
        {
            if (values[0] is < 1 or > 10485760) throw new SqlException(SqlStates.InvalidParameterValue, "invalid varchar length");
            return new(fact.Type, Length: values[0]);
        }
        if (fact.Type.Kind is SqlKind.Timestamp or SqlKind.Timestamptz or SqlKind.Time)
        {
            if (values.Length != 1 || values[0] < 0) throw Errors.Syntax("timestamp requires one unsigned precision");
            return new(fact.Type, Precision: Math.Min(values[0], 6));
        }
        throw Errors.Unsupported("modifier for this type");
    }

    internal static bool Fits(long value, SqlType type) { var fact = Fact(type); return value >= fact.Min && value <= fact.Max; }
    internal static long Check(long value, SqlType type)
    {
        var fact = Fact(type);
        if (value < fact.Min || value > fact.Max) throw Errors.Overflow();
        return value;
    }
}
