package org.jed.hostext;

import java.util.List;
import org.jed.Environment;
import org.jed.HostWindow;
import org.jed.SqlException;
import org.jed.SqlType;
import org.jed.SqlValue;
import static org.jed.HostWindow.Seek.*;

/** Partition, peer and frame examples from extensibility.md §4.2.10. */
final class LayoutWindows {
    private LayoutWindows() {}
    private static HostWindow kernel(String name, List<String> slots, String result, long cost, boolean frame, HostWindow.Callback callback) {
        return new HostWindow(Layouts.COMPONENT_ID + "." + name, slots, result, cost, frame, callback);
    }
    static void register(Environment.Builder b) {
        b.registerWindow("win_row_number", kernel("row_number", List.of(), "i64", 1, false, w -> SqlValue.ofInteger(w.position()+1)));
        b.registerWindow("win_rank", kernel("rank", List.of(), "i64", 3, false, w -> SqlValue.ofInteger(w.peerGroup().start()+1)));
        b.registerWindow("win_dense_rank", kernel("dense_rank", List.of(), "i64", 1, false, w -> {
            int previous = w.state() == null ? 0 : (Integer)w.state();
            if (w.position() == w.peerGroup().start()) previous++;
            w.state(previous); return SqlValue.ofInteger(previous);
        }));
        b.registerWindow("win_lag", kernel("lag", List.of("anyelement","i64"), "anyelement", 1, false, w -> {
            var offset = w.current(1);
            return w.partition(0, offset.isNull() ? Long.MAX_VALUE : -offset.asInteger(), CURRENT);
        }), List.of("value","offset"), List.of("1"));
        b.registerWindow("win_pos", kernel("pos", List.of(), "text", 1, false,
            w -> SqlValue.ofText(w.position() + "/" + w.size())));
        b.registerWindow("win_tail", kernel("tail", List.of("anyelement"), "anyelement", 1, false,
            w -> w.partition(0, 0, TAIL)));
        b.registerWindow("frame_sum", kernel("frame_sum", List.of("i64"), "i64", 2, true, w -> {
            var bounds = w.frameBounds();
            long sum = 0; boolean found = false;
            for (int i = 0; i < bounds.end() - bounds.start(); i++) {
                var value = w.frame(0, i, HEAD);
                if (value.isNull()) continue;
                try { sum = Math.addExact(sum, value.asInteger()); }
                catch (ArithmeticException overflow) { throw new SqlException("22003","bigint out of range"); }
                found = true;
            }
            return found ? SqlValue.ofInteger(sum) : SqlValue.nullValue(SqlType.I64);
        }));
        b.registerWindow("frame_last", kernel("frame_last", List.of("anyelement"), "anyelement", 1, true,
            w -> w.frame(0, 0, TAIL)));
        b.registerWindow("frame_bounds", kernel("frame_bounds", List.of(), "text", 1, true,
            w -> SqlValue.ofText(w.frameBounds().start() + ".." + w.frameBounds().end())));
        b.registerWindow("frame_peek", kernel("frame_peek", List.of(), "i64", 1, false,
            w -> SqlValue.ofInteger(w.frameBounds().start())));
        b.registerWindow("bad_window", kernel("bad_window", List.of("i64"), "i16", 1, true, w -> {
            switch ((int)w.current(0).asInteger()) {
                case 1: return SqlValue.ofInteger(100000);
                case 2: return SqlValue.ofText("wrong");
                case 3: return w.current(1);
                case 4: return w.frame(0, 0, CURRENT);
                case 5: w.peers(-1, 0); break;
                case 6: if (w.position() > 0) throw new SqlException("22012", "division by zero"); break;
                case 7: try { w.current(1); } catch (SqlException ignored) { } break;
                default: break;
            }
            return SqlValue.ofInteger(1);
        }));
    }
}
