package org.jed;

import java.util.ArrayList;
import java.util.List;

/**
 * Lane kernels (extensibility.md §4.2.1 "Lane kernels", layout-classes.md §7.4): a host function
 * that receives each argument column in its layout class's lane form and fills one result per row.
 */
public final class HostLane {
    private HostLane() { }

    /**
     * One argument column in its class's form. Exactly one array is set: {@code bools} (bool),
     * {@code shorts} (int16), {@code ints} (int32), {@code longs} (int64), {@code floats} (float32),
     * {@code doubles} (float64), or {@code bytes} with {@code stride} (bytes(n): row i is
     * bytes[i*stride, (i+1)*stride)) or with {@code ends} (varbytes: row i is bytes[ends[i-1], ends[i])).
     */
    public static final class Lane {
        public boolean[] bools; public short[] shorts; public int[] ints; public long[] longs;
        public float[] floats; public double[] doubles; public byte[] bytes; public int stride; public int[] ends;
        public int rows;
    }
    /** Room for one result per row in the result class's form; for varbytes set {@code var[i]}. */
    public static final class Out {
        public boolean[] bools; public short[] shorts; public int[] ints; public long[] longs;
        public float[] floats; public double[] doubles; public byte[] bytes; public int stride; public byte[][] var;
    }
    /** How a lane kernel fails at a row: the rows before {@code row} stand. */
    public static final class LaneException extends RuntimeException {
        private static final long serialVersionUID = 1L;
        private final int row; private final SqlException error;
        public LaneException(int row, SqlException error) { super(error.getMessage()); this.row = row; this.error = error; }
        public int row() { return row; }
        public SqlException error() { return error; }
    }
    @FunctionalInterface public interface Kernel { void apply(List<Lane> arguments, Out out); }

    /** The lane form of a type: its layout class. */
    enum Form { BOOL, INT16, INT32, INT64, FLOAT32, FLOAT64, FIXED, VAR }
    static Form form(SqlType type) {
        if (type.kind() == SqlType.Kind.HOST) {
            HostType.HostClass c = type.hostType().hostClass();
            return switch (c.id()) { case "bool" -> Form.BOOL; case "int16" -> Form.INT16; case "int32" -> Form.INT32; case "int64" -> Form.INT64; case "bytes" -> Form.FIXED; default -> Form.VAR; };
        }
        return switch (type.kind()) {
            case BOOLEAN -> Form.BOOL; case I16 -> Form.INT16; case I32, DATE -> Form.INT32;
            case I64, TIME, TIMESTAMP, TIMESTAMPTZ -> Form.INT64; case F32 -> Form.FLOAT32; case F64 -> Form.FLOAT64;
            case UUID -> Form.FIXED; case TEXT, BPCHAR, BYTEA, JSON, JSONPATH -> Form.VAR;
            default -> throw new SqlException("0A000", "a lane kernel does not take type " + type);
        };
    }
    static int width(SqlType type) { return type.kind() == SqlType.Kind.HOST ? type.hostType().hostClass().width() : 16; }

    static Lane lane(SqlType type, List<SqlValue> values) {
        Lane lane = new Lane(); int n = values.size(); lane.rows = n;
        switch (form(type)) {
            case BOOL -> { lane.bools = new boolean[n]; for (int i = 0; i < n; i++) lane.bools[i] = bool(values.get(i)); }
            case INT16 -> { lane.shorts = new short[n]; for (int i = 0; i < n; i++) lane.shorts[i] = (short) integer(values.get(i)); }
            case INT32 -> { lane.ints = new int[n]; for (int i = 0; i < n; i++) lane.ints[i] = (int) integer(values.get(i)); }
            case INT64 -> { lane.longs = new long[n]; for (int i = 0; i < n; i++) lane.longs[i] = integer(values.get(i)); }
            case FLOAT32 -> { lane.floats = new float[n]; for (int i = 0; i < n; i++) lane.floats[i] = (float) values.get(i).asFloat(); }
            case FLOAT64 -> { lane.doubles = new double[n]; for (int i = 0; i < n; i++) lane.doubles[i] = values.get(i).asFloat(); }
            case FIXED -> {
                int w = width(type); lane.stride = w; lane.bytes = new byte[w * n];
                for (int i = 0; i < n; i++) System.arraycopy(bytes(values.get(i)), 0, lane.bytes, i * w, w);
            }
            case VAR -> {
                var out = new java.io.ByteArrayOutputStream(); lane.ends = new int[n];
                for (int i = 0; i < n; i++) { out.writeBytes(bytes(values.get(i))); lane.ends[i] = out.size(); }
                lane.bytes = out.toByteArray();
            }
        }
        return lane;
    }
    static Out out(SqlType type, int n) {
        Out out = new Out();
        switch (form(type)) {
            case BOOL -> out.bools = new boolean[n]; case INT16 -> out.shorts = new short[n]; case INT32 -> out.ints = new int[n];
            case INT64 -> out.longs = new long[n]; case FLOAT32 -> out.floats = new float[n]; case FLOAT64 -> out.doubles = new double[n];
            case FIXED -> { out.stride = width(type); out.bytes = new byte[out.stride * n]; }
            case VAR -> out.var = new byte[n][];
        }
        return out;
    }
    static SqlValue value(SqlType type, Out out, int i) {
        Form form = form(type);
        if (type.kind() == SqlType.Kind.HOST) return switch (form) {
            case BOOL -> SqlValue.ofHostBool(type, out.bools[i]);
            case INT16 -> SqlValue.ofHostInt(type, out.shorts[i]); case INT32 -> SqlValue.ofHostInt(type, out.ints[i]); case INT64 -> SqlValue.ofHostInt(type, out.longs[i]);
            case FIXED -> SqlValue.ofHostBytes(type, java.util.Arrays.copyOfRange(out.bytes, i * out.stride, (i + 1) * out.stride));
            default -> { if (out.var[i] == null) throw new SqlException("22000", "a lane kernel left a result unset"); yield SqlValue.ofHostBytes(type, out.var[i]); }
        };
        return switch (type.kind()) {
            case BOOLEAN -> SqlValue.ofBoolean(out.bools[i]);
            case I16 -> SqlValue.ofInteger(type, out.shorts[i]); case I32 -> SqlValue.ofInteger(type, out.ints[i]); case I64 -> SqlValue.ofInteger(type, out.longs[i]);
            case DATE -> SqlValue.ofDate(out.ints[i]);
            case TIME -> SqlValue.ofTime(out.longs[i]);
            case TIMESTAMP, TIMESTAMPTZ -> SqlValue.ofTimestamp(type, out.longs[i]);
            case F32 -> SqlValue.ofFloat(type, out.floats[i]); case F64 -> SqlValue.ofFloat(type, out.doubles[i]);
            case UUID -> SqlValue.ofUuid(SqlUuid.fromBytes(java.util.Arrays.copyOfRange(out.bytes, i * 16, (i + 1) * 16)));
            case BYTEA -> SqlValue.ofBytes(require(out.var[i]));
            case TEXT -> SqlValue.ofText(SqlText.decode(require(out.var[i])));
            case BPCHAR -> SqlValue.ofBpcharStored(SqlType.BPCHAR, SqlText.decode(require(out.var[i])));
            case JSON -> SqlValue.ofJson(SqlText.decode(require(out.var[i])));
            default -> throw new SqlException("0A000", "a lane kernel does not return type " + type);
        };
    }
    private static byte[] require(byte[] b) { if (b == null) throw new SqlException("22000", "a lane kernel left a result unset"); return b; }
    private static boolean bool(SqlValue v) { return v.type().kind() == SqlType.Kind.HOST ? v.hostBool() : v.asBoolean(); }
    private static long integer(SqlValue v) {
        if (v.type().kind() == SqlType.Kind.HOST) return v.hostInt();
        return switch (v.type().kind()) { case DATE -> v.asDate(); case TIME -> v.asTime(); case TIMESTAMP, TIMESTAMPTZ -> v.asTimestamp(); default -> v.asInteger(); };
    }
    private static byte[] bytes(SqlValue v) {
        return switch (v.type().kind()) {
            case HOST -> v.hostBodyUnsafe(); case BYTEA -> v.asBytes(); case UUID -> v.asUuid().toBytes();
            case TEXT, BPCHAR -> SqlText.encode(v.asText()); case JSON -> SqlText.encode(v.asJson()); case JSONPATH -> SqlText.encode(v.asJsonPath().toString());
            default -> throw new SqlException("0A000", "a lane kernel does not take type " + v.type());
        };
    }

    /** A batch kernel running a lane kernel: the rows before a failing row stand. */
    static HostFunction.BatchKernel batch(List<SqlType> arguments, SqlType result, Kernel kernel) {
        return (columns, output) -> {
            int n = columns.isEmpty() ? 1 : columns.getFirst().size();
            var lanes = new ArrayList<Lane>(columns.size());
            for (int c = 0; c < columns.size(); c++) lanes.add(lane(arguments.get(c), columns.get(c)));
            Out out = out(result, n);
            try { kernel.apply(List.copyOf(lanes), out); }
            catch (LaneException failure) {
                for (int i = 0; i < failure.row() && i < n; i++) output.add(value(result, out, i));
                throw failure.error();
            }
            for (int i = 0; i < n; i++) output.add(value(result, out, i));
        };
    }
}
