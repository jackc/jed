package org.jed;

/** Resolves text's any-non-array concatenation overload before scalar literal coercion. */
final class TextConcat {
    private TextConcat() {}
    static ScalarPlan.Expression resolve(SqlParser.Binary syntax, ScalarPlan.Resolver resolver) {
        if (!syntax.op().equals("||")) return null;
        ScalarPlan.Expression a = resolver.resolve(syntax.left(), null), b = resolver.resolve(syntax.right(), null);
        if (a.type().kind() == SqlType.Kind.ARRAY || b.type().kind() == SqlType.Kind.ARRAY) return null;
        if (!a.type().isString() && !b.type().isString()) {
            if (a.type().isHost()) a = RegexFunctions.text(syntax.left(), resolver);
            if (b.type().isHost()) b = RegexFunctions.text(syntax.right(), resolver);
        }
        boolean typedText = a.type().isString() && !bare(syntax.left()) || b.type().isString() && !bare(syntax.right());
        if (!typedText && (a.type() == SqlType.JSONB || b.type() == SqlType.JSONB || a.type() == SqlType.BYTEA || b.type() == SqlType.BYTEA)) return null;
        boolean textLike = a.type().isString() || b.type().isString() || a.type() == SqlType.UNKNOWN || b.type() == SqlType.UNKNOWN || syntax.left() instanceof SqlParser.Parameter || syntax.right() instanceof SqlParser.Parameter;
        if (!textLike) return null;
        ScalarPlan.Expression left = argument(syntax.left(), a, resolver), right = argument(syntax.right(), b, resolver);
        return new ScalarPlan.Expression(SqlType.TEXT, meter -> {
            meter.operation(); SqlValue x = left.run(meter);
            SqlValue y = right.run(meter); if (x.isNull() || y.isNull()) return SqlValue.nullValue(SqlType.TEXT);
            String output = x.asText() + y.asText();
            if (!left.constant() || !right.constant()) meter.scalarInput(SqlText.encodedLength(output));
            return SqlValue.ofText(output);
        }, left.constant() && right.constant());
    }
    private static ScalarPlan.Expression argument(SqlParser.Expr syntax, ScalarPlan.Expression input, ScalarPlan.Resolver resolver) {
        if (input.type() == SqlType.UNKNOWN || syntax instanceof SqlParser.Parameter) return resolver.resolve(syntax, SqlType.TEXT);
        if (input.type().kind() == SqlType.Kind.TEXT) return input;
        if (input.type().isNumeric() && syntax instanceof SqlParser.Literal) return ScalarPlan.constant(SqlCasts.cast(input.run(null), SqlType.TEXT));
        if (input.type().kind() == SqlType.Kind.BPCHAR) return ScalarPlan.stripped(input);
        if (input.type().isComposite() || input.type().kind() == SqlType.Kind.RANGE) throw new SqlException("0A000", "text concatenation of composites or ranges is not supported");
        return new ScalarPlan.Expression(SqlType.TEXT, meter -> {
            meter.operation();
            SqlValue value = input.run(meter);
            return value.type().isHost() ? SqlCasts.hostCast(value, SqlType.TEXT, true, meter) : SqlCasts.cast(value, SqlType.TEXT, meter);
        }, input.constant());
    }
    private static boolean bare(SqlParser.Expr syntax) { return syntax instanceof SqlParser.Literal || syntax instanceof SqlParser.Parameter; }
}
