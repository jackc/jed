namespace Jed;

internal sealed partial class Parser
{
    private string OperatorSymbol()
    {
        if (token.Kind != TokenKind.Symbol || !Lexer.OperatorSymbol(token.Text) || Is("=>")) throw Errors.Syntax("expected operator symbol");
        return Take().Text;
    }
    private DefinitionSyntax DefineOperator()
    {
        if (Is("class") || Is("family")) throw Errors.Unsupported("operator class or family");
        var symbol = OperatorSymbol(); Expect("(");
        var function = ""; var left = ""; var right = ""; var commutator = ""; var negator = "";
        byte selectivity = 0;
        var seen = new HashSet<string>(StringComparer.Ordinal);
        do
        {
            var option = Name();
            if (option is "hashes" or "merges" or "join") throw Errors.Unsupported("operator option " + option);
            if (option == "procedure") option = "function";
            if (!seen.Add(option)) throw Errors.Syntax("duplicate operator option");
            Expect("=");
            switch (option)
            {
                case "leftarg": left = TypeName(); break;
                case "rightarg": right = TypeName(); break;
                case "function": function = Name(); break;
                case "commutator": commutator = OperatorSymbol(); break;
                case "negator": negator = OperatorSymbol(); break;
                case "restrict":
                    selectivity = Name() switch { "opaque" => 0, "match" => 1, "matching" => 2,
                        _ => throw new SqlException(SqlStates.InvalidParameterValue, "invalid selectivity class") };
                    break;
                default: throw Errors.Syntax("unknown operator option " + option);
            }
        } while (Eat(","));
        Expect(")");
        if (right.Length == 0 || function.Length == 0) throw new SqlException(SqlStates.InvalidFunctionDefinition, "FUNCTION and RIGHTARG are required");
        return new("create", new CatalogOperator(symbol, left, right, function, commutator, negator, selectivity));
    }
    private DefinitionSyntax DropOperator()
    {
        var optional = Eat("if"); if (optional) Expect("exists");
        var items = new List<DefinitionSyntax>();
        do
        {
            var symbol = OperatorSymbol(); Expect("(");
            var left = Eat("none") ? "" : TypeName(); Expect(",");
            var right = TypeName(); Expect(")");
            items.Add(new("drop", new CatalogOperator(symbol, left, right, "", "", "", 0), Optional: optional));
        } while (Eat(","));
        var cascade = Eat("cascade"); if (!cascade) Eat("restrict");
        return items[0] with { Cascade = cascade, More = items.Skip(1).ToArray() };
    }
    private DefinitionSyntax CastDefinition(bool drop)
    {
        var optional = drop && Eat("if"); if (optional) Expect("exists");
        Expect("("); var source = TypeName(); Expect("as"); var target = TypeName(); Expect(")");
        if (drop)
        {
            var cascade = Eat("cascade"); if (!cascade) Eat("restrict");
            return new("drop", new CatalogCast(source, target, "", 0), Optional: optional, Cascade: cascade);
        }
        if (Eat("without")) throw Errors.Unsupported("WITHOUT FUNCTION cast");
        Expect("with"); if (Eat("inout")) throw Errors.Unsupported("WITH INOUT cast");
        Expect("function"); var function = Name();
        string[]? types = null;
        if (Is("(")) types = DefinitionParameters(false).Select(parameter => parameter.Type).ToArray();
        byte context = 0;
        if (Eat("as"))
        {
            if (Eat("implicit")) context = 2;
            else { Expect("assignment"); context = 1; }
        }
        return new("create", new CatalogCast(source, target, function, context), FunctionTypes: types);
    }
}

