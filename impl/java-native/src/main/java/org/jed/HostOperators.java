package org.jed;

import java.util.List;

/** Host operators: overloads of the built-in binary symbols (extensibility.md §4.2.2, host-types.md §6). */
final class HostOperators {
    private HostOperators() { }

    /** Whether a built-in operator of {@code symbol} accepts two built-in operand types, implicit promotions included. */
    static boolean builtinAccepts(String symbol, SqlType left, SqlType right) {
        if (List.of("+", "-", "*", "/", "%").contains(symbol) && left.isNumeric() && right.isNumeric()) return true;
        if (symbol.equals("||") && (left.isString() || right.isString())) return true;
        return false;
    }
}
