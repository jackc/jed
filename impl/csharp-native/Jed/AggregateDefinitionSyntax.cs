namespace Jed;

// grammar.md §63. The ordered-set argument split is a property of the
// aggregate, not of its identity for DROP or duplicate detection.
internal sealed partial class Parser
{
    private DefinitionSyntax AggregateDefinition(bool drop, bool replace = false)
    {
        if (replace) throw Errors.Unsupported("CREATE OR REPLACE AGGREGATE");
        var optional = drop && Eat("if"); if (optional) Expect("exists");
        var items = new List<DefinitionSyntax>();
        do
        {
            var name = Name(); Expect("(");
            var arguments = new List<string>(); ushort? direct = null;
            if (Is("basetype") && Peek().Text == "=") throw Errors.Unsupported("old-style CREATE AGGREGATE");
            if (!Eat("*"))
            {
                if (Is(")")) throw Errors.Syntax("zero-argument aggregate requires *");
                do
                {
                    if (Eat("order"))
                    {
                        if (direct is not null) throw Errors.Syntax("duplicate ORDER BY");
                        Expect("by"); direct = checked((ushort)arguments.Count);
                    }
                    if (Peek().Kind is TokenKind.Word or TokenKind.QuotedName && Peek().Text is not ("order" or "precision" or "varying" or "with" or "without")) Name();
                    arguments.Add(TypeName());
                } while (Eat(",") || Is("order"));
            }
            Expect(")");
            if (drop)
            {
                items.Add(new("drop", new CatalogAggregate(name, arguments.ToArray(), "", "", "", 0, null, null, null, null, null, direct), Optional: optional));
                continue;
            }
            Expect("(");
            var options = new Dictionary<string, string>(StringComparer.Ordinal);
            do
            {
                var option = Name();
                if (option is "parallel" or "serialfunc" or "deserialfunc" or "sortop" or "sspace" or "msspace" or "finalfunc_modify" or "mfinalfunc_modify" or "mfinalfunc_extra")
                    throw Errors.Unsupported("aggregate option " + option);
                var flag = option is "hypothetical" or "finalfunc_extra";
                if (!flag) Expect("=");
                var value = option switch
                {
                    "initcond" or "minitcond" => StringLiteral(),
                    "stype" or "mstype" => TypeName(),
                    "kernel" => token.Kind == TokenKind.String ? StringLiteral() : Name(),
                    "sfunc" or "finalfunc" or "msfunc" or "minvfunc" or "mfinalfunc" or "combinefunc" => Name(),
                    "hypothetical" or "finalfunc_extra" => "true",
                    _ => throw Errors.Syntax("unknown aggregate option " + option)
                };
                if (!options.TryAdd(option, value)) throw Errors.Syntax("duplicate aggregate option " + option);
            } while (Eat(","));
            Expect(")");
            string? Get(string key) => options.GetValueOrDefault(key);
            var kernel = Get("kernel");
            var moving = options.Keys.Any(key => key.StartsWith('m'));
            static SqlException Invalid(string message) => new(SqlStates.InvalidFunctionDefinition, message);
            if (kernel is not null && (options.Count > 1 || direct is not null)) throw Invalid("conflicting aggregate kernel options");
            if (kernel is null && (Get("sfunc") is null || Get("stype") is null)) throw Invalid("aggregate needs SFUNC and STYPE");
            if (moving && direct is not null) throw Errors.Unsupported("moving ordered aggregate");
            if (moving && (Get("msfunc") is null || Get("minvfunc") is null || Get("mstype") is null || direct is not null))
                throw Invalid("incomplete or conflicting moving-aggregate options");
            var flags = (byte)((kernel is null ? 0 : 128) | (Get("initcond") is null ? 0 : 1) | (moving ? 2 : 0) |
                (Get("minitcond") is null ? 0 : 4) | (Get("combinefunc") is null ? 0 : 8) | (direct is null ? 0 : 16) |
                (Get("hypothetical") is null ? 0 : 32) | (Get("finalfunc_extra") is null ? 0 : 64));
            return new("create", new CatalogAggregate(name, arguments.ToArray(), Get("sfunc") ?? "", Get("stype") ?? "", Get("finalfunc") ?? "",
                flags, kernel, Get("initcond"), moving ? [Get("msfunc")!, Get("minvfunc")!, Get("mstype")!, Get("mfinalfunc") ?? ""] : null,
                Get("minitcond"), Get("combinefunc"), direct));
        } while (Eat(","));
        var cascade = Eat("cascade"); if (!cascade) Eat("restrict");
        return items[0] with { Cascade = cascade, More = items.Skip(1).ToArray() };
    }
}
