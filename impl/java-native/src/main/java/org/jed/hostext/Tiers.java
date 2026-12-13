package org.jed.hostext;

import java.util.List;
import org.jed.Environment;
import org.jed.HostFunction;
import org.jed.SqlType;
import org.jed.SqlValue;

/** Component order test extension (host-types.md §11.2). */
public final class Tiers {
    private Tiers() {}
    public static void register(Environment.Builder builder) {
        builder.component("jed.example/tiers-early", b -> {
            add(b, "early", "tier_pick", SqlType.I64);
            add(b, "early", "tier_exact", SqlType.I64);
            add(b, "early", "tier_amb", SqlType.I32);
            add(b, "early", "tier_amb", SqlType.I64);
            add(b, "early", "tier_tie", SqlType.I32, SqlType.I64);
            add(b, "early", "tier_lr", SqlType.I32, SqlType.I64);
            b.registerOperator("<~>", "tier_lr", "i32", "i64");
        });
        builder.component("jed.example/tiers-late", b -> {
            add(b, "late", "tier_pick", SqlType.TEXT);
            add(b, "late", "tier_exact", SqlType.I32);
            add(b, "late", "tier_amb", SqlType.TEXT);
            add(b, "late", "tier_tie", SqlType.I64, SqlType.I32);
            add(b, "late", "tier_rl", SqlType.I64, SqlType.I32);
            b.registerOperator("<~>", "tier_rl", "i64", "i32");
        });
    }
    private static void add(Environment.Builder b, String tier, String name, SqlType... types) {
        String tag = tier + " " + String.join(",", List.of(types).stream().map(SqlType::toString).toList());
        b.registerFunction(HostFunction.scalar(name, List.of(types), SqlType.TEXT, values -> SqlValue.ofText(tag))
            .strict(false).volatility(HostFunction.Volatility.IMMUTABLE));
    }
}
