package org.jed.hostext;

import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;

import org.jed.Environment;
import org.jed.HostFunction;
import org.jed.HostGistOpclass;
import org.jed.HostType;
import org.jed.SqlException;
import org.jed.SqlType;
import org.jed.SqlValue;

/**
 * jed's worked example of a host type extension: PostgreSQL's inet and cidr network address types,
 * with their functions, operators, casts and a GiST operator class, built only on the public
 * host-type surface (spec/design/host-types.md §11). A port of impl/go/hostext/inet.
 *
 * <p>Register it on an environment builder before opening a database that uses it:
 * {@code Inet.register(builder)}.
 */
public final class Inet {
    /** The component identity recorded for both types and every function. */
    public static final String COMPONENT_ID = "jed.example/inet";

    // The two types, fresh per registration (a HostType is mutable until registered and carries its
    // GiST opclass, so it must not be shared across environments). Both are of PostgreSQL's network
    // category I, and inet is its preferred type (§2.4, §11).
    private final HostType inetType;
    private final HostType cidrType;

    private Inet() {
        inetType = HostType.of("inet", COMPONENT_ID, text -> input(text, false), body -> output(body, false))
            .withCategory('I').preferred();
        cidrType = HostType.of("cidr", COMPONENT_ID, text -> input(text, true), body -> output(body, true))
            .withCategory('I');
    }

    /** The five containment/overlap operators and the functions behind them. */
    private static final String[][] NETWORK_OPS = {
        {"<<", "network_sub"},
        {"<<=", "network_subeq"},
        {">>", "network_sup"},
        {">>=", "network_supeq"},
        {"&&", "network_overlap"},
    };

    /**
     * Adds the inet and cidr types, their functions, casts, operators and the inet_ops GiST operator
     * class to builder.
     */
    public static void register(Environment.Builder builder) {
        new Inet().registerOn(builder);
    }

    private void registerOn(Environment.Builder b) {
        b.registerType(inetType);
        b.registerType(cidrType);
        for (Function f : functions()) {
            List<SqlType> args = new ArrayList<>();
            for (String a : f.args) args.add(typeOf(a));
            HostFunction hf = HostFunction.scalar(f.name, args, typeOf(f.result), f.kernel)
                .volatility(HostFunction.Volatility.IMMUTABLE)
                .crossCore(true)
                .component(COMPONENT_ID + "/" + f.name + "(" + String.join(",", f.args) + ")", 0);
            b.registerFunction(hf);
        }
        String[][] casts = {
            {"cidr", "inet", "inet", "implicit"},
            {"inet", "cidr", "cidr", "assignment"},
            {"inet", "text", "text", "explicit"},
            {"cidr", "text", "text", "explicit"},
        };
        for (String[] c : casts) b.registerCast(c[0], c[1], c[2], c[3]);
        String[][] pairs = {{"inet", "inet"}, {"cidr", "inet"}, {"inet", "cidr"}, {"cidr", "cidr"}};
        for (String[] p : pairs) {
            for (String[] o : NETWORK_OPS) b.registerOperator(o[0], o[1], p[0], p[1],
                switch (o[0]) { case "<<" -> ">>"; case "<<=" -> ">>="; case ">>" -> "<<"; case ">>=" -> "<<="; default -> o[0]; });
        }
        String[][] arith = {
            {"+", "inetpl", "inet", "i64"},
            {"+", "int8pl_inet", "i64", "inet"},
            {"-", "inetmi_int8", "inet", "i64"},
            {"-", "inetmi", "inet", "inet"},
        };
        for (String[] o : arith) b.registerOperator(o[0], o[1], o[2], o[3]);
        for (String t : new String[] {"inet", "cidr"}) {
            List<HostGistOpclass.Operator> ops = new ArrayList<>();
            for (String right : new String[] {"inet", "cidr"}) {
                for (String[] o : NETWORK_OPS) ops.add(new HostGistOpclass.Operator(o[0], right));
            }
            b.registerGistOpclass(t, new HostGistOpclass("inet_ops", ops, Inet::leafKey, Inet::union, Inet::consistent, true));
        }
    }

    private SqlType typeOf(String name) {
        return switch (name) {
            case "inet" -> inetType.type();
            case "cidr" -> cidrType.type();
            case "text" -> SqlType.TEXT;
            case "i32" -> SqlType.I32;
            case "i64" -> SqlType.I64;
            case "bool" -> SqlType.BOOLEAN;
            default -> throw new IllegalStateException("unknown type " + name);
        };
    }

    // ---- input / output ------------------------------------------------------------------------

    /** network_in. */
    static byte[] input(String text, boolean isCidr) {
        String typ = isCidr ? "cidr" : "inet";
        Addr a = new Addr();
        int bits;
        Cstr src = new Cstr(text.getBytes(StandardCharsets.UTF_8), 0);
        if (text.indexOf(':') >= 0) {
            a.family = FAMILY_V6;
            bits = cidrPtonV6(src, a.ip);
        } else {
            a.family = FAMILY_V4;
            bits = isCidr ? cidrPtonV4(src, a.ip) : netPtonV4(src, a.ip);
        }
        if (bits < 0 || bits > a.maxbits()) {
            throw new SqlException("22P02", "invalid input syntax for type " + typ + ": \"" + text + "\"");
        }
        if (isCidr && !addressOK(a.bytes(), bits)) {
            // Go also carries Detail "Value has bits set to right of mask."
            throw new SqlException("22P02", "invalid cidr value: \"" + text + "\"");
        }
        a.bits = bits;
        return a.body();
    }

    /** network_out. */
    static String output(byte[] body, boolean isCidr) {
        Addr a = decode(body);
        if (a == null) return "";
        String s = netNtop(a.family, a.bytes(), a.bits);
        if (isCidr && s.indexOf('/') < 0) s += "/" + a.bits;
        return s;
    }

    // ---- GiST opclass --------------------------------------------------------------------------

    // A bound is `family ‖ bits ‖ prefix`: the leading bits shared by every network under it, its
    // bytes masked past bits. Family 0 (with bits 0) covers both families (host-types.md §11).

    /** A row's bound: its own network. */
    static byte[] leafKey(byte[] body) {
        Addr a = decode(body);
        if (a == null) return new byte[] {0, 0};
        return boundOf(a.family, a.bits, a.bytes());
    }

    static byte[] boundOf(int family, int bits, byte[] ip) {
        int n = (bits + 7) / 8;
        byte[] masked = maskBytes(Arrays.copyOf(ip, n), bits);
        byte[] out = new byte[2 + n];
        out[0] = (byte) family;
        out[1] = (byte) bits;
        System.arraycopy(masked, 0, out, 2, n);
        return out;
    }

    /** Keeps the prefix two bounds share. */
    static byte[] union(byte[] x, byte[] y) {
        if (x.length < 2 || y.length < 2 || x[0] == 0 || y[0] == 0 || x[0] != y[0]) return new byte[] {0, 0};
        int n = x[1] & 0xFF;
        if ((y[1] & 0xFF) < n) n = y[1] & 0xFF;
        byte[] xp = Arrays.copyOfRange(x, 2, x.length), yp = Arrays.copyOfRange(y, 2, y.length);
        n = bitncommon(padded(xp, n), padded(yp, n), n);
        return boundOf(x[0] & 0xFF, n, padded(xp, n));
    }

    /** p extended with zero bytes to hold bits bits. */
    static byte[] padded(byte[] p, int bits) {
        int need = (bits + 7) / 8;
        if (p.length >= need) return p;
        return Arrays.copyOf(p, need);
    }

    /**
     * Whether a row under bound could satisfy `row SYMBOL query` for any of the five operators: same
     * family, and bound and query agree on their first min(bound bits, query bits) bits.
     */
    static boolean consistent(byte[] bound, String symbol, SqlValue query) {
        if (bound.length < 2 || bound[0] == 0) return true;
        Addr q = decode(query.hostBody());
        if (q == null) return true;
        if ((bound[0] & 0xFF) != q.family) return false;
        int n = bound[1] & 0xFF;
        if (q.bits < n) n = q.bits;
        return bitncmp(padded(Arrays.copyOfRange(bound, 2, bound.length), n), q.bytes(), n) == 0;
    }

    // ---- functions (PostgreSQL's network.c) ----------------------------------------------------

    // Every function is strict (jed never passes a NULL to a host kernel), immutable and cross-core.

    private record Function(String name, String[] args, String result, HostFunction.ScalarKernel kernel) {}

    private List<Function> functions() {
        List<Function> fs = new ArrayList<>();
        for (String t : new String[] {"inet", "cidr"}) {
            boolean cidr = t.equals("cidr");
            fs.add(new Function("abbrev", new String[] {t}, "text", args -> {
                Addr a = arg(args.get(0));
                if (cidr) return SqlValue.ofText(cidrNtop(a.family, a.bytes(), a.bits));
                return SqlValue.ofText(netNtop(a.family, a.bytes(), a.bits));
            }));
            // text: network_show — the whole address, always with /bits.
            fs.add(new Function("text", new String[] {t}, "text", args -> {
                Addr a = arg(args.get(0));
                String s = netNtop(a.family, a.bytes(), a.maxbits());
                return SqlValue.ofText(s + "/" + a.bits);
            }));
            fs.add(new Function("set_masklen", new String[] {t, "i32"}, t, args -> {
                Addr a = arg(args.get(0));
                int bits = (int) args.get(1).asInteger();
                if (bits == -1) bits = a.maxbits();
                if (bits < 0 || bits > a.maxbits()) throw new SqlException("22023", "invalid mask length: " + bits);
                if (cidr) return cidrType.value(setMasklen(a, bits).body());
                a.bits = bits;
                return inetType.value(a.body());
            }));
        }
        fs.add(new Function("broadcast", new String[] {"inet"}, "inet", args -> {
            Addr a = arg(args.get(0));
            int bits = a.bits;
            for (int k = 0; k < a.size(); k++) {
                int mask;
                if (bits >= 8) {
                    mask = 0;
                    bits -= 8;
                } else if (bits == 0) {
                    mask = 0xff;
                } else {
                    mask = 0xff >> bits;
                    bits = 0;
                }
                a.ip[k] = (byte) (a.ip[k] | mask);
            }
            return inetType.value(a.body());
        }));
        fs.add(new Function("family", new String[] {"inet"}, "i32", args -> {
            if (arg(args.get(0)).family == FAMILY_V4) return SqlValue.ofInteger(SqlType.I32, 4);
            return SqlValue.ofInteger(SqlType.I32, 6);
        }));
        // host: the whole address, never a mask.
        fs.add(new Function("host", new String[] {"inet"}, "text", args -> {
            Addr a = arg(args.get(0));
            return SqlValue.ofText(netNtop(a.family, a.bytes(), a.maxbits()));
        }));
        fs.add(new Function("hostmask", new String[] {"inet"}, "inet", args -> {
            Addr a = arg(args.get(0));
            Addr d = new Addr();
            d.family = a.family;
            int bits = a.maxbits() - a.bits;
            for (int k = a.size() - 1; bits > 0; k--) {
                if (bits >= 8) {
                    d.ip[k] = (byte) 0xff;
                    bits -= 8;
                } else {
                    d.ip[k] = (byte) (0xff >> (8 - bits));
                    bits = 0;
                }
            }
            d.bits = a.maxbits();
            return inetType.value(d.body());
        }));
        fs.add(new Function("netmask", new String[] {"inet"}, "inet", args -> {
            Addr a = arg(args.get(0));
            Addr d = new Addr();
            d.family = a.family;
            int bits = a.bits;
            for (int k = 0; bits > 0; k++) {
                if (bits >= 8) {
                    d.ip[k] = (byte) 0xff;
                    bits -= 8;
                } else {
                    d.ip[k] = (byte) (0xff << (8 - bits));
                    bits = 0;
                }
            }
            d.bits = a.maxbits();
            return inetType.value(d.body());
        }));
        fs.add(new Function("masklen", new String[] {"inet"}, "i32", args ->
            SqlValue.ofInteger(SqlType.I32, arg(args.get(0)).bits)));
        fs.add(new Function("network", new String[] {"inet"}, "cidr", args -> {
            Addr a = arg(args.get(0));
            return cidrType.value(setMasklen(a, a.bits).body());
        }));
        fs.add(new Function("inet_merge", new String[] {"inet", "inet"}, "cidr", args -> {
            Addr a = arg(args.get(0)), b = arg(args.get(1));
            if (a.family != b.family) throw new SqlException("22023", "cannot merge addresses from different families");
            int n = a.bits;
            if (b.bits < n) n = b.bits;
            return cidrType.value(setMasklen(a, bitncommon(a.bytes(), b.bytes(), n)).body());
        }));
        fs.add(new Function("inet_same_family", new String[] {"inet", "inet"}, "bool", args ->
            SqlValue.ofBoolean(arg(args.get(0)).family == arg(args.get(1)).family)));
        // The cast functions: cidr(inet) is inet_to_cidr; inet(cidr) relabels (PostgreSQL's binary
        // coercion), since a cidr's body is already a valid inet body.
        fs.add(new Function("cidr", new String[] {"inet"}, "cidr", args -> {
            Addr a = arg(args.get(0));
            return cidrType.value(setMasklen(a, a.bits).body());
        }));
        fs.add(new Function("inet", new String[] {"cidr"}, "inet", args -> inetType.value(args.get(0).hostBody())));
        // The operator functions, over every inet/cidr operand pair so a cidr column is indexable
        // without a cast.
        for (String l : new String[] {"inet", "cidr"}) {
            for (String r : new String[] {"inet", "cidr"}) {
                fs.add(new Function("network_sub", new String[] {l, r}, "bool", boolOp((a, b) ->
                    a.bits > b.bits && bitncmp(a.bytes(), b.bytes(), b.bits) == 0)));
                fs.add(new Function("network_subeq", new String[] {l, r}, "bool", boolOp((a, b) ->
                    a.bits >= b.bits && bitncmp(a.bytes(), b.bytes(), b.bits) == 0)));
                fs.add(new Function("network_sup", new String[] {l, r}, "bool", boolOp((a, b) ->
                    a.bits < b.bits && bitncmp(a.bytes(), b.bytes(), a.bits) == 0)));
                fs.add(new Function("network_supeq", new String[] {l, r}, "bool", boolOp((a, b) ->
                    a.bits <= b.bits && bitncmp(a.bytes(), b.bytes(), a.bits) == 0)));
                fs.add(new Function("network_overlap", new String[] {l, r}, "bool", boolOp((a, b) -> {
                    int n = a.bits;
                    if (b.bits < n) n = b.bits;
                    return bitncmp(a.bytes(), b.bytes(), n) == 0;
                })));
            }
        }
        fs.add(new Function("inetpl", new String[] {"inet", "i64"}, "inet", args ->
            inetpl(arg(args.get(0)), args.get(1).asInteger())));
        fs.add(new Function("int8pl_inet", new String[] {"i64", "inet"}, "inet", args ->
            inetpl(arg(args.get(1)), args.get(0).asInteger())));
        // PostgreSQL negates in two's complement: -minimum is minimum.
        fs.add(new Function("inetmi_int8", new String[] {"inet", "i64"}, "inet", args ->
            inetpl(arg(args.get(0)), -args.get(1).asInteger())));
        fs.add(new Function("inetmi", new String[] {"inet", "inet"}, "i64", args ->
            inetmi(arg(args.get(0)), arg(args.get(1)))));
        return fs;
    }

    /** A host argument decoded (always a well-formed inet or cidr body). */
    private static Addr arg(SqlValue v) {
        Addr a = decode(v.hostBody());
        return a == null ? new Addr() : a;
    }

    @FunctionalInterface private interface AddrPredicate { boolean test(Addr a, Addr b); }

    /** A family-checked binary predicate: different families are never related. */
    private static HostFunction.ScalarKernel boolOp(AddrPredicate f) {
        return args -> {
            Addr a = arg(args.get(0)), b = arg(args.get(1));
            if (a.family != b.family) return SqlValue.ofBoolean(false);
            return SqlValue.ofBoolean(f.test(a, b));
        };
    }

    /** cidr_set_masklen_internal: the address masked to bits. */
    private static Addr setMasklen(Addr a, int bits) {
        Addr d = new Addr();
        d.family = a.family;
        d.bits = bits;
        byte[] m = maskBytes(a.bytes(), bits);
        System.arraycopy(m, 0, d.ip, 0, m.length);
        return d;
    }

    private static SqlException outOfRange() {
        return new SqlException("22003", "result is out of range");
    }

    /** internal_inetpl: the address plus addend, keeping the mask length. */
    private SqlValue inetpl(Addr a, long addend) {
        Addr d = a.copy();
        int carry = 0;
        for (int k = a.size() - 1; k >= 0; k--) {
            carry = (a.ip[k] & 0xFF) + (int) (addend & 0xff) + carry;
            d.ip[k] = (byte) carry;
            carry >>= 8;
            addend &= ~0xffL;
            addend /= 0x100;
        }
        if (!((addend == 0 && carry == 0) || (addend == -1 && carry == 1))) throw outOfRange();
        return inetType.value(d.body());
    }

    /** network.c's inetmi: the difference of two addresses as an i64. */
    private static SqlValue inetmi(Addr a, Addr b) {
        if (a.family != b.family) throw new SqlException("22023", "cannot subtract inet values of different sizes");
        long res = 0;
        int carry = 1;
        int byteN = 0;
        for (int k = a.size() - 1; k >= 0; k--) {
            carry = (a.ip[k] & 0xFF) + (~(b.ip[k] & 0xFF) & 0xff) + carry;
            int lobyte = carry & 0xff;
            if (byteN < 8) {
                res |= ((long) lobyte) << (byteN * 8);
            } else if ((res < 0 && lobyte != 0xff) || (res >= 0 && lobyte != 0)) {
                throw outOfRange();
            }
            carry >>= 8;
            byteN++;
        }
        if (carry == 0 && byteN < 8) res |= -1L << (byteN * 8);
        return SqlValue.ofInteger(SqlType.I64, res);
    }

    // ---- the address layer (inet_net_pton.c, inet_net_ntop.c, inet_cidr_ntop.c) ----------------

    // Ported line for line so every quirk of the text forms PostgreSQL accepts and prints carries
    // over (spec/design/host-types.md §11). Bit and byte arithmetic only — no library parsing.

    static final int FAMILY_V4 = 0x04;
    static final int FAMILY_V6 = 0x06;

    /** One decoded inet/cidr value: family, mask length and the full address (4 or 16 bytes). */
    static final class Addr {
        int family;
        int bits;
        final byte[] ip = new byte[16];

        int size() { return family == FAMILY_V4 ? 4 : 16; }
        int maxbits() { return size() * 8; }
        byte[] bytes() { return Arrays.copyOf(ip, size()); }
        Addr copy() {
            Addr d = new Addr();
            d.family = family;
            d.bits = bits;
            System.arraycopy(ip, 0, d.ip, 0, 16);
            return d;
        }
        /** The canonical body `family ‖ network ‖ bits ‖ address`, in PostgreSQL's network_cmp order. */
        byte[] body() {
            int n = size();
            byte[] out = new byte[2 + 2 * n];
            out[0] = (byte) family;
            System.arraycopy(maskBytes(bytes(), bits), 0, out, 1, n);
            out[1 + n] = (byte) bits;
            System.arraycopy(ip, 0, out, 2 + n, n);
            return out;
        }
    }

    /** Reads a canonical body; null for a body the input never produces. */
    static Addr decode(byte[] body) {
        Addr a = new Addr();
        if (body.length == 0) return null;
        a.family = body[0] & 0xFF;
        int n;
        switch (a.family) {
            case FAMILY_V4 -> n = 4;
            case FAMILY_V6 -> n = 16;
            default -> { return null; }
        }
        if (body.length != 2 + 2 * n) return null;
        a.bits = body[1 + n] & 0xFF;
        if (a.bits > n * 8) return null;
        System.arraycopy(body, 2 + n, a.ip, 0, n);
        return a;
    }

    /** b with every bit past the first bits cleared. */
    static byte[] maskBytes(byte[] b, int bits) {
        byte[] out = new byte[b.length];
        for (int i = 0; i < b.length; i++) {
            if (bits >= 8) {
                out[i] = b[i];
                bits -= 8;
            } else if (bits > 0) {
                out[i] = (byte) (b[i] & (0xff << (8 - bits)));
                bits = 0;
            }
        }
        return out;
    }

    /** A byte string read as the NUL-terminated C string the PostgreSQL routines walk. */
    private record Cstr(byte[] s, int off) {
        int at(int i) { return off + i < s.length ? s[off + i] & 0xFF : 0; }
        Cstr from(int i) { return new Cstr(s, Math.min(off + i, s.length)); }
    }

    private static boolean isDigit(int c) { return c >= '0' && c <= '9'; }

    /** The hex digit's value, or -1. */
    private static int hexVal(int c) {
        if (c >= '0' && c <= '9') return c - '0';
        if (c >= 'a' && c <= 'f') return c - 'a' + 10;
        if (c >= 'A' && c <= 'F') return c - 'A' + 10;
        return -1;
    }

    /** Saturates a /width being accumulated so absurdly long digit strings stay out of range. */
    private static int widthCap(int bits) { return bits > 1000 ? 1000 : bits; }

    /** inet_net_pton_ipv4 (inet input, IPv4): -1 on any error. */
    static int netPtonV4(Cstr src, byte[] dst) {
        int[] i = {0};
        int n = 0;
        int size = 4;
        int ch;
        for (;;) {
            ch = src.at(i[0]++);
            if (!isDigit(ch)) break;
            int tmp = 0;
            for (;;) {
                tmp = tmp * 10 + (ch - '0');
                if (tmp > 255) return -1;
                ch = src.at(i[0]++);
                if (ch == 0 || !isDigit(ch)) break;
            }
            if (size == 0) return -1;
            size--;
            dst[n] = (byte) tmp;
            n++;
            if (ch == 0 || ch == '/') break;
            if (ch != '.') return -1;
        }
        int bits = -1;
        if (ch == '/' && isDigit(src.at(i[0])) && n > 0) {
            ch = src.at(i[0]++);
            bits = 0;
            for (;;) {
                bits = widthCap(bits * 10 + (ch - '0'));
                ch = src.at(i[0]++);
                if (ch == 0 || !isDigit(ch)) break;
            }
            if (ch != 0) return -1;
            if (bits > 32) return -1;
        }
        if (ch != 0) return -1;
        if (bits == -1) {
            if (n == 4) bits = 32;
            else return -1;
        }
        if (n == 0) return -1;
        if (bits / 8 > n) return -1;
        for (; n < 4; n++) dst[n] = 0;
        return bits;
    }

    /** inet_cidr_pton_ipv4 (cidr input, IPv4, size 4): -1 on any error. */
    static int cidrPtonV4(Cstr src, byte[] dst) {
        int i = 0;
        int n = 0;
        int size = 4;
        int ch = src.at(i++);
        if (ch == '0' && (src.at(i) == 'x' || src.at(i) == 'X')) {
            if (hexVal(src.at(i + 1)) >= 0) {
                // Hexadecimal: eat the nybble string.
                int dirty = 0;
                int tmp = 0;
                i++; // skip x or X
                for (;;) {
                    ch = src.at(i++);
                    int h = hexVal(ch);
                    if (ch == 0 || h < 0) break;
                    if (dirty == 0) tmp = h;
                    else tmp = tmp << 4 | h;
                    dirty++;
                    if (dirty == 2) {
                        if (size <= 0) return -1;
                        size--;
                        dst[n] = (byte) tmp;
                        n++;
                        dirty = 0;
                    }
                }
                if (dirty != 0) {
                    if (size <= 0) return -1;
                    size--;
                    dst[n] = (byte) (tmp << 4);
                    n++;
                }
                return cidrV4Width(src, i, ch, dst, n, size);
            }
        }
        if (!isDigit(ch)) return -1;
        // Decimal: eat the dotted digit string.
        for (;;) {
            int tmp = 0;
            for (;;) {
                tmp = tmp * 10 + (ch - '0');
                if (tmp > 255) return -1;
                ch = src.at(i++);
                if (ch == 0 || !isDigit(ch)) break;
            }
            if (size <= 0) return -1;
            size--;
            dst[n] = (byte) tmp;
            n++;
            if (ch == 0 || ch == '/') break;
            if (ch != '.') return -1;
            ch = src.at(i++);
            if (!isDigit(ch)) return -1;
        }
        return cidrV4Width(src, i, ch, dst, n, size);
    }

    /** Finishes inet_cidr_pton_ipv4 after the address: the /width, the classful default, the zero extension. */
    private static int cidrV4Width(Cstr src, int i, int ch, byte[] dst, int n, int size) {
        int bits = -1;
        if (ch == '/' && isDigit(src.at(i)) && n > 0) {
            ch = src.at(i++);
            bits = 0;
            for (;;) {
                bits = widthCap(bits * 10 + (ch - '0'));
                ch = src.at(i++);
                if (ch == 0 || !isDigit(ch)) break;
            }
            if (ch != 0) return -1;
            if (bits > 32) return -1;
        }
        if (ch != 0) return -1;
        if (n == 0) return -1;
        if (bits == -1) {
            int d0 = dst[0] & 0xFF;
            if (d0 >= 240) bits = 32; // class E
            else if (d0 >= 224) bits = 8; // class D
            else if (d0 >= 192) bits = 24; // class C
            else if (d0 >= 128) bits = 16; // class B
            else bits = 8; // class A
            if (bits < n * 8) bits = n * 8;
            if (bits == 8 && d0 == 224) bits = 4;
        }
        while (bits > n * 8) {
            if (size <= 0) return -1;
            size--;
            dst[n] = 0;
            n++;
        }
        return bits;
    }

    /** inet_net_pton.c's getbits: a /width of at most 128 with no leading zeros; -1 on failure. */
    private static int getbits(Cstr src) {
        int val = 0, n = 0;
        for (int i = 0; ; i++) {
            int ch = src.at(i);
            if (ch == 0) break;
            if (!isDigit(ch)) return -1;
            if (n != 0 && val == 0) return -1; // no leading zeros
            n++;
            val = val * 10 + (ch - '0');
            if (val > 128) return -1;
        }
        if (n == 0) return -1;
        return val;
    }

    /** inet_net_pton.c's getv4: an embedded dotted quad (and optional /width) in IPv6 input. */
    private static boolean getv4(Cstr src, byte[] dst, int dstOff, int[] bits) {
        int val = 0, n = 0, o = 0;
        for (int i = 0; ; i++) {
            int ch = src.at(i);
            if (ch == 0) break;
            if (isDigit(ch)) {
                if (n != 0 && val == 0) return false; // no leading zeros
                n++;
                val = val * 10 + (ch - '0');
                if (val > 255) return false;
                continue;
            }
            if (ch == '.' || ch == '/') {
                if (o > 3) return false; // too many octets
                dst[dstOff + o] = (byte) val;
                o++;
                if (ch == '/') {
                    int b = getbits(src.from(i + 1));
                    if (b < 0) return false;
                    bits[0] = b;
                    return true;
                }
                val = 0;
                n = 0;
                continue;
            }
            return false;
        }
        if (n == 0) return false;
        if (o > 3) return false;
        dst[dstOff + o] = (byte) val;
        return true;
    }

    /** inet_cidr_pton_ipv6 (inet and cidr input, IPv6): -1 on any error. */
    static int cidrPtonV6(Cstr src, byte[] dst) {
        byte[] tmp = new byte[16];
        int tp = 0, endp = 16, colonp = -1;
        int i = 0;
        if (src.at(0) == ':') {
            i = 1;
            if (src.at(1) != ':') return -1;
        }
        int curtok = i;
        boolean sawXdigit = false;
        int val = 0, digits = 0;
        int[] bits = {-1};
        for (;;) {
            int ch = src.at(i);
            i++;
            if (ch == 0) break;
            int h = hexVal(ch);
            if (h >= 0) {
                val = val << 4 | h;
                digits++;
                if (digits > 4) return -1;
                sawXdigit = true;
                continue;
            }
            if (ch == ':') {
                curtok = i;
                if (!sawXdigit) {
                    if (colonp >= 0) return -1;
                    colonp = tp;
                    continue;
                } else if (src.at(i) == 0) {
                    return -1;
                }
                if (tp + 2 > endp) return -1;
                tmp[tp] = (byte) (val >> 8);
                tmp[tp + 1] = (byte) val;
                tp += 2;
                sawXdigit = false;
                digits = 0;
                val = 0;
                continue;
            }
            if (ch == '.' && tp + 4 <= endp && getv4(src.from(curtok), tmp, tp, bits)) {
                tp += 4;
                sawXdigit = false;
                break;
            }
            if (ch == '/') {
                int b = getbits(src.from(i));
                if (b >= 0) {
                    bits[0] = b;
                    break;
                }
            }
            return -1;
        }
        if (sawXdigit) {
            if (tp + 2 > endp) return -1;
            tmp[tp] = (byte) (val >> 8);
            tmp[tp + 1] = (byte) val;
            tp += 2;
        }
        if (bits[0] == -1) bits[0] = 128;
        if (colonp >= 0) {
            int n = tp - colonp;
            if (tp == endp) return -1;
            for (int k = 1; k <= n; k++) {
                tmp[endp - k] = tmp[colonp + n - k];
                tmp[colonp + n - k] = 0;
            }
            tp = endp;
        }
        if (tp != endp) return -1;
        System.arraycopy(tmp, 0, dst, 0, 16);
        return bits[0];
    }

    /** network.c's addressOK: no bit set right of the mask. */
    static boolean addressOK(byte[] a, int bits) {
        int maxbits = a.length * 8;
        if (bits == maxbits) return true;
        int b = bits / 8;
        int mask = 0xff;
        if (bits != 0) mask >>= bits % 8;
        for (; b < a.length; b++) {
            if ((a[b] & mask) != 0) return false;
            mask = 0xff;
        }
        return true;
    }

    /** pg_inet_net_ntop: inet output (the mask omitted when it is the whole address). */
    static String netNtop(int family, byte[] ip, int bits) {
        if (family == FAMILY_V4) {
            StringBuilder sb = new StringBuilder();
            for (int k = 0; k < 4; k++) {
                if (k > 0) sb.append('.');
                sb.append(ip[k] & 0xFF);
            }
            if (bits != 32) sb.append('/').append(bits);
            return sb.toString();
        }
        int[] words = new int[8];
        for (int k = 0; k < 16; k++) words[k / 2] |= (ip[k] & 0xFF) << ((1 - k % 2) * 8);
        int bestBase = -1, bestLen = 0, curBase = -1, curLen = 0;
        for (int k = 0; k < 8; k++) {
            if (words[k] == 0) {
                if (curBase == -1) {
                    curBase = k;
                    curLen = 1;
                } else {
                    curLen++;
                }
            } else if (curBase != -1) {
                if (bestBase == -1 || curLen > bestLen) {
                    bestBase = curBase;
                    bestLen = curLen;
                }
                curBase = -1;
            }
        }
        if (curBase != -1 && (bestBase == -1 || curLen > bestLen)) {
            bestBase = curBase;
            bestLen = curLen;
        }
        if (bestBase != -1 && bestLen < 2) bestBase = -1;
        StringBuilder sb = new StringBuilder();
        for (int k = 0; k < 8; k++) {
            if (bestBase != -1 && k >= bestBase && k < bestBase + bestLen) {
                if (k == bestBase) sb.append(':');
                continue;
            }
            if (k != 0) sb.append(':');
            if (k == 6 && bestBase == 0 && (bestLen == 6 || (bestLen == 7 && words[7] != 0x0001) || (bestLen == 5 && words[5] == 0xffff))) {
                sb.append(ip[12] & 0xFF).append('.').append(ip[13] & 0xFF).append('.').append(ip[14] & 0xFF).append('.').append(ip[15] & 0xFF);
                break;
            }
            sb.append(Integer.toHexString(words[k]));
        }
        if (bestBase != -1 && bestBase + bestLen == 8) sb.append(':');
        if (bits != -1 && bits != 128) sb.append('/').append(bits);
        return sb.toString();
    }

    /** pg_inet_cidr_ntop: abbrev(cidr), which prints only the network's significant part. */
    static String cidrNtop(int family, byte[] ip, int bits) {
        StringBuilder sb = new StringBuilder();
        if (family == FAMILY_V4) {
            if (bits == 0) sb.append('0');
            int k = 0;
            for (int b = bits / 8; b > 0; b--) {
                sb.append(ip[k] & 0xFF);
                k++;
                if (b > 1) sb.append('.');
            }
            int b = bits % 8;
            if (b > 0) {
                if (sb.length() > 0) sb.append('.');
                int m = ((1 << b) - 1) << (8 - b);
                sb.append((ip[k] & 0xFF) & m);
            }
            sb.append('/').append(bits);
            return sb.toString();
        }
        if (bits == 0) {
            sb.append("::");
        } else {
            int[] s = new int[16];
            int p = (bits + 7) / 8;
            for (int k = 0; k < p; k++) s[k] = ip[k] & 0xFF;
            int rb = bits % 8;
            if (rb != 0) s[p - 1] &= (0xff << (8 - rb)) & 0xff;
            int words = (bits + 15) / 16;
            if (words == 1) words = 2;
            int zeroS = 0, zeroL = 0, tmpS = 0, tmpL = 0;
            for (int k = 0; k < words * 2; k += 2) {
                if ((s[k] | s[k + 1]) == 0) {
                    if (tmpL == 0) tmpS = k / 2;
                    tmpL++;
                } else if (tmpL != 0 && zeroL < tmpL) {
                    zeroS = tmpS;
                    zeroL = tmpL;
                    tmpL = 0;
                }
            }
            if (tmpL != 0 && zeroL < tmpL) {
                zeroS = tmpS;
                zeroL = tmpL;
            }
            boolean isV4 = zeroL != words && zeroS == 0 && (zeroL == 6 || (zeroL == 5 && s[10] == 0xff && s[11] == 0xff) || (zeroL == 7 && s[14] != 0 && s[15] != 1));
            int si = 0;
            for (int w = 0; w < words; w++) {
                if (zeroL != 0 && w >= zeroS && w < zeroS + zeroL) {
                    if (w == zeroS) sb.append(':');
                    if (w == words - 1) sb.append(':');
                    si += 2;
                    continue;
                }
                if (isV4 && w > 5) {
                    sb.append(w == 6 ? ':' : '.');
                    sb.append(s[si]);
                    si++;
                    if (w != 7 || bits > 120) {
                        sb.append('.');
                        sb.append(s[si]);
                        si++;
                    }
                } else {
                    if (sb.length() > 0) sb.append(':');
                    sb.append(Integer.toHexString(s[si] * 256 + s[si + 1]));
                    si += 2;
                }
            }
        }
        sb.append('/').append(bits);
        return sb.toString();
    }

    /** network.c's bitncmp: compare the first n bits of l and r. */
    static int bitncmp(byte[] l, byte[] r, int n) {
        int b = n / 8;
        for (int k = 0; k < b; k++) {
            int lk = l[k] & 0xFF, rk = r[k] & 0xFF;
            if (lk != rk) return lk > rk ? 1 : -1;
        }
        if (n % 8 == 0) return 0;
        int lb = l[b] & 0xFF, rb = r[b] & 0xFF;
        for (int k = n % 8; k > 0; k--) {
            boolean lh = (lb & 0x80) != 0, rh = (rb & 0x80) != 0;
            if (lh != rh) return lh ? 1 : -1;
            lb <<= 1;
            rb <<= 1;
        }
        return 0;
    }

    /** network.c's bitncommon: how many leading bits of the first n l and r share. */
    static int bitncommon(byte[] l, byte[] r, int n) {
        int nbits = n % 8;
        int b = 0;
        for (; b < n / 8; b++) {
            if (l[b] != r[b]) {
                nbits = 7;
                break;
            }
        }
        if (nbits != 0) {
            int diff = (l[b] ^ r[b]) & 0xFF;
            while ((diff >> (8 - nbits)) != 0) nbits--;
        }
        return 8 * b + nbits;
    }
}
