using System.Collections.Concurrent;
using System.Text.RegularExpressions;

namespace Jed;

/// <summary>A layout class a host type may claim (host-types.md §2.1; layout_classes.toml codes).</summary>
public enum HostClassKind : byte { Varbytes = 0, Bool = 1, Int16 = 2, Int32 = 3, Int64 = 4, Bytes = 7 }

/// <summary>A layout class with its width (bytes(n) only).</summary>
public readonly record struct HostClass(HostClassKind Kind, int Width = 0)
{
    public static HostClass Varbytes => new(HostClassKind.Varbytes);
    public static HostClass Bool => new(HostClassKind.Bool);
    public static HostClass Int16 => new(HostClassKind.Int16);
    public static HostClass Int32 => new(HostClassKind.Int32);
    public static HostClass Int64 => new(HostClassKind.Int64);
    public static HostClass Bytes(int width) => new(HostClassKind.Bytes, width);
    internal bool IsInteger => Kind is HostClassKind.Int16 or HostClassKind.Int32 or HostClassKind.Int64;
    internal bool IsBytes => Kind is HostClassKind.Varbytes or HostClassKind.Bytes;
    /// <summary>The class has a constant key width (the scalar = GiST opclass, fixed keys).</summary>
    internal bool FixedKey => Kind is not HostClassKind.Varbytes;
    internal SqlKind Carrier => Kind switch
    {
        HostClassKind.Varbytes => SqlKind.Bytea,
        HostClassKind.Bool => SqlKind.Boolean,
        HostClassKind.Int16 => SqlKind.I16,
        HostClassKind.Int32 => SqlKind.I32,
        HostClassKind.Int64 => SqlKind.I64,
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
        _ => $"bytes({Width})"
    };
}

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
    internal HostBytesInput? BytesInput { get; private init; }
    internal HostBytesOutput? BytesOutput { get; private init; }
    internal HostIntInput? IntInput { get; private init; }
    internal HostIntOutput? IntOutput { get; private init; }
    internal HostBoolInput? BoolInput { get; private init; }
    internal HostBoolOutput? BoolOutput { get; private init; }
    /// <summary>The registry of the environment that registered this type (its casts).</summary>
    internal HostRegistry? Registry { get; set; }
    // host-types.md §7: the type's default GiST operator class, set at registration.
    internal HostGistOpclass? GistOpclass { get; set; }
    internal char Category { get; private set; } = 'U';
    internal bool IsPreferred { get; private set; }
    internal HostTypeKey? CustomKey { get; private set; }
    internal bool IsNotComparable { get; private set; }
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
    public HostType WithIntTypmod(HostTypmodIn typmodIn, HostTypmodOut typmodOut, HostIntTypmodApply apply)
    {
        TypmodIn = typmodIn; TypmodOut = typmodOut; IntTypmodApply = apply;
        if (!Class.IsInteger) TypmodFormMismatch = true;
        return this;
    }
    public HostType WithClassRule(HostClassRule rule) { ClassRule = rule ?? throw new ArgumentNullException(nameof(rule)); return this; }

    internal bool HasTypmod => TypmodIn is not null;
    internal bool Comparable => !IsNotComparable;

    /// <summary>The SQL type of this host type's values.</summary>
    public SqlType Type => type ??= SqlType.HostOf(this);

    /// <summary>A value of a varbytes or bytes(n) type, from its body.</summary>
    public SqlValue Value(byte[] body) => HostValues.FromBody(this, body ?? throw new ArgumentNullException(nameof(body)));
    /// <summary>A value of an integer-class type.</summary>
    public SqlValue IntValue(long value) => HostValues.FromInteger(this, value);
    /// <summary>A value of a bool-class type.</summary>
    public SqlValue BoolValue(bool value) => HostValues.FromBoolean(this, value);

    // A process-wide table of registered types for the by-name constructors (host-types.md §3).
    private static readonly ConcurrentDictionary<string, HostType> NameOnlyTypes = new(StringComparer.Ordinal);
    internal static HostType NameOnlyType(string name) => NameOnlyTypes.GetOrAdd(name, static n => new(n, "", HostClass.Varbytes) { NameOnly = true });

    internal static readonly Regex ValidName = new("^[a-z_][a-z0-9_]*$", RegexOptions.CultureInvariant);
}

/// <summary>A host GiST operator class (host-types.md §7).</summary>
public sealed class HostGistOpclass
{
    public required string Name { get; init; }
    public required IReadOnlyList<(string Symbol, SqlType Right)> Operators { get; init; }
    public Func<byte[], byte[]>? LeafKey { get; init; }
    public required Func<byte[], byte[], byte[]> Union { get; init; }
    public required Func<byte[], string, SqlValue, bool> Consistent { get; init; }
    internal byte[] Leaf(byte[] body) => LeafKey is null ? body : LeafKey(body);
    internal bool Accelerates(string symbol, SqlType right) => Operators.Any(op => op.Symbol == symbol && op.Right == right);
}

internal sealed record HostCast(SqlType Source, SqlType Target, HostFunction Function, HostCastContext Context);
internal sealed record HostOperator(string Symbol, HostFunction Function, SqlType Left, SqlType Right);
