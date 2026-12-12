namespace Jed.HostExtensions;

/// <summary>
/// The inet example host extension (host-types.md §11): PostgreSQL's inet and cidr, built only on
/// the host-type surface. Register it before opening a database that uses it.
/// </summary>
public static class Inet
{
    public const string ComponentId = "jed.example/inet";

    public static DatabaseEnvironmentBuilder Register(DatabaseEnvironmentBuilder builder)
    {
        ArgumentNullException.ThrowIfNull(builder);
        var inet = HostType.Varbytes("inet", ComponentId, text => Input(text, false), body => InetCodec.Output(body, false))
            .WithCategory('I').Preferred();
        var cidr = HostType.Varbytes("cidr", ComponentId, text => Input(text, true), body => InetCodec.Output(body, true))
            .WithCategory('I');
        builder.RegisterType(inet).RegisterType(cidr);
        var i = inet.Type; var c = cidr.Type;
        void Function(string name, SqlType[] args, SqlType result, Func<IReadOnlyList<SqlValue>, SqlValue> kernel)
        {
            var id = $"{ComponentId}/{name}({string.Join(",", args.Select(a => a.Name()))})";
            builder.RegisterFunction(new HostFunction(name, args, result, arguments => Guard(() => kernel(arguments)))
            { Volatility = FunctionVolatility.Immutable, CrossCoreDeterministic = true, ComponentId = id });
        }
        static byte[] B(SqlValue value) => value.HostBody!;
        foreach (var (type, isCidr) in new[] { (i, false), (c, true) })
        {
            Function("abbrev", [type], SqlType.Text, a => SqlValue.Text(InetCodec.Abbrev(B(a[0]), isCidr)));
            Function("text", [type], SqlType.Text, a => SqlValue.Text(InetCodec.Text(B(a[0]))));
            var self = isCidr ? cidr : inet;
            Function("set_masklen", [type, SqlType.I32], type, a => self.Value(InetCodec.SetMasklen(B(a[0]), a[1].AsInteger(), isCidr)));
        }
        Function("broadcast", [i], i, a => inet.Value(InetCodec.Broadcast(B(a[0]))));
        Function("family", [i], SqlType.I32, a => SqlValue.Integer(InetCodec.Family(B(a[0])), SqlType.I32));
        Function("host", [i], SqlType.Text, a => SqlValue.Text(InetCodec.Host(B(a[0]))));
        Function("hostmask", [i], i, a => inet.Value(InetCodec.Hostmask(B(a[0]))));
        Function("netmask", [i], i, a => inet.Value(InetCodec.Netmask(B(a[0]))));
        Function("masklen", [i], SqlType.I32, a => SqlValue.Integer(InetCodec.Masklen(B(a[0])), SqlType.I32));
        Function("network", [i], c, a => cidr.Value(InetCodec.Network(B(a[0]))));
        Function("inet_merge", [i, i], c, a => cidr.Value(InetCodec.InetMerge(B(a[0]), B(a[1]))));
        Function("inet_same_family", [i, i], SqlType.Boolean, a => SqlValue.Boolean(InetCodec.InetSameFamily(B(a[0]), B(a[1]))));
        Function("cidr", [i], c, a => cidr.Value(InetCodec.Cidr(B(a[0]))));
        Function("inet", [c], i, a => inet.Value(InetCodec.Inet(B(a[0]))));
        var networkOps = new (string Symbol, string Function, Func<byte[], byte[], bool> Op)[]
        {
            ("<<", "network_sub", InetCodec.NetworkSub), ("<<=", "network_subeq", InetCodec.NetworkSubeq),
            (">>", "network_sup", InetCodec.NetworkSup), (">>=", "network_supeq", InetCodec.NetworkSupeq),
            ("&&", "network_overlap", InetCodec.NetworkOverlap),
        };
        foreach (var l in new[] { i, c })
            foreach (var r in new[] { i, c })
                foreach (var (_, name, op) in networkOps)
                    Function(name, [l, r], SqlType.Boolean, a => SqlValue.Boolean(op(B(a[0]), B(a[1]))));
        Function("inetpl", [i, SqlType.I64], i, a => inet.Value(InetCodec.Inetpl(B(a[0]), a[1].AsInteger())));
        Function("int8pl_inet", [SqlType.I64, i], i, a => inet.Value(InetCodec.Inetpl(B(a[1]), a[0].AsInteger())));
        Function("inetmi_int8", [i, SqlType.I64], i, a => inet.Value(InetCodec.InetmiInt8(B(a[0]), a[1].AsInteger())));
        Function("inetmi", [i, i], SqlType.I64, a => SqlValue.Integer(InetCodec.Inetmi(B(a[0]), B(a[1]))));
        builder.RegisterCast("cidr", "inet", "inet", HostCastContext.Implicit)
            .RegisterCast("inet", "cidr", "cidr", HostCastContext.Assignment)
            .RegisterCast("inet", "text", "text", HostCastContext.Explicit)
            .RegisterCast("cidr", "text", "text", HostCastContext.Explicit);
        foreach (var (l, r) in new[] { ("inet", "inet"), ("cidr", "inet"), ("inet", "cidr"), ("cidr", "cidr") })
            foreach (var (symbol, name, _) in networkOps)
                builder.RegisterOperator(symbol, name, l, r, commutator: symbol switch
                {
                    "<<" => ">>", ">>" => "<<", "<<=" => ">>=", ">>=" => "<<=", _ => symbol
                });
        builder.RegisterOperator("+", "inetpl", "inet", "i64").RegisterOperator("+", "int8pl_inet", "i64", "inet")
            .RegisterOperator("-", "inetmi_int8", "inet", "i64").RegisterOperator("-", "inetmi", "inet", "inet");
        var operators = new[] { i, c }.SelectMany(right => networkOps.Select(op => (op.Symbol, right))).ToArray();
        foreach (var type in new[] { "inet", "cidr" })
            builder.RegisterGistOpclass(type, new HostGistOpclass
            {
                Name = "inet_ops", CanonicalUnion = true, Operators = operators, LeafKey = InetCodec.LeafKey, Union = InetCodec.Union,
                Consistent = (bound, _, query) => InetCodec.Consistent(bound, query.HostBody!),
            });
        return builder;
    }

    private static byte[] Input(string text, bool isCidr)
    {
        try { return InetCodec.Input(text, isCidr); }
        catch (InetInputException error) { throw new SqlException(SqlStates.InvalidTextRepresentation, error.Message); }
    }
    private static SqlValue Guard(Func<SqlValue> body)
    {
        try { return body(); }
        catch (InetFunctionException error) { throw new SqlException(error.SqlState, error.Message); }
    }
}
