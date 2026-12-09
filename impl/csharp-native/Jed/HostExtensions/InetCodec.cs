#nullable enable
using System;
using System.Globalization;
using System.Text;

namespace Jed.HostExtensions;

// The address logic of the jed "inet" example host extension (spec/design/host-types.md §11): pure
// byte-array code, ported line for line from the Go core's impl/go/hostext/inet (addr.go,
// functions.go, inet.go), which ports PostgreSQL 18's network.c, inet_net_pton.c, inet_net_ntop.c
// and inet_cidr_ntop.c. No engine types are referenced; the wiring wraps these routines.
//
// Body: family(0x04|0x06) ‖ network (address masked to bits) ‖ bits ‖ address (4 or 16 bytes).
//
// ---- Go registration (inet.go / functions.go), to be mirrored exactly --------------------------
//
// Component id: "jed.example/inet". Each function's component id is
//   "jed.example/inet/" + name + "(" + string.Join(",", args) + ")"
// and every function is VolatilityImmutable, CrossCore(true). Registration order is the order below.
//
// Types: inet (category 'I', preferred), cidr (category 'I'). Input(text, isCidr) / Output(body, isCidr).
//
// Functions (Go loop `for t in ["inet","cidr"]` first, so abbrev(inet), text(inet), set_masklen(inet,i32),
// abbrev(cidr), text(cidr), set_masklen(cidr,i32), then the rest):
//   SQL name           args            result  method
//   abbrev             (inet)          text    Abbrev(body, isCidr: false)
//   text               (inet)          text    Text(body)
//   set_masklen        (inet, i32)     inet    SetMasklen(body, bits, isCidr: false)
//   abbrev             (cidr)          text    Abbrev(body, isCidr: true)
//   text               (cidr)          text    Text(body)
//   set_masklen        (cidr, i32)     cidr    SetMasklen(body, bits, isCidr: true)
//   broadcast          (inet)          inet    Broadcast(body)
//   family             (inet)          i32     Family(body)
//   host               (inet)          text    Host(body)
//   hostmask           (inet)          inet    Hostmask(body)
//   netmask            (inet)          inet    Netmask(body)
//   masklen            (inet)          i32     Masklen(body)
//   network            (inet)          cidr    Network(body)
//   inet_merge         (inet, inet)    cidr    InetMerge(a, b)
//   inet_same_family   (inet, inet)    bool    InetSameFamily(a, b)
//   cidr               (inet)          cidr    Cidr(body)           (inet_to_cidr)
//   inet               (cidr)          inet    Inet(body)           (relabel: body unchanged)
//   then for l in [inet, cidr], for r in [inet, cidr] (order: (inet,inet),(inet,cidr),(cidr,inet),(cidr,cidr)):
//     network_sub      (l, r)          bool    NetworkSub(a, b)     operator <<
//     network_subeq    (l, r)          bool    NetworkSubeq(a, b)   operator <<=
//     network_sup      (l, r)          bool    NetworkSup(a, b)     operator >>
//     network_supeq    (l, r)          bool    NetworkSupeq(a, b)   operator >>=
//     network_overlap  (l, r)          bool    NetworkOverlap(a, b) operator &&
//   inetpl             (inet, i64)     inet    Inetpl(body, addend)
//   int8pl_inet        (i64, inet)     inet    Inetpl(body: args[1], addend: args[0])
//   inetmi_int8        (inet, i64)     inet    InetmiInt8(body, n)
//   inetmi             (inet, inet)    i64     Inetmi(a, b)
//
// Casts (source, target, function, context):
//   (cidr, inet, "inet", Implicit), (inet, cidr, "cidr", Assignment),
//   (inet, text, "text", Explicit), (cidr, text, "text", Explicit)
//
// Operators: for pair in [(inet,inet),(cidr,inet),(inet,cidr),(cidr,cidr)], for o in networkOps:
//   RegisterOperator(o.symbol, o.fn, pair.left, pair.right), networkOps =
//   [("<<","network_sub"),("<<=","network_subeq"),(">>","network_sup"),(">>=","network_supeq"),("&&","network_overlap")]
// then ("+","inetpl",inet,i64), ("+","int8pl_inet",i64,inet), ("-","inetmi_int8",inet,i64), ("-","inetmi",inet,inet).
//
// GiST: for t in [inet, cidr]: opclass "inet_ops" on t, operators = for right in [inet, cidr], for o in
//   networkOps: (o.symbol, right); LeafKey / Union / Consistent below (Consistent ignores the symbol;
//   the query is the right operand's body).
//
// Errors:
//   InetInputException      SQLSTATE 22P02 (invalid_text_representation) — both input messages.
//   InetFunctionException   22023 (invalid_parameter_value): "invalid mask length: N",
//                                 "cannot merge addresses from different families",
//                                 "cannot subtract inet values of different sizes";
//                           22003 (numeric_value_out_of_range): "result is out of range".

/// <summary>An inet/cidr input error: SQLSTATE 22P02 with PostgreSQL's message (and detail).</summary>
internal sealed class InetInputException : Exception
{
    public InetInputException(string message, string? detail) : base(message)
    {
        Detail = detail;
    }

    public string? Detail { get; }

    public string SqlState => "22P02";
}

/// <summary>An inet function kernel error, carrying the SQLSTATE and message Go raises.</summary>
internal sealed class InetFunctionException : Exception
{
    public InetFunctionException(string sqlState, string message) : base(message)
    {
        SqlState = sqlState;
    }

    public string SqlState { get; }
}

internal static class InetCodec
{
    private const byte FamilyV4 = 0x04;
    private const byte FamilyV6 = 0x06;

    private const string InvalidParameterValue = "22023";
    private const string NumericValueOutOfRange = "22003";

    // ---- decoded address ----------------------------------------------------------------------

    private struct Addr
    {
        public byte Family;
        public int Bits;
        public byte[] Ip; // always 16 bytes

        public readonly int Size => Family == FamilyV4 ? 4 : 16;

        public readonly int Maxbits => Size * 8;

        public readonly byte[] Bytes()
        {
            byte[] b = new byte[Size];
            Array.Copy(Ip, b, Size);
            return b;
        }

        public readonly Addr Clone()
        {
            return new Addr { Family = Family, Bits = Bits, Ip = (byte[])Ip.Clone() };
        }

        public readonly byte[] Body()
        {
            int n = Size;
            byte[] outb = new byte[2 + 2 * n];
            outb[0] = Family;
            byte[] masked = MaskBytes(Bytes(), Bits);
            Array.Copy(masked, 0, outb, 1, n);
            outb[1 + n] = (byte)Bits;
            Array.Copy(Ip, 0, outb, 2 + n, n);
            return outb;
        }
    }

    private static Addr NewAddr(byte family) => new Addr { Family = family, Ip = new byte[16] };

    // decode reads a canonical body; false for a body the input never produces.
    private static bool Decode(byte[] body, out Addr a)
    {
        a = NewAddr(0);
        if (body.Length == 0)
        {
            return false;
        }
        a.Family = body[0];
        int n;
        switch (a.Family)
        {
            case FamilyV4:
                n = 4;
                break;
            case FamilyV6:
                n = 16;
                break;
            default:
                return false;
        }
        if (body.Length != 2 + 2 * n)
        {
            return false;
        }
        a.Bits = body[1 + n];
        if (a.Bits > n * 8)
        {
            return false;
        }
        Array.Copy(body, 2 + n, a.Ip, 0, n);
        return true;
    }

    // Arg decodes a kernel argument (always a well-formed body in practice); like Go, an undecodable
    // body yields the zero value (family 0, treated as 16 bytes).
    private static Addr Arg(byte[] body)
    {
        Decode(body, out Addr a);
        return a;
    }

    // maskBytes returns b with every bit past the first bits cleared.
    private static byte[] MaskBytes(byte[] b, int bits)
    {
        byte[] outb = new byte[b.Length];
        for (int i = 0; i < b.Length; i++)
        {
            if (bits >= 8)
            {
                outb[i] = b[i];
                bits -= 8;
            }
            else if (bits > 0)
            {
                outb[i] = (byte)(b[i] & unchecked((byte)(0xff << (8 - bits))));
                bits = 0;
            }
        }
        return outb;
    }

    private static string Itoa(int v) => v.ToString(CultureInfo.InvariantCulture);

    // ---- C-string reader ----------------------------------------------------------------------

    // At reads s as a NUL-terminated C string starting at offset off: past the end it reads '\0'.
    private static byte At(byte[] s, int i) => i < s.Length ? s[i] : (byte)0;

    private static bool IsDigit(byte c) => c >= '0' && c <= '9';

    private static bool HexVal(byte c, out int v)
    {
        if (c >= '0' && c <= '9')
        {
            v = c - '0';
            return true;
        }
        if (c >= 'a' && c <= 'f')
        {
            v = c - 'a' + 10;
            return true;
        }
        if (c >= 'A' && c <= 'F')
        {
            v = c - 'A' + 10;
            return true;
        }
        v = 0;
        return false;
    }

    // widthCap saturates a /width being accumulated (anything above 255 is rejected anyway).
    private static int WidthCap(int bits) => bits > 1000 ? 1000 : bits;

    // netPtonV4 is inet_net_pton_ipv4 (inet input, IPv4): -1 on any error.
    private static int NetPtonV4(byte[] src, byte[] dst)
    {
        int i = 0;
        int n = 0;
        int size = 4;
        byte ch;
        while (true)
        {
            ch = At(src, i++);
            if (!IsDigit(ch))
            {
                break;
            }
            int tmp = 0;
            while (true)
            {
                tmp = tmp * 10 + (ch - '0');
                if (tmp > 255)
                {
                    return -1;
                }
                ch = At(src, i++);
                if (ch == 0 || !IsDigit(ch))
                {
                    break;
                }
            }
            if (size == 0)
            {
                return -1;
            }
            size--;
            dst[n] = (byte)tmp;
            n++;
            if (ch == 0 || ch == '/')
            {
                break;
            }
            if (ch != '.')
            {
                return -1;
            }
        }
        int bits = -1;
        if (ch == '/' && IsDigit(At(src, i)) && n > 0)
        {
            ch = At(src, i++);
            bits = 0;
            while (true)
            {
                bits = WidthCap(bits * 10 + (ch - '0'));
                ch = At(src, i++);
                if (ch == 0 || !IsDigit(ch))
                {
                    break;
                }
            }
            if (ch != 0)
            {
                return -1;
            }
            if (bits > 32)
            {
                return -1;
            }
        }
        if (ch != 0)
        {
            return -1;
        }
        if (bits == -1)
        {
            if (n == 4)
            {
                bits = 32;
            }
            else
            {
                return -1;
            }
        }
        if (n == 0)
        {
            return -1;
        }
        if (bits / 8 > n)
        {
            return -1;
        }
        for (; n < 4; n++)
        {
            dst[n] = 0;
        }
        return bits;
    }

    // cidrPtonV4 is inet_cidr_pton_ipv4 (cidr input, IPv4, size 4): -1 on any error.
    private static int CidrPtonV4(byte[] src, byte[] dst)
    {
        int i = 0;
        int n = 0;
        int size = 4;
        byte ch = At(src, i++);
        if (ch == '0' && (At(src, i) == 'x' || At(src, i) == 'X'))
        {
            if (HexVal(At(src, i + 1), out _))
            {
                // Hexadecimal: eat the nybble string.
                int dirty = 0;
                int tmp = 0;
                i++; // skip x or X
                while (true)
                {
                    ch = At(src, i++);
                    bool ok = HexVal(ch, out int h);
                    if (ch == 0 || !ok)
                    {
                        break;
                    }
                    if (dirty == 0)
                    {
                        tmp = h;
                    }
                    else
                    {
                        tmp = (tmp << 4) | h;
                    }
                    dirty++;
                    if (dirty == 2)
                    {
                        if (size <= 0)
                        {
                            return -1;
                        }
                        size--;
                        dst[n] = (byte)tmp;
                        n++;
                        dirty = 0;
                    }
                }
                if (dirty != 0)
                {
                    if (size <= 0)
                    {
                        return -1;
                    }
                    size--;
                    dst[n] = unchecked((byte)(tmp << 4));
                    n++;
                }
                return CidrV4Width(src, i, ch, dst, n, size);
            }
        }
        if (!IsDigit(ch))
        {
            return -1;
        }
        // Decimal: eat the dotted digit string.
        while (true)
        {
            int tmp = 0;
            while (true)
            {
                tmp = tmp * 10 + (ch - '0');
                if (tmp > 255)
                {
                    return -1;
                }
                ch = At(src, i++);
                if (ch == 0 || !IsDigit(ch))
                {
                    break;
                }
            }
            if (size <= 0)
            {
                return -1;
            }
            size--;
            dst[n] = (byte)tmp;
            n++;
            if (ch == 0 || ch == '/')
            {
                break;
            }
            if (ch != '.')
            {
                return -1;
            }
            ch = At(src, i++);
            if (!IsDigit(ch))
            {
                return -1;
            }
        }
        return CidrV4Width(src, i, ch, dst, n, size);
    }

    // cidrV4Width finishes inet_cidr_pton_ipv4 after the address: the /width, the classful default,
    // and the zero extension.
    private static int CidrV4Width(byte[] src, int i, byte ch, byte[] dst, int n, int size)
    {
        int bits = -1;
        if (ch == '/' && IsDigit(At(src, i)) && n > 0)
        {
            ch = At(src, i++);
            bits = 0;
            while (true)
            {
                bits = WidthCap(bits * 10 + (ch - '0'));
                ch = At(src, i++);
                if (ch == 0 || !IsDigit(ch))
                {
                    break;
                }
            }
            if (ch != 0)
            {
                return -1;
            }
            if (bits > 32)
            {
                return -1;
            }
        }
        if (ch != 0)
        {
            return -1;
        }
        if (n == 0)
        {
            return -1;
        }
        if (bits == -1)
        {
            if (dst[0] >= 240)
            {
                bits = 32; // class E
            }
            else if (dst[0] >= 224)
            {
                bits = 8; // class D
            }
            else if (dst[0] >= 192)
            {
                bits = 24; // class C
            }
            else if (dst[0] >= 128)
            {
                bits = 16; // class B
            }
            else
            {
                bits = 8; // class A
            }
            if (bits < n * 8)
            {
                bits = n * 8;
            }
            if (bits == 8 && dst[0] == 224)
            {
                bits = 4;
            }
        }
        while (bits > n * 8)
        {
            if (size <= 0)
            {
                return -1;
            }
            size--;
            dst[n] = 0;
            n++;
        }
        return bits;
    }

    // getbits is inet_net_pton.c's getbits over the C string at src[off..]: a /width of at most 128
    // with no leading zeros.
    private static bool Getbits(byte[] src, int off, ref int bits)
    {
        int val = 0, n = 0;
        for (int i = 0; ; i++)
        {
            byte ch = At(src, off + i);
            if (ch == 0)
            {
                break;
            }
            if (!IsDigit(ch))
            {
                return false;
            }
            if (n != 0 && val == 0)
            {
                return false; // no leading zeros
            }
            n++;
            val = val * 10 + (ch - '0');
            if (val > 128)
            {
                return false;
            }
        }
        if (n == 0)
        {
            return false;
        }
        bits = val;
        return true;
    }

    // getv4 is inet_net_pton.c's getv4 over src[off..]: an embedded dotted quad (and optional /width)
    // in IPv6 input, written to dst[dstOff..].
    private static bool Getv4(byte[] src, int off, byte[] dst, int dstOff, ref int bits)
    {
        int val = 0, n = 0, o = 0;
        for (int i = 0; ; i++)
        {
            byte ch = At(src, off + i);
            if (ch == 0)
            {
                break;
            }
            if (IsDigit(ch))
            {
                if (n != 0 && val == 0)
                {
                    return false; // no leading zeros
                }
                n++;
                val = val * 10 + (ch - '0');
                if (val > 255)
                {
                    return false;
                }
                continue;
            }
            if (ch == '.' || ch == '/')
            {
                if (o > 3)
                {
                    return false; // too many octets
                }
                dst[dstOff + o] = (byte)val;
                o++;
                if (ch == '/')
                {
                    return Getbits(src, off + i + 1, ref bits);
                }
                val = 0;
                n = 0;
                continue;
            }
            return false;
        }
        if (n == 0)
        {
            return false;
        }
        if (o > 3)
        {
            return false;
        }
        dst[dstOff + o] = (byte)val;
        return true;
    }

    // cidrPtonV6 is inet_cidr_pton_ipv6 (inet and cidr input, IPv6): -1 on any error.
    private static int CidrPtonV6(byte[] src, byte[] dst)
    {
        byte[] tmp = new byte[16];
        int tp = 0, endp = 16, colonp = -1;
        int i = 0;
        if (At(src, 0) == ':')
        {
            i = 1;
            if (At(src, 1) != ':')
            {
                return -1;
            }
        }
        int curtok = i;
        bool sawXdigit = false;
        int val = 0, digits = 0;
        int bits = -1;
        while (true)
        {
            byte ch = At(src, i);
            i++;
            if (ch == 0)
            {
                break;
            }
            if (HexVal(ch, out int h))
            {
                val = (val << 4) | h;
                digits++;
                if (digits > 4)
                {
                    return -1;
                }
                sawXdigit = true;
                continue;
            }
            if (ch == ':')
            {
                curtok = i;
                if (!sawXdigit)
                {
                    if (colonp >= 0)
                    {
                        return -1;
                    }
                    colonp = tp;
                    continue;
                }
                else if (At(src, i) == 0)
                {
                    return -1;
                }
                if (tp + 2 > endp)
                {
                    return -1;
                }
                tmp[tp] = (byte)(val >> 8);
                tmp[tp + 1] = unchecked((byte)val);
                tp += 2;
                sawXdigit = false;
                digits = 0;
                val = 0;
                continue;
            }
            if (ch == '.' && tp + 4 <= endp && Getv4(src, curtok, tmp, tp, ref bits))
            {
                tp += 4;
                sawXdigit = false;
                break;
            }
            if (ch == '/' && Getbits(src, i, ref bits))
            {
                break;
            }
            return -1;
        }
        if (sawXdigit)
        {
            if (tp + 2 > endp)
            {
                return -1;
            }
            tmp[tp] = (byte)(val >> 8);
            tmp[tp + 1] = unchecked((byte)val);
            tp += 2;
        }
        if (bits == -1)
        {
            bits = 128;
        }
        if (colonp >= 0)
        {
            int n = tp - colonp;
            if (tp == endp)
            {
                return -1;
            }
            for (int k = 1; k <= n; k++)
            {
                tmp[endp - k] = tmp[colonp + n - k];
                tmp[colonp + n - k] = 0;
            }
            tp = endp;
        }
        if (tp != endp)
        {
            return -1;
        }
        Array.Copy(tmp, dst, 16);
        return bits;
    }

    // addressOK is network.c's addressOK: no bit set right of the mask.
    private static bool AddressOK(byte[] a, int bits)
    {
        int maxbits = a.Length * 8;
        if (bits == maxbits)
        {
            return true;
        }
        int b = bits / 8;
        byte mask = 0xff;
        if (bits != 0)
        {
            mask = (byte)(mask >> (bits % 8));
        }
        for (; b < a.Length; b++)
        {
            if ((a[b] & mask) != 0)
            {
                return false;
            }
            mask = 0xff;
        }
        return true;
    }

    // ---- text output --------------------------------------------------------------------------

    // netNtop is pg_inet_net_ntop: inet output (the mask omitted when it is the whole address).
    private static string NetNtop(byte family, byte[] ip, int bits)
    {
        if (family == FamilyV4)
        {
            var sb4 = new StringBuilder();
            for (int k = 0; k < 4; k++)
            {
                if (k > 0)
                {
                    sb4.Append('.');
                }
                sb4.Append(Itoa(ip[k]));
            }
            if (bits != 32)
            {
                sb4.Append('/').Append(Itoa(bits));
            }
            return sb4.ToString();
        }
        int[] words = new int[8];
        for (int k = 0; k < 16; k++)
        {
            words[k / 2] |= ip[k] << ((1 - k % 2) * 8);
        }
        int bestBase = -1, bestLen = 0, curBase = -1, curLen = 0;
        for (int k = 0; k < 8; k++)
        {
            if (words[k] == 0)
            {
                if (curBase == -1)
                {
                    curBase = k;
                    curLen = 1;
                }
                else
                {
                    curLen++;
                }
            }
            else if (curBase != -1)
            {
                if (bestBase == -1 || curLen > bestLen)
                {
                    bestBase = curBase;
                    bestLen = curLen;
                }
                curBase = -1;
            }
        }
        if (curBase != -1 && (bestBase == -1 || curLen > bestLen))
        {
            bestBase = curBase;
            bestLen = curLen;
        }
        if (bestBase != -1 && bestLen < 2)
        {
            bestBase = -1;
        }
        var sb = new StringBuilder();
        for (int k = 0; k < 8; k++)
        {
            if (bestBase != -1 && k >= bestBase && k < bestBase + bestLen)
            {
                if (k == bestBase)
                {
                    sb.Append(':');
                }
                continue;
            }
            if (k != 0)
            {
                sb.Append(':');
            }
            if (k == 6 && bestBase == 0 && (bestLen == 6 || (bestLen == 7 && words[7] != 0x0001) || (bestLen == 5 && words[5] == 0xffff)))
            {
                sb.Append(Itoa(ip[12])).Append('.').Append(Itoa(ip[13])).Append('.').Append(Itoa(ip[14])).Append('.').Append(Itoa(ip[15]));
                break;
            }
            sb.Append(words[k].ToString("x", CultureInfo.InvariantCulture));
        }
        if (bestBase != -1 && bestBase + bestLen == 8)
        {
            sb.Append(':');
        }
        if (bits != -1 && bits != 128)
        {
            sb.Append('/').Append(Itoa(bits));
        }
        return sb.ToString();
    }

    // cidrNtop is pg_inet_cidr_ntop: abbrev(cidr), which prints only the network's significant part.
    private static string CidrNtop(byte family, byte[] ip, int bits)
    {
        var sb = new StringBuilder();
        if (family == FamilyV4)
        {
            if (bits == 0)
            {
                sb.Append('0');
            }
            int k = 0;
            for (int b = bits / 8; b > 0; b--)
            {
                sb.Append(Itoa(ip[k]));
                k++;
                if (b > 1)
                {
                    sb.Append('.');
                }
            }
            int rb = bits % 8;
            if (rb > 0)
            {
                if (sb.Length > 0)
                {
                    sb.Append('.');
                }
                int m = ((1 << rb) - 1) << (8 - rb);
                sb.Append(Itoa(ip[k] & m));
            }
            sb.Append('/').Append(Itoa(bits));
            return sb.ToString();
        }
        if (bits == 0)
        {
            sb.Append("::");
        }
        else
        {
            byte[] s = new byte[16];
            int p = (bits + 7) / 8;
            Array.Copy(ip, s, p);
            int rb = bits % 8;
            if (rb != 0)
            {
                s[p - 1] &= unchecked((byte)(0xff << (8 - rb)));
            }
            int words = (bits + 15) / 16;
            if (words == 1)
            {
                words = 2;
            }
            int zeroS = 0, zeroL = 0, tmpS = 0, tmpL = 0;
            for (int k = 0; k < words * 2; k += 2)
            {
                if ((s[k] | s[k + 1]) == 0)
                {
                    if (tmpL == 0)
                    {
                        tmpS = k / 2;
                    }
                    tmpL++;
                }
                else if (tmpL != 0 && zeroL < tmpL)
                {
                    zeroS = tmpS;
                    zeroL = tmpL;
                    tmpL = 0;
                }
            }
            if (tmpL != 0 && zeroL < tmpL)
            {
                zeroS = tmpS;
                zeroL = tmpL;
            }
            bool isV4 = zeroL != words && zeroS == 0 && (zeroL == 6 || (zeroL == 5 && s[10] == 0xff && s[11] == 0xff) || (zeroL == 7 && s[14] != 0 && s[15] != 1));
            int si = 0;
            for (int w = 0; w < words; w++)
            {
                if (zeroL != 0 && w >= zeroS && w < zeroS + zeroL)
                {
                    if (w == zeroS)
                    {
                        sb.Append(':');
                    }
                    if (w == words - 1)
                    {
                        sb.Append(':');
                    }
                    si += 2;
                    continue;
                }
                if (isV4 && w > 5)
                {
                    sb.Append(w == 6 ? ':' : '.');
                    sb.Append(Itoa(s[si]));
                    si++;
                    if (w != 7 || bits > 120)
                    {
                        sb.Append('.');
                        sb.Append(Itoa(s[si]));
                        si++;
                    }
                }
                else
                {
                    if (sb.Length > 0)
                    {
                        sb.Append(':');
                    }
                    sb.Append((s[si] * 256 + s[si + 1]).ToString("x", CultureInfo.InvariantCulture));
                    si += 2;
                }
            }
        }
        sb.Append('/').Append(Itoa(bits));
        return sb.ToString();
    }

    // ---- bit comparisons ----------------------------------------------------------------------

    // bitncmp is network.c's bitncmp: compare the first n bits of l and r.
    private static int Bitncmp(byte[] l, byte[] r, int n)
    {
        int b = n / 8;
        for (int k = 0; k < b; k++)
        {
            if (l[k] != r[k])
            {
                return l[k] > r[k] ? 1 : -1;
            }
        }
        if (n % 8 == 0)
        {
            return 0;
        }
        int lb = l[b], rb = r[b];
        for (int k = n % 8; k > 0; k--)
        {
            bool lh = (lb & 0x80) != 0, rh = (rb & 0x80) != 0;
            if (lh != rh)
            {
                return lh ? 1 : -1;
            }
            lb <<= 1;
            rb <<= 1;
        }
        return 0;
    }

    // bitncommon is network.c's bitncommon: how many leading bits of the first n l and r share.
    private static int Bitncommon(byte[] l, byte[] r, int n)
    {
        int nbits = n % 8;
        int b = 0;
        for (; b < n / 8; b++)
        {
            if (l[b] != r[b])
            {
                nbits = 7;
                break;
            }
        }
        if (nbits != 0)
        {
            int diff = l[b] ^ r[b];
            while ((diff >> (8 - nbits)) != 0)
            {
                nbits--;
            }
        }
        return 8 * b + nbits;
    }

    // ---- input / output -----------------------------------------------------------------------

    /// <summary>network_in: text to body. Throws <see cref="InetInputException"/> (22P02).</summary>
    public static byte[] Input(string text, bool isCidr)
    {
        string typ = isCidr ? "cidr" : "inet";
        byte[] src = Encoding.UTF8.GetBytes(text);
        Addr a = NewAddr(0);
        int bits;
        bool hasColon = Array.IndexOf(src, (byte)':') >= 0;
        byte[] buf = new byte[16];
        if (hasColon)
        {
            a.Family = FamilyV6;
            bits = CidrPtonV6(src, buf);
        }
        else
        {
            a.Family = FamilyV4;
            byte[] dst4 = new byte[4];
            bits = isCidr ? CidrPtonV4(src, dst4) : NetPtonV4(src, dst4);
            Array.Copy(dst4, buf, 4);
        }
        a.Ip = buf;
        if (bits < 0 || bits > a.Maxbits)
        {
            throw new InetInputException("invalid input syntax for type " + typ + ": \"" + text + "\"", null);
        }
        if (isCidr && !AddressOK(a.Bytes(), bits))
        {
            throw new InetInputException("invalid cidr value: \"" + text + "\"", "Value has bits set to right of mask.");
        }
        a.Bits = bits;
        return a.Body();
    }

    /// <summary>network_out: body to text ("" for an undecodable body, as Go).</summary>
    public static string Output(byte[] body, bool isCidr)
    {
        if (!Decode(body, out Addr a))
        {
            return "";
        }
        string s = NetNtop(a.Family, a.Bytes(), a.Bits);
        if (isCidr && s.IndexOf('/') < 0)
        {
            s += "/" + Itoa(a.Bits);
        }
        return s;
    }

    // ---- GiST opclass inet_ops ----------------------------------------------------------------

    // A bound is `family ‖ bits ‖ prefix`: the leading bits shared by every network under it, its
    // bytes masked past bits. Family 0 (with bits 0) covers both families.

    /// <summary>A row's bound: its own network.</summary>
    public static byte[] LeafKey(byte[] body)
    {
        if (!Decode(body, out Addr a))
        {
            return new byte[] { 0, 0 };
        }
        return BoundOf(a.Family, a.Bits, a.Bytes());
    }

    private static byte[] BoundOf(byte family, int bits, byte[] ip)
    {
        int n = (bits + 7) / 8;
        byte[] prefix = new byte[n];
        Array.Copy(ip, prefix, n);
        byte[] masked = MaskBytes(prefix, bits);
        byte[] outb = new byte[2 + n];
        outb[0] = family;
        outb[1] = (byte)bits;
        Array.Copy(masked, 0, outb, 2, n);
        return outb;
    }

    /// <summary>The prefix two bounds share.</summary>
    public static byte[] Union(byte[] x, byte[] y)
    {
        if (x.Length < 2 || y.Length < 2 || x[0] == 0 || y[0] == 0 || x[0] != y[0])
        {
            return new byte[] { 0, 0 };
        }
        int n = x[1];
        if (y[1] < n)
        {
            n = y[1];
        }
        n = Bitncommon(Padded(x, n), Padded(y, n), n);
        return BoundOf(x[0], n, Padded(x, n));
    }

    // Padded returns bound's prefix (bound[2..]) extended with zero bytes to hold bits bits.
    private static byte[] Padded(byte[] bound, int bits)
    {
        int have = bound.Length - 2;
        int need = (bits + 7) / 8;
        byte[] outb = new byte[Math.Max(have, need)];
        Array.Copy(bound, 2, outb, 0, have);
        return outb;
    }

    /// <summary>
    /// Whether a row under bound could satisfy `row OP query` for any of the five operators: same
    /// family, and bound and query agree on their first min(bound bits, query bits) bits. queryBody
    /// is the right operand's body.
    /// </summary>
    public static bool Consistent(byte[] bound, byte[] queryBody)
    {
        if (bound.Length < 2 || bound[0] == 0)
        {
            return true;
        }
        if (!Decode(queryBody, out Addr q))
        {
            return true;
        }
        if (bound[0] != q.Family)
        {
            return false;
        }
        int n = bound[1];
        if (q.Bits < n)
        {
            n = q.Bits;
        }
        return Bitncmp(Padded(bound, n), q.Bytes(), n) == 0;
    }

    // ---- functions ----------------------------------------------------------------------------

    /// <summary>abbrev(inet) / abbrev(cidr).</summary>
    public static string Abbrev(byte[] body, bool isCidr)
    {
        Addr a = Arg(body);
        return isCidr ? CidrNtop(a.Family, a.Bytes(), a.Bits) : NetNtop(a.Family, a.Bytes(), a.Bits);
    }

    /// <summary>text(inet) / text(cidr): network_show — the whole address, always with /bits.</summary>
    public static string Text(byte[] body)
    {
        Addr a = Arg(body);
        return NetNtop(a.Family, a.Bytes(), a.Maxbits) + "/" + Itoa(a.Bits);
    }

    /// <summary>set_masklen(inet, i32) / set_masklen(cidr, i32). -1 means the full length; anything
    /// else out of [0, maxbits] raises 22023 "invalid mask length: N".</summary>
    public static byte[] SetMasklen(byte[] body, long bits, bool isCidr)
    {
        Addr a = Arg(body);
        if (bits == -1)
        {
            bits = a.Maxbits;
        }
        if (bits < 0 || bits > a.Maxbits)
        {
            throw new InetFunctionException(InvalidParameterValue, "invalid mask length: " + bits.ToString(CultureInfo.InvariantCulture));
        }
        if (isCidr)
        {
            return MaskedTo(a, (int)bits).Body();
        }
        a.Bits = (int)bits;
        return a.Body();
    }

    // MaskedTo is cidr_set_masklen_internal: the address masked to bits.
    private static Addr MaskedTo(Addr a, int bits)
    {
        Addr d = NewAddr(a.Family);
        d.Bits = bits;
        byte[] masked = MaskBytes(a.Bytes(), bits);
        Array.Copy(masked, d.Ip, masked.Length);
        return d;
    }

    /// <summary>broadcast(inet) → inet.</summary>
    public static byte[] Broadcast(byte[] body)
    {
        Addr a = Arg(body);
        int bits = a.Bits;
        for (int k = 0; k < a.Size; k++)
        {
            byte mask;
            if (bits >= 8)
            {
                mask = 0;
                bits -= 8;
            }
            else if (bits == 0)
            {
                mask = 0xff;
            }
            else
            {
                mask = (byte)(0xff >> bits);
                bits = 0;
            }
            a.Ip[k] |= mask;
        }
        return a.Body();
    }

    /// <summary>family(inet) → i32: 4 or 6.</summary>
    public static long Family(byte[] body) => Arg(body).Family == FamilyV4 ? 4 : 6;

    /// <summary>host(inet) → text: the whole address, never a mask.</summary>
    public static string Host(byte[] body)
    {
        Addr a = Arg(body);
        return NetNtop(a.Family, a.Bytes(), a.Maxbits);
    }

    /// <summary>hostmask(inet) → inet.</summary>
    public static byte[] Hostmask(byte[] body)
    {
        Addr a = Arg(body);
        Addr d = NewAddr(a.Family);
        int bits = a.Maxbits - a.Bits;
        for (int k = a.Size - 1; bits > 0; k--)
        {
            if (bits >= 8)
            {
                d.Ip[k] = 0xff;
                bits -= 8;
            }
            else
            {
                d.Ip[k] = (byte)(0xff >> (8 - bits));
                bits = 0;
            }
        }
        d.Bits = a.Maxbits;
        return d.Body();
    }

    /// <summary>netmask(inet) → inet.</summary>
    public static byte[] Netmask(byte[] body)
    {
        Addr a = Arg(body);
        Addr d = NewAddr(a.Family);
        int bits = a.Bits;
        for (int k = 0; bits > 0; k++)
        {
            if (bits >= 8)
            {
                d.Ip[k] = 0xff;
                bits -= 8;
            }
            else
            {
                d.Ip[k] = unchecked((byte)(0xff << (8 - bits)));
                bits = 0;
            }
        }
        d.Bits = a.Maxbits;
        return d.Body();
    }

    /// <summary>masklen(inet) → i32.</summary>
    public static long Masklen(byte[] body) => Arg(body).Bits;

    /// <summary>network(inet) → cidr.</summary>
    public static byte[] Network(byte[] body)
    {
        Addr a = Arg(body);
        return MaskedTo(a, a.Bits).Body();
    }

    /// <summary>inet_merge(inet, inet) → cidr; 22023 "cannot merge addresses from different families".</summary>
    public static byte[] InetMerge(byte[] x, byte[] y)
    {
        Addr a = Arg(x), b = Arg(y);
        if (a.Family != b.Family)
        {
            throw new InetFunctionException(InvalidParameterValue, "cannot merge addresses from different families");
        }
        int n = a.Bits;
        if (b.Bits < n)
        {
            n = b.Bits;
        }
        return MaskedTo(a, Bitncommon(a.Bytes(), b.Bytes(), n)).Body();
    }

    /// <summary>inet_same_family(inet, inet) → bool.</summary>
    public static bool InetSameFamily(byte[] x, byte[] y) => Arg(x).Family == Arg(y).Family;

    /// <summary>cidr(inet) → cidr: inet_to_cidr.</summary>
    public static byte[] Cidr(byte[] body)
    {
        Addr a = Arg(body);
        return MaskedTo(a, a.Bits).Body();
    }

    /// <summary>inet(cidr) → inet: a relabel; the body is returned unchanged.</summary>
    public static byte[] Inet(byte[] body) => body;

    // ---- operators ----------------------------------------------------------------------------

    /// <summary>network_sub, operator &lt;&lt;. Different families are never related.</summary>
    public static bool NetworkSub(byte[] x, byte[] y)
    {
        Addr a = Arg(x), b = Arg(y);
        return a.Family == b.Family && a.Bits > b.Bits && Bitncmp(a.Bytes(), b.Bytes(), b.Bits) == 0;
    }

    /// <summary>network_subeq, operator &lt;&lt;=.</summary>
    public static bool NetworkSubeq(byte[] x, byte[] y)
    {
        Addr a = Arg(x), b = Arg(y);
        return a.Family == b.Family && a.Bits >= b.Bits && Bitncmp(a.Bytes(), b.Bytes(), b.Bits) == 0;
    }

    /// <summary>network_sup, operator &gt;&gt;.</summary>
    public static bool NetworkSup(byte[] x, byte[] y)
    {
        Addr a = Arg(x), b = Arg(y);
        return a.Family == b.Family && a.Bits < b.Bits && Bitncmp(a.Bytes(), b.Bytes(), a.Bits) == 0;
    }

    /// <summary>network_supeq, operator &gt;&gt;=.</summary>
    public static bool NetworkSupeq(byte[] x, byte[] y)
    {
        Addr a = Arg(x), b = Arg(y);
        return a.Family == b.Family && a.Bits <= b.Bits && Bitncmp(a.Bytes(), b.Bytes(), a.Bits) == 0;
    }

    /// <summary>network_overlap, operator &amp;&amp;.</summary>
    public static bool NetworkOverlap(byte[] x, byte[] y)
    {
        Addr a = Arg(x), b = Arg(y);
        if (a.Family != b.Family)
        {
            return false;
        }
        int n = a.Bits;
        if (b.Bits < n)
        {
            n = b.Bits;
        }
        return Bitncmp(a.Bytes(), b.Bytes(), n) == 0;
    }

    /// <summary>inetpl (inet + i64) and int8pl_inet (i64 + inet): internal_inetpl, keeping the mask
    /// length; 22003 "result is out of range".</summary>
    public static byte[] Inetpl(byte[] body, long addend)
    {
        Addr a = Arg(body);
        Addr d = a.Clone();
        int carry = 0;
        for (int k = a.Size - 1; k >= 0; k--)
        {
            carry = a.Ip[k] + (int)(addend & 0xff) + carry;
            d.Ip[k] = unchecked((byte)carry);
            carry >>= 8;
            addend &= ~0xffL;
            addend /= 0x100;
        }
        if (!((addend == 0 && carry == 0) || (addend == -1 && carry == 1)))
        {
            throw OutOfRange();
        }
        return d.Body();
    }

    /// <summary>inetmi_int8 (inet - i64): inetpl of the two's-complement negation (-min is min).</summary>
    public static byte[] InetmiInt8(byte[] body, long n) => Inetpl(body, unchecked(-n));

    /// <summary>inetmi (inet - inet) → i64; 22023 "cannot subtract inet values of different sizes",
    /// 22003 "result is out of range".</summary>
    public static long Inetmi(byte[] x, byte[] y)
    {
        Addr a = Arg(x), b = Arg(y);
        if (a.Family != b.Family)
        {
            throw new InetFunctionException(InvalidParameterValue, "cannot subtract inet values of different sizes");
        }
        long res = 0;
        int carry = 1;
        int byteN = 0;
        for (int k = a.Size - 1; k >= 0; k--)
        {
            carry = a.Ip[k] + (~(int)b.Ip[k] & 0xff) + carry;
            int lobyte = carry & 0xff;
            if (byteN < 8)
            {
                res |= (long)lobyte << (byteN * 8);
            }
            else if ((res < 0 && lobyte != 0xff) || (res >= 0 && lobyte != 0))
            {
                throw OutOfRange();
            }
            carry >>= 8;
            byteN++;
        }
        if (carry == 0 && byteN < 8)
        {
            res |= -1L << (byteN * 8);
        }
        return res;
    }

    private static InetFunctionException OutOfRange() => new InetFunctionException(NumericValueOutOfRange, "result is out of range");
}
