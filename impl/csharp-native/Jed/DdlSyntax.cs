namespace Jed;

internal sealed record CreateTypeSyntax(string Name, ColumnSyntax[] Fields) : StatementSyntax;
internal sealed record DropTypeSyntax(string Name, bool IfExists, bool Cascade) : StatementSyntax
{
    internal string[]? More { get; init; }
    internal bool Domain { get; init; }
}
internal sealed record CreateEnumSyntax(string Name, string[] Labels) : StatementSyntax;
// domain.md §1, §5.
internal sealed record DomainConstraintSyntax(string? Name, bool NotNull, Expression? Check, string? CheckText, bool NotValid = false);
internal sealed record CreateDomainSyntax(string Name, string Base, string? Collation, Expression? Default, string? DefaultText, DomainConstraintSyntax[] Constraints) : StatementSyntax;
internal sealed record AlterDomainSyntax(string Name, string Action, string? Constraint = null, DomainConstraintSyntax? Added = null,
    Expression? Default = null, string? DefaultText = null, bool IfExists = false, string? NewName = null) : StatementSyntax;
internal sealed record AlterEnumSyntax(string Name, string Label, bool IfNotExists, string? Neighbor, bool Before) : StatementSyntax;

internal sealed record ConstraintSyntax(string Kind, string? Name, string[] Columns, Expression? Expression = null,
    string? Text = null, string? Parent = null, string[]? ParentColumns = null, byte OnDelete = 0, byte OnUpdate = 0, bool MatchFull = false, ExclusionSyntax? Exclusion = null);
internal sealed record ExclusionSyntax(string Method, Expression[] Elements, string[] Operators, string?[] Opclasses, Expression? Predicate, string? PredicateText);
internal sealed record IndexKeySyntax(Expression Expression, string Text, byte Options, bool Ordered = false)
{
    // host-types.md §7.3: an optional operator-class name after the key.
    internal string? Opclass { get; init; }
}
internal sealed record CreateIndexSyntax(string? Name, string Table, IndexKeySyntax[] Keys, bool Unique, bool IfNotExists,
    string Method, Expression? Predicate = null, string? PredicateText = null) : StatementSyntax
{
    // attached-databases.md §3: an attachment's index names are its own namespace.
    internal bool Attached { get; init; }
}
internal sealed record DropIndexSyntax(string Name, bool IfExists, bool Cascade) : StatementSyntax;
internal sealed record AlterBatchSyntax(AlterTableSyntax[] Actions) : StatementSyntax;
internal sealed record AlterTableSyntax(string Table, string Operation, string? Column = null, string? Name = null,
    Expression? Expression = null, string? Text = null, ColumnSyntax? Definition = null, ConstraintSyntax? Constraint = null,
    bool IfExists = false, bool Cascade = false, ConstraintSyntax[]? AddedConstraints = null, SequenceOptions? Sequence = null, bool TableIfExists = false) : StatementSyntax;

internal sealed partial class Parser
{
    internal static Expression ParseExpression(string text)
    {
        var parser = new Parser(text); var expression = parser.Expr();
        if (parser.token.Kind != TokenKind.End) throw Errors.Syntax("unexpected token after expression");
        return expression;
    }
    // format.md "Check-expression text": the canonical token rendering of a stored expression.
    internal static (Expression Expression, string Text) CanonicalExpression(string text)
    {
        var parser = new Parser(text); var captured = parser.CapturedExpression();
        if (parser.token.Kind != TokenKind.End) throw Errors.Syntax("unexpected token after expression");
        return captured;
    }
    private (Expression Expression, string Text) CapturedExpression()
    {
        var previous = capturedTokens; var capture = new List<Token>(); capturedTokens = capture;
        try { var expression = Expr(); return (expression, string.Join(' ', capture.Select(RenderToken))); }
        catch (SqlException error) when (error.SqlState == SqlStates.SyntaxError && capture.Any(token => token.Kind == TokenKind.Word && token.Text == "select"))
        { throw Errors.Unsupported("subquery in stored expression"); }
        finally { capturedTokens = previous; previous?.AddRange(capture); }
    }
    internal static string RenderToken(Token token) => token.Kind switch
    {
        TokenKind.QuotedName => "\"" + token.Text.Replace("\"", "\"\"", StringComparison.Ordinal) + "\"",
        TokenKind.String => "'" + token.Text.Replace("'", "''", StringComparison.Ordinal) + "'",
        TokenKind.Parameter => "$" + token.Text,
        TokenKind.Integer => token.Text.TrimStart('0') is { Length: > 0 } integer ? integer : "0",
        TokenKind.Decimal => RenderDecimal(token.Text),
        _ => token.Text == "!=" ? "<>" : token.Text
    };
    private static string RenderDecimal(string text)
    {
        var value = ExactDecimal.Parse(text).ToString();
        if (!value.Contains('.')) value += ".";
        return value.StartsWith("0.", StringComparison.Ordinal) ? value[1..] : value;
    }
    private string[] ColumnNames()
    {
        Expect("("); var result = new List<string>(); do { result.Add(Name()); } while (Eat(",")); Expect(")"); return result.ToArray();
    }
    private StatementSyntax CreateDefinition()
    {
        var replaceView = Eat("or"); if (replaceView) Expect("replace");
        if (Eat("unlogged")) throw Errors.Unsupported(Is("materialized") ? "materialized views cannot be unlogged" : "unlogged tables");
        var temporary = Eat("temp") || Eat("temporary");
        if (temporary && !Is("table") && !Is("view") && !Is("recursive")) throw Errors.Syntax("expected TABLE or VIEW after TEMP");
        if (Is("materialized") && Peek().Text == "view")
        {
            if (replaceView) throw Errors.Syntax("CREATE OR REPLACE MATERIALIZED VIEW is not supported");
            Take(); Expect("view"); return CreateMatview();
        }
        var recursiveView = Eat("recursive");
        if (Eat("view")) return CreateView(replaceView, temporary, recursiveView);
        if (Eat("aggregate")) return AggregateDefinition(false, replaceView);
        if (Eat("function")) return DefineFunction(replaceView);
        if (recursiveView) throw Errors.Syntax("expected VIEW after RECURSIVE");
        if (replaceView) throw Errors.Syntax("expected VIEW");
        if (Eat("operator")) return DefineOperator();
        if (Eat("cast")) return CastDefinition(false);
        if (Eat("sequence")) return CreateSequence();
        if (Eat("domain")) return CreateDomain();
        if (Eat("type"))
        {
            var name = QualifiedName(); Expect("as");
            if (Eat("enum"))
            {
                Expect("("); var labels = new List<string>();
                if (!Is(")")) do { labels.Add(StringLiteral()); } while (Eat(","));
                Expect(")"); return new CreateEnumSyntax(name, labels.ToArray());
            }
            Expect("("); var fields = new List<ColumnSyntax>();
            do
            {
                var field = Name(); var type = TypeName(); var notNull = Eat("not"); if (notNull) Expect("null");
                fields.Add(new(field, type, notNull, false, null));
            } while (Eat(","));
            Expect(")"); return new CreateTypeSyntax(name, fields.ToArray());
        }
        var unique = Eat("unique");
        if (Eat("index"))
        {
            var optional = Is("if") && Peek().Text == "not" && Eat("if"); if (optional) { Expect("not"); Expect("exists"); }
            var name = Is("on") && (Peek().Text != "on" || Peek(2).Text is "(" or "using") ? null : QualifiedName(); if (optional && name is null) throw Errors.Syntax("IF NOT EXISTS requires an index name");
            Expect("on"); var table = QualifiedName(); var method = Eat("using") ? Name() : "btree";
            Expect("("); var keys = new List<IndexKeySyntax>();
            do
            {
                // The outer parentheses delimit an index element. Its persisted
                // expression starts at the first token inside them.
                var parenthesized = Eat("("); var (expression, text) = CapturedExpression();
                if (parenthesized) Expect(")");
                if (!parenthesized && expression.Op is not ("name" or "call" or "collate")) throw Errors.Syntax("index expression requires parentheses");
                string? opclass = null;
                if (token.Kind is TokenKind.Word or TokenKind.QuotedName && !(token.Kind == TokenKind.Word && token.Text is "asc" or "desc" or "nulls")) opclass = Name();
                var descending = Eat("desc"); var ordered = descending || Eat("asc");
                var first = descending;
                if (Eat("nulls")) { ordered = true; if (Eat("first")) first = true; else { Expect("last"); first = false; } }
                keys.Add(new(expression, text, (byte)((descending ? 1 : 0) | (first ? 2 : 0)), ordered) { Opclass = opclass });
            } while (Eat(","));
            Expect(")"); Expression? predicate = null; string? predicateText = null;
            if (Eat("where")) (predicate, predicateText) = CapturedExpression();
            return new CreateIndexSyntax(name, table, keys.ToArray(), unique, optional, method, predicate, predicateText);
        }
        if (unique) throw Errors.Syntax("expected INDEX after UNIQUE");
        Expect("table"); var ifAbsent = Is("if") && Peek().Text == "not" && Eat("if"); if (ifAbsent) { Expect("not"); Expect("exists"); }
        var tableName = QualifiedName();
        temporary |= DatabaseDomains.Name(tableName).Domain == "temp";
        if (Is("as") || Is("on")) return TableAs(tableName, null, ifAbsent, temporary);
        Expect("(");
        if (token.Kind is TokenKind.Word or TokenKind.QuotedName && Peek().Text is "," or ")")
        {
            var aliases = new List<string>(); do { aliases.Add(Name()); } while (Eat(",")); Expect(")");
            return TableAs(tableName, aliases.ToArray(), ifAbsent, temporary);
        }
        var columns = new List<ColumnSyntax>(); var constraints = new List<ConstraintSyntax>();
        do
        {
            if (IsTableConstraint()) constraints.Add(ReadConstraint(null));
            else columns.Add(ColumnDefinition(constraints));
        } while (Eat(","));
        Expect(")");
        return new CreateTableSyntax(tableName, columns.ToArray(), [], ifAbsent, constraints.ToArray(), temporary, OnCommit(temporary));
    }
    private byte OnCommit(bool temporary)
    {
        if (!Eat("on")) return 0;
        Expect("commit");
        var prefix = temporary ? 0 : 128;
        if (Eat("drop")) return (byte)(prefix | 2);
        if (Eat("delete")) { Expect("rows"); return (byte)(prefix | 1); }
        Expect("preserve"); Expect("rows"); return (byte)prefix;
    }
    private bool IsTableConstraint() => Is("constraint") && Peek(2).Text is "check" or "unique" or "primary" or "foreign" or "exclude" || Is("primary") && Peek().Text == "key" || Is("unique") && Peek().Text == "(" ||
        Is("check") && Peek().Text == "(" || Is("foreign") && Peek().Text == "key" || Is("exclude") && Peek().Text is "(" or "using";
    private ColumnSyntax ColumnDefinition(List<ConstraintSyntax> constraints)
    {
        var name = Name(); var type = TypeName(); var notNull = false; var primary = false;
        Expression? value = null; string? defaultText = null; var identity = false; var always = false; SequenceOptions? sequence = null; string? collation = null;
        Expression? generated = null; string? generatedText = null; var generatedVirtual = false;
        while (true)
        {
            if (Eat("collate")) { if (collation is not null) throw Errors.Syntax("multiple column collations"); collation = Name(); }
            else if (Eat("not")) { Expect("null"); notNull = true; }
            else if (Eat("null")) { }
            else if (Eat("default"))
            {
                if (generated is not null) throw Errors.Syntax($"both default and generation expression specified for column \"{name}\"");
                if (value is not null || identity) throw Errors.Syntax("multiple column defaults");
                (value, defaultText) = CapturedExpression();
            }
            else if (Eat("generated"))
            {
                var generatedAlways = Eat("always"); if (!generatedAlways) { Expect("by"); Expect("default"); }
                Expect("as");
                if (Is("("))
                {
                    // generated-columns.md §1: GENERATED ALWAYS AS (expr) STORED.
                    if (!generatedAlways) throw Errors.Syntax("for a generated column, GENERATED ALWAYS must be specified");
                    Expect("("); var (expression, text) = CapturedExpression(); Expect(")");
                    // §1: the bare form is VIRTUAL, PostgreSQL 18's default.
                    var isVirtual = !Eat("stored"); if (isVirtual) Eat("virtual");
                    generatedVirtual = isVirtual;
                    if (generated is not null) throw Errors.Syntax($"multiple generation clauses specified for column \"{name}\"");
                    if (value is not null) throw Errors.Syntax($"both default and generation expression specified for column \"{name}\"");
                    if (identity) throw Errors.Syntax($"both identity and generation expression specified for column \"{name}\"");
                    generated = expression; generatedText = text;
                    continue;
                }
                if (generated is not null) throw Errors.Syntax($"both identity and generation expression specified for column \"{name}\"");
                if (identity || value is not null) throw Errors.Syntax("multiple column defaults or identities");
                identity = true; always = generatedAlways;
                Expect("identity");
                if (Eat("(")) { sequence = ReadSequenceOptions(false, true); Expect(")"); }
            }
            else if (Is("primary"))
            {
                Expect("primary"); Expect("key"); if (!primary) constraints.Add(new("primary", null, [name])); primary = true; notNull = true;
            }
            else if (Is("check") || Is("unique") || Is("constraint") || Is("references")) constraints.Add(ReadConstraint(name));
            else break;
        }
        return new(name, type, notNull, false, value, defaultText, identity, always, sequence, collation) { Generated = generated, GeneratedText = generatedText, GeneratedVirtual = generatedVirtual };
    }
    private ConstraintSyntax ReadConstraint(string? column)
    {
        var name = Eat("constraint") ? Name() : null;
        if (Eat("exclude"))
        {
            var method = Eat("using") ? Name() : "btree";
            Expect("("); var elements = new List<Expression>(); var operators = new List<string>(); var opclasses = new List<string?>();
            do
            {
                elements.Add(Expr()); opclasses.Add(Is("with") ? null : Name()); Expect("with");
                if (token.Kind != TokenKind.Symbol) throw Errors.Syntax("expected exclusion operator");
                operators.Add(Take().Text);
            } while (Eat(","));
            Expect(")"); Expression? predicate = null; string? text = null;
            if (Eat("where")) { Expect("("); (predicate, text) = CapturedExpression(); Expect(")"); }
            return new("exclude", name, elements.Select(element => element.Text).ToArray(), Exclusion: new(method, elements.ToArray(), operators.ToArray(), opclasses.ToArray(), predicate, text));
        }
        if (Eat("check"))
        {
            Expect("("); var (expression, text) = CapturedExpression(); Expect(")");
            return new("check", name, column is null ? [] : [column], expression, text);
        }
        if (Eat("primary")) { Expect("key"); return new("primary", name, column is null ? ColumnNames() : [column]); }
        if (Eat("unique")) return new("unique", name, column is null ? ColumnNames() : [column]);
        var local = column is null ? ReadForeignColumns() : new[] { column };
        Expect("references"); var parent = QualifiedName(); var remote = Is("(") ? ColumnNames() : null;
        byte delete = 0, update = 0; var full = false; var sawDelete = false; var sawUpdate = false;
        if (Eat("match")) { if (Eat("partial")) throw Errors.Unsupported("MATCH PARTIAL"); if (Eat("full")) full = true; else Expect("simple"); }
        while (Eat("on"))
        {
            var deleting = Eat("delete"); if (!deleting) Expect("update");
            if (deleting ? sawDelete : sawUpdate) throw Errors.Syntax("duplicate referential action");
            var action = ReferentialAction();
            if (deleting) { delete = action; sawDelete = true; } else { update = action; sawUpdate = true; }
        }
        return new("foreign", name, local, Parent: parent, ParentColumns: remote, OnDelete: delete, OnUpdate: update, MatchFull: full);
    }
    private string[] ReadForeignColumns() { Expect("foreign"); Expect("key"); return ColumnNames(); }
    private byte ReferentialAction()
    {
        if (Eat("no")) { Expect("action"); return 0; }
        if (Eat("restrict")) return 1;
        if (Eat("cascade")) return 2;
        Expect("set"); if (Eat("null")) return 3; Expect("default"); return 4;
    }
    private string StringLiteral()
    {
        if (token.Kind != TokenKind.String) throw Errors.Syntax("expected string literal");
        return Take().Text;
    }
    private DomainConstraintSyntax? DomainConstraint(bool alter)
    {
        string? name = null;
        if (Eat("constraint")) name = Name();
        if (Eat("not"))
        {
            Expect("null");
            if (alter && Is("not") && Peek().Text == "valid") throw Errors.Unsupported("NOT NULL constraints cannot be marked NOT VALID");
            return new(name, true, null, null);
        }
        if (Eat("check"))
        {
            Expect("("); var (expression, text) = CapturedExpression(); Expect(")");
            var notValid = false;
            if (Is("not") && Peek().Text == "valid")
            {
                if (!alter) throw Errors.Syntax("CHECK constraints for domains cannot be marked NOT VALID");
                Eat("not"); Expect("valid"); notValid = true;
            }
            return new(name, false, expression, text, notValid);
        }
        if (name is not null) throw Errors.Syntax("expected domain constraint");
        return null;
    }
    private StatementSyntax CreateDomain()
    {
        var name = QualifiedName(); Eat("as"); var baseType = TypeName();
        string? collation = null; Expression? value = null; string? defaultText = null;
        var constraints = new List<DomainConstraintSyntax>(); bool sawNull = false;
        while (true)
        {
            if (Eat("collate")) { if (collation is not null) throw Errors.Syntax("multiple COLLATE clauses not allowed"); collation = Name(); }
            else if (Eat("default"))
            {
                if (value is not null) throw Errors.Syntax("multiple default expressions");
                (value, defaultText) = CapturedExpression();
            }
            else if (Is("null") || Is("constraint") && Peek(2).Text == "null") { if (Eat("constraint")) Name(); Expect("null"); sawNull = true; }
            else if (DomainConstraint(false) is { } constraint)
            {
                if (constraint.NotNull && constraints.Any(item => item.NotNull)) throw new SqlException(SqlStates.InvalidObjectDefinition, "redundant NOT NULL constraint definition");
                constraints.Add(constraint);
            }
            else break;
            if (sawNull && constraints.Any(item => item.NotNull)) throw Errors.Syntax("conflicting NULL/NOT NULL constraints");
        }
        return new CreateDomainSyntax(name, baseType, collation, value, defaultText, constraints.ToArray());
    }
    private StatementSyntax AlterDomain()
    {
        var name = QualifiedName();
        if (Eat("add"))
        {
            var constraint = DomainConstraint(true) ?? throw Errors.Syntax("expected domain constraint");
            return new AlterDomainSyntax(name, "add", Added: constraint);
        }
        if (Eat("validate")) { Expect("constraint"); return new AlterDomainSyntax(name, "validate", Name()); }
        if (Eat("drop"))
        {
            if (Eat("default")) return new AlterDomainSyntax(name, "drop_default");
            if (Eat("not")) { Expect("null"); return new AlterDomainSyntax(name, "drop_not_null"); }
            Expect("constraint"); var ifExists = Is("if") && Peek().Text == "exists" && Eat("if"); if (ifExists) Expect("exists");
            var constraint = Name(); if (!Eat("cascade")) Eat("restrict");
            return new AlterDomainSyntax(name, "drop_constraint", constraint, IfExists: ifExists);
        }
        if (Eat("set"))
        {
            if (Eat("default")) { var (expression, text) = CapturedExpression(); return new AlterDomainSyntax(name, "set_default", Default: expression, DefaultText: text); }
            if (Eat("not")) { Expect("null"); return new AlterDomainSyntax(name, "add", Added: new(null, true, null, null)); }
            throw Errors.Unsupported("this ALTER DOMAIN form");
        }
        if (Eat("rename"))
        {
            if (Eat("constraint")) { var from = Name(); Expect("to"); return new AlterDomainSyntax(name, "rename_constraint", from, NewName: Name()); }
            Expect("to"); return new AlterDomainSyntax(name, "rename", NewName: QualifiedName());
        }
        throw Errors.Unsupported("this ALTER DOMAIN form");
    }
    private StatementSyntax AlterDefinition()
    {
        if (Eat("aggregate")) throw Errors.Unsupported("ALTER AGGREGATE");
        if (Eat("operator")) throw Errors.Unsupported("ALTER OPERATOR");
        if (Eat("function")) return ChangeFunction(false);
        if (Eat("domain")) return AlterDomain();
        if (Eat("type"))
        {
            var typeName = QualifiedName();
            if (!Eat("add")) throw Errors.Unsupported("this ALTER TYPE form");
            Expect("value"); var ifNotExists = Is("if") && Eat("if"); if (ifNotExists) { Expect("not"); Expect("exists"); }
            var label = StringLiteral(); string? neighbor = null; var before = false;
            if (Eat("before")) { before = true; neighbor = StringLiteral(); }
            else if (Eat("after")) neighbor = StringLiteral();
            return new AlterEnumSyntax(typeName, label, ifNotExists, neighbor, before);
        }
        if (Eat("view")) return AlterView();
        if (Is("materialized") && Peek().Text == "view") { Take(); Take(); return AlterView(true); }
        if (Eat("sequence")) return AlterSequence();
        Expect("table"); var optional = Is("if") && Peek().Text == "exists" && Eat("if"); if (optional) Expect("exists");
        var table = QualifiedName();
        var actions = new List<AlterTableSyntax> { AlterAction(table) with { TableIfExists = optional } };
        if (actions[0].Operation.StartsWith("rename", StringComparison.Ordinal)) return actions[0];
        while (Eat(",")) actions.Add(AlterAction(table) with { TableIfExists = optional });
        return actions.Count == 1 ? actions[0] : new AlterBatchSyntax(actions.ToArray());
    }
    private AlterTableSyntax AlterAction(string table)
    {
        if (Eat("rename"))
        {
            if (Eat("to")) return new AlterTableSyntax(table, "rename", Name: Name());
            var constraint = Eat("constraint"); if (!constraint) Eat("column");
            var column = Name(); Expect("to"); return new AlterTableSyntax(table, constraint ? "rename_constraint" : "rename_column", column, Name());
        }
        if (Eat("add"))
        {
            if (IsTableConstraint()) return new AlterTableSyntax(table, "add_constraint", Constraint: ReadConstraint(null));
            Eat("column"); var optional = Is("if") && Peek().Text == "not" && Eat("if"); if (optional) { Expect("not"); Expect("exists"); }
            var constraints = new List<ConstraintSyntax>(); var column = ColumnDefinition(constraints);
            return new AlterTableSyntax(table, "add_column", Definition: column, IfExists: optional, AddedConstraints: constraints.ToArray());
        }
        if (Eat("drop"))
        {
            if (Eat("primary")) { Expect("key"); var all = Eat("cascade"); if (!all) Eat("restrict"); return new AlterTableSyntax(table, "drop_primary", Cascade: all); }
            var constraint = Eat("constraint"); if (!constraint) Eat("column");
            var optional = Eat("if"); if (optional) Expect("exists"); var name = Name(); var cascade = Eat("cascade"); if (!cascade) Eat("restrict");
            return new AlterTableSyntax(table, constraint ? "drop_constraint" : "drop_column", Column: name, IfExists: optional, Cascade: cascade);
        }
        Expect("alter"); Eat("column"); var target = Name();
        if (Eat("add")) return AddIdentity(table, target);
        if (Is("restart")) return IdentityChanges(table, target, false);
        if (Eat("set"))
        {
            if (Eat("not")) { Expect("null"); return new AlterTableSyntax(table, "not_null", target); }
            if (Eat("data")) return AlterType(table, target);
            if (Is("expression") && Peek().Text == "as")
            {
                Take(); Expect("as"); Expect("("); var (generation, generationText) = CapturedExpression(); Expect(")");
                return new AlterTableSyntax(table, "set_expression", target, Expression: generation, Text: generationText);
            }
            if (!Is("default")) return IdentityChanges(table, target, true);
            Expect("default"); var (expression, text) = CapturedExpression(); return new AlterTableSyntax(table, "default", target, Expression: expression, Text: text);
        }
        if (Eat("drop"))
        {
            if (Eat("not")) { Expect("null"); return new AlterTableSyntax(table, "nullable", target); }
            if (Eat("identity")) { var optional = Eat("if"); if (optional) Expect("exists"); return new AlterTableSyntax(table, "drop_identity", target, IfExists: optional); }
            if (Eat("expression")) { var optional = Eat("if"); if (optional) Expect("exists"); return new AlterTableSyntax(table, "drop_expression", target, IfExists: optional); }
            Expect("default"); return new AlterTableSyntax(table, "drop_default", target);
        }
        return AlterType(table, target);
    }
    private AlterTableSyntax AlterType(string table, string target)
    {
        Expect("type"); var type = TypeName();
        var expression = Eat("using") ? Expr() : null;
        return new AlterTableSyntax(table, "type", target, Name: type, Expression: expression);
    }
}
