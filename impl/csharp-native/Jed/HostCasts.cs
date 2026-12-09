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
}
