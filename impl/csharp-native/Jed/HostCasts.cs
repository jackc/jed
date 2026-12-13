namespace Jed;

/// <summary>Registered host casts as expression nodes (host-types.md §5.2).</summary>
internal static class HostCasts
{
    /// <summary>The cast's function call over <paramref name="inner"/>, then the target's modifier.</summary>
    internal static Resolved Node(HostCast cast, Resolved inner, TypeSpec? target = null)
    {
        var call = new Resolved("host", cast.Target, default, [inner], cast.Function.Name, HostFunction: cast.Function) { HostCast = true };
        return target is not null && Resolve.HasModifier(target) ? new("cast", cast.Target, default, [call], Target: target) : call;
    }
    internal static bool ContainsHostCall(Resolved expression) => expression.HostFunction is not null || expression.Args.Any(ContainsHostCall);
    /// <summary>A reconciling conversion to <paramref name="target"/> through its implicit cast.</summary>
    internal static Resolved Reconcile(Resolved value, SqlType target) =>
        value.Type == target || value.Type == SqlType.Unknown ? value
        : HostRegistry.Find(value.Type, target, HostCastContext.Implicit) is { } cast ? Node(cast, value)
        // §5.3: an array of a host type converts element-wise, each element charged its cast.
        : value.Type.Kind == SqlKind.Array && target.Kind == SqlKind.Array && HostRegistry.Find(value.Type.Element!, target.Element!, HostCastContext.Implicit) is not null
            ? new Resolved("host_array_cast", target, default, [value])
        : new Resolved("promote", target, default, [value]);
    /// <summary>The charge for converting <paramref name="value"/> to <paramref name="target"/> through
    /// registered casts (host-types.md §5.3): the cast's cost per non-NULL value or element.</summary>
    /// <summary>The charge for storing an assigned scalar expression of type <paramref name="from"/> whose
    /// value is NULL: the store's cast is a STRICT call, charged its declared cost before the NULL check
    /// skips the kernel (host-types.md §5.2). A NULL array is free (§5.3).</summary>
    internal static long NullStoreCost(SqlType from, SqlType target, HostRegistry? environment = null)
    {
        if (from == target || from == SqlType.Unknown || from.Kind == SqlKind.Array || target.Kind == SqlKind.Array) return 0;
        var cast = from.IsHost || target.IsHost || environment is null ? HostRegistry.Find(from, target, HostCastContext.Explicit) : environment.Cast(from, target);
        return cast?.Function.Cost ?? 0;
    }
    internal static long ConversionCost(SqlValue value, SqlType target, HostRegistry? environment = null)
    {
        if (value.IsNull || value.Type == target) return 0;
        HostCast? Find(SqlType from, SqlType to) => from.IsHost || to.IsHost || environment is null ? HostRegistry.Find(from, to, HostCastContext.Explicit) : environment.Cast(from, to);
        if (value.Type.Kind == SqlKind.Array && target.Kind == SqlKind.Array)
            return Find(value.Type.Element!, target.Element!) is null ? 0 : value.AsArray().Values.Sum(item => ConversionCost(item, target.Element!, environment));
        return Find(value.Type, target)?.Function.Cost ?? 0;
    }
    /// <summary>An element-wise array conversion through registered casts, each non-NULL element
    /// charged the cast's cost and guarded before its call (host-types.md §5.2).</summary>
    internal static SqlValue CastArray(SqlValue value, SqlType target, Meter meter, HostFunction? cast = null)
    {
        if (value.IsNull) return SqlValue.Null(target);
        var array = value.AsArray();
        var elements = new List<SqlValue>(array.Values.Count);
        foreach (var element in array.Values)
        {
            if (cast is not null)
            {
                if (element.IsNull) { elements.Add(SqlValue.Null(target.Element!)); continue; }
                meter.Charge(cast.Cost); meter.Guard();
                var node = new Resolved("host", cast.Result, default, [Resolve.Constant(element)], cast.Name, HostFunction: cast);
                elements.Add(HostFunctionExecution.Call(node, [element], meter, null)); continue;
            }
            var cost = ConversionCost(element, target.Element!);
            if (cost != 0) { meter.Charge(cost); meter.Guard(); }
            elements.Add(Resolve.Cast(element, target.Element!));
        }
        return SqlValue.Array(new SqlArray(target.Element!, elements, array.Dimensions, array.LowerBounds));
    }
    internal static bool Hosted(SqlType type) => type.IsHost || type.Element is { } element && Hosted(element);
}
