using System.Collections.Concurrent;
using System.Text.RegularExpressions;

namespace Jed;

/// <summary>A layout class a host type may claim (host-types.md §2.1; layout_classes.toml codes).</summary>
public enum HostClassKind : byte { Varbytes = 0, Bool = 1, Int16 = 2, Int32 = 3, Int64 = 4, Float32 = 5, Float64 = 6, Bytes = 7, Interval = 8, Decimal = 9, Jsonb = 10 }

/// <summary>A layout class with its width (bytes(n) only).</summary>
public readonly record struct HostClass(HostClassKind Kind, int Width = 0)
{
    public static HostClass Varbytes => new(HostClassKind.Varbytes);
    public static HostClass Bool => new(HostClassKind.Bool);
    public static HostClass Int16 => new(HostClassKind.Int16);
    public static HostClass Int32 => new(HostClassKind.Int32);
    public static HostClass Int64 => new(HostClassKind.Int64);
    public static HostClass Float32 => new(HostClassKind.Float32);
    public static HostClass Float64 => new(HostClassKind.Float64);
    public static HostClass Decimal => new(HostClassKind.Decimal);
    public static HostClass Jsonb => new(HostClassKind.Jsonb);
    public static HostClass Interval => new(HostClassKind.Interval);
    public static HostClass Bytes(int width) => new(HostClassKind.Bytes, width);
    internal bool IsInteger => Kind is HostClassKind.Int16 or HostClassKind.Int32 or HostClassKind.Int64;
    internal bool IsBytes => Kind is HostClassKind.Varbytes or HostClassKind.Bytes;
    /// <summary>The class has a constant key width (the scalar = GiST opclass, fixed keys).</summary>
    internal bool FixedKey => Kind is not (HostClassKind.Varbytes or HostClassKind.Decimal or HostClassKind.Jsonb);
    internal SqlKind Carrier => Kind switch
    {
        HostClassKind.Varbytes => SqlKind.Bytea,
        HostClassKind.Bool => SqlKind.Boolean,
        HostClassKind.Int16 => SqlKind.I16,
        HostClassKind.Int32 => SqlKind.I32,
        HostClassKind.Int64 => SqlKind.I64,
        HostClassKind.Float32 => SqlKind.F32,
        HostClassKind.Float64 => SqlKind.F64,
        HostClassKind.Decimal => SqlKind.Decimal,
        HostClassKind.Interval => SqlKind.Interval,
        HostClassKind.Jsonb => SqlKind.Jsonb,
        _ => SqlKind.Uuid
    };
    internal (long Min, long Max) Range => Kind switch
    {
        HostClassKind.Int16 => (short.MinValue, short.MaxValue),
        HostClassKind.Int32 => (int.MinValue, int.MaxValue),
        _ => (long.MinValue, long.MaxValue)
    };
    public override string ToString() => Kind switch
    {
        HostClassKind.Varbytes => "varbytes",
        HostClassKind.Bool => "bool",
        HostClassKind.Int16 => "int16",
        HostClassKind.Int32 => "int32",
        HostClassKind.Int64 => "int64",
        HostClassKind.Bytes => $"bytes({Width})",
        _ => Kind.ToString().ToLowerInvariant()
    };
}

public sealed record EngineCodec(string Name, SqlType Type, HostClass Class, string Modifier, bool SessionInput);

public enum HostCastContext { Explicit, Assignment, Implicit }

public delegate byte[] HostBytesInput(string text);
public delegate string HostBytesOutput(byte[] body);
public delegate long HostIntInput(string text);
public delegate string HostIntOutput(long value);
public delegate bool HostBoolInput(string text);
public delegate string HostBoolOutput(bool value);
public delegate int HostTypmodIn(IReadOnlyList<long> modifiers);
public delegate string HostTypmodOut(int typmod);
public delegate byte[] HostTypmodApply(byte[] body, int typmod, bool explicitContext);
public delegate long HostIntTypmodApply(long value, int typmod, bool explicitContext);
public delegate HostClass HostClassRule(int typmod);
public delegate byte[] HostTypeKey(byte[] body);

/// <summary>
/// A host-registered scalar type (host-types.md §2): a name, an identity, a layout class and its
/// text input and output. Register it on a <see cref="DatabaseEnvironmentBuilder"/>.
/// </summary>
public sealed class HostType
{
    public string Name { get; }
    public string ComponentId { get; }
    public uint Version { get; private set; }
    public HostClass Class { get; }
    internal EngineCodec? Codec { get; private init; }
    internal Func<string, double>? FloatInput { get; private init; }
    internal Func<double, string>? FloatOutput { get; private init; }
    internal Func<long, bool>? StoredRange { get; private set; }
    internal bool NumericStorage => Codec?.Modifier == "decimal" || (RecordedFlags & 0x80) != 0;
    public static IReadOnlyList<EngineCodec> EngineCodecs => Array.AsReadOnly(CodecCatalog.Host);
    internal HostBytesInput? BytesInput { get; private init; }
    internal HostBytesOutput? BytesOutput { get; private init; }
    internal HostIntInput? IntInput { get; private init; }
    internal HostIntOutput? IntOutput { get; private init; }
    internal HostBoolInput? BoolInput { get; private init; }
    internal HostBoolOutput? BoolOutput { get; private init; }
    /// <summary>The registry of the environment that registered this type (its casts).</summary>
    internal HostRegistry? Registry { get; set; }
    // host-types.md §7: the type's default GiST operator class, set at registration.
    internal HostGinOpclass? GinOpclass { get; set; }
    internal HostGistOpclass? GistOpclass { get; set; }
    internal Dictionary<string, HostGistOpclass> NamedGist { get; } = new(StringComparer.Ordinal);
    internal HostGistOpclass? SelectGist(string? name) => name is null || GistOpclass?.Name == name ? GistOpclass : NamedGist.GetValueOrDefault(name);
    internal char Category { get; private set; } = 'U';
    internal bool IsPreferred { get; private set; }
    internal HostTypeKey? CustomKey { get; private set; }
    internal bool IsNotComparable { get; private set; }
    internal Func<IReadOnlyList<string>, int>? TextTypmodIn { get; private set; }
    internal Func<string, int, long>? IntTypmodInput { get; private set; }
    internal Func<HostInputContext, string, long>? SessionIntInput { get; private set; }
    internal HostTypmodIn? TypmodIn { get; private set; }
    internal HostTypmodOut? TypmodOut { get; private set; }
    internal HostTypmodApply? TypmodApply { get; private set; }
    internal HostIntTypmodApply? IntTypmodApply { get; private set; }
    internal HostClassRule? ClassRule { get; private set; }
    internal bool TypmodFormMismatch { get; private set; }
    internal bool CategoryInvalid { get; private set; }
    /// <summary>The opclass registered on this type in some environment (set at registration).</summary>
    internal HostGistOpclass? Gist { get; set; }
    /// <summary>A name-only placeholder, built by the by-name value constructors.</summary>
    internal bool NameOnly { get; private init; }
    private SqlType? type;

    private HostType(string name, string componentId, HostClass hostClass)
    { Name = name ?? throw new ArgumentNullException(nameof(name)); ComponentId = componentId ?? throw new ArgumentNullException(nameof(componentId)); Class = hostClass; }

    public static HostType Varbytes(string name, string componentId, HostBytesInput input, HostBytesOutput output)
        => new(name, componentId, HostClass.Varbytes) { BytesInput = input ?? throw new ArgumentNullException(nameof(input)), BytesOutput = output ?? throw new ArgumentNullException(nameof(output)) };
    public static HostType Bytes(string name, string componentId, int width, HostBytesInput input, HostBytesOutput output)
        => new(name, componentId, HostClass.Bytes(width)) { BytesInput = input ?? throw new ArgumentNullException(nameof(input)), BytesOutput = output ?? throw new ArgumentNullException(nameof(output)) };
    public static HostType Integer(string name, string componentId, HostClass integerClass, HostIntInput input, HostIntOutput output)
    {
        if (!integerClass.IsInteger) throw new SqlException(SqlStates.InvalidParameterValue, $"host type {name}: an integer type needs an integer class");
        return new(name, componentId, integerClass) { IntInput = input ?? throw new ArgumentNullException(nameof(input)), IntOutput = output ?? throw new ArgumentNullException(nameof(output)) };
    }
    public static HostType Boolean(string name, string componentId, HostBoolInput input, HostBoolOutput output)
        => new(name, componentId, HostClass.Bool) { BoolInput = input ?? throw new ArgumentNullException(nameof(input)), BoolOutput = output ?? throw new ArgumentNullException(nameof(output)) };

    public static HostType FromCodec(string name, string componentId, string codec)
    {
        var descriptor = CodecCatalog.Host.FirstOrDefault(item => item.Name == codec)
            ?? throw new SqlException(SqlStates.InvalidParameterValue, $"unknown host codec {codec}");
        var type = new HostType(name, componentId, descriptor.Class) { Codec = descriptor };
        if (descriptor.Type == SqlType.Time) type.WithStoredRange(x => x is >= 0 and <= TimeOfDay.Day);
        return type;
    }

    public static HostType Floating(string name, string componentId, HostClass hostClass, Func<string, double> input, Func<double, string> output)
    {
        if (hostClass.Kind is not (HostClassKind.Float32 or HostClassKind.Float64))
            throw new SqlException(SqlStates.InvalidParameterValue, $"host type {name} needs a floating-point class");
        return new(name, componentId, hostClass) { FloatInput = input, FloatOutput = output };
    }

    public HostType WithStoredRange(Func<long, bool> contains)
    {
        if (!Class.IsInteger) throw new SqlException(SqlStates.InvalidParameterValue, "a stored range requires an integer class");
        StoredRange = contains ?? throw new ArgumentNullException(nameof(contains));
        return this;
    }
    public HostType WithVersion(uint version) { Version = version; return this; }
    public HostType WithCategory(char category) { Category = category; CategoryInvalid = category is < (char)0x20 or > (char)0x7E; return this; }
    public HostType Preferred() { IsPreferred = true; return this; }
    public HostType WithKey(HostTypeKey key) { CustomKey = key ?? throw new ArgumentNullException(nameof(key)); return this; }
    public HostType NotComparable() { IsNotComparable = true; return this; }
    public HostType WithTypmod(HostTypmodIn typmodIn, HostTypmodOut typmodOut, HostTypmodApply apply)
    {
        TypmodIn = typmodIn; TypmodOut = typmodOut; TypmodApply = apply;
        if (!Class.IsBytes) TypmodFormMismatch = true;
        return this;
    }
    public HostType WithTextTypmod(Func<IReadOnlyList<string>, int> read, HostTypmodOut render, HostTypmodApply apply)
    {
        TextTypmodIn = read;
        return WithTypmod(args => read(args.Select(n => n.ToString(System.Globalization.CultureInfo.InvariantCulture)).ToArray()), render, apply);
    }
    public HostType WithIntTypmodInput(Func<string, int, long> read)
    {
        if (!Class.IsInteger || IntTypmodApply is null) throw new SqlException(SqlStates.InvalidParameterValue, "integer modifier input needs integer typmods");
        IntTypmodInput = read; return this;
    }
    public HostType WithSessionIntInput(Func<HostInputContext, string, long> read)
    {
        if (!Class.IsInteger || Codec is not null) throw new SqlException(SqlStates.InvalidParameterValue, "session input needs integer callbacks");
        SessionIntInput = read; return this;
    }
    public HostType WithIntTypmod(HostTypmodIn typmodIn, HostTypmodOut typmodOut, HostIntTypmodApply apply)
    {
        TypmodIn = typmodIn; TypmodOut = typmodOut; IntTypmodApply = apply;
        if (!Class.IsInteger) TypmodFormMismatch = true;
        return this;
    }
    public HostType WithClassRule(HostClassRule rule) { ClassRule = rule ?? throw new ArgumentNullException(nameof(rule)); return this; }

    internal bool HasCodecModifier => Codec is { Modifier: not "none" };
    internal bool HasTypmod => HasCodecModifier || TypmodIn is not null;

    // host-types.md §9: a type directory entry this handle cannot use. The placeholder keeps the
    // file's recorded identity (written back unchanged) and names the reason in its XX002.
    internal string? Unavailable { get; private init; }
    internal byte RecordedFlags { get; private init; }
    internal IReadOnlyDictionary<int, HostClass> RecordedPairs { get; private init; } = new Dictionary<int, HostClass>();
    internal bool MissingKey => Unavailable is not null && (RecordedFlags & 0x1F) == 0x07;
    internal static HostType Placeholder(string name, string componentId, uint version, HostClass hostClass, byte flags, IReadOnlyDictionary<int, HostClass> pairs, string reason)
        => new(name, componentId, hostClass)
        {
            Version = version, Unavailable = reason, RecordedFlags = flags, RecordedPairs = pairs, IsNotComparable = (flags & 0x1F) == 0x18,
            GistOpclass = (flags & 0x40) != 0 ? HostGistOpclass.Missing : null,
        };
    // The first unavailable host type `type` is or contains (an array element, a composite field).
    internal static HostType? UnavailableIn(SqlType? type, int depth = 0)
    {
        if (type is null || depth > 64) return null;
        if (type.Host is { Unavailable: not null } host) return host;
        if (UnavailableIn(type.Element, depth + 1) is { } element) return element;
        if (type.Kind == SqlKind.Composite) foreach (var field in type.Fields) if (UnavailableIn(field.Type, depth + 1) is { } inField) return inField;
        return null;
    }
    // host-types.md §9: the XX002 of a write, an index or an ALTER on a table with such a column.
    internal static void RequireAvailable(CatalogTable table)
    {
        foreach (var column in table.Columns) if (UnavailableIn(column.Type.Type) is { } host) throw host.UnavailableError();
    }
    internal SqlException UnavailableError() => new(SqlStates.CollationVersionMismatch, $"type \"{Name}\" is not available: {Unavailable}");
    // The layout a directory entry records, as the §9 reasons name it.
    internal static string LayoutName(byte classCode, int width, bool gist, int kind)
    {
        var name = classCode switch { 0 => "varbytes", 1 => "bool", 2 => "int16", 3 => "int32", 4 => "int64", 5 => "float32", 6 => "float64", 7 => $"bytes({width})", 8 => "interval", 9 => "decimal", _ => "jsonb" };
        if (kind == 0x07) name += " with a custom key"; else if (kind == 0x18) name += ", not comparable";
        return gist ? name + " with a GiST operator class" : name;
    }
    internal bool Comparable => !IsNotComparable;

    /// <summary>The SQL type of this host type's values.</summary>
    public SqlType Type => type ??= SqlType.HostOf(this);

    /// <summary>A value of a varbytes or bytes(n) type, from its body.</summary>
    public SqlValue Value(byte[] body) => HostValues.FromBody(this, body ?? throw new ArgumentNullException(nameof(body)));
    /// <summary>A value of an integer-class type.</summary>
    public SqlValue IntValue(long value) => HostValues.FromInteger(this, value);
    public SqlValue FloatValue(double value) => Class.Kind is HostClassKind.Float32 or HostClassKind.Float64
        ? SqlValue.Float(value, HostCarrier.Type(Class)).Retag(Type) : SqlValue.HostMisbuilt(Type, new("float"));
    /// <summary>A value of a bool-class type.</summary>
    public SqlValue BoolValue(bool value) => HostValues.FromBoolean(this, value);

    // A process-wide table of registered types for the by-name constructors (host-types.md §3).
    private static readonly ConcurrentDictionary<string, HostType> NameOnlyTypes = new(StringComparer.Ordinal);
    internal static HostType NameOnlyType(string name) => NameOnlyTypes.GetOrAdd(name, static n => new(n, "", HostClass.Varbytes) { NameOnly = true });

    internal static readonly Regex ValidName = new("^[a-z_][a-z0-9_]*$", RegexOptions.CultureInvariant);
}

public delegate double HostGistDistanceBound(ReadOnlySpan<byte> bound);
public sealed record HostGistOrder(string Symbol, SqlType Right, Func<SqlValue, HostGistDistanceBound?> Prepare);
public delegate bool HostGistBoundTest(ReadOnlySpan<byte> bound);
public delegate HostGistBoundTest? HostGistPrepare(int position, IReadOnlyList<SqlValue> probes);
public sealed record HostGistPredicate(string Name, SqlType[] Arguments, int[] IndexedArguments, HostGistPrepare Prepare);

/// <summary>A host GiST operator class (host-types.md §7).</summary>
public sealed class HostGistOpclass
{
    public required string Name { get; init; }
    public string? ComponentId { get; init; }
    public uint Version { get; init; }
    public required IReadOnlyList<(string Symbol, SqlType Right)> Operators { get; init; }
    public IReadOnlyList<HostGistPredicate> PredicateBounds { get; init; } = [];
    public IReadOnlyList<HostGistOrder> Ordering { get; init; } = [];
    public bool CanonicalUnion { get; init; }
    public Func<byte[], byte[]>? LeafKey { get; init; }
    public required Func<byte[], byte[], byte[]> Union { get; init; }
    public required Func<byte[], string, SqlValue, bool> Consistent { get; init; }
    internal byte[] Leaf(byte[] body) => LeafKey is null ? body : LeafKey(body);
    internal bool Accelerates(string symbol, SqlType right) => Operators.Any(op => op.Symbol == symbol && op.Right == right);
    // host-types.md §9: the opclass of an unavailable type. Its bounds decode, its union is empty, and
    // it has no other routine, so its index is never used.
    internal static readonly HostGistOpclass Missing = new()
    {
        Name = "", Operators = [], Union = (_, _) => [],
        Consistent = (_, _, _) => throw new InvalidOperationException("an unavailable type's GiST index is never used"),
    };
    internal bool Usable => !ReferenceEquals(this, Missing);
}

internal sealed record HostCast(SqlType Source, SqlType Target, HostFunction Function, HostCastContext Context, int Cost = 10);
public enum HostSelectivity { Opaque, Matching, Equality, Inequality, Match }
internal sealed record HostOperator(string Symbol, HostFunction Function, SqlType Left, SqlType Right,
    string? Commutator = null, HostSelectivity Selectivity = HostSelectivity.Opaque);
