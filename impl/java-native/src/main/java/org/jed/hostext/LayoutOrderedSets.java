package org.jed.hostext;

import java.util.ArrayList;
import java.util.List;
import org.jed.Environment;
import org.jed.HostAggregate;
import org.jed.HostOrderedSet;
import org.jed.SqlArray;
import org.jed.SqlException;
import org.jed.SqlType;
import org.jed.SqlValue;

final class LayoutOrderedSets {
    private LayoutOrderedSets() {}
    private static HostAggregate collect(String name, SqlType type) {
        var array = SqlType.array(type);
        return HostAggregate.of(name, List.of(type), array, type, (state, args) -> {
            var items = new ArrayList<>(state.asArray().elements());
            items.add(args.getFirst());
            return SqlValue.ofArray(array, SqlArray.vector(items));
        }).initial(SqlValue.ofArray(array, SqlArray.empty())).keepsInputs(true).orderDependent().component(Layouts.COMPONENT_ID, 0);
    }
    static void register(Environment.Builder b) {
        b.registerOrderedSet(new HostOrderedSet("sorted_first", List.of("anyelement"), 0, false, types ->
            HostAggregate.of("sorted_first", types, types.getFirst(), types.getFirst(), (state, args) -> state)
                .orderDependent().component(Layouts.COMPONENT_ID, 0)));
        b.registerOrderedSet(new HostOrderedSet("pct_disc", List.of("f64", "i64"), 1, false, types ->
            collect("pct_disc", SqlType.I64).orderedFinal((state, args) -> {
                var p = args.getFirst().asFloat();
                if (!(p >= 0 && p <= 1)) throw new SqlException("22003", "invalid fraction");
                var a = state.asArray();
                return a.size() == 0 ? SqlValue.nullValue(SqlType.I64) : a.element(Math.max(0, (int)Math.ceil(p * a.size()) - 1));
            })));
        b.registerOrderedSet(new HostOrderedSet("ordered_join", List.of("text", "text"), 1, false, types ->
            collect("ordered_join", SqlType.TEXT).orderedFinal((state, args) -> {
                var a = state.asArray();
                return a.size() == 0 ? SqlValue.nullValue(SqlType.TEXT)
                    : SqlValue.ofText(String.join(args.getFirst().asText(), a.elements().stream().map(SqlValue::asText).toList()));
            })));
        b.registerOrderedSet(new HostOrderedSet("key_pairs", List.of("i64", "text"), 0, false, types ->
            HostAggregate.of("key_pairs", types, SqlType.TEXT, SqlType.TEXT, (state, args) -> {
                String x = args.getFirst().isNull() ? "NULL" : Long.toString(args.getFirst().asInteger());
                String y = args.getLast().isNull() ? "NULL" : args.getLast().asText();
                return SqlValue.ofText((state.asText().isEmpty() ? "" : state.asText() + ",") + x + ":" + y);
            }).strict(false).initial(SqlValue.ofText("")).orderDependent().component(Layouts.COMPONENT_ID, 0)));
        b.registerOrderedSet(new HostOrderedSet("hypo_rank", List.of("i64", "i64"), 1, true, types ->
            collect("hypo_rank", SqlType.I64).orderedFinal((state, args) -> SqlValue.ofInteger(1 +
                state.asArray().elements().stream().filter(v -> v.asInteger() < args.getFirst().asInteger()).count()))));
    }
}
