namespace Jed;

// extensibility.md §4.2.6: specialize each generic signature at the call,
// including the implicit array collecting a spread variadic argument.
internal static class HostGenericResolve
{
    internal static bool Unknown(Expression arg) => arg.Op is "null" or "text" or "parameter";
    internal static SqlType? Operand(Expression arg) => Unknown(arg) ? null : Resolve.Expr(arg).Type;
    internal static Resolved? Call(Expression call, HostGenericFunction registration)
    {
        var slots = registration.Arguments;
        var count = slots.Count;
        var variadic = registration.Variadic;
        var spread = variadic && call.Args.LastOrDefault()?.Op != "variadic";
        if (call.Args.Length < count || !spread && call.Args.Length != count || call.Args.Any(arg => arg.Op == "named")) return null;
        if (!variadic && call.Args.Any(arg => arg.Op == "variadic")) return null;
        var syntax = call.Args.Select(arg => arg.Op == "variadic" ? arg.Args[0] : arg).ToArray();
        var types = syntax.Select(Operand).ToArray();
        SqlType? element = null, common = null;
        var compatible = false; var polymorphic = false;
        string Slot(int i) => spread && i >= count - 1 ? slots[^1] switch
        {
            "anycompatiblearray" => "anycompatible", "anyarray" => "anyelement", _ => slots[^1]
        } : slots[i];
        for (var i = 0; i < types.Length; i++)
        {
            var slot = Slot(i); var type = types[i];
            if (slot == "any") continue;
            if (slot == "family:integer")
            {
                if (type is null || !type.IsInteger()) return null;
                common = common is null ? type : Resolve.Common(common, type);
                continue;
            }
            if (!slot.StartsWith("any", StringComparison.Ordinal)) continue;
            var useCommon = slot.StartsWith("anycompatible", StringComparison.Ordinal);
            compatible |= useCommon; polymorphic |= !useCommon;
            if (type is null) continue;
            if (slot is "anyarray" or "anycompatiblearray" && type.Kind != SqlKind.Array ||
                slot == "anyrange" && type.Kind != SqlKind.Range || slot == "anyenum" && type.Kind != SqlKind.Enum) return null;
            var member = slot is "anyarray" or "anycompatiblearray" or "anyrange" ? type.Element! : type;
            if (useCommon)
            {
                try { common = common is null ? member : Resolve.Common(common, member); }
                catch (SqlException) { return null; }
            }
            else if (element is null) element = member;
            else if (element != member) return null;
        }
        if (polymorphic && element is null) throw Errors.Type("could not determine polymorphic type because input has type unknown");
        if (compatible) common ??= SqlType.Text;
        SqlType Type(string slot, SqlType? current) => slot switch
        {
            "any" => current ?? SqlType.Text, "family:integer" or "same_as_input" => current!,
            "anyelement" or "anyenum" => element!, "anyrange" => current!, "anyarray" => SqlType.Array(element!),
            "anycompatible" or "promoted" => common!, "anycompatiblearray" => SqlType.Array(common!),
            _ => SqlTypes.ParseSpec(slot).Type
        };
        if (variadic && !spread && slots[^1] == "any" && types[^1]?.Kind != SqlKind.Array)
            throw Errors.Type("VARIADIC argument must be an array");
        var result = Type(registration.Result, types[0]);
        var typed = new List<Resolved>();
        for (var i = 0; i < syntax.Length; i++)
        {
            if (Slot(i) == "any" && syntax[i].Op == "parameter" && syntax[i].Parameter?.Type == SqlType.Unknown)
                throw new SqlException(SqlStates.IndeterminateDatatype, "could not determine parameter type");
            var target = Type(Slot(i), types[i]);
            var value = Resolve.Expr(syntax[i], target);
            if (value.Type != target)
            {
                if (value.Type.Kind == SqlKind.Array && target.Kind == SqlKind.Array)
                {
                    if (!Resolve.CanCast(value.Type.Element!, target.Element!)) return null;
                    value = new("promote", target, default, [value]);
                }
                else if (value.Type != SqlType.Unknown && HostFunctionResolve.Coercion(syntax[i], value, target) is null) return null;
                else value = HostCasts.Reconcile(value, target);
            }
            typed.Add(value);
        }
        if (spread && slots[^1] != "any")
        {
            var rest = typed.Skip(count - 1).ToArray(); typed.RemoveRange(count - 1, rest.Length);
            typed.Add(new("array", Type(slots[^1], null), default, rest));
        }
        var arguments = typed.ToArray();
        var bound = new HostFunction(registration.Name, arguments.Select(value => value.Type), result, registration.Kernel)
        {
            Strict = registration.Strict, Volatility = registration.Volatility, ComponentId = registration.ComponentId,
            SemanticVersion = registration.SemanticVersion, Traps = registration.Traps, Cost = registration.Cost,
            Generic = registration, CrossCoreDeterministic = true,
            ContextKernel = registration.Bind?.Invoke(variadic && !spread,
                arguments.Select(value => value.Op == "constant" ? value.Constant : (SqlValue?)null).ToArray())
        };
        return new("host", result, default, arguments, bound.Name, HostFunction: bound);
    }
}
