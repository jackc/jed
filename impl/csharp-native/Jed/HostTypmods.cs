namespace Jed;

/// <summary>Host type modifiers and class rules (host-types.md §2.5).</summary>
internal static class HostTypmods
{
    internal static int In(HostType host, IReadOnlyList<long> modifiers)
    {
        int typmod;
        try { typmod = host.TypmodIn!(modifiers); }
        catch (SqlException) { throw; }
        catch (Exception) { throw new SqlException(SqlStates.InvalidParameterValue, $"invalid type modifier for type {host.Name}"); }
        if (typmod < 0) throw new SqlException(SqlStates.InvalidParameterValue, $"typmod_in for type {host.Name} returned a negative typmod");
        _ = UseClass(host, typmod);
        return typmod;
    }

    internal static string Out(HostType host, int typmod) => host.TypmodOut!(typmod);
    internal static string Name(SqlType type, int? typmod) => type.Host is { } host && typmod is { } t && host.HasTypmod ? host.Name + Out(host, t) : type.Name();

    /// <summary>The class of a use (host-types.md §8): rule(typmod) at a use with a typmod, else the registered class.</summary>
    internal static HostClass UseClass(HostType host, int? typmod)
    {
        // host-types.md §9: an unavailable type's use keeps the class the file recorded for it.
        if (host.Unavailable is not null) return typmod is { } recorded && host.RecordedPairs.TryGetValue(recorded, out var pair) ? pair : host.Class;
        if (typmod is not { } t || host.ClassRule is null) return host.Class;
        var rule = host.ClassRule(t);
        var fits = host.Class.IsInteger ? rule.IsInteger : host.Class.IsBytes && (rule.Kind == HostClassKind.Varbytes || rule.Kind == HostClassKind.Bytes && rule.Width is >= 1 and <= 255);
        if (!fits) throw new SqlException(SqlStates.InvalidParameterValue, $"class rule for type {host.Name} returned class {rule}");
        return rule;
    }

    /// <summary>typmod_apply: the value coerced to the typmod, checked against the use's class.</summary>
    internal static SqlValue Apply(SqlValue value, int typmod, bool explicitContext)
    {
        if (value.IsNull) return value;
        var host = value.Type.Host!;
        SqlValue result;
        try
        {
            result = host.IntTypmodApply is { } intApply
                ? SqlValue.HostInline(host.Type, intApply(value.RawInteger, typmod, explicitContext))
                : SqlValue.OwnedBytes(host.TypmodApply!(value.ByteSpan.ToArray(), typmod, explicitContext), host.Type);
        }
        catch (SqlException) { throw; }
        catch (Exception error) { throw HostFunctionExecution.NormalizeError(error); }
        return HostValues.CheckClass(host, result, UseClass(host, typmod));
    }

    /// <summary>The typmod_apply calls a store of <paramref name="value"/> makes: one per non-NULL scalar or element.</summary>
    internal static long Calls(SqlValue value, TypeSpec spec)
    {
        if (spec.Typmod is null || value.IsNull) return 0;
        if (value.Type.Kind == SqlKind.Array) return value.AsArray().Values.Sum(item => Calls(item, spec));
        return value.Type.IsHost ? 1 : 0;
    }
}
