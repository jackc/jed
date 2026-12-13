namespace Jed;

// builtin-registration.md D12: LANGUAGE internal names an already registered
// kernel. The SQL definition records its signature and verifies any stated facts.
internal sealed record DefinitionSyntax(string Operation, CatalogDefinition Definition, bool Replace = false,
    bool Optional = false, bool Cascade = false, string? Rename = null, bool Signature = true,
    DefinitionSyntax[]? More = null, FunctionVolatility? Volatility = null, bool? Strict = null,
    bool? Traps = null, long? Cost = null, long? Rows = null, string[]? FunctionTypes = null) : StatementSyntax;

internal sealed partial class Parser
{
    private CatalogParameter[] DefinitionParameters(bool defaults)
    {
        Expect("(");
        var result = new List<CatalogParameter>();
        if (!Eat(")"))
        {
            do
            {
                if (Is("out") || Is("inout")) throw Errors.Unsupported("output parameters");
                Eat("in"); var variadic = Eat("variadic");
                var named = Peek().Kind is TokenKind.Word or TokenKind.QuotedName &&
                    Peek().Text is not ("default" or "precision" or "varying" or "with" or "without" or "order");
                var label = named ? Name() : null;
                var type = TypeName();
                var value = defaults && (Eat("default") || Eat("=")) ? CapturedExpression().Text : null;
                if (result.Count != 0 && result[^1].Variadic) throw new SqlException("42P13", "VARIADIC parameter must be last");
                result.Add(new(type, label, value, variadic));
            } while (Eat(","));
            Expect(")");
        }
        return result.ToArray();
    }

    private DefinitionSyntax DefineFunction(bool replace)
    {
        var name = Name();
        var parameters = DefinitionParameters(true);
        Expect("returns");
        byte returns = 0;
        var columns = new List<(string Name, string Type)>();
        var result = "";
        if (Eat("table"))
        {
            Expect("("); returns = 2;
            do { columns.Add((Name(), TypeName())); } while (Eat(","));
            Expect(")");
        }
        else
        {
            if (Eat("setof")) returns = 1;
            result = TypeName();
        }
        string? kernel = null;
        var language = false;
        FunctionVolatility? volatility = null;
        bool? strict = null, traps = null;
        long? cost = null, rows = null;
        static SqlException Duplicate() => Errors.Syntax("conflicting or redundant function options");
        long Count()
        {
            if (token.Kind != TokenKind.Integer || !long.TryParse(Take().Text, out var n)) throw Errors.Syntax("expected integer");
            return n;
        }
        while (token.Kind != TokenKind.End && !Is(";"))
        {
            if (Eat("language")) { if (language) throw Duplicate(); Expect("internal"); language = true; }
            else if (Eat("as")) { if (kernel is not null) throw Duplicate(); kernel = StringLiteral(); }
            else if (Eat("window"))
            {
                if (returns == 3) throw Duplicate();
                if (returns != 0) throw new SqlException(SqlStates.InvalidFunctionDefinition, "window function cannot return a set");
                returns = 3;
            }
            else if (Is("immutable") || Is("stable") || Is("volatile"))
            {
                if (volatility is not null) throw Duplicate();
                volatility = Take().Text switch { "immutable" => FunctionVolatility.Immutable, "stable" => FunctionVolatility.Stable, _ => FunctionVolatility.Volatile };
            }
            else if (Is("returns") || Is("strict") || Is("called"))
            {
                if (strict is not null) throw Duplicate();
                if (Eat("strict")) strict = true;
                else
                {
                    strict = Eat("returns"); if (strict.Value) Expect("null"); else Expect("called");
                    Expect("on"); Expect("null"); Expect("input");
                }
            }
            else if (Is("not") || Is("leakproof"))
            {
                if (traps is not null) throw Duplicate();
                traps = Eat("not"); Expect("leakproof");
            }
            else if (Eat("cost")) { if (cost is not null) throw Duplicate(); cost = Count(); }
            else if (Eat("rows")) { if (rows is not null) throw Duplicate(); rows = Eat("-") ? -Count() : Count(); }
            else if (Is("security") || Is("parallel") || Is("support") || Is("set")) throw Errors.Unsupported("function option " + token.Text);
            else throw Errors.Syntax("unexpected function option");
        }
        if (!language || kernel is null) throw new SqlException(SqlStates.InvalidFunctionDefinition, "LANGUAGE internal and AS are required");
        return new("create", new CatalogFunction(name, parameters, result, returns, columns.ToArray(), kernel, 0), replace,
            Volatility: volatility, Strict: strict, Traps: traps, Cost: cost, Rows: rows);
    }

    private DefinitionSyntax ChangeFunction(bool drop)
    {
        var optional = Eat("if"); if (optional) Expect("exists");
        var items = new List<DefinitionSyntax>();
        do
        {
            var name = Name(); var signature = Is("(");
            var parameters = signature ? DefinitionParameters(false) : [];
            items.Add(new(drop ? "drop" : "alter", new CatalogFunction(name, parameters, "", 0, [], "", 0), Optional: optional, Signature: signature));
        } while (drop && Eat(","));
        if (!drop)
        {
            if (!Eat("rename")) throw Errors.Unsupported("ALTER FUNCTION action");
            Expect("to"); return items[0] with { Rename = Name() };
        }
        var cascade = Eat("cascade"); if (!cascade) Eat("restrict");
        return items[0] with { Cascade = cascade, More = items.Skip(1).ToArray() };
    }
}
