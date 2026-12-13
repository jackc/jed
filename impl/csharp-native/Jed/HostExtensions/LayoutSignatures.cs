namespace Jed.HostExtensions;

// host-types.md §11.1 and extensibility.md §4.2.6–8.
public static partial class Layouts
{
    private static string Describe(SqlType type)
    {
        var name = type.Name();
        if (type.Host is { } host) return name + "@" + host.ComponentId;
        if (type.EnumLabels is { } labels) return name + "{" + string.Join(",", labels.Labels.Select(item => item.Label)) + "}";
        if (type.Kind == SqlKind.Composite)
            return name + "(" + string.Join(", ", type.Fields.Select(item => item.Name + " " + item.Type.Name())) + ")";
        return type.Element is { } element ? name + "<" + element.Name() + ">" : name;
    }

    private static SqlValue First(SqlValue value)
    {
        var array = value.AsArray();
        return array.Count == 0 ? SqlValue.Null(array.ElementType) : array.Values[0];
    }

    private static SqlValue Append(IReadOnlyList<SqlValue> arguments)
    {
        var type = arguments[0].Type.Element!;
        var values = arguments[0].IsNull ? [] : arguments[0].AsArray().Values;
        return SqlValue.Array(new(type, values.Append(arguments[1])));
    }

    private static SqlValue Sum(IReadOnlyList<SqlValue> arguments) => SqlValue.Integer(
        arguments[0].AsArray().Values.Where(value => !value.IsNull).Aggregate(0L, (sum, value) => unchecked(sum + value.AsInteger())));

    private static SqlValue CheckedInteger(Func<long> compute)
    {
        try { return SqlValue.Integer(compute()); }
        catch (OverflowException) { throw new SqlException(SqlStates.NumericValueOutOfRange, "bigint out of range"); }
    }

    private static void RegisterSignatures(DatabaseEnvironmentBuilder builder)
    {
        builder.RegisterEngineAggregate("ksum", ["ord64"], "int64_sum")
            .RegisterEngineAggregate("kspread", ["ord64"], "integer_var_pop")
            .RegisterEngineAggregate("kcount", [], "star_count")
            .RegisterEngineAggregate("kcount", ["any"], "any_count")
            .RegisterEngineAggregate("kmin", ["anyelement"], "any_min")
            .RegisterEngineAggregate("kgather", ["anyelement"], "any_array_agg")
            .RegisterEngineAggregate("kglue", ["text", "text"], "text_string_agg");
        var text = SqlType.Text; var i32 = SqlType.I32; var i64 = SqlType.I64;
        var numbers = SqlType.Array(i64); var strings = SqlType.Array(text);
        static string Id(string name, IEnumerable<string> args) => $"{ComponentId}/{name}({string.Join(",", args)})";
        void Exact(string name, SqlType[] args, SqlType result, HostScalarKernel kernel,
            string?[]? names = null, string?[]? defaults = null, bool variadic = false)
        {
            builder.RegisterFunction(new HostFunction(name, args, result, kernel)
            {
                Volatility = FunctionVolatility.Immutable, ComponentId = Id(name, args.Select(type => type.Name())),
                CrossCoreDeterministic = true, Parameters = args.Select((arg, i) =>
                    new CatalogParameter(arg.Name(), names?[i], defaults?[i], variadic && i == args.Length - 1)).ToArray()
            });
        }
        void Generic(string name, string[] arguments, string result, HostScalarKernel kernel, bool strict = true,
            bool variadic = false, Func<bool, IReadOnlyList<SqlValue?>, HostContextKernel>? bind = null)
            => builder.RegisterGenericFunction(new(name, arguments, result, kernel)
            {
                Volatility = FunctionVolatility.Immutable, ComponentId = Id(name, arguments), Strict = strict, Variadic = variadic, Bind = bind
            });
        Generic("fam_double", ["family:integer"], "same_as_input", a => CheckedInteger(() => checked(a[0].AsInteger() * 2)));
        builder.RegisterFunction(new HostFunction("fam_double", [i32], text, a => SqlValue.Text("exact " + a[0]))
        { ComponentId = Id("fam_double", ["i32"]), CrossCoreDeterministic = true, Volatility = FunctionVolatility.Immutable });
        Generic("fam_max", ["family:integer", "family:integer"], "promoted", a => SqlValue.Integer(Math.Max(a[0].AsInteger(), a[1].AsInteger())));
        Generic("same", ["anyelement"], "anyelement", a => a[0]);
        Generic("first_elem", ["anyarray"], "anyelement", a => First(a[0]));
        Generic("pick", ["anycompatible", "anycompatible"], "anycompatible", a => a[0]);
        Generic("append_to", ["anycompatiblearray", "anycompatible"], "anycompatiblearray", Append);
        Generic("range_lo", ["anyrange"], "anyelement", a => a[0].AsRange().Lower ?? SqlValue.Null());
        Generic("enum_text", ["anyenum"], "text", a => SqlValue.Text(a[0].ToString()));
        Generic("enum_first", ["anyenum", "anyenum"], "anyenum", a => a[0]);
        Exact("arr_total", [numbers], i64, Sum);
        Exact("span_len", [SqlType.Range(i64)], i64, a => a[0].AsRange() is { Upper: { } hi, Lower: { } lo }
            ? CheckedInteger(() => checked(hi.AsInteger() - lo.AsInteger())) : SqlValue.Null());
        Exact("words", [text], strings, a => SqlValue.Array(new(text,
            a[0].AsText().Split((char[]?)null, StringSplitOptions.RemoveEmptyEntries).Select(SqlValue.Text))));
        Exact("greet", [text, text, text], text, a => SqlValue.Text($"{a[1]}, {a[0]}{a[2]}"),
            ["name", "greeting", "punct"], [null, "'hello'", "'!'"]);
        Exact("span_days", [i32, i32], i64, a => SqlValue.Integer(a[0].AsInteger() * 7 + a[1].AsInteger()),
            ["weeks", "days"], ["0", "0"]);
        Exact("dflt", [i64], text, _ => SqlValue.Text("one"));
        Exact("dflt", [i64, i64], text, a => SqlValue.Text("two " + a[1]), defaults: [null, "10"]);
        Exact("total", [numbers], i64, Sum, variadic: true);
        Generic("joined", ["text", "anyarray"], "text", a => SqlValue.Text(string.Join(a[0].AsText(),
            a[1].AsArray().Values.Where(value => !value.IsNull))), variadic: true);
        Generic("first_of", ["anycompatiblearray"], "anycompatible", a => First(a[0]), variadic: true);
        Exact("one_or_many", [i64], text, _ => SqlValue.Text("one"));
        Exact("one_or_many", [numbers], text, a => SqlValue.Text("many " + a[0].AsArray().Count), variadic: true);
        Generic("describe", ["anyelement"], "text", a => SqlValue.Text(Describe(a[0].Type)), strict: false);
        Generic("zero_of", ["anyelement"], "anyelement", a =>
        {
            var type = a[0].Type;
            return type.IsInteger() ? SqlValue.Integer(0, type) : type.IsFloat() ? SqlValue.Float(0, type) :
                type == text ? SqlValue.Text("") : type == SqlType.Boolean ? SqlValue.Boolean(false) : SqlValue.Null(type);
        }, strict: false);
        Generic("any_type", ["any"], "text", a => SqlValue.Text(a[0].Type.Name()), strict: false);
        Generic("join_any", ["text", "any"], "text", _ => SqlValue.Null(), strict: false, variadic: true,
            bind: (variadic, _) => (_, a) =>
            {
                if (a[0].IsNull || variadic && a[1].IsNull) return SqlValue.Null();
                var values = variadic ? a[1].AsArray().Values : a.Skip(1);
                return SqlValue.Text(string.Join(a[0].AsText(), values.Select(v => (v.IsNull ? "NULL" : v.ToString()) + "::" + v.Type.Name())));
            });
        Generic("matches", ["text", "text"], "boolean", _ => SqlValue.Null(), bind: (_, constants) =>
        {
            string[]? prepared = null;
            return (context, a) =>
            {
                if (prepared is null || constants[1] is null)
                {
                    context.Charge(10);
                    var alternatives = a[1].AsText().Split('|');
                    if (alternatives.Any(string.IsNullOrEmpty))
                        throw new SqlException(SqlStates.InvalidRegularExpression, "empty alternative");
                    prepared = alternatives;
                }
                return SqlValue.Boolean(prepared.Any(part => a[0].AsText().Contains(part, StringComparison.Ordinal)));
            };
        });

        void Kernel(string name, Func<IReadOnlyList<HostKernelType>, SqlType, bool> accepts, HostScalarKernel invoke,
            bool strict = true, bool traps = false, FunctionVolatility volatility = FunctionVolatility.Immutable,
            long cost = 1, uint version = 0, bool keepsInputs = false) => builder.RegisterKernel(new(ComponentId + "." + name, accepts, invoke)
            { Strict = strict, Traps = traps, Volatility = volatility, Cost = cost, Version = version, KeepsInputs = keepsInputs });
        static bool Mood(SqlType type) => type.EnumLabels?.Labels.Select(label => label.Label).SequenceEqual(["sad", "ok", "happy"]) == true;
        Kernel("describe", (a, r) => a.Count == 1 && r == text, a => SqlValue.Text(Describe(a[0].Type)), strict: false);
        Kernel("label_of", (a, r) => a.Count == 1 && Mood(a[0].Type) && r == text, a => SqlValue.Text("label:" + a[0]));
        Kernel("later", (a, r) => a.Count == 2 && r.Kind == SqlKind.Enum && a.All(t => t.Type == r),
            a => Evaluate.Compare(a[0], a[1]) > 0 ? a[0] : a[1]);
        Kernel("pair_text", (a, r) => a.Count == 1 && a[0].Type.Fields is [{ Name: "x", Type: var x }, { Name: "y", Type: var y }] &&
            x == i32 && y == text && r == text, a => SqlValue.Text(a[0].ToString()));
        Kernel("twice", (a, r) => a.Count == 1 && a[0].Domain is not null && a[0].Type == i32 && r == i64,
            a => SqlValue.Integer(2 * a[0].AsInteger()));
        Kernel("int_sum", (a, r) => a.Count == 2 && a.All(slot => slot.Type.IsInteger()) && r == i64,
            a => CheckedInteger(() => checked(a[0].AsInteger() + a[1].AsInteger())), traps: true);
        Kernel("prefix_all", (a, r) => a.Count == 2 && a[0].Type == text && a[1].Type == strings && r == text,
            a => SqlValue.Text(a[0].AsText() + a[1]));
        Kernel("echo", (a, r) => a.Count == 1 && a[0].Type == text && r == text, a => a[0], volatility: FunctionVolatility.Stable, cost: 3);
        Kernel("versioned", (a, r) => a.Count == 1 && a[0].Type == i64 && r == i64, a => a[0], version: 1);
        Kernel("array_append", (a, r) => a.Count == 2 && (r == SqlType.Unknown || r.Kind == SqlKind.Array && a[0].Type == r && r.Element == a[1].Type), Append, strict: false, keepsInputs: true);
        Kernel("array_first", (a, r) => a.Count == 1 && (r == SqlType.Unknown || a[0].Type.Element == r), a => First(a[0]));
        Kernel("nn_sum", (a, r) => a.Count == 2 && a.All(slot => slot.Type == i64) && r == i64,
            a => CheckedInteger(() => checked((a[0].IsNull ? 0 : a[0].AsInteger()) + (a[1].IsNull ? 0 : a[1].AsInteger()))), strict: false);
        Kernel("sum_mark3", (a, r) => a.Count == 3 && a.All(slot => slot.Type == i64) && r == i64,
            a => a[0].IsNull || a[1].IsNull ? SqlValue.Null() : CheckedInteger(() => checked(a[0].AsInteger() + a[1].AsInteger() +
                (a[2].IsNull ? 1000 : a[2].AsInteger()))), strict: false);
    }
}
