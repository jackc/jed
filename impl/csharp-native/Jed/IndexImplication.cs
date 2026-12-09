namespace Jed;

// The bounded syntactic prover in indexes.md §9.1: four procedures prove a
// predicate TRUE, two prove it FALSE (refutation). It never evaluates SQL; a
// bound parameter reads as its custom-plan value, an unbound one is unknown.
internal sealed class IndexImplication
{
    private const int Budget = 10_000;
    private int steps = Budget;
    private readonly Resolved[] terms;
    private IndexImplication(Resolved premise) => terms = PredicatePlan.Conjuncts(premise).ToArray();

    internal static bool Proves(Resolved premise, Resolved required) => new IndexImplication(premise).Conj(required);

    private readonly record struct Atom(Resolved Operand, Resolved Constant, string Op, Resolved? Collated);

    private bool Step()
    {
        if (steps <= 0) return false;
        steps--; return true;
    }

    // An IN list is an n-ary OR of its equalities; NOT IN is NOT of that list.
    private static Resolved[]? List(Resolved value) => value.Op == "in_list" && value.Text != "not"
        ? value.Args.Skip(1).Select(item => new Resolved("=", SqlType.Boolean, default, [value.Args[0], item], Collation: value.Collation)).ToArray()
        : null;
    private static Resolved? Not(Resolved value) => value.Op == "not" ? value.Args[0] :
        value.Op == "in_list" && value.Text == "not" ? value with { Text = "" } : null;

    private bool Conj(Resolved p)
    {
        if (!Step()) return false;
        if (p.Op == "and") return Conj(p.Args[0]) && Conj(p.Args[1]);
        foreach (var w in terms) if (Clause(w, p)) return true;
        if (p.Op == "or") return Conj(p.Args[0]) || Conj(p.Args[1]);
        if (List(p) is { } elements) { foreach (var element in elements) if (Conj(element)) return true; return false; }
        if (Not(p) is { } q) return ConjNeg(q);
        return false;
    }
    private bool ConjNeg(Resolved q)
    {
        if (!Step()) return false;
        if (q.Op == "or") return ConjNeg(q.Args[0]) && ConjNeg(q.Args[1]);
        if (List(q) is { } elements) { foreach (var element in elements) if (!ConjNeg(element)) return false; return true; }
        foreach (var w in terms) if (ClauseNeg(w, q)) return true;
        if (q.Op == "and") return ConjNeg(q.Args[0]) || ConjNeg(q.Args[1]);
        if (Not(q) is { } r) return Conj(r);
        return false;
    }
    private bool Clause(Resolved w, Resolved p)
    {
        if (!Step()) return false;
        if (Resolve.Equivalent(w, p)) return true;
        if (p.Op == "and") return Clause(w, p.Args[0]) && Clause(w, p.Args[1]);
        if (w.Op == "or") return Clause(w.Args[0], p) && Clause(w.Args[1], p);
        if (List(w) is { } premises) { foreach (var element in premises) if (!Clause(element, p)) return false; return true; }
        if (w.Op == "and") return Clause(w.Args[0], p) || Clause(w.Args[1], p);
        if (AnyPremise(w) is { } members)
        {
            if (members.Length == 0) return false;
            foreach (var member in members) if (!Implies(member, p)) return false;
            return true;
        }
        if (p.Op == "or" && (Clause(w, p.Args[0]) || Clause(w, p.Args[1]))) return true;
        if (List(p) is { } targets) foreach (var element in targets) if (Clause(w, element)) return true;
        if (Not(p) is { } q && ClauseNeg(w, q)) return true;
        return Comparison(w) is { } atom && Implies(atom, p);
    }
    private bool Implies(Atom atom, Resolved p)
    {
        if (!Step()) return false;
        if (p.Op == "and") return Implies(atom, p.Args[0]) && Implies(atom, p.Args[1]);
        if (p.Op == "or") return Implies(atom, p.Args[0]) || Implies(atom, p.Args[1]);
        if (List(p) is { } elements) { foreach (var element in elements) if (Implies(atom, element)) return true; return false; }
        if (p.Op == "is_not_null" && Resolve.Equivalent(atom.Operand, p.Args[0])) return true;
        if (Not(p) is { } q) return Refutes(atom, q);
        return Comparison(p) is { } second && Resolve.Equivalent(atom.Operand, second.Operand) && Step(atom, second, false);
    }
    private bool ClauseNeg(Resolved w, Resolved q)
    {
        if (!Step()) return false;
        if (q.Op == "or") return ClauseNeg(w, q.Args[0]) && ClauseNeg(w, q.Args[1]);
        if (List(q) is { } targets) { foreach (var element in targets) if (!ClauseNeg(w, element)) return false; return true; }
        if (q.Op == "and") return ClauseNeg(w, q.Args[0]) || ClauseNeg(w, q.Args[1]);
        if (w.Op == "and") return ClauseNeg(w.Args[0], q) || ClauseNeg(w.Args[1], q);
        if (w.Op == "or") return ClauseNeg(w.Args[0], q) && ClauseNeg(w.Args[1], q);
        if (List(w) is { } premises) { foreach (var element in premises) if (!ClauseNeg(element, q)) return false; return true; }
        if (Not(w) is { } r && Resolve.Equivalent(r, q)) return true;
        if (w.Op is "is_null" or "is_not_null" && q.Op is "is_null" or "is_not_null" && w.Op != q.Op && Resolve.Equivalent(w.Args[0], q.Args[0])) return true;
        if (AnyPremise(w) is { } members)
        {
            if (members.Length == 0) return false;
            foreach (var member in members) if (!Refutes(member, q)) return false;
            return true;
        }
        if (Not(q) is { } inner && Clause(w, inner)) return true;
        return Comparison(w) is { } atom && Refutes(atom, q);
    }
    private bool Refutes(Atom atom, Resolved q)
    {
        if (!Step()) return false;
        if (q.Op == "or") return Refutes(atom, q.Args[0]) && Refutes(atom, q.Args[1]);
        if (q.Op == "and") return Refutes(atom, q.Args[0]) || Refutes(atom, q.Args[1]);
        if (List(q) is { } elements) { foreach (var element in elements) if (!Refutes(atom, element)) return false; return true; }
        if (q.Op == "is_null" && Resolve.Equivalent(atom.Operand, q.Args[0])) return true;
        if (Not(q) is { } r) return Implies(atom, r);
        return Comparison(q) is { } second && Resolve.Equivalent(atom.Operand, second.Operand) && Step(atom, second, true);
    }

    // An x = ANY(array) premise: its non-NULL elements as equality atoms, or
    // null when w is no such premise (or an element is no prover constant).
    private static Atom[]? AnyPremise(Resolved w)
    {
        if (w.Op != "quantified" || w.Text != "= any" || w.Args.Length != 2 || w.Args[0].Op == "row") return null;
        IEnumerable<Resolved>? elements = null;
        var array = w.Args[1];
        if (array.Op == "array" && array.Text != "nested") elements = array.Args;
        else if (array.Op == "constant" && !array.ParameterUnbound)
            elements = array.Constant.IsNull ? [] : array.Constant.AsArray().Values.Select(item => new Resolved("constant", item.Type, item, []));
        if (elements is null) return null;
        var items = elements.Take(101).ToArray();
        if (items.Length > 100) return null;
        var atoms = new List<Atom>();
        foreach (var item in items)
        {
            if (item.Op == "constant" && !item.ParameterUnbound && item.Constant.IsNull) continue;
            if (!ProverConstant(item)) return null;
            atoms.Add(new(w.Args[0], item, "=", w));
        }
        return atoms.ToArray();
    }
    private static bool ProverConstant(Resolved value) => value.Op == "constant" && !value.ParameterUnbound && !value.Constant.IsNull &&
        value.Type.Kind is SqlKind.I16 or SqlKind.I32 or SqlKind.I64 or SqlKind.Text or SqlKind.Decimal or SqlKind.Date or SqlKind.Timestamp or SqlKind.Timestamptz or SqlKind.Boolean or SqlKind.Uuid;
    private static string Flip(string op) => op switch { "<" => ">", "<=" => ">=", ">" => "<", ">=" => "<=", "!=" => "<>", _ => op };
    private static string Negate(string op) => op switch { "=" => "<>", "<>" or "!=" => "=", "<" => ">=", ">=" => "<", ">" => "<=", "<=" => ">", _ => op };
    private static Atom? Comparison(Resolved term)
    {
        if (term.Op is "=" or "<>" or "!=" or "<" or "<=" or ">" or ">=" && term.Args.Length == 2)
        {
            var op = term.Op == "!=" ? "<>" : term.Op;
            if (ProverConstant(term.Args[1])) return new(term.Args[0], term.Args[1], op, term);
            if (ProverConstant(term.Args[0])) return new(term.Args[1], term.Args[0], Flip(op), term);
            return null;
        }
        if (term.Op == "not" && term.Args[0].Op is "=" or "<>" or "!=" or "<" or "<=" or ">" or ">=" && Comparison(term.Args[0]) is { } inner)
            return inner with { Op = Negate(inner.Op) };
        if (term.Op == "column" && term.Type == SqlType.Boolean) return new(term, True, "=", null);
        if (term.Op == "not" && term.Args[0] is { Op: "column" } column && column.Type == SqlType.Boolean) return new(column, False, "=", null);
        return null;
    }
    private static readonly Resolved True = new("constant", SqlType.Boolean, SqlValue.Boolean(true), []);
    private static readonly Resolved False = new("constant", SqlType.Boolean, SqlValue.Boolean(false), []);

    private bool Step(Atom first, Atom second, bool refute)
    {
        if (!Step()) return false;
        var a = first.Constant.Constant; var b = second.Constant.Constant;
        static bool Integer(SqlType type) => type.IsInteger();
        if (a.Type != b.Type && !(Integer(a.Type) && Integer(b.Type)))
        {
            if (!(Integer(a.Type) && b.Type == SqlType.Decimal || a.Type == SqlType.Decimal && Integer(b.Type))) return false;
            a = Resolve.Cast(a, SqlType.Decimal); b = Resolve.Cast(b, SqlType.Decimal);
        }
        if ((first.Op is "<" or "<=" or ">" or ">=" || second.Op is "<" or "<=" or ">" or ">=") &&
            (first.Collated?.Collation?.Table is not null || second.Collated?.Collation?.Table is not null)) return false;
        var order = Evaluate.Compare(a, b);
        bool Holds(string op) => op switch { "=" => order == 0, "<>" => order != 0, "<" => order < 0, "<=" => order <= 0, ">" => order > 0, ">=" => order >= 0, _ => false };
        var op2 = second.Op;
        if (!refute)
            return first.Op switch
            {
                "=" => Holds(op2),
                "<" => op2 is "<" or "<=" or "<>" && order <= 0,
                "<=" => op2 is "<" or "<>" && order < 0 || op2 == "<=" && order <= 0,
                ">" => op2 is ">" or ">=" or "<>" && order >= 0,
                ">=" => op2 is ">" or "<>" && order > 0 || op2 == ">=" && order >= 0,
                "<>" => op2 == "<>" && order == 0,
                _ => false
            };
        return first.Op switch
        {
            "=" => !Holds(op2),
            "<" => op2 is "=" or ">=" or ">" && order <= 0,
            "<=" => op2 is "=" or ">=" && order < 0 || op2 == ">" && order <= 0,
            ">" => op2 is "<" or "<=" or "=" && order >= 0,
            ">=" => op2 is "<=" or "=" && order > 0 || op2 == "<" && order >= 0,
            "<>" => op2 == "=" && order == 0,
            _ => false
        };
    }
}
