using System.Globalization;
using System.Text;

namespace Jed;

/// <summary>An immutable, owned scalar value. default(SqlValue) is untyped SQL NULL.</summary>
public readonly partial struct SqlValue
{
    private static readonly object NullPayload = new();
    private readonly long integer;
    private readonly object? payload;
    // Text has no numeric payload. Share that slot with its cached UTF-8 size
    // so an immutable value occupies three words without boxing scalar bits.
    internal int TextBytes => type?.Kind is SqlKind.Text or SqlKind.Bpchar or SqlKind.Json or SqlKind.Jsonpath ? (int)integer : 0;
    private readonly SqlType? type;
    public SqlType Type => type ?? SqlType.Unknown;
    public bool IsNull => type is null || ReferenceEquals(payload, NullPayload);
    internal bool IsDeferred => payload is DeferredSqlValue;
    internal static SqlValue Deferred(SqlType type, DeferredSqlValue value) => new(type, true, payload: value);
    internal ValueTask<SqlValue> ResolveAsync(CancellationToken cancellationToken = default) => payload is DeferredSqlValue deferred ? deferred.ResolveAsync(cancellationToken) : new(this);

    private SqlValue(SqlType type, bool present, long integer = 0, int textBytes = 0, object? payload = null)
    {
        this.type = type;
        this.integer = type.Kind is SqlKind.Text or SqlKind.Bpchar or SqlKind.Json or SqlKind.Jsonpath ? textBytes : integer;
        this.payload = present ? payload : NullPayload;
    }

    public static SqlValue Null(SqlType? type = null) => new(type ?? SqlType.Unknown, false);
    public static SqlValue Integer(long value, SqlType? type = null)
    {
        type ??= SqlType.I64;
        if (!type.IsInteger()) throw Errors.Type("integer value requires an integer type");
        return new(type, true, SqlTypes.Check(value, type));
    }
    public static SqlValue Json(string value)
    {
        _ = JsonInput.Parse(value, decode: false, canonical: false);
        return StoredJson(value);
    }
    internal static SqlValue StoredJson(string value) => new(SqlType.Json, true, payload: value, textBytes: TextEncoding.ByteCount(value));
    public static SqlValue Jsonpath(SqlJsonPath value) => new(SqlType.Jsonpath, true, textBytes: TextEncoding.ByteCount(value.Text), payload: value);
    public SqlJsonPath AsJsonpath() { RequireValue(); if (Type != SqlType.Jsonpath) throw Errors.Type("value is not jsonpath"); return (SqlJsonPath)payload!; }
    public static SqlValue Jsonb(SqlJsonNode value) => new(SqlType.Jsonb, true, payload: value);
    public string AsJsonText() { RequireValue(); if (Type != SqlType.Json) throw Errors.Type("value is not json"); return (string)payload!; }
    public SqlJsonNode AsJsonb() { RequireValue(); if (Type != SqlType.Jsonb) throw Errors.Type("value is not jsonb"); return (SqlJsonNode)payload!; }
    public static SqlValue Boolean(bool value) => new(SqlType.Boolean, true, value ? 1 : 0);
    public static SqlValue Date(int days) => new(SqlType.Date, true, days);
    public static SqlValue Timestamp(long micros, bool withZone = false) => new(withZone ? SqlType.Timestamptz : SqlType.Timestamp, true, micros);
    public static SqlValue Time(long micros) => new(SqlType.Time, true, micros);
    public long AsTime()
    {
        RequireValue();
        if (Type != SqlType.Time) throw Errors.Type("value is not a time");
        return integer;
    }
    public static SqlValue Interval(SqlInterval interval) => new(SqlType.Interval, true, payload: interval);
    public static SqlValue Array(SqlArray array) => new(SqlType.Array(array.ElementType), true, payload: array);
    public static SqlValue Range(SqlRange range) => new(range.Type, true, payload: range);
    public static SqlValue Composite(SqlComposite composite) => new(composite.Type, true, payload: composite);
    internal static SqlValue EnumValue(SqlType type, EnumLabel label) => new(type, true, payload: label);
    internal EnumLabel AsEnum()
    {
        RequireValue(); if (Type.Kind != SqlKind.Enum) throw Errors.Type("value is not an enum"); return (EnumLabel)payload!;
    }
    public SqlArray AsArray()
    {
        RequireValue(); if (Type.Kind != SqlKind.Array) throw Errors.Type("value is not an array"); return (SqlArray)payload!;
    }
    public SqlRange AsRange()
    {
        RequireValue(); if (Type.Kind != SqlKind.Range) throw Errors.Type("value is not a range"); return (SqlRange)payload!;
    }
    public SqlComposite AsComposite()
    {
        RequireValue(); if (Type.Kind != SqlKind.Composite) throw Errors.Type("value is not a record"); return (SqlComposite)payload!;
    }
    public int AsDate()
    {
        RequireValue();
        if (Type != SqlType.Date) throw Errors.Type("value is not a date");
        return (int)integer;
    }
    public long AsTimestamp()
    {
        RequireValue();
        if (Type.Kind is not (SqlKind.Timestamp or SqlKind.Timestamptz)) throw Errors.Type("value is not a timestamp");
        return integer;
    }
    public SqlInterval AsInterval()
    {
        RequireValue();
        if (Type != SqlType.Interval) throw Errors.Type("value is not an interval");
        return (SqlInterval)payload!;
    }
    public static SqlValue Decimal(ExactDecimal value) => new(SqlType.Decimal, true, payload: value.CheckCap());
    internal static SqlValue StoredDecimal(ExactDecimal value) => new(SqlType.Decimal, true, payload: value);
    public static SqlValue Float(double value, SqlType? type = null)
    {
        type ??= SqlType.F64;
        if (!type.IsFloat()) throw Errors.Type("float value requires a floating point type");
        if (type == SqlType.F32) value = FloatValue.Narrow(value);
        return new(type, true, BitConverter.DoubleToInt64Bits(value));
    }
    public double AsFloat()
    {
        RequireValue();
        if (!Type.IsFloat()) throw Errors.Type("value is not floating point");
        return BitConverter.Int64BitsToDouble(integer);
    }
    public static SqlValue Bytes(ReadOnlySpan<byte> value) => new(SqlType.Bytea, true, payload: value.ToArray());
    internal static SqlValue OwnedBytes(byte[] value, SqlType? type = null) => new(type ?? SqlType.Bytea, true, payload: value);
    // host-types.md §3: a host value of an integer or bool class keeps its lane value inline.
    // The host codec and its class carrier share the same value representation.
    internal SqlValue Retag(SqlType target) => new(target, !IsNull, integer, payload: payload);
    internal static SqlValue HostInline(SqlType type, long value) => new(type, true, value);
    // A value built in another class's form than its type's (a kernel's result, checked at entry).
    internal static SqlValue HostMisbuilt(SqlType type, HostMisbuiltForm form) => new(type, true, payload: form);
    internal HostMisbuiltForm? Misbuilt => payload as HostMisbuiltForm;
    internal long RawInteger => integer;
    /// <summary>A host value of a varbytes or bytes(n) type, built by type name (host-types.md §3).</summary>
    public static SqlValue Host(string typeName, byte[] body) => HostType.NameOnlyType(typeName).Value(body);
    /// <summary>A host value of an integer-class type, built by type name.</summary>
    public static SqlValue HostInt(string typeName, long value) => HostType.NameOnlyType(typeName).IntValue(value);
    /// <summary>A host value of a bool-class type, built by type name.</summary>
    public static SqlValue HostBool(string typeName, bool value) => HostType.NameOnlyType(typeName).BoolValue(value);
    /// <summary>The host type's name, or empty for a built-in value.</summary>
    public string HostTypeName => type?.Host is { } host ? host.Name : "";
    /// <summary>A varbytes or bytes(n) host value's body.</summary>
    public byte[]? HostBody => type?.Host is { Class.IsBytes: true } && payload is byte[] body ? body : null;
    /// <summary>An integer-class host value's lane value.</summary>
    public long? HostInteger => type?.Host is { Class.IsInteger: true } && !IsNull && payload is null ? integer : null;
    /// <summary>A bool-class host value's lane value.</summary>
    public bool? HostBoolean => type?.Host is { Class.Kind: HostClassKind.Bool } && !IsNull && payload is null ? integer != 0 : null;
    public ExactDecimal AsDecimal()
    {
        RequireValue();
        if (Type != SqlType.Decimal) throw Errors.Type("value is not decimal");
        return (ExactDecimal)payload!;
    }
    public byte[] AsBytes() => ByteSpan.ToArray();
    internal ReadOnlySpan<byte> ByteSpan
    {
        get
        {
            RequireValue();
            if (Type.Kind is not (SqlKind.Bytea or SqlKind.Uuid)) throw Errors.Type("value is not binary");
            return (byte[])payload!;
        }
    }
    public static SqlValue Text(string value)
    {
        ArgumentNullException.ThrowIfNull(value);
        var bytes = TextEncoding.ByteCount(value);
        return new(SqlType.Text, true, payload: value, textBytes: bytes);
    }

    // bpchar.md §2: a blank-padded string; it keeps its padding, and compares stripped.
    public static SqlValue Bpchar(string value)
    {
        ArgumentNullException.ThrowIfNull(value);
        return new(SqlType.Bpchar, true, payload: value, textBytes: TextEncoding.ByteCount(value));
    }
    internal static string StripPadding(string value) => value.TrimEnd(' ');
    // The string a comparison, key or text conversion reads: a bpchar's stripped value.
    internal string ComparableText() => Type.Kind == SqlKind.Bpchar ? StripPadding(AsText()) : AsText();

    public long AsInteger()
    {
        RequireValue();
        if (!Type.IsInteger()) throw Errors.Type("value is not an integer");
        return integer;
    }
    public bool AsBoolean()
    {
        RequireValue();
        if (Type != SqlType.Boolean) throw Errors.Type("value is not a boolean");
        return integer != 0;
    }
    public string AsText()
    {
        RequireValue();
        if (Type.Kind is not (SqlKind.Text or SqlKind.Bpchar)) throw Errors.Type("value is not text");
        return (string)payload!;
    }
    private void RequireValue()
    {
        if (IsDeferred) throw new InvalidOperationException("deferred SQL value must be resolved before access");
        if (IsNull) throw new SqlException(SqlStates.NullValueNotAllowed, "cannot read SQL NULL as a nonnullable value");
    }
    public override string ToString() => IsNull ? "NULL" : Type.Host is not null ? HostValues.Output(this) : Type.Kind switch
    {
        SqlKind.Boolean => integer == 0 ? "false" : "true",
        SqlKind.Text or SqlKind.Bpchar or SqlKind.Json => (string)payload!,
        SqlKind.Jsonpath => ((SqlJsonPath)payload!).Text,
        SqlKind.Jsonb => ((SqlJsonNode)payload!).ToString(),
        SqlKind.Decimal => ((ExactDecimal)payload!).ToString(),
        SqlKind.Date => TemporalInput.RenderDate((int)integer),
        SqlKind.Timestamp or SqlKind.Timestamptz => TemporalInput.RenderTimestamp(integer, Type == SqlType.Timestamptz),
        SqlKind.Interval => ((SqlInterval)payload!).ToString(),
        SqlKind.Time => TimeOfDay.Render(integer),
        SqlKind.Array => ((SqlArray)payload!).ToString(),
        SqlKind.Range => ((SqlRange)payload!).ToString(),
        SqlKind.Composite => ((SqlComposite)payload!).ToString(),
        SqlKind.Enum => ((EnumLabel)payload!).Label,
        SqlKind.F32 or SqlKind.F64 => FloatValue.Render(AsFloat(), Type == SqlType.F32),
        SqlKind.Bytea => "\\x" + Convert.ToHexStringLower((byte[])payload!),
        SqlKind.Uuid => new Guid((byte[])payload!, bigEndian: true).ToString("D", CultureInfo.InvariantCulture),
        _ => integer.ToString(CultureInfo.InvariantCulture)
    };
}

internal static class TextEncoding
{
    internal static readonly UTF8Encoding Utf8 = new(false, true);
    internal static void Validate(string text)
    {
        _ = ByteCount(text);
    }
    internal static int ByteCount(string text)
    {
        try { return Utf8.GetByteCount(text); }
        catch (EncoderFallbackException) { throw new SqlException(SqlStates.CharacterNotInRepertoire, "invalid Unicode scalar in host string"); }
    }

    // ASCII-only identifier folding is independent of the host's Unicode tables.
    internal static string FoldName(string value) => string.Create(value.Length, value, (span, input) =>
    {
        for (var i = 0; i < input.Length; i++)
            span[i] = input[i] is >= 'A' and <= 'Z' ? (char)(input[i] + ('a' - 'A')) : input[i];
    });
}
