namespace Jed;

internal static class FunctionResolve
{
    // aggregates.md §5. The spelling f(*) resolves f() and is legal only
    // for a zero-argument aggregate or a ranking window call with OVER.
    internal static void RejectStar(Expression expression)
    {
        if (expression.Text is "row_number" or "rank" or "dense_rank" or "percent_rank" or "cume_dist" ||
            FunctionCatalog.Facts.Any(row => row.Name == expression.Text && row.Families.Length == row.Defaults.Length) ||
            expression.Declarations?.Definitions.OfType<CatalogFunction>().Any(f => f.Name == expression.Text && f.Parameters.Length == 0) == true ||
            expression.Context?.Environment?.Functions.Any(f => f.Name == expression.Text && f.Arguments.Count == 0) == true ||
            expression.Text is "json_build_array" or "json_build_object" or "jsonb_build_array" or "jsonb_build_object")
            throw new SqlException(SqlStates.WrongObjectType, $"{expression.Text} is not an aggregate function");
        throw new SqlException(SqlStates.UndefinedFunction, $"function {expression.Text}() does not exist");
    }
    internal static Resolved Call(Expression expression) => HostFunctionResolve.Call(expression, BuiltinThroughHostCasts);

    // host-types.md §5.2: a host argument fills a built-in function's slot through its implicit
    // cast to a built-in type, tried only once the call as written fails.
    private static Resolved BuiltinThroughHostCasts(Expression expression)
    {
        SqlException failure;
        try { return Builtin(expression); }
        catch (SqlException error) when (error.SqlState is SqlStates.UndefinedFunction or SqlStates.DatatypeMismatch) { failure = error; }
        Expression[]? args = null;
        for (var i = 0; i < expression.Args.Length; i++)
        {
            if (expression.Args[i].Op is "text" or "null" or "parameter" or "named" or "variadic" or "star") continue;
            Resolved value;
            try { value = Resolve.Expr(expression.Args[i]); }
            catch (SqlException) { continue; }
            if (!value.Type.IsHost) continue;
            var registry = Resolve.HostRegistryOf(expression);
            var casts = registry.Casts.Where(cast => cast.Source == value.Type && !cast.Target.IsHost && cast.Context == HostCastContext.Implicit).ToArray();
            if (casts.Length > 1)
            {
                var viable = new List<HostCast>();
                foreach (var cast in casts)
                {
                    var probe = (Expression[])(args ?? expression.Args).Clone();
                    probe[i] = new("bound", "", [], Binding: HostCasts.Node(cast, value));
                    try
                    {
                        var result = Builtin(expression with { Args = probe });
                        // A family slot admits no implicit cast. Separate public
                        // kernels for different widths are distinct candidates.
                        var kernels = EngineCatalog.Kernels.Where(kernel => kernel.Builtin == expression.Text &&
                            kernel.Arguments.Length == probe.Length && kernel.Arguments[i].Allows(cast.Target)).ToArray();
                        if (kernels.Length == 0 || kernels.All(kernel => casts.All(other => kernel.Arguments[i].Allows(other.Target)))) continue;
                        viable.Add(cast);
                    }
                    catch (SqlException) { }
                }
                casts = viable.Where(cast => cast.Cost == viable.Min(other => other.Cost)).ToArray();
                if (casts.Length > 1) throw new SqlException(SqlStates.AmbiguousFunction, "ambiguous builtin cast");
            }
            if (casts.Length != 1) continue;
            args ??= (Expression[])expression.Args.Clone();
            args[i] = new Expression("bound", "", [], Binding: HostCasts.Node(casts[0], value));
        }
        if (args is null) System.Runtime.ExceptionServices.ExceptionDispatchInfo.Throw(failure);
        try { return Builtin(expression with { Args = args! }); }
        catch (SqlException) { System.Runtime.ExceptionServices.ExceptionDispatchInfo.Throw(failure); throw; }
    }

    private static Resolved Builtin(Expression expression)
    {
        if (expression.Text == "merge_action") throw Errors.Syntax("merge_action() requires MERGE RETURNING");
        if (expression.Text == "timezone")
        {
            if (expression.Args.Length != 2) throw new SqlException(SqlStates.UndefinedFunction, "timezone requires two arguments");
            return Resolve.Expr(expression with { Op = "at_time_zone", Text = "", Args = [expression.Args[1], expression.Args[0]] });
        }
        if (VariadicResolve.TryCall(expression, out var variadic)) return variadic;
        if (JsonResolve.TryCall(expression, out var jsonCall)) return jsonCall;
        if (OpenResolve.TryCall(expression, out var openCall)) return openCall;
        if (expression.Args.Any(argument => argument.Op == "variadic")) throw new SqlException(SqlStates.UndefinedFunction, "function is not variadic");
        var name = expression.Text;
        if (name == "date_trunc")
        {
            if (expression.Args.Length is not (2 or 3)) throw new SqlException(SqlStates.UndefinedFunction, "invalid date_trunc arity");
            var unit = Resolve.TextSlot(Resolve.Expr(expression.Args[0], SqlType.Text));
            var value = Resolve.Expr(expression.Args[1]);
            if (unit.Type != SqlType.Text || value.Type.Kind is not (SqlKind.Timestamp or SqlKind.Timestamptz or SqlKind.Interval) || expression.Args.Length == 3 && value.Type != SqlType.Timestamptz)
                throw new SqlException(SqlStates.UndefinedFunction, "invalid date_trunc operands");
            var operands = expression.Args.Length == 2 ? new[] { unit, value } : new[] { unit, value, Resolve.TextSlot(Resolve.Expr(expression.Args[2], SqlType.Text)) };
            if (operands.Length == 3 && operands[2].Type != SqlType.Text) throw new SqlException(SqlStates.UndefinedFunction, "invalid time zone argument");
            var fact = new FunctionFact(name, [], value.Type.Name(), "propagates", 1, false, [], []);
            return new("call", value.Type, default, operands, name, Function: fact);
        }
        if (name is "mod" or "div" or "gcd" or "lcm" or "width_bucket") return Numeric(expression);
        if (name is "enum_first" or "enum_last" or "enum_range") return EnumFunction(expression);
        if (name is "coalesce" or "greatest" or "least" or "nullif")
        {
            if (name == "nullif" && expression.Args.Length != 2) throw Errors.Syntax("NULLIF requires two arguments");
            if (name == "nullif")
            {
                var (left, right) = Resolve.Pair(expression.Args[0], expression.Args[1]);
                if (left.Type == SqlType.Unknown && right.Type == SqlType.Unknown)
                    (left, right) = (Resolve.Adapt(expression.Args[0], left, SqlType.Text), Resolve.Adapt(expression.Args[1], right, SqlType.Text));
                SqlType nullifCommon;
                try { nullifCommon = Resolve.Common(left.Type, right.Type); }
                catch (SqlException error) when (error.SqlState == SqlStates.DatatypeMismatch)
                { throw new SqlException(SqlStates.UndefinedFunction, "no equality operator for NULLIF"); }
                if (nullifCommon == SqlType.F64 && !(left.Type.IsFloat() && right.Type.IsFloat()))
                { left = Resolve.FloatOperand(left); right = Resolve.FloatOperand(right); }
                Resolve.RequireOrderable(left.Type); Resolve.RequireOrderable(right.Type);
                // host-types.md §5.2: the implied a = b reconciles both sides; NULLIF returns a as converted.
                if (left.Type.IsHost || right.Type.IsHost)
                {
                    left = HostCasts.Reconcile(left, nullifCommon); right = HostCasts.Reconcile(right, nullifCommon);
                }
                return new(name, left.Type, default, [left, right]);
            }
            var unified = Resolve.Unify(expression.Args, adaptFloatLiterals: false, commonSite: true);
            if (name is "greatest" or "least")
            {
                try { Resolve.RequireOrderable(unified[0].Type); }
                catch (SqlException error) when (error.SqlState == SqlStates.DatatypeMismatch) { throw new SqlException(SqlStates.UndefinedFunction, "arguments are not orderable"); }
            }
            return new(name, unified[0].Type, default, unified);
        }
        // A nonliteral argument may itself contain overloaded calls. Resolve it
        // once, then adapt its literal leaves after choosing the signature.
        var initial = new Dictionary<Expression, Resolved>(ReferenceEqualityComparer.Instance);
        Resolved Initial(Expression argument)
        {
            if (!initial.TryGetValue(argument, out var value))
            {
                value = Resolve.Expr(argument);
                initial.Add(argument, value);
            }
            return value;
        }
        var candidates = new List<(FunctionFact Fact, Expression[] Args, int Score)>();
        var stringFallback = false;
        for (var pass = 0; pass < 2 && candidates.Count == 0; pass++)
        {
            stringFallback = pass == 1;
            foreach (var fact in FunctionCatalog.Facts.Where(f => f.Name == name))
            {
                var args = Arrange(fact, expression.Args);
                if (args is null) continue;
                var score = 0; var valid = true;
                for (var i = 0; i < args.Length; i++)
                {
                    var family = fact.Families[Math.Min(i, fact.Families.Length - 1)];
                    if (args[i].Op == "null" || UnknownParameter(args[i]) || family == "any") continue;
                    if (args[i].Op == "text" && stringFallback)
                    {
                        if (family is "text" or "bytea" or "uuid" or "date" or "timestamp" or "timestamptz" or "interval" or "json" or "jsonb" or "jsonpath") continue;
                        valid = false; break;
                    }
                    var type = Initial(args[i]).Type;
                    if (Matches(type, family)) continue;
                    if (family is "decimal" or "float" && NumericCoercion(type, args[i].Op, family == "float") is var implicitType && implicitType != SqlType.Unknown)
                    {
                        score += ArgCoercionFacts.Rows.First(row => row.From == type.Name() && row.To == implicitType).Cost;
                        continue;
                    }
                    // bpchar.md §7: a bpchar argument reaches a text slot through the stripping cast.
                    if (type == SqlType.Bpchar && family == "text") { score += 3; continue; }
                    valid = false; break;
                }
                if (valid) candidates.Add((fact, args, score));
            }
        }
        if (candidates.Count == 0) throw new SqlException(SqlStates.UndefinedFunction, $"no matching function: {name}");
        var bestScore = candidates.Min(c => c.Score);
        candidates.RemoveAll(c => c.Score != bestScore);
        // Unknown literals prefer text if any candidate admits it. Otherwise the
        // surviving signature must determine one family, without a host default.
        for (var i = 0; i < expression.Args.Length && candidates.Count > 1; i++)
        {
            if (expression.Args[i].Op != "null" && !UnknownParameter(expression.Args[i]) && !(stringFallback && expression.Args[i].Op == "text")) continue;
            var position = i;
            if (candidates.Any(c => c.Fact.Families[Math.Min(position, c.Fact.Families.Length - 1)] == "text"))
                candidates.RemoveAll(c => c.Fact.Families[Math.Min(position, c.Fact.Families.Length - 1)] != "text");
        }
        if (candidates.Count != 1) throw new SqlException(SqlStates.AmbiguousFunction, $"ambiguous function: {name}");
        var chosen = candidates[0];
        var resolved = new Resolved[chosen.Args.Length];
        for (var i = 0; i < resolved.Length; i++)
        {
            var family = chosen.Fact.Families[Math.Min(i, chosen.Fact.Families.Length - 1)];
            var arg = chosen.Args[i];
            var hint = family == "integer" && arg.Op == "integer" ? SqlType.Unknown : FamilyType(family);
            resolved[i] = arg.Op is "null" or "text" or "parameter" or "integer" or "decimal"
                ? Resolve.Expr(arg, hint)
                : Resolve.Adapt(arg, Initial(arg), hint);
            if (family == "text" && resolved[i].Type == SqlType.Bpchar) resolved[i] = Resolve.BpcharToText(resolved[i]);
            if (family == "float" && resolved[i].Type.IsNumeric() && !resolved[i].Type.IsFloat()) resolved[i] = Resolve.FloatOperand(resolved[i]);
            if (family == "decimal" && resolved[i].Type.IsInteger())
                resolved[i] = new("promote", SqlType.Decimal, default, [resolved[i]]);
        }
        var result = chosen.Fact.Result == "promoted" ? resolved[0].Type : ResultType(chosen.Fact.Result);
        if (result == SqlType.F64)
            for (var i = 0; i < resolved.Length; i++)
                if (resolved[i].Type == SqlType.F32) resolved[i] = new("float_widen", SqlType.F64, default, [resolved[i]]);
        return SimilarFunctions.Prepare(RegexResolve.Prepare(new("call", result, default, resolved, name, Function: chosen.Fact), expression.Context?.Unicode));
    }

    // enum.md §6: the support functions take enum arguments only; a bare NULL
    // beside an enum argument of enum_range takes that argument's type.
    private static Resolved EnumFunction(Expression expression)
    {
        var name = expression.Text;
        if (expression.Args.Length != (name == "enum_range" ? expression.Args.Length is 1 or 2 ? expression.Args.Length : 0 : 1) || expression.Args.Any(argument => argument.Op is "named" or "variadic"))
            throw new SqlException(SqlStates.UndefinedFunction, $"no matching function: {name}");
        Resolved[] args;
        if (expression.Args.Length == 2 && expression.Args.Any(argument => argument.Op == "null"))
        {
            var typed = expression.Args[0].Op == "null" ? 1 : 0;
            var other = Resolve.Expr(expression.Args[typed]);
            if (other.Type.Kind != SqlKind.Enum) throw new SqlException(SqlStates.UndefinedFunction, $"no matching function: {name}");
            var open = Resolve.Expr(expression.Args[1 - typed], other.Type);
            args = typed == 1 ? [open, other] : [other, open];
        }
        else args = expression.Args.Select(argument => Resolve.Expr(argument)).ToArray();
        if (args.Any(argument => argument.Type.Kind != SqlKind.Enum) || args.Length == 2 && args[0].Type != args[1].Type)
            throw new SqlException(SqlStates.UndefinedFunction, $"no matching function: {name}");
        var fact = FunctionCatalog.Facts.First(f => f.Name == name && f.Families.Length == args.Length);
        return new("call", name == "enum_range" ? SqlType.Array(args[0].Type) : args[0].Type, default, args, name, Function: fact);
    }

    private static Resolved Numeric(Expression expression)
    {
        var name = expression.Text;
        var arity = name == "width_bucket" ? 4 : 2;
        if (expression.Args.Length != arity || expression.Args.Any(argument => argument.Op == "named"))
            throw new SqlException(SqlStates.UndefinedFunction, $"invalid arguments for {name}");
        Resolved[] operands;
        SqlType result;
        if (name == "mod")
        {
            try { operands = Resolve.Unify(expression.Args); }
            catch (SqlException error) when (error.SqlState == SqlStates.DatatypeMismatch)
            { throw new SqlException(SqlStates.UndefinedFunction, "no matching numeric function"); }
            if (!operands[0].Type.IsNumeric()) throw Errors.Type("numeric operands required");
            result = operands[0].Type;
        }
        else if (name == "width_bucket")
        {
            operands = new Resolved[4];
            for (var i = 0; i < operands.Length; i++) operands[i] = Resolve.Expr(expression.Args[i]);
            if (!operands[3].Type.IsInteger() && operands[3].Type != SqlType.Unknown)
                throw new SqlException(SqlStates.UndefinedFunction, "bucket count requires integer");
            var floating = operands[0].Type.IsFloat() || operands[1].Type.IsFloat() || operands[2].Type.IsFloat();
            for (var i = 0; i < 3; i++)
            {
                if (!floating)
                {
                    if (!DecimalArgument(operands[i].Type))
                        throw new SqlException(SqlStates.UndefinedFunction, "no matching numeric function");
                    continue;
                }
                if (operands[i].Type.IsFloat() || operands[i].Type == SqlType.Unknown) continue;
                var target = NumericCoercion(operands[i].Type, expression.Args[i].Op, floating: true);
                if (target != SqlType.Unknown) operands[i] = Resolve.FloatOperand(operands[i]);
            }
            if (floating)
                for (var i = 0; i < 3; i++)
                    if (!operands[i].Type.IsFloat() && operands[i].Type != SqlType.Unknown)
                        throw new SqlException(SqlStates.UndefinedFunction, "no matching numeric function");
            result = SqlType.I32;
        }
        else
        {
            var (left, right) = Resolve.Pair(expression.Args[0], expression.Args[1]);
            if (!DecimalArgument(left.Type) || !DecimalArgument(right.Type))
                throw new SqlException(SqlStates.UndefinedFunction, "no matching numeric function");
            operands = [left, right];
            result = name == "div" ? SqlType.Decimal : Resolve.Common(left.Type, right.Type);
            if (result == SqlType.Unknown) result = SqlType.I64;
        }
        var fact = new FunctionFact(name, [], result.Name(), "propagates", 1, false, [], []);
        return new("call", result, default, operands, name, Function: fact);
    }

    // Admission is shared spec data; integer-to-decimal conversion stays inside
    // the numeric kernel, preserving result widths and avoiding a cast charge.
    private static bool DecimalArgument(SqlType type) => type == SqlType.Decimal || type == SqlType.Unknown
        || NumericCoercion(type, "", floating: false) != SqlType.Unknown;

    private static SqlType NumericCoercion(SqlType type, string syntax, bool floating)
    {
        var literal = syntax switch { "integer" => "integer_literal", "decimal" => "decimal_literal", _ => "" };
        var own = type.Name();
        var best = SqlType.Unknown;
        var cost = int.MaxValue;
        foreach (var row in ArgCoercionFacts.Rows)
        {
            if (row.From != own && (literal.Length == 0 || row.From != literal)) continue;
            if (floating ? !row.To.IsFloat() : row.To != SqlType.Decimal) continue;
            if (row.Cost >= cost) continue;
            best = row.To;
            cost = row.Cost;
        }
        return best;
    }

    private static Expression[]? Arrange(FunctionFact fact, Expression[] supplied)
    {
        if (fact.Variadic)
        {
            if (supplied.Length < fact.Families.Length || supplied.Any(e => e.Op == "named")) return null;
            return supplied;
        }
        if (supplied.Length > fact.Families.Length) return null;
        var result = new Expression?[fact.Families.Length];
        var named = false;
        for (var i = 0; i < supplied.Length; i++)
        {
            var arg = supplied[i]; var index = i;
            if (arg.Op == "named")
            {
                named = true; index = Array.IndexOf(fact.ArgumentNames, arg.Text);
                if (index < 0) return null;
                arg = arg.Args[0];
            }
            else if (named) throw Errors.Syntax("positional argument follows named argument");
            if (result[index] is not null) throw Errors.Syntax("duplicate argument");
            result[index] = arg;
        }
        var firstDefault = result.Length - fact.Defaults.Length;
        for (var i = 0; i < result.Length; i++)
        {
            if (result[i] is not null) continue;
            if (i < firstDefault) return null;
            result[i] = new("integer", fact.Defaults[i - firstDefault], []);
        }
        return result.Select(e => e!).ToArray();
    }

    internal static bool Matches(SqlType type, string family) => family switch
    {
        "any" => true,
        "integer" => type.IsInteger(),
        "float" => type.IsFloat(),
        "array" => type.Kind == SqlKind.Array,
        "range" => type.Kind == SqlKind.Range,
        "composite" => type.Kind == SqlKind.Composite,
        _ => type.Name() == family
    };
    private static SqlType FamilyType(string family) => family switch
    {
        "integer" => SqlType.I64, "float" => SqlType.F64,
        "any" or "array" or "range" or "composite" => SqlType.Unknown,
        _ => SqlTypes.Parse(family)
    };
    private static SqlType ResultType(string result)
    {
        if (result == "text[]") return SqlType.Array(SqlType.Text);
        if (ScalarCatalog.KnownNames.Contains(result, StringComparer.Ordinal)) return SqlTypes.Parse(result);
        throw Errors.Unsupported($"function result {result}");
    }
    // functions.md §9.1: a bind parameter an earlier occurrence typed is typed here.
    private static bool UnknownParameter(Expression argument) => argument.Op == "parameter" && (argument.Parameter?.Type ?? SqlType.Unknown) == SqlType.Unknown;
}
