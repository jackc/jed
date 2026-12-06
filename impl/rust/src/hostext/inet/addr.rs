//! The address layer: PostgreSQL's `inet_net_pton.c`, `inet_net_ntop.c` and `inet_cidr_ntop.c`,
//! ported line for line so every quirk of the text forms PostgreSQL accepts and prints carries over
//! (spec/design/host-types.md §11). Bit and byte arithmetic only — no library parsing.

pub(super) const FAMILY_V4: u8 = 0x04;
pub(super) const FAMILY_V6: u8 = 0x06;

/// One decoded inet/cidr value: family, mask length and the full address (4 or 16 bytes).
#[derive(Clone, Copy, Default)]
pub(super) struct Addr {
    pub(super) family: u8,
    pub(super) bits: i32,
    pub(super) ip: [u8; 16],
}

impl Addr {
    /// The address length in bytes.
    pub(super) fn size(&self) -> usize {
        if self.family == FAMILY_V4 { 4 } else { 16 }
    }

    /// The address length in bits.
    pub(super) fn maxbits(&self) -> i32 {
        self.size() as i32 * 8
    }

    /// The address bytes.
    pub(super) fn bytes(&self) -> &[u8] {
        &self.ip[..self.size()]
    }

    /// The canonical body `family ‖ network ‖ bits ‖ address` (host-types.md §11), whose byte order
    /// is PostgreSQL's `network_cmp` order.
    pub(super) fn body(&self) -> Vec<u8> {
        let n = self.size();
        let mut out = Vec::with_capacity(2 + 2 * n);
        out.push(self.family);
        out.extend_from_slice(&mask_bytes(self.bytes(), self.bits));
        out.push(self.bits as u8);
        out.extend_from_slice(self.bytes());
        out
    }
}

/// Read a canonical body; `None` for a body the input never produces.
pub(super) fn decode(body: &[u8]) -> Option<Addr> {
    let mut a = Addr::default();
    if body.is_empty() {
        return None;
    }
    a.family = body[0];
    let n = match a.family {
        FAMILY_V4 => 4,
        FAMILY_V6 => 16,
        _ => return None,
    };
    if body.len() != 2 + 2 * n {
        return None;
    }
    a.bits = body[1 + n] as i32;
    if a.bits > n as i32 * 8 {
        return None;
    }
    a.ip[..n].copy_from_slice(&body[2 + n..]);
    Some(a)
}

/// `b` with every bit past the first `bits` cleared.
pub(super) fn mask_bytes(b: &[u8], mut bits: i32) -> Vec<u8> {
    let mut out = vec![0u8; b.len()];
    for i in 0..b.len() {
        if bits >= 8 {
            out[i] = b[i];
            bits -= 8;
        } else if bits > 0 {
            out[i] = b[i] & (0xffu32 << (8 - bits)) as u8;
            bits = 0;
        }
    }
    out
}

/// Read `s` as the NUL-terminated C string the PostgreSQL routines walk: past the end it reads `\0`.
fn at(s: &[u8], i: usize) -> u8 {
    s.get(i).copied().unwrap_or(0)
}

fn is_digit(c: u8) -> bool {
    c.is_ascii_digit()
}

fn hex_val(c: u8) -> Option<i32> {
    match c {
        b'0'..=b'9' => Some((c - b'0') as i32),
        b'a'..=b'f' => Some((c - b'a') as i32 + 10),
        b'A'..=b'F' => Some((c - b'A') as i32 + 10),
        _ => None,
    }
}

/// Saturate a `/width` being accumulated so absurdly long digit strings stay out of range
/// deterministically (C's int overflow is undefined; any value above 255 is rejected anyway).
fn width_cap(bits: i32) -> i32 {
    bits.min(1000)
}

/// A cursor over a C string: `next` reads the byte at the position and advances.
struct Cursor<'a> {
    s: &'a [u8],
    i: usize,
}

impl Cursor<'_> {
    fn next(&mut self) -> u8 {
        let c = at(self.s, self.i);
        self.i += 1;
        c
    }

    fn peek(&self) -> u8 {
        at(self.s, self.i)
    }
}

/// `inet_net_pton_ipv4` (inet input, IPv4): -1 on any error.
pub(super) fn net_pton_v4(src: &[u8], dst: &mut [u8]) -> i32 {
    let mut c = Cursor { s: src, i: 0 };
    let mut n = 0usize;
    let mut size = 4;
    let mut ch;
    loop {
        ch = c.next();
        if !is_digit(ch) {
            break;
        }
        let mut tmp = 0i32;
        loop {
            tmp = tmp * 10 + (ch - b'0') as i32;
            if tmp > 255 {
                return -1;
            }
            ch = c.next();
            if ch == 0 || !is_digit(ch) {
                break;
            }
        }
        if size == 0 {
            return -1;
        }
        size -= 1;
        dst[n] = tmp as u8;
        n += 1;
        if ch == 0 || ch == b'/' {
            break;
        }
        if ch != b'.' {
            return -1;
        }
    }
    let mut bits = -1i32;
    if ch == b'/' && is_digit(c.peek()) && n > 0 {
        ch = c.next();
        bits = 0;
        loop {
            bits = width_cap(bits * 10 + (ch - b'0') as i32);
            ch = c.next();
            if ch == 0 || !is_digit(ch) {
                break;
            }
        }
        if ch != 0 {
            return -1;
        }
        if bits > 32 {
            return -1;
        }
    }
    if ch != 0 {
        return -1;
    }
    if bits == -1 {
        if n == 4 {
            bits = 32;
        } else {
            return -1;
        }
    }
    if n == 0 {
        return -1;
    }
    if bits / 8 > n as i32 {
        return -1;
    }
    while n < 4 {
        dst[n] = 0;
        n += 1;
    }
    bits
}

/// `inet_cidr_pton_ipv4` (cidr input, IPv4, size 4): -1 on any error.
pub(super) fn cidr_pton_v4(src: &[u8], dst: &mut [u8]) -> i32 {
    let mut c = Cursor { s: src, i: 0 };
    let mut n = 0usize;
    let mut size = 4i32;
    let mut ch = c.next();
    if ch == b'0' && (c.peek() == b'x' || c.peek() == b'X') && hex_val(at(src, c.i + 1)).is_some() {
        // Hexadecimal: eat the nybble string.
        let mut dirty = 0;
        let mut tmp = 0i32;
        c.i += 1; // skip x or X
        loop {
            ch = c.next();
            let Some(h) = hex_val(ch).filter(|_| ch != 0) else {
                break;
            };
            if dirty == 0 {
                tmp = h;
            } else {
                tmp = (tmp << 4) | h;
            }
            dirty += 1;
            if dirty == 2 {
                if size <= 0 {
                    return -1;
                }
                size -= 1;
                dst[n] = tmp as u8;
                n += 1;
                dirty = 0;
            }
        }
        if dirty != 0 {
            if size <= 0 {
                return -1;
            }
            size -= 1;
            dst[n] = (tmp << 4) as u8;
            n += 1;
        }
        return cidr_v4_width(&mut c, ch, dst, n, size);
    }
    if !is_digit(ch) {
        return -1;
    }
    // Decimal: eat the dotted digit string.
    loop {
        let mut tmp = 0i32;
        loop {
            tmp = tmp * 10 + (ch - b'0') as i32;
            if tmp > 255 {
                return -1;
            }
            ch = c.next();
            if ch == 0 || !is_digit(ch) {
                break;
            }
        }
        if size <= 0 {
            return -1;
        }
        size -= 1;
        dst[n] = tmp as u8;
        n += 1;
        if ch == 0 || ch == b'/' {
            break;
        }
        if ch != b'.' {
            return -1;
        }
        ch = c.next();
        if !is_digit(ch) {
            return -1;
        }
    }
    cidr_v4_width(&mut c, ch, dst, n, size)
}

/// Finish `inet_cidr_pton_ipv4` after the address: the `/width`, the classful default, and the
/// zero extension.
fn cidr_v4_width(c: &mut Cursor, mut ch: u8, dst: &mut [u8], mut n: usize, mut size: i32) -> i32 {
    let mut bits = -1i32;
    if ch == b'/' && is_digit(c.peek()) && n > 0 {
        ch = c.next();
        bits = 0;
        loop {
            bits = width_cap(bits * 10 + (ch - b'0') as i32);
            ch = c.next();
            if ch == 0 || !is_digit(ch) {
                break;
            }
        }
        if ch != 0 {
            return -1;
        }
        if bits > 32 {
            return -1;
        }
    }
    if ch != 0 {
        return -1;
    }
    if n == 0 {
        return -1;
    }
    if bits == -1 {
        bits = if dst[0] >= 240 {
            32 // class E
        } else if dst[0] >= 224 {
            8 // class D
        } else if dst[0] >= 192 {
            24 // class C
        } else if dst[0] >= 128 {
            16 // class B
        } else {
            8 // class A
        };
        if bits < n as i32 * 8 {
            bits = n as i32 * 8;
        }
        if bits == 8 && dst[0] == 224 {
            bits = 4;
        }
    }
    while bits > n as i32 * 8 {
        if size <= 0 {
            return -1;
        }
        size -= 1;
        dst[n] = 0;
        n += 1;
    }
    bits
}

/// `inet_net_pton.c`'s `getbits`: a `/width` of at most 128 with no leading zeros.
fn getbits(src: &[u8], bits: &mut i32) -> bool {
    let (mut val, mut n) = (0i32, 0);
    let mut i = 0;
    loop {
        let ch = at(src, i);
        if ch == 0 {
            break;
        }
        if !is_digit(ch) {
            return false;
        }
        if n != 0 && val == 0 {
            return false; // no leading zeros
        }
        n += 1;
        val = val * 10 + (ch - b'0') as i32;
        if val > 128 {
            return false;
        }
        i += 1;
    }
    if n == 0 {
        return false;
    }
    *bits = val;
    true
}

/// `inet_net_pton.c`'s `getv4`: an embedded dotted quad (and optional `/width`) in IPv6 input.
fn getv4(src: &[u8], dst: &mut [u8], bits: &mut i32) -> bool {
    let (mut val, mut n, mut o) = (0i32, 0, 0usize);
    let mut i = 0;
    loop {
        let ch = at(src, i);
        if ch == 0 {
            break;
        }
        if is_digit(ch) {
            if n != 0 && val == 0 {
                return false; // no leading zeros
            }
            n += 1;
            val = val * 10 + (ch - b'0') as i32;
            if val > 255 {
                return false;
            }
            i += 1;
            continue;
        }
        if ch == b'.' || ch == b'/' {
            if o > 3 {
                return false; // too many octets
            }
            dst[o] = val as u8;
            o += 1;
            if ch == b'/' {
                return getbits(&src[i + 1..], bits);
            }
            val = 0;
            n = 0;
            i += 1;
            continue;
        }
        return false;
    }
    if n == 0 {
        return false;
    }
    if o > 3 {
        return false;
    }
    dst[o] = val as u8;
    true
}

/// `inet_cidr_pton_ipv6` (inet and cidr input, IPv6): -1 on any error.
pub(super) fn cidr_pton_v6(src: &[u8], dst: &mut [u8]) -> i32 {
    let mut tmp = [0u8; 16];
    let (mut tp, endp) = (0usize, 16usize);
    let mut colonp: Option<usize> = None;
    let mut i = 0usize;
    if at(src, 0) == b':' {
        i = 1;
        if at(src, 1) != b':' {
            return -1;
        }
    }
    let mut curtok = i;
    let mut saw_xdigit = false;
    let (mut val, mut digits) = (0i32, 0);
    let mut bits = -1i32;
    loop {
        let ch = at(src, i);
        i += 1;
        if ch == 0 {
            break;
        }
        if let Some(h) = hex_val(ch) {
            val = (val << 4) | h;
            digits += 1;
            if digits > 4 {
                return -1;
            }
            saw_xdigit = true;
            continue;
        }
        if ch == b':' {
            curtok = i;
            if !saw_xdigit {
                if colonp.is_some() {
                    return -1;
                }
                colonp = Some(tp);
                continue;
            } else if at(src, i) == 0 {
                return -1;
            }
            if tp + 2 > endp {
                return -1;
            }
            tmp[tp] = (val >> 8) as u8;
            tmp[tp + 1] = val as u8;
            tp += 2;
            saw_xdigit = false;
            digits = 0;
            val = 0;
            continue;
        }
        if ch == b'.' && tp + 4 <= endp && getv4(&src[curtok..], &mut tmp[tp..], &mut bits) {
            tp += 4;
            saw_xdigit = false;
            break;
        }
        if ch == b'/' && getbits(&src[i..], &mut bits) {
            break;
        }
        return -1;
    }
    if saw_xdigit {
        if tp + 2 > endp {
            return -1;
        }
        tmp[tp] = (val >> 8) as u8;
        tmp[tp + 1] = val as u8;
        tp += 2;
    }
    if bits == -1 {
        bits = 128;
    }
    if let Some(colonp) = colonp {
        let n = tp - colonp;
        if tp == endp {
            return -1;
        }
        for k in 1..=n {
            tmp[endp - k] = tmp[colonp + n - k];
            tmp[colonp + n - k] = 0;
        }
        tp = endp;
    }
    if tp != endp {
        return -1;
    }
    dst[..16].copy_from_slice(&tmp);
    bits
}

/// `network.c`'s `addressOK`: no bit set right of the mask.
pub(super) fn address_ok(a: &[u8], bits: i32) -> bool {
    let maxbits = a.len() as i32 * 8;
    if bits == maxbits {
        return true;
    }
    let mut b = (bits / 8) as usize;
    let mut mask: u8 = 0xff;
    if bits != 0 {
        mask >>= (bits % 8) as u32;
    }
    while b < a.len() {
        if a[b] & mask != 0 {
            return false;
        }
        mask = 0xff;
        b += 1;
    }
    true
}

/// `pg_inet_net_ntop`: inet output (the mask omitted when it is the whole address).
pub(super) fn net_ntop(family: u8, ip: &[u8], bits: i32) -> String {
    if family == FAMILY_V4 {
        let mut sb = String::new();
        for (k, b) in ip.iter().take(4).enumerate() {
            if k > 0 {
                sb.push('.');
            }
            sb.push_str(&b.to_string());
        }
        if bits != 32 {
            sb.push_str(&format!("/{bits}"));
        }
        return sb;
    }
    let mut words = [0i32; 8];
    for (k, b) in ip.iter().take(16).enumerate() {
        words[k / 2] |= (*b as i32) << ((1 - (k % 2) as i32) * 8);
    }
    let (mut best_base, mut best_len, mut cur_base, mut cur_len) = (-1i32, 0i32, -1i32, 0i32);
    for (k, w) in words.iter().enumerate() {
        if *w == 0 {
            if cur_base == -1 {
                cur_base = k as i32;
                cur_len = 1;
            } else {
                cur_len += 1;
            }
        } else if cur_base != -1 {
            if best_base == -1 || cur_len > best_len {
                best_base = cur_base;
                best_len = cur_len;
            }
            cur_base = -1;
        }
    }
    if cur_base != -1 && (best_base == -1 || cur_len > best_len) {
        best_base = cur_base;
        best_len = cur_len;
    }
    if best_base != -1 && best_len < 2 {
        best_base = -1;
    }
    let mut sb = String::new();
    for k in 0..8i32 {
        if best_base != -1 && k >= best_base && k < best_base + best_len {
            if k == best_base {
                sb.push(':');
            }
            continue;
        }
        if k != 0 {
            sb.push(':');
        }
        if k == 6
            && best_base == 0
            && (best_len == 6
                || (best_len == 7 && words[7] != 0x0001)
                || (best_len == 5 && words[5] == 0xffff))
        {
            sb.push_str(&format!("{}.{}.{}.{}", ip[12], ip[13], ip[14], ip[15]));
            break;
        }
        sb.push_str(&format!("{:x}", words[k as usize]));
    }
    if best_base != -1 && best_base + best_len == 8 {
        sb.push(':');
    }
    if bits != -1 && bits != 128 {
        sb.push_str(&format!("/{bits}"));
    }
    sb
}

/// `pg_inet_cidr_ntop`: `abbrev(cidr)`, which prints only the network's significant part.
pub(super) fn cidr_ntop(family: u8, ip: &[u8], bits: i32) -> String {
    let mut sb = String::new();
    if family == FAMILY_V4 {
        if bits == 0 {
            sb.push('0');
        }
        let mut k = 0usize;
        let mut b = bits / 8;
        while b > 0 {
            sb.push_str(&ip[k].to_string());
            k += 1;
            if b > 1 {
                sb.push('.');
            }
            b -= 1;
        }
        let b = bits % 8;
        if b > 0 {
            if !sb.is_empty() {
                sb.push('.');
            }
            let m = ((1i32 << b) - 1) << (8 - b);
            sb.push_str(&((ip[k] as i32) & m).to_string());
        }
        sb.push_str(&format!("/{bits}"));
        return sb;
    }
    if bits == 0 {
        sb.push_str("::");
    } else {
        let mut s = [0u8; 16];
        let p = ((bits + 7) / 8) as usize;
        s[..p].copy_from_slice(&ip[..p]);
        let b = bits % 8;
        if b != 0 {
            s[p - 1] &= (0xffu32 << (8 - b)) as u8;
        }
        let mut words = (bits + 15) / 16;
        if words == 1 {
            words = 2;
        }
        let (mut zero_s, mut zero_l, mut tmp_s, mut tmp_l) = (0i32, 0i32, 0i32, 0i32);
        let mut k = 0;
        while k < words * 2 {
            let ku = k as usize;
            if s[ku] | s[ku + 1] == 0 {
                if tmp_l == 0 {
                    tmp_s = k / 2;
                }
                tmp_l += 1;
            } else if tmp_l != 0 && zero_l < tmp_l {
                zero_s = tmp_s;
                zero_l = tmp_l;
                tmp_l = 0;
            }
            k += 2;
        }
        if tmp_l != 0 && zero_l < tmp_l {
            zero_s = tmp_s;
            zero_l = tmp_l;
        }
        let is_v4 = zero_l != words
            && zero_s == 0
            && (zero_l == 6
                || (zero_l == 5 && s[10] == 0xff && s[11] == 0xff)
                || (zero_l == 7 && s[14] != 0 && s[15] != 1));
        let mut si = 0usize;
        for w in 0..words {
            if zero_l != 0 && w >= zero_s && w < zero_s + zero_l {
                if w == zero_s {
                    sb.push(':');
                }
                if w == words - 1 {
                    sb.push(':');
                }
                si += 2;
                continue;
            }
            if is_v4 && w > 5 {
                sb.push(if w == 6 { ':' } else { '.' });
                sb.push_str(&s[si].to_string());
                si += 1;
                if w != 7 || bits > 120 {
                    sb.push('.');
                    sb.push_str(&s[si].to_string());
                    si += 1;
                }
            } else {
                if !sb.is_empty() {
                    sb.push(':');
                }
                sb.push_str(&format!("{:x}", s[si] as i32 * 256 + s[si + 1] as i32));
                si += 2;
            }
        }
    }
    sb.push_str(&format!("/{bits}"));
    sb
}

/// `network.c`'s `bitncmp`: compare the first `n` bits of `l` and `r`.
pub(super) fn bitncmp(l: &[u8], r: &[u8], n: i32) -> i32 {
    let b = (n / 8) as usize;
    for k in 0..b {
        if l[k] != r[k] {
            return if l[k] > r[k] { 1 } else { -1 };
        }
    }
    if n % 8 == 0 {
        return 0;
    }
    let (mut lb, mut rb) = (l[b] as i32, r[b] as i32);
    let mut k = n % 8;
    while k > 0 {
        let (lh, rh) = (lb & 0x80 != 0, rb & 0x80 != 0);
        if lh != rh {
            return if lh { 1 } else { -1 };
        }
        lb <<= 1;
        rb <<= 1;
        k -= 1;
    }
    0
}

/// `network.c`'s `bitncommon`: how many leading bits of the first `n` of `l` and `r` they share.
pub(super) fn bitncommon(l: &[u8], r: &[u8], n: i32) -> i32 {
    let mut nbits = n % 8;
    let mut b = 0usize;
    while b < (n / 8) as usize {
        if l[b] != r[b] {
            nbits = 7;
            break;
        }
        b += 1;
    }
    if nbits != 0 {
        let diff = (l[b] ^ r[b]) as i32;
        while (diff >> (8 - nbits)) != 0 {
            nbits -= 1;
        }
    }
    8 * b as i32 + nbits
}
