package org.jed;

import java.util.ArrayList;
import java.util.List;

/** Typed, incremental FROM generators; generation is charged independently of result emission. */
final class TableFunctionPlan implements RelationPlan {
    private final String function;
    private final CostMeter planningMeter;
    private final SqlParser.Call callMetadata;
    private final List<ScalarPlan.Expression> arguments = new ArrayList<>();
    private final List<ScalarPlan.Binding> bindings;
    private final SqlType type;
    private final boolean record;
    private final boolean json, each, keys, path;
    private final boolean regex;
    private final ScalarPlan.Expression scalar;
    private RegexFunctions.Invocation regexInvocation;
    private List<JsonNode> pathItems;
    private String jsonSource;
    private JsonNode document;
    private boolean initialized, finished;
    private long current, stop, step;
    private Decimal decimalCurrent, decimalStop, decimalStep;
    private List<SqlValue> elements;
    private int element;
    TableFunctionPlan(SqlParser.TableFunction syntax, QueryEnvironment environment) {
        planningMeter = environment.meter(); callMetadata = syntax.call(); function = syntax.call().name();
        regex = function.equals("regexp_matches") || function.equals("regexp_split_to_table");
        path = function.equals("jsonb_path_query") || function.equals("jsonb_path_query_tz");
        if (!syntax.definitions().isEmpty() && (!function.equals("unnest") || syntax.call().args().size() != 1))
            throw new SqlException("42601", "column definition list requires a record result");
        var fact = SetReturningCatalog.FACTS.stream().filter(row -> (row.name().equals(function) || path && row.name().equals("jsonb_path_query")) && (path || regex || row.arity() == syntax.call().args().size())).findFirst()
            .orElse(null);
        if (fact == null) {
            if (SetReturningCatalog.FACTS.stream().anyMatch(row -> row.name().equals(function)))
                throw new SqlException("42883", "table function argument count does not match");
            if (AggregatePlan.aggregateName(function)) throw new SqlException("42803", "aggregate function is not allowed in FROM");
            scalar = environment.resolver().resolve(callMetadata, null);
            type = scalar.type();
            json = each = keys = record = false;
            if (syntax.columns().size() > 1) throw new SqlException("42P10", "too many table-function column aliases");
            String label = syntax.alias() == null ? function : syntax.alias();
            String column = syntax.columns().isEmpty() ? label : syntax.columns().getFirst();
            bindings = List.of(new ScalarPlan.Binding(List.of(label), column, type, false, true, scalar.collation().asColumn()));
            return;
        }
        scalar = null;
        if (!path && !regex && syntax.call().args().stream().anyMatch(arg -> arg instanceof SqlParser.NamedArgument)) throw new SqlException("42883", "table function does not declare argument names");
        json = function.startsWith("json") && !path;
        each = json && function.contains("_each"); keys = json && function.endsWith("_object_keys");
        var resolver = environment.resolver();
        var declared = new ArrayList<SqlType>(); var unique = new java.util.HashSet<String>();
        for (SqlParser.Column column : syntax.definitions()) {
            if (!unique.add(column.name())) throw new SqlException("42701", "duplicate column name in definition list");
            SqlType definition = resolver.type(column.type());
            // A domain, or a composite with domain-typed fields, in a column-definition list is a follow-on (domain.md §4).
            SqlType named = definition.kind() == SqlType.Kind.ARRAY ? definition.element() : definition;
            if (resolver.declaredType(column.type()).hasDomain() || named.isComposite() && named.fields().stream().anyMatch(field -> field.declaredType().hasDomain()))
                throw new SqlException("0A000", "a domain in a column definition list is not supported yet");
            declared.add(definition);
        }
        if (regex) { regexInvocation = RegexFunctions.invocation(syntax.call(), resolver); type = regexInvocation.type; }
        else if (path) { arguments.addAll(JsonPathFunctions.arguments(syntax.call(), resolver)); type = SqlType.JSONB; }
        else if (function.equals("generate_series")) {
            SqlType promoted = null; boolean numeric = false;
            for (SqlParser.Expr arg : syntax.call().args()) {
                var value = resolver.resolve(arg, null); arguments.add(value);
                if (value.type() == SqlType.UNKNOWN) continue;
                // functions.md §10: any decimal argument selects the numeric overload; floats have none.
                if (value.type().kind() == SqlType.Kind.DECIMAL) { numeric = true; continue; }
                if (!value.type().isInteger()) throw new SqlException("42883", "generate_series requires integer or numeric arguments");
                promoted = promoted == null ? value.type() : ScalarPlan.common(promoted, value.type());
            }
            type = numeric ? SqlType.DECIMAL : promoted == null ? SqlType.I64 : promoted;
        } else if (function.equals("unnest")) {
            var value = resolver.resolve(syntax.call().args().getFirst(), null); arguments.add(value);
            if (value.type() == SqlType.UNKNOWN) throw new SqlException("42P18", "could not determine array element type");
            if (value.type().kind() != SqlType.Kind.ARRAY) throw new SqlException("42883", "unnest requires an array argument");
            type = Engine.unmodified(value.type().element());
        } else if (json) {
            SqlType input = SqlType.named(fact.families().getFirst());
            var value = resolver.resolve(syntax.call().args().getFirst(), input);
            if (!value.type().equals(input)) throw new SqlException("42883", "table function argument type does not match");
            arguments.add(value); type = SqlType.named(fact.result());
        } else throw new SqlException("0A000", "table function is not implemented yet: " + function);
        record = type.kind() == SqlType.Kind.RECORD;
        if (record != !declared.isEmpty()) throw new SqlException("42601", record ? "record-returning function requires a column definition list" : "column definition list requires a record-returning function");
        if (record) {
            if (type.fields().size() != declared.size()) throw SqlException.typeMismatch("function return row and query-specified return row do not match");
            for (int i = 0; i < declared.size(); i++) if (!binaryCompatible(type.fields().get(i).type(), declared.get(i))) throw SqlException.typeMismatch("function return row and query-specified return row do not match");
        }
        if (syntax.columns().size() > (each ? 2 : 1)) throw new SqlException("42P10", "too many table-function column aliases");
        String label = syntax.alias() == null ? function : syntax.alias();
        String column = syntax.columns().isEmpty() ? fact.columnSource().equals("function") ? syntax.alias() == null ? function : syntax.alias() : fact.column() : syntax.columns().getFirst();
        if (record) {
            var output = new ArrayList<ScalarPlan.Binding>();
            for (int i = 0; i < declared.size(); i++) output.add(new ScalarPlan.Binding(List.of(label), syntax.definitions().get(i).name(), declared.get(i)));
            bindings = List.copyOf(output);
        } else if (each) {
            String key = syntax.columns().isEmpty() ? "key" : syntax.columns().getFirst();
            String value = syntax.columns().size() < 2 ? fact.column() : syntax.columns().get(1);
            bindings = List.of(new ScalarPlan.Binding(List.of(label), key, SqlType.TEXT), new ScalarPlan.Binding(List.of(label), value, type));
        } else bindings = List.of(new ScalarPlan.Binding(List.of(label), column, type, false, true, function.equals("unnest") ? arguments.getFirst().collation().asColumn() : CollationDerivation.NONE));
    }
    @Override public PlanNode explain(boolean verbose) {
        long count = scalar == null ? EstimatorFacts.DEFAULT_SRF_ROWS : 1;
        if (function.equals("generate_series")) {
            Long first, last, stride;
            if (type.kind() == SqlType.Kind.DECIMAL) {
                // estimator.md §7.2: the bounds and step at their largest scale, exact when every unscaled integer fits i64.
                Decimal[] values = new Decimal[] {decimal(0), decimal(1), callMetadata.args().size() == 2 ? Decimal.of(1) : decimal(2)};
                Long[] unscaled = new Long[3];
                if (values[0] != null && values[1] != null && values[2] != null) {
                    int scale = Math.max(values[0].scale(), Math.max(values[1].scale(), values[2].scale()));
                    for (int i = 0; i < 3; i++) unscaled[i] = unscaled(values[i], scale);
                }
                first = unscaled[0]; last = unscaled[1]; stride = unscaled[2];
            } else {
                first = integer(0); last = integer(1);
                stride = callMetadata.args().size() == 2 ? 1L : integer(2);
            }
            if (first != null && last != null && stride != null && stride != 0) {
                if (stride > 0 ? first > last : first < last) count = 0;
                else { long difference = stride > 0 ? last - first : first - last; long quotient = Long.divideUnsigned(difference, stride > 0 ? stride : -stride); count = quotient < 0 ? Long.MAX_VALUE : PlanEstimate.add(quotient, 1); }
            }
        }
        long work = regex || path || json || scalar != null ? 1 : 0;
        for (SqlParser.Expr argument : callMetadata.args()) work = PlanEstimate.add(work, PlanEstimate.operations(argument));
        return new PlanNode("SRF " + function, "", count, PlanEstimate.add(work, PlanEstimate.mul(count, Costs.GENERATED_ROW)), List.of(), "buffered");
    }
    private Long integer(int index) {
        if (!StatisticsEstimate.literalSyntax(callMetadata.args().get(index))) return null;
        ScalarPlan.Expression expression = arguments.get(index);
        if (!expression.constant()) return null;
        try { SqlValue value = planningMeter.unmetered(() -> expression.run(planningMeter)); return value.isNull() || !value.type().isInteger() ? null : value.asInteger(); }
        catch (SqlException failure) { if (failure.sqlState().equals("42P02")) return null; throw failure; }
    }
    private Decimal decimal(int index) {
        if (!StatisticsEstimate.literalSyntax(callMetadata.args().get(index))) return null;
        ScalarPlan.Expression expression = arguments.get(index);
        if (!expression.constant()) return null;
        try {
            SqlValue value = planningMeter.unmetered(() -> expression.run(planningMeter));
            if (value.isNull()) return null;
            if (value.type().isInteger()) return Decimal.of(value.asInteger());
            return value.type().kind() == SqlType.Kind.DECIMAL ? value.asDecimal() : null;
        } catch (SqlException failure) { if (failure.sqlState().equals("42P02")) return null; throw failure; }
    }
    private static Long unscaled(Decimal value, int scale) {
        String digits = value.coefficientDigits();
        if (scale - value.scale() > 19 || digits.length() + scale - value.scale() > 19) return null;
        try { return Long.parseLong((value.negative() ? "-" : "") + digits + "0".repeat(scale - value.scale())); }
        catch (NumberFormatException overflow) { return null; }
    }
    @Override public List<ScalarPlan.Binding> bindings() { return bindings; }
    @Override public List<String> names() { return bindings.stream().map(ScalarPlan.Binding::name).toList(); }
    @Override public List<SqlType> types() { return bindings.stream().map(ScalarPlan.Binding::type).toList(); }
    @Override public void touch(boolean[] columns) { }
    private void initialize(CostMeter meter) {
        initialized = true;
        if (regex) { elements = regexInvocation.rows(meter); return; }
        List<SqlValue> values = new ArrayList<>();
        for (ScalarPlan.Expression arg : arguments) values.add(arg.run(meter));
        if (values.stream().anyMatch(SqlValue::isNull)) { finished = true; return; }
        if (path) {
            pathItems = JsonPathEval.evaluateRows(values.get(1).asJsonPath(), values.get(0).asJsonb(), values.get(2).asJsonb(), values.get(3).asBoolean(), meter).items();
        } else if (function.equals("generate_series") && type.kind() == SqlType.Kind.DECIMAL) {
            decimalCurrent = promote(values.get(0)); decimalStop = promote(values.get(1)); decimalStep = values.size() == 3 ? promote(values.get(2)) : Decimal.of(1);
            if (decimalStep.isZero()) throw new SqlException("22023", "step size cannot equal zero");
        } else if (function.equals("generate_series")) {
            current = values.get(0).asInteger(); stop = values.get(1).asInteger(); step = values.size() == 3 ? values.get(2).asInteger() : 1;
            if (step == 0) throw new SqlException("22023", "step size cannot be equal to zero");
            finished = step > 0 ? current > stop : current < stop;
        } else if (json) {
            SqlValue input = values.getFirst();
            jsonSource = input.type() == SqlType.JSON ? input.asJson() : null;
            document = jsonSource == null ? input.asJsonb() : JsonNode.parse(jsonSource, false);
            JsonNode.Kind expected = each || keys ? JsonNode.Kind.OBJECT : JsonNode.Kind.ARRAY;
            if (jsonSource != null && document.kind() != JsonNode.Kind.ARRAY && document.kind() != JsonNode.Kind.OBJECT) JsonInput.decodedValidation(jsonSource);
            if (document.kind() != expected) throw new SqlException("22023", "table function requires a JSON " + expected.name().toLowerCase(java.util.Locale.ROOT));
            if (jsonSource != null && (type == SqlType.TEXT || keys || each)) JsonInput.decodedValidation(jsonSource);
        } else elements = values.getFirst().asArray().elements();
    }
    private final PlanMetrics metrics = new PlanMetrics();
    @Override public void requireAnalyze() {}
    @Override public PlanNode actualPlan(boolean verbose) { return metrics.render(explain(verbose)); }
    @Override public Row next(CostMeter meter) {
        long before = meter.cost();
        try { return nextMeasured(meter); } finally { metrics.total(before, meter); }
    }
    private Row nextMeasured(CostMeter meter) {
        if (scalar != null) {
            if (finished) return null;
            finished = true;
            SqlValue value = scalar.run(meter);
            meter.charge(Costs.GENERATED_ROW); meter.guard();
            return new Row(names(), List.of(value));
        }
        if (!initialized) initialize(meter);
        if (finished) return null;
        if (json) return nextJson(meter);
        SqlValue value;
        if (path) {
            if (element == pathItems.size()) { finished = true; return null; }
            value = SqlValue.ofJsonb(pathItems.get(element++));
        } else if (function.equals("generate_series") && type.kind() == SqlType.Kind.DECIMAL) {
            // functions.md §10: compare charge, guard, generated_row, the row, add charge.
            ScalarPlan.decimalWork("compare", decimalCurrent, decimalStop, meter);
            int order = decimalCurrent.compareTo(decimalStop);
            if (decimalStep.negative() ? order < 0 : order > 0) { finished = true; return null; }
            meter.charge(Costs.GENERATED_ROW); meter.guard();
            value = SqlValue.ofDecimal(decimalCurrent);
            ScalarPlan.decimalWork("+", decimalCurrent, decimalStep, meter);
            try { decimalCurrent = decimalCurrent.add(decimalStep); }
            catch (SqlException overflow) { if (!overflow.sqlState().equals("22003")) throw overflow; finished = true; }
            return new Row(names(), List.of(value));
        } else if (function.equals("generate_series")) {
            value = SqlValue.ofInteger(type, current);
            try {
                long next = Math.addExact(current, step);
                finished = !type.contains(next) || (step > 0 ? next > stop : next < stop); current = next;
            } catch (ArithmeticException overflow) { finished = true; }
        } else {
            if (element == elements.size()) { finished = true; return null; }
            value = elements.get(element++);
        }
        meter.guard(); meter.charge(Costs.GENERATED_ROW); meter.guard();
        if (!record) return new Row(names(), List.of(value));
        var fields = new ArrayList<SqlValue>();
        for (int i = 0; i < bindings.size(); i++) fields.add(value.isNull() ? SqlValue.nullValue(bindings.get(i).type()) : binaryCoerce(value.asComposite().get(i), bindings.get(i).type()));
        return new Row(names(), fields);
    }
    private static Decimal promote(SqlValue value) { return value.type().isInteger() ? Decimal.of(value.asInteger()) : value.asDecimal(); }
    private Row nextJson(CostMeter meter) {
        int size = each || keys ? document.members().size() : document.elements().size();
        if (element == size) { finished = true; return null; }
        int index = element++;
        meter.guard(); meter.charge(Costs.GENERATED_ROW); meter.guard();
        if (keys) return new Row(names(), List.of(SqlValue.ofText(jsonText(document.members().get(index).key()))));
        JsonNode node = each ? document.members().get(index).value() : document.elements().get(index);
        SqlValue value;
        if (type == SqlType.JSONB) value = SqlValue.ofJsonb(node);
        else if (type == SqlType.JSON) value = SqlValue.ofJson(jsonSource.substring(node.start, node.end));
        else if (node.kind() == JsonNode.Kind.NULL) value = SqlValue.nullValue(SqlType.TEXT);
        else if (node.kind() == JsonNode.Kind.STRING) value = SqlValue.ofText(jsonText(node.string()));
        else {
            if (jsonSource == null && !arguments.getFirst().constant() && (node.kind() == JsonNode.Kind.ARRAY || node.kind() == JsonNode.Kind.OBJECT)) meter.scalarInput(node.renderedBytes());
            value = SqlValue.ofText(jsonSource == null ? node.render() : jsonSource.substring(node.start, node.end));
        }
        return new Row(names(), each ? List.of(SqlValue.ofText(jsonText(document.members().get(index).key())), value) : List.of(value));
    }
    private static String jsonText(String text) {
        for (int i = 0; i < text.length(); i++) {
            char c = text.charAt(i);
            if (c == 0) throw new SqlException("22P05", "JSON string contains a zero code point");
            if (Character.isHighSurrogate(c)) {
                if (++i == text.length() || !Character.isLowSurrogate(text.charAt(i))) throw new SqlException("22P02", "invalid JSON surrogate pair");
            } else if (Character.isLowSurrogate(c)) throw new SqlException("22P02", "invalid JSON surrogate pair");
        }
        return text;
    }
    private static boolean binaryCompatible(SqlType source, SqlType target) {
        if (source.isInteger() && target.isInteger()) return true;
        if (source.kind() != target.kind()) return false;
        if (source.kind() == SqlType.Kind.ARRAY) return binaryCompatible(source.element(), target.element());
        if (source.isComposite() || source.kind() == SqlType.Kind.RANGE) return source.equals(target);
        return true;
    }
    private static SqlValue binaryCoerce(SqlValue value, SqlType target) {
        if (value.isNull()) return SqlValue.nullValue(target);
        if (target.isInteger()) return SqlValue.ofInteger(target, value.asInteger());
        if (target.kind() == SqlType.Kind.ARRAY) {
            SqlArray array = value.asArray(); var elements = new ArrayList<SqlValue>();
            for (SqlValue element : array.elements()) elements.add(binaryCoerce(element, target.element()));
            return SqlValue.ofArray(target, new SqlArray(array.dims(), array.lowerBounds(), elements));
        }
        return value.relabel(target);
    }
    @Override public void close() { finished = true; elements = null; document = null; jsonSource = null; pathItems = null; }
}
