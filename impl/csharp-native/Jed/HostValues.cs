namespace Jed;

/// <summary>A host value built in a form its type's class cannot hold (host-types.md §2.1).</summary>
internal sealed record HostMisbuiltForm(string Form, object? Lane = null);

/// <summary>Host values: construction, the class checks at entry, input and output (host-types.md §2–§3).</summary>
internal static class HostValues
{
    internal static SqlValue FromBody(HostType host, byte[] body)
    {
        if (host.NameOnly) return SqlValue.HostMisbuilt(host.Type, new("bytes", body));
        return host.Class.IsBytes ? SqlValue.OwnedBytes(body, host.Type) : SqlValue.HostMisbuilt(host.Type, new("bytes"));
    }
    internal static SqlValue FromInteger(HostType host, long value)
    {
        if (host.NameOnly) return SqlValue.HostMisbuilt(host.Type, new("integer", value));
        return host.Class.IsInteger ? SqlValue.HostInline(host.Type, value) : SqlValue.HostMisbuilt(host.Type, new("integer"));
    }
    internal static SqlValue FromBoolean(HostType host, bool value)
    {
        if (host.NameOnly) return SqlValue.HostMisbuilt(host.Type, new("boolean", value));
        return host.Class.Kind == HostClassKind.Bool ? SqlValue.HostInline(host.Type, value ? 1 : 0) : SqlValue.HostMisbuilt(host.Type, new("boolean"));
    }

    private static string FormOf(HostClass hostClass) => hostClass.Kind switch
    {
        HostClassKind.Bool => "a boolean",
        HostClassKind.Int16 or HostClassKind.Int32 or HostClassKind.Int64 => "an integer",
        _ => "bytes"
    };

    /// <summary>
    /// The checks wherever a value enters the engine as a value of <paramref name="expected"/>
    /// (an input's, kernel's or cast's result, a bound parameter): the value's own form against
    /// the class, an integer's range and a bytes(n) width.
    /// </summary>
    internal static SqlValue Check(HostType expected, SqlValue value, HostClass? useClass = null)
    {
        if (value.IsNull) return SqlValue.Null(expected.Type);
        var hostClass = useClass ?? expected.Class;
        var own = value.Type.Host;
        if (own is null || own.Name != expected.Name || !own.NameOnly && !ReferenceEquals(own, expected) && own.ComponentId != expected.ComponentId)
            throw new SqlException(SqlStates.DataException, $"host function returned a value of type {value.Type.Name()}, not {expected.Name}");
        // A name-only value carries its form in its misbuilt marker; any other value its payload.
        if (value.Misbuilt is { } misbuilt && !(own.NameOnly && misbuilt.Lane is not null))
            throw new SqlException(SqlStates.DataException, $"a value of host type {expected.Name} must be built from {FormOf(expected.Class)}");
        if (own.NameOnly) value = Retag(expected, value);
        return CheckClass(expected, value, hostClass);
    }

    private static SqlValue Retag(HostType expected, SqlValue value)
    {
        var lane = value.Misbuilt!.Lane;
        return lane switch
        {
            byte[] body when expected.Class.IsBytes => SqlValue.OwnedBytes(body, expected.Type),
            long integer when expected.Class.IsInteger => SqlValue.HostInline(expected.Type, integer),
            bool flag when expected.Class.Kind == HostClassKind.Bool => SqlValue.HostInline(expected.Type, flag ? 1 : 0),
            _ => throw new SqlException(SqlStates.DataException, $"a value of host type {expected.Name} must be built from {FormOf(expected.Class)}")
        };
    }

    internal static SqlValue CheckClass(HostType expected, SqlValue value, HostClass hostClass)
    {
        if (hostClass.IsInteger)
        {
            var (min, max) = hostClass.Range;
            var lane = value.RawInteger;
            if (lane < min || lane > max) throw new SqlException(SqlStates.NumericValueOutOfRange, $"value out of range for type {expected.Name}");
            if (value.Type != expected.Type) return SqlValue.HostInline(expected.Type, lane);
        }
        else if (hostClass.Kind == HostClassKind.Bytes)
        {
            var length = value.ByteSpan.Length;
            if (length != hostClass.Width)
                throw new SqlException(SqlStates.DataException, $"a value of host type {expected.Name} must be {hostClass.Width} bytes, not {length}");
        }
        return value;
    }

    /// <summary>The type's input (host-types.md §2): a jed error as is, any other as 22P02.</summary>
    internal static SqlValue Input(HostType host, string text)
    {
        try
        {
            var value = host.Class.Kind switch
            {
                HostClassKind.Varbytes or HostClassKind.Bytes => SqlValue.OwnedBytes(host.BytesInput!(text), host.Type),
                HostClassKind.Bool => SqlValue.HostInline(host.Type, host.BoolInput!(text) ? 1 : 0),
                _ => SqlValue.HostInline(host.Type, host.IntInput!(text))
            };
            return CheckClass(host, value, host.Class);
        }
        catch (SqlException) { throw; }
        catch (Exception)
        {
            throw new SqlException(SqlStates.InvalidTextRepresentation, $"invalid input syntax for type {host.Name}: \"{text}\"");
        }
    }

    /// <summary>The type's output; it cannot fail.</summary>
    internal static string Output(SqlValue value)
    {
        var host = value.Type.Host!;
        if (value.Misbuilt is not null) return "<misbuilt>";
        return host.Class.Kind switch
        {
            HostClassKind.Varbytes or HostClassKind.Bytes => host.BytesOutput!(value.ByteSpan.ToArray()),
            HostClassKind.Bool => host.BoolOutput!(value.RawInteger != 0),
            _ => host.IntOutput!(value.RawInteger)
        };
    }
}

/// <summary>A host value's class carrier: the built-in value whose bytes a class's value takes (host-types.md §8).</summary>
internal static class HostCarrier
{
    internal static SqlType Type(HostClass hostClass) => hostClass.Kind switch
    {
        HostClassKind.Varbytes => SqlType.Bytea,
        HostClassKind.Bytes => SqlType.Uuid,
        HostClassKind.Bool => SqlType.Boolean,
        HostClassKind.Int16 => SqlType.I16,
        HostClassKind.Int32 => SqlType.I32,
        _ => SqlType.I64
    };
    internal static int Width(HostClass hostClass) => hostClass.Kind switch
    {
        HostClassKind.Varbytes => 0, HostClassKind.Bytes => hostClass.Width, HostClassKind.Bool => 1,
        HostClassKind.Int16 => 2, HostClassKind.Int32 => 4, _ => 8
    };
    internal static SqlValue Of(SqlValue value, HostClass hostClass) => value.IsNull ? SqlValue.Null(Type(hostClass)) : hostClass.Kind switch
    {
        HostClassKind.Varbytes => SqlValue.OwnedBytes(value.ByteSpan.ToArray()),
        HostClassKind.Bytes => SqlValue.OwnedBytes(value.ByteSpan.ToArray(), SqlType.Uuid),
        HostClassKind.Bool => SqlValue.Boolean(value.RawInteger != 0),
        _ => SqlValue.Integer(value.RawInteger, Type(hostClass))
    };
    internal static SqlValue Of(SqlValue value) => Of(value, value.Type.Host!.Class);
    internal static SqlValue Back(HostType host, SqlValue carrier) => carrier.IsNull ? SqlValue.Null(host.Type) : host.Class.Kind switch
    {
        HostClassKind.Varbytes or HostClassKind.Bytes => SqlValue.OwnedBytes(carrier.ByteSpan.ToArray(), host.Type),
        HostClassKind.Bool => SqlValue.HostInline(host.Type, carrier.AsBoolean() ? 1 : 0),
        _ => SqlValue.HostInline(host.Type, carrier.AsInteger())
    };
    /// <summary>A use's class from its spec (host-types.md §8): rule(typmod) or the registered class.</summary>
    internal static HostClass UseClass(TypeSpec spec) => HostTypmods.UseClass(spec.Type.Host!, spec.Typmod);
}
