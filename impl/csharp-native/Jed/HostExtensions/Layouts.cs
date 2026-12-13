using System.Globalization;
using System.Text;

namespace Jed.HostExtensions;

/// <summary>
/// jed's test extension for host layout classes (host-types.md §11.1): one host type of each class a
/// host may claim, the custom-key and not-comparable kinds, a string-category type with an implicit
/// cast to text, typmods and class rules, lane kernels and aggregates. No PostgreSQL counterpart.
/// </summary>
public static partial class Layouts
{
    public const string ComponentId = "jed.example/layouts";
    private sealed class InputError : Exception;

    public static DatabaseEnvironmentBuilder Register(DatabaseEnvironmentBuilder builder)
    {
        ArgumentNullException.ThrowIfNull(builder);
        var band = HostType.Integer("band64", ComponentId, HostClass.Int64, OrdInput, OrdOutput);
        var ord16 = HostType.Integer("ord16", ComponentId, HostClass.Int16, OrdInput, OrdOutput);
        var ord32 = HostType.Integer("ord32", ComponentId, HostClass.Int32, OrdInput, OrdOutput);
        var ord64 = HostType.Integer("ord64", ComponentId, HostClass.Int64, OrdInput, OrdOutput);
        var hex3 = HostType.Bytes("hex3", ComponentId, 3, HexInput(3), HexOutput);
        var hex8 = HostType.Bytes("hex8", ComponentId, 8, HexInput(8), HexOutput);
        var hex16 = HostType.Bytes("hex16", ComponentId, 16, HexInput(16), HexOutput);
        var icase = HostType.Varbytes("icase", ComponentId, TextInput, TextOutput).WithKey(IcaseKey);
        var opaque = HostType.Varbytes("opaque", ComponentId, TextInput, TextOutput).NotComparable();
        var label = HostType.Varbytes("label", ComponentId, TextInput, TextOutput).WithCategory('S');
        var bounded = HostType.Varbytes("bounded", ComponentId, TextInput, TextOutput).WithTypmod(BoundedTypmodIn, ParenTypmodOut, BoundedApply);
        var step64 = HostType.Integer("step64", ComponentId, HostClass.Int64, OrdInput, OrdOutput).WithIntTypmod(Step64TypmodIn, ParenTypmodOut, (v, n, _) => v - v % n);
        var flag = HostType.Boolean("flag", ComponentId, FlagInput, v => v ? "yes" : "no");
        var tag = HostType.Varbytes("tag", ComponentId, TagInput, TextOutput).WithTypmod(TagTypmodIn, ParenTypmodOut, TagApply).WithClassRule(n => HostClass.Bytes(n));
        var scaled = HostType.Integer("scaled", ComponentId, HostClass.Int64, OrdInput, OrdOutput).WithIntTypmod(ScaledTypmodIn, ParenTypmodOut, ScaledApply)
            .WithClassRule(p => p <= 4 ? HostClass.Int16 : p <= 9 ? HostClass.Int32 : HostClass.Int64);
        var celsius = HostType.Floating("celsius", ComponentId, HostClass.Float64,
            text => FloatValue.Parse(text.EndsWith('C') ? text[..^1] : text, false), number => SqlValue.Float(number).ToString() + "C");
        HostType Codec(string name, string codec) => HostType.FromCodec(name, ComponentId, codec);
        var rawbytes = Codec("rawbytes", "bytea_io").WithTypmod(
            args => args.Count == 1 && args[0] is >= 1 and <= 1000 ? (int)args[0] : throw new SqlException(SqlStates.InvalidParameterValue, "invalid byte limit for type rawbytes"),
            ParenTypmodOut, (body, n, explicitCast) => body.Length <= n ? body : explicitCast ? body[..n] :
                throw new SqlException(SqlStates.StringDataRightTruncation, "value too long for type rawbytes"));
        var ticks = HostType.Integer("ticks", ComponentId, HostClass.Int64, InputNumber, value => value.ToString(CultureInfo.InvariantCulture) + "s")
            .WithIntTypmod(args => args is [>= 1 and <= 86400] ? (int)args[0] : throw new SqlException(SqlStates.InvalidParameterValue, "invalid ticks unit"),
                ParenTypmodOut, (value, unit, _) => value - value % unit)
            .WithIntTypmodInput(Ticks);
        var zstamp = HostType.Integer("zstamp", ComponentId, HostClass.Int64, InputNumber, value => "@" + value.ToString(CultureInfo.InvariantCulture))
            .WithSessionIntInput(Zoned);
        var shape = Codec("shape", "bytea_io").WithTextTypmod(
            args => args is ["point", "-12" or "-9223372036854775808"] or ["123"] or ["1", "Case"]
                ? 2 : throw new SqlException(SqlStates.InvalidParameterValue, "invalid modifier for type shape"),
            _ => "(point,-12)", (body, n, explicitCast) => body.Length <= n ? body : explicitCast ? body[..n] :
                throw new SqlException(SqlStates.StringDataRightTruncation, "value too long for type shape"));
        var wide16 = HostType.Integer("wide16", ComponentId, HostClass.Int16, OrdInput, OrdOutput);
        var wide32 = HostType.Integer("wide32", ComponentId, HostClass.Int32, OrdInput, OrdOutput);
        var wide64 = HostType.Integer("wide64", ComponentId, HostClass.Int64, OrdInput, OrdOutput);
        var twin16 = HostType.Integer("twin16", ComponentId, HostClass.Int16, OrdInput, OrdOutput);
        var wordset = HostType.Varbytes("wordset", ComponentId, TextInput, TextOutput);
        var all = new[] { wordset, ticks, zstamp, shape, wide16, wide32, wide64, twin16, celsius, rawbytes, Codec("isodate", "date_io"), Codec("isots", "timestamp_io"), Codec("isotstz", "timestamptz_io"),
            Codec("kelvin", "float32_io"), Codec("money2", "decimal_io"), Codec("lapse", "interval_io"), Codec("doc", "jsonb_io"), Codec("tod", "time_io"),
            band, ord16, ord32, ord64, hex3, hex8, hex16, icase, opaque, label, bounded, step64, flag, tag, scaled };
        foreach (var type in all) builder.RegisterType(type);
        SqlType T(string name) => all.FirstOrDefault(t => t.Name == name)?.Type
            ?? ScalarCatalog.Facts.First(f => f.Aliases.Contains(name, StringComparer.Ordinal)).Type;
        static string Component(string name, string[] args) => $"{ComponentId}/{name}({string.Join(",", args)})";
        void Function(string name, string[] args, string result, Func<IReadOnlyList<SqlValue>, SqlValue> kernel,
            bool strict = true, FunctionVolatility volatility = FunctionVolatility.Immutable, bool traps = true,
            bool preservesEquality = false, bool growth = false)
            => builder.RegisterFunction(new HostFunction(name, args.Select(T), T(result), a => kernel(a))
            { Volatility = volatility, Strict = strict, Traps = traps, PreservesEquality = preservesEquality, ChargesGrowth = growth,
                CrossCoreDeterministic = true, ComponentId = Component(name, args) });

        foreach (var type in new[] { ord16, ord32, ord64 })
        {
            Function(type.Name, ["i64"], type.Name, a => type.IntValue(a[0].AsInteger()));
            Function("ord_value", [type.Name], "i64", a => SqlValue.Integer(a[0].HostInteger!.Value), traps: false, preservesEquality: true);
        }
        Function("ord_add", ["ord64", "i64"], "ord64", a =>
        {
            var x = a[0].HostInteger!.Value; var y = a[1].AsInteger();
            long sum;
            try { sum = checked(x + y); } catch (OverflowException) { throw new SqlException(SqlStates.NumericValueOutOfRange, "ord64 out of range"); }
            return ord64.IntValue(sum);
        });
        foreach (var type in new[] { hex3, hex8, hex16 })
        {
            Function(type.Name, ["bytea"], type.Name, a => type.Value(a[0].AsBytes()));
            Function("hex_bytes", [type.Name], "bytea", a => SqlValue.Bytes(a[0].HostBody!));
        }
        Function("label_text", ["label"], "text", a => SqlValue.Text(Encoding.UTF8.GetString(a[0].HostBody!)));
        Function("step64", ["i64"], "step64", a => step64.IntValue(a[0].AsInteger()));
        Function("step_value", ["step64"], "i64", a => SqlValue.Integer(a[0].HostInteger!.Value));
        Function("flag", ["bool"], "flag", a => flag.BoolValue(a[0].AsBoolean()));
        Function("flag_value", ["flag"], "bool", a => SqlValue.Boolean(a[0].HostBoolean!.Value), traps: false);
        Function("flag_from_int", ["i64"], "flag", a => SqlValue.HostInt("flag", a[0].AsInteger()));
        Function("ord_from_bool", ["bool"], "ord64", a => SqlValue.HostBool("ord64", a[0].AsBoolean()));
        Function("lower", ["icase"], "icase", a => icase.Value(IcaseKey(a[0].HostBody!)));
        Function("twice", ["text"], "text", a => SqlValue.Text(a[0].AsText() + a[0].AsText()));
        Function("ord_distance", ["ord64", "ord64"], "i64", a =>
        {
            var distance = Int128.Abs((Int128)a[0].HostInteger!.Value - a[1].HostInteger!.Value);
            return distance > long.MaxValue ? throw new SqlException(SqlStates.NumericValueOutOfRange, "ord_distance out of range") : SqlValue.Integer((long)distance);
        });
        Function("hex_not", ["hex8"], "hex8", a => hex8.Value(a[0].HostBody!.Select(b => unchecked((byte)~b)).ToArray()));
        Function("flag_isnt", ["flag"], "bool", a => SqlValue.Boolean(!a[0].HostBoolean!.Value));
        Function("flag_is", ["flag"], "bool", a => SqlValue.Boolean(a[0].HostBoolean!.Value));
        void Context(string name, string[] arguments, FunctionVolatility volatility, HostContextKernel kernel)
            => builder.RegisterFunction(new HostFunction(name, arguments.Select(T), SqlType.I64, kernel)
            { Volatility = volatility, CrossCoreDeterministic = true, ComponentId = Component(name, arguments) });
        Context("ctx_burn", ["i64"], FunctionVolatility.Immutable, (context, args) =>
        {
            for (long i = 0; i < args[0].AsInteger(); i++) context.Charge(1);
            return args[0];
        });
        Context("ctx_reserve", ["i64"], FunctionVolatility.Immutable, (context, args) =>
        { context.ReserveScalar(args[0].AsInteger()); return args[0]; });
        Context("random_i64", [], FunctionVolatility.Volatile, (context, _) =>
            SqlValue.Integer(System.Buffers.Binary.BinaryPrimitives.ReadInt64BigEndian(context.RandomBytes(8))));
        static SqlValue Zone(HostCallContext context, IReadOnlyList<SqlValue> args) =>
            SqlValue.Integer(context.TimeZoneOffset(args[0].AsTimestamp()));
        Context("zone_offset", ["timestamptz"], FunctionVolatility.Stable, Zone);
        Context("zone_offset_immutable", ["timestamptz"], FunctionVolatility.Immutable, Zone);
        builder.RegisterFunction(new HostFunction("sized_len", [SqlType.Text], SqlType.I64, args => SqlValue.Integer(args[0].TextBytes))
        { Volatility = FunctionVolatility.Immutable, SizeCost = 1, CrossCoreDeterministic = true, ComponentId = Component("sized_len", ["text"]) });
        builder.RegisterFunction(new HostFunction("ord_heavy", [ord64.Type], SqlType.I64, args => SqlValue.Integer(Number(args[0])))
        { Volatility = FunctionVolatility.Immutable, Cost = 25, CrossCoreDeterministic = true, ComponentId = Component("ord_heavy", ["ord64"]) });
        Function("ord_near", ["ord64", "ord64"], "bool", a =>
            SqlValue.Boolean(Int128.Abs((Int128)Number(a[0]) - Number(a[1])) <= 1), traps: false);
        builder.RegisterOperator("##", "ord_near", "ord64", "ord64", commutator: "##", selectivity: HostSelectivity.Match);
        static long Number(SqlValue value) => value.HostInteger ?? value.AsInteger();
        static long Checked(Int128 result) => result < long.MinValue || result > long.MaxValue
            ? throw new SqlException(SqlStates.NumericValueOutOfRange, "bigint out of range") : (long)result;
        static long Quotient(long x, long y, bool remainder)
        {
            if (y == 0) throw new SqlException(SqlStates.DivisionByZero, "division by zero");
            return remainder ? (long)((Int128)x % y) : Checked((Int128)x / y);
        }
        foreach (var name in new[] { "ord_plus", "ord_plus_restated", "ord_sum" })
            Function(name, ["ord64", "ord64"], "ord64", a => ord64.IntValue(Checked((Int128)Number(a[0]) + Number(a[1]))));
        Function("ord_minus", ["ord64", "ord64"], "ord64", a => ord64.IntValue(Checked((Int128)Number(a[0]) - Number(a[1]))));
        Function("ord_quot", ["ord64", "ord64"], "ord64", a => ord64.IntValue(Quotient(Number(a[0]), Number(a[1]), false)));
        Function("mod", ["ord64", "ord64"], "ord64", a => ord64.IntValue(Quotient(Number(a[0]), Number(a[1]), true)));
        foreach (var name in new[] { "ord_neg", "ord_negate" })
            Function(name, ["ord64"], "ord64", a => ord64.IntValue(Checked(-(Int128)Number(a[0]))));
        Function("ord_magnitude", ["ord64"], "ord64", a => ord64.IntValue(Checked(Int128.Abs(Number(a[0])))));
        Function("ord16_plus", ["ord16", "ord16"], "ord16", a => ord16.IntValue(Number(a[0]) + Number(a[1])));
        Function("i64_plus", ["i64", "i64"], "i64", a => SqlValue.Integer(Checked((Int128)Number(a[0]) + Number(a[1]))));
        Function("ord_from_sum", ["i64", "i64"], "ord64", a => ord64.IntValue(Checked((Int128)Number(a[0]) + Number(a[1]))));
        Function("ord_or_zero", ["ord64"], "ord64", a => a[0].IsNull ? ord64.IntValue(0) : a[0], strict: false);
        Function("glue", ["text", "text"], "text", a => SqlValue.Text(a[0].AsText() + a[1].AsText()), growth: true);
        Function("clip", ["text"], "text", a => SqlValue.Text(a[0].AsText().Trim(' ')));
        Function("shout", ["text"], "text", a => SqlValue.Text(UnicodeData.Fold(a[0].AsText(), true, ConstantFold.Unicode.Value)));
        foreach (var type in new[] { "f32", "f64" })
            Function("magnitude", [type], type, a => SqlValue.Float(Math.Abs(a[0].AsFloat()), a[0].Type));

        static string[] Words(byte[] body) => TextOutput(body).Split(',', StringSplitOptions.RemoveEmptyEntries);
        static byte[][] Terms(byte[] body) => Words(body).Select(TextInput).ToArray();
        static SqlValue Match(IReadOnlyList<SqlValue> args, bool all)
        {
            if (args.Any(value => value.IsNull)) return SqlValue.Boolean(true);
            var words = Words(args[0].ByteSpan.ToArray()).ToHashSet(StringComparer.Ordinal);
            var query = Words(args[1].ByteSpan.ToArray());
            return SqlValue.Boolean(all ? query.All(words.Contains) : query.Any(words.Contains));
        }
        Function("wordset_contains", ["wordset", "wordset"], "bool", a => Match(a, true));
        Function("wordset_overlap", ["wordset", "wordset"], "bool", a => Match(a, false));
        Function("wordset_or_null", ["wordset", "wordset"], "bool", a => Match(a, false), strict: false);
        Function("wordset_volatile", ["wordset", "wordset"], "bool", a => Match(a, false), volatility: FunctionVolatility.Volatile);
        builder.RegisterOperator("@>", "wordset_contains", "wordset", "wordset")
            .RegisterOperator("&&", "wordset_overlap", "wordset", "wordset", "&&")
            .RegisterOperator("&#", "wordset_or_null", "wordset", "wordset", "&#")
            .RegisterOperator("&%", "wordset_volatile", "wordset", "wordset")
            .RegisterGinOpclass("wordset", new()
            {
                Name = "wordset_ops",
                Operators = [("@>", wordset.Type), ("&&", wordset.Type), ("&#", wordset.Type), ("&%", wordset.Type)],
                ExtractValue = Terms,
                ExtractQuery = (symbol, value) => new(Terms(value.ByteSpan.ToArray()), symbol == "@>" ? HostGinMode.All : HostGinMode.Any)
            });

        static long Band(long n) => n / 10 - (n % 10 < 0 ? 1 : 0);
        static double Distance(SqlValue a, SqlValue b) => Math.Abs((double)Number(a) - Number(b));
        Function("band64", ["i64"], "band64", a => band.IntValue(Number(a[0])));
        Function("band_has", ["band64", "i64"], "bool", a => SqlValue.Boolean(Band(Number(a[0])) == Number(a[1])));
        Function("band_or_null", ["band64", "i64"], "bool", a => SqlValue.Boolean(
            a[0].IsNull || a[1].IsNull || Band(Number(a[0])) == Number(a[1])), strict: false);
        Function("band_volatile", ["i64", "band64"], "bool", a => SqlValue.Boolean(Number(a[0]) == Band(Number(a[1]))), volatility: FunctionVolatility.Volatile);
        Function("band_near", ["band64", "band64", "f64"], "bool", a => SqlValue.Boolean(Distance(a[0], a[1]) <= a[2].AsFloat()), traps: false);
        Function("band_lt", ["band64", "band64"], "bool", a => SqlValue.Boolean(Number(a[0]) < Number(a[1])), traps: false);
        Function("band_distance", ["band64", "band64"], "f64", a => SqlValue.Float(Distance(a[0], a[1])), traps: false);
        Function("band_nullable_distance", ["band64", "band64"], "f64", a =>
            Number(a[0]) == 0 || Number(a[1]) == 0 ? SqlValue.Null(SqlType.F64) : SqlValue.Float(Distance(a[0], a[1])), traps: false);
        static HostGistDistanceBound DistanceBound(SqlValue probe)
        {
            double point = Number(probe);
            return bytes =>
            {
                if (bytes.Length != 16) throw StorageFormat.Corrupt("invalid band bound");
                return Math.Max(0, Math.Max(KeyEncoding.ReadInteger(bytes[..8]) - point, point - KeyEncoding.ReadInteger(bytes[8..])));
            };
        }
        builder.RegisterCast("i64", "band64", "band64", HostCastContext.Assignment)
            .RegisterOperator("~=", "band_has", "band64", "i64").RegisterOperator("~", "band_has", "band64", "i64")
            .RegisterOperator("~~", "band_has", "band64", "i64").RegisterOperator("~#", "band_or_null", "band64", "i64")
            .RegisterOperator("~%", "band_volatile", "i64", "band64")
            .RegisterOperator("<^>", "band_distance", "band64", "band64", "<^>").RegisterOperator("<#>", "band_nullable_distance", "band64", "band64", "<#>")
            .RegisterGistOpclass("band64", new HostGistOpclass
            {
                Name = "band_ops", CanonicalUnion = true,
                Ordering = [new("<^>", band.Type, DistanceBound), new("<#>", band.Type, DistanceBound)],
                PredicateBounds =
                [
                    new("band_near", [band.Type, band.Type, SqlType.F64], [0, 1], (_, probes) =>
                    {
                        double point = Number(probes[0]); var radius = probes[1].AsFloat() + 1;
                        return bytes =>
                        {
                            if (bytes.Length != 16) throw StorageFormat.Corrupt("invalid band bound");
                            return (double)KeyEncoding.ReadInteger(bytes[..8]) - point <= radius &&
                                point - KeyEncoding.ReadInteger(bytes[8..]) <= radius;
                        };
                    }),
                    new("band_lt", [band.Type, band.Type], [0], (_, probes) =>
                    {
                        var point = Number(probes[0]);
                        return bytes => bytes.Length == 16 ? KeyEncoding.ReadInteger(bytes[..8]) < point
                            : throw StorageFormat.Corrupt("invalid band bound");
                    })
                ],
                Operators = [("~=", SqlType.I64), ("~", SqlType.I64), ("~~", SqlType.I64), ("~#", SqlType.I64), ("=", band.Type)],
                LeafKey = body => [..body, ..body],
                Union = (a, b) =>
                {
                    if (a.Length != 16 || b.Length != 16) throw StorageFormat.Corrupt("invalid band bound");
                    var lower = a.AsSpan(0, 8).SequenceCompareTo(b.AsSpan(0, 8)) <= 0 ? a : b;
                    var upper = a.AsSpan(8).SequenceCompareTo(b.AsSpan(8)) >= 0 ? a : b;
                    return [..lower[..8], ..upper[8..]];
                },
                Consistent = (bound, op, q) =>
                {
                    if (bound.Length != 16) throw StorageFormat.Corrupt("invalid band bound");
                    var lo = KeyEncoding.ReadInteger(bound.AsSpan(0, 8)); var hi = KeyEncoding.ReadInteger(bound.AsSpan(8));
                    return op == "=" ? lo <= Number(q) && Number(q) <= hi : Band(lo) <= Number(q) && Number(q) <= Band(hi);
                },
            });
        builder.RegisterGistOpclass("band64", new HostGistOpclass
        {
            Name = "band_eq_ops", Operators = [("=", band.Type)], Ordering = [new("<^>", band.Type, _ => null)],
            LeafKey = body => [1, ..body], Union = (_, _) => [0],
            Consistent = (bound, _, query) => bound.Length switch
            {
                1 when bound[0] == 0 => true,
                9 when bound[0] == 1 => KeyEncoding.ReadInteger(bound.AsSpan(1)) == Number(query),
                _ => throw StorageFormat.Corrupt("invalid band equality bound")
            }
        }, isDefault: false);
        builder.RegisterOperator("<->", "ord_distance", "ord64", "ord64").RegisterOperator("^", "ord_distance", "ord64", "ord64")
            .RegisterOperator("+", "ord_plus", "ord64", "ord64").RegisterOperator("-", "ord_minus", "ord64", "ord64")
            .RegisterOperator("/", "ord_quot", "ord64", "ord64").RegisterOperator("+", "ord16_plus", "ord16", "ord16")
            .RegisterPrefixOperator("-", "ord_neg", "ord64").RegisterPrefixOperator("~", "hex_not", "hex8")
            .RegisterPrefixOperator("~", "flag_isnt", "flag").RegisterPrefixOperator("!!", "flag_is", "flag");
        Function("json_size", ["json"], "i64", a => SqlValue.Integer(Encoding.UTF8.GetByteCount(a[0].AsJsonText())));
        Function("jsonb_count", ["jsonb"], "i64", a =>
        {
            var node = a[0].AsJsonb();
            return SqlValue.Integer(node.Kind switch { SqlJsonKind.Object => node.Members!.Count, SqlJsonKind.Array => node.Elements!.Count, _ => 0 });
        });
        Function("path_size", ["jsonpath"], "i64", a => SqlValue.Integer(Encoding.UTF8.GetByteCount(a[0].AsJsonpath().Text)));

        builder.RegisterCast("i64", "ord64", "ord64", HostCastContext.Assignment)
            .RegisterCast("ord64", "i64", "ord_value", HostCastContext.Explicit)
            .RegisterCast("label", "text", "label_text", HostCastContext.Implicit)
            .RegisterOperator("+", "ord_add", "ord64", "i64")
            .RegisterCast("i64", "step64", "step64", HostCastContext.Assignment)
            .RegisterCast("step64", "i64", "step_value", HostCastContext.Explicit)
            .RegisterCast("bool", "flag", "flag", HostCastContext.Assignment)
            .RegisterCast("flag", "bool", "flag_value", HostCastContext.Explicit);

        void Lane(string name, string[] args, string result, HostLaneKernel kernel)
            => builder.RegisterFunction(HostFunction.Lanes(name, args.Select(T), T(result), kernel,
                FunctionVolatility.Immutable, componentId: Component(name, args), crossCoreDeterministic: true));
        static HostLaneException Fail(int row, string state, string message) => new(row, new SqlException(state, message));
        Lane("lane_scale", ["i64", "i32"], "i64", (a, o) =>
        {
            for (var i = 0; i < a[0].Count; i++)
            {
                long x = a[0].Int64[i], y = a[1].Int32[i];
                try { o.Int64[i] = checked(x * y); } catch (OverflowException) { throw Fail(i, SqlStates.NumericValueOutOfRange, "lane_scale out of range"); }
            }
        });
        Lane("lane_ord", ["ord16"], "i16", (a, o) =>
        {
            for (var i = 0; i < a[0].Count; i++)
            {
                var v = a[0].Int16[i];
                if (v == short.MinValue) throw Fail(i, SqlStates.NumericValueOutOfRange, "lane_ord out of range");
                o.Int16[i] = (short)-v;
            }
        });
        Lane("lane_flip", ["hex8"], "hex8", (a, o) =>
        {
            var s = a[0].Stride;
            for (var i = 0; i < a[0].Bytes.Length; i += s)
                for (var k = 0; k < s; k++) o.Bytes[i + k] = a[0].Bytes[i + s - 1 - k];
        });
        Lane("lane_tag", ["label", "bool"], "label", (a, o) =>
        {
            for (var i = 0; i < a[0].Count; i++)
            {
                var upper = a[1].Bool[i]; var t = a[0].Row(i).ToArray();
                for (var k = 0; k < t.Length; k++)
                    if (upper && t[k] is >= (byte)'a' and <= (byte)'z') t[k] -= 'a' - 'A';
                    else if (!upper && t[k] is >= (byte)'A' and <= (byte)'Z') t[k] += 'a' - 'A';
                o.Var[i] = t;
            }
        });
        Lane("lane_flag_not", ["flag"], "flag", (a, o) => { for (var i = 0; i < a[0].Count; i++) o.Bool[i] = !a[0].Bool[i]; });
        Lane("lane_ratio", ["f32", "f64"], "f64", (a, o) =>
        {
            for (var i = 0; i < a[0].Count; i++)
            {
                var b = a[1].Float64[i];
                if (b == 0) throw Fail(i, SqlStates.DivisionByZero, "division by zero");
                o.Float64[i] = a[0].Float32[i] / b;
            }
        });

        SqlValue OrdStep(SqlValue state, IReadOnlyList<SqlValue> args)
        {
            var x = state.HostInteger!.Value; var y = args[0].HostInteger!.Value;
            try { return ord64.IntValue(checked(x + y)); }
            catch (OverflowException) { throw new SqlException(SqlStates.NumericValueOutOfRange, "ord64 out of range"); }
        }
        HostAggregate Row(string name, string[] args, string state, string result, HostAggregateStep step, SqlValue? initial = null,
            HostAggregateFinal? final = null, bool orderDependent = false)
            => new(name, args.Select(T), T(state), T(result), step)
            { ComponentId = Component(name, args), Initial = initial, Final = final, OrderDependent = orderDependent };
        HostAggregate LaneAggregate(string name, string[] args, string state, string result, HostAggregateLaneStep step, SqlValue? initial = null)
            => HostAggregate.Lanes(name, args.Select(T), T(state), T(result), step, Component(name, args), initial);
        Function("widest", ["wide32"], "text", _ => SqlValue.Text("wide32"));
        Function("widest", ["wide64"], "text", _ => SqlValue.Text("wide64"));
        Function("rung", ["wide32", "wide64"], "text", _ => SqlValue.Text("wide32,wide64"));
        Function("rung", ["wide64", "wide32"], "text", _ => SqlValue.Text("wide64,wide32"));
        builder.RegisterKernelCast("wide16", "wide32", "int16_to_int32", HostCastContext.Implicit, 1)
            .RegisterKernelCast("wide32", "wide64", "int32_to_int64", HostCastContext.Implicit, 1)
            .RegisterKernelCast("wide16", "wide64", "int16_to_int64", HostCastContext.Implicit, 2)
            .RegisterKernelCast("wide64", "wide16", "int64_to_int16", HostCastContext.Assignment)
            .RegisterKernelCast("twin16", "i32", "int16_to_int32", HostCastContext.Implicit)
            .RegisterKernelCast("twin16", "i64", "int16_to_int64", HostCastContext.Implicit);
        RegisterAggregateExtras(builder);
        builder.RegisterAggregate(Row("ord_sum", ["ord64"], "ord64", "ord64", OrdStep));
        builder.RegisterAggregate(Row("sum", ["ord32"], "ord64", "ord64", OrdStep, ord64.IntValue(0)));
        builder.RegisterAggregate(LaneAggregate("lane_sumsq", ["i64"], "i64", "i64", (state, a) =>
        {
            var acc = state.AsInteger();
            for (var i = 0; i < a[0].Count; i++)
            {
                var v = a[0].Int64[i];
                try { acc = checked(acc + checked(v * v)); }
                catch (OverflowException) { throw Fail(i, SqlStates.NumericValueOutOfRange, "lane_sumsq out of range"); }
            }
            return SqlValue.Integer(acc);
        }, SqlValue.Integer(0)));
        builder.RegisterAggregate(LaneAggregate("hex_xor", ["hex8"], "hex8", "hex8", (state, a) =>
        {
            var acc = state.HostBody!.ToArray(); var n = a[0].Stride;
            for (var i = 0; i < a[0].Bytes.Length; i += n)
                for (var k = 0; k < n; k++) acc[k] ^= a[0].Bytes[i + k];
            return hex8.Value(acc);
        }));
        builder.RegisterAggregate(Row("label_join", ["label"], "label", "text", (state, a) =>
        {
            var acc = state.HostBody!.ToList();
            if (acc.Count > 0) acc.Add((byte)',');
            acc.AddRange(a[0].HostBody!);
            return label.Value(acc.ToArray());
        }, label.Value([]), state => SqlValue.Text("[" + Encoding.UTF8.GetString(state.HostBody!) + "]"), orderDependent: true));
        builder.RegisterAggregate(Row("sum_until_neg", ["i64"], "i64", "i64", (state, a) =>
        {
            var v = a[0].AsInteger();
            if (v < 0) return SqlValue.Null(SqlType.I64);
            try { return SqlValue.Integer(checked(state.AsInteger() + v)); }
            catch (OverflowException) { throw new SqlException(SqlStates.NumericValueOutOfRange, "sum_until_neg out of range"); }
        }, SqlValue.Integer(0)));
        RegisterSignatures(builder);
        RegisterWindows(builder);
        RegisterSets(builder);
        return builder;
    }

    private static long OrdInput(string text)
    {
        if (!text.StartsWith('#')) throw new InputError();
        var rest = text[1..]; var digits = rest.StartsWith('-') ? rest[1..] : rest;
        if (digits.Length == 0 || digits.Any(c => c is < '0' or > '9')) throw new InputError();
        return long.TryParse(rest, NumberStyles.AllowLeadingSign, CultureInfo.InvariantCulture, out var n) ? n : throw new InputError();
    }
    private static string OrdOutput(long value) => "#" + value.ToString(CultureInfo.InvariantCulture);
    private static HostBytesInput HexInput(int n) => text =>
    {
        if (text.Length != 2 * n || text.Any(c => !Uri.IsHexDigit(c))) throw new InputError();
        return Convert.FromHexString(text);
    };
    private static string HexOutput(byte[] body) => Convert.ToHexStringLower(body);
    private static byte[] TextInput(string text) => Encoding.UTF8.GetBytes(text);
    private static string TextOutput(byte[] body) => Encoding.UTF8.GetString(body);
    private static byte[] IcaseKey(byte[] body) => body.Select(c => c is >= (byte)'A' and <= (byte)'Z' ? (byte)(c + ('a' - 'A')) : c).ToArray();
    private static bool FlagInput(string text) => text switch { "yes" => true, "no" => false, _ => throw new InputError() };
    private static byte[] TagInput(string text) => text.Any(c => c is < (char)0x20 or > (char)0x7E) ? throw new InputError() : Encoding.ASCII.GetBytes(text);
    private static int OneModifier(IReadOnlyList<long> mods, long lo, long hi, string message)
        => mods.Count != 1 || mods[0] < lo || mods[0] > hi ? throw new SqlException(SqlStates.InvalidParameterValue, message) : (int)mods[0];
    private static int TagTypmodIn(IReadOnlyList<long> mods) => OneModifier(mods, 1, 255, "length for type tag must be between 1 and 255");
    private static int BoundedTypmodIn(IReadOnlyList<long> mods) => OneModifier(mods, 1, 1000, "length for type bounded must be between 1 and 1000");
    private static int Step64TypmodIn(IReadOnlyList<long> mods) => OneModifier(mods, 1, 1000000, "step for type step64 must be between 1 and 1000000");
    private static int ScaledTypmodIn(IReadOnlyList<long> mods) => OneModifier(mods, 1, 18, "precision for type scaled must be between 1 and 18");
    private static string ParenTypmodOut(int typmod) => "(" + typmod.ToString(CultureInfo.InvariantCulture) + ")";
    private static byte[] TagApply(byte[] body, int n, bool explicitContext)
    {
        if (body.Length <= n) { var output = new byte[n]; body.CopyTo(output, 0); for (var i = body.Length; i < n; i++) output[i] = (byte)' '; return output; }
        if (!explicitContext && body.Skip(n).Any(c => c != ' '))
            throw new SqlException(SqlStates.StringDataRightTruncation, $"value too long for type tag({n})");
        return body[..n];
    }
    private static long ScaledApply(long value, int p, bool explicitContext)
    {
        long limit = 1; for (var i = 0; i < p; i++) limit *= 10;
        if (value <= -limit || value >= limit) throw new SqlException(SqlStates.NumericValueOutOfRange, $"value out of range for type scaled({p})");
        return value;
    }
    private static byte[] BoundedApply(byte[] body, int n, bool explicitContext)
    {
        var text = Encoding.UTF8.GetString(body);
        var runes = text.EnumerateRunes().ToArray();
        if (runes.Length <= n) return body;
        if (!explicitContext) throw new SqlException(SqlStates.StringDataRightTruncation, $"value too long for type bounded({n})");
        return Encoding.UTF8.GetBytes(string.Concat(runes.Take(n).Select(r => r.ToString())));
    }
}
