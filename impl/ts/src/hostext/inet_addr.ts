// The address layer of the example inet extension: PostgreSQL's inet_net_pton.c, inet_net_ntop.c and
// inet_cidr_ntop.c, ported line for line (from impl/go/hostext/inet/addr.go) so every quirk of the
// text forms PostgreSQL accepts and prints carries over (spec/design/host-types.md §11). Bit and byte
// arithmetic only — no library parsing.

export const FAMILY_V4 = 0x04;
export const FAMILY_V6 = 0x06;

// Addr is one decoded inet/cidr value: family, mask length and the full address (16 bytes; an IPv4
// address uses the first 4).
export class Addr {
  family = 0;
  bits = 0;
  ip: Uint8Array = new Uint8Array(16);

  // size is the address length in bytes.
  size(): number {
    return this.family === FAMILY_V4 ? 4 : 16;
  }

  // maxbits is the address length in bits.
  maxbits(): number {
    return this.size() * 8;
  }

  // bytes returns (a view of) the address bytes.
  bytes(): Uint8Array {
    return this.ip.subarray(0, this.size());
  }

  // copy returns an independent copy.
  copy(): Addr {
    const a = new Addr();
    a.family = this.family;
    a.bits = this.bits;
    a.ip = this.ip.slice();
    return a;
  }

  // body encodes the canonical body `family ‖ network ‖ bits ‖ address` (host-types.md §11), whose
  // byte order is PostgreSQL's network_cmp order.
  body(): Uint8Array {
    const n = this.size();
    const out = new Uint8Array(2 + 2 * n);
    out[0] = this.family;
    out.set(maskBytes(this.bytes(), this.bits), 1);
    out[1 + n] = this.bits;
    out.set(this.bytes(), 2 + n);
    return out;
  }
}

// decode reads a canonical body; null for a body the input never produces.
export function decode(body: Uint8Array): Addr | null {
  if (body.length === 0) return null;
  const a = new Addr();
  a.family = body[0]!;
  let n: number;
  if (a.family === FAMILY_V4) n = 4;
  else if (a.family === FAMILY_V6) n = 16;
  else return null;
  if (body.length !== 2 + 2 * n) return null;
  a.bits = body[1 + n]!;
  if (a.bits > n * 8) return null;
  a.ip.set(body.subarray(2 + n));
  return a;
}

// maskBytes returns b with every bit past the first bits cleared.
export function maskBytes(b: Uint8Array, bits: number): Uint8Array {
  const out = new Uint8Array(b.length);
  for (let i = 0; i < b.length; i++) {
    if (bits >= 8) {
      out[i] = b[i]!;
      bits -= 8;
    } else if (bits > 0) {
      out[i] = b[i]! & (0xff << (8 - bits)) & 0xff;
      bits = 0;
    }
  }
  return out;
}

// Cstr reads UTF-8 bytes as the NUL-terminated C string the PostgreSQL routines walk: past the end
// it reads 0.
export class Cstr {
  readonly b: Uint8Array;
  readonly off: number;

  constructor(b: Uint8Array, off = 0) {
    this.b = b;
    this.off = off;
  }

  at(i: number): number {
    const k = this.off + i;
    return k < this.b.length ? this.b[k]! : 0;
  }

  from(i: number): Cstr {
    return new Cstr(this.b, this.off + i);
  }
}

const C0 = 0x30;

function isDigit(c: number): boolean {
  return c >= C0 && c <= 0x39;
}

// hexVal is the value of a hex digit, or -1.
function hexVal(c: number): number {
  if (c >= C0 && c <= 0x39) return c - C0;
  if (c >= 0x61 && c <= 0x66) return c - 0x61 + 10;
  if (c >= 0x41 && c <= 0x46) return c - 0x41 + 10;
  return -1;
}

const DOT = 0x2e;
const SLASH = 0x2f;
const COLON = 0x3a;

// widthCap saturates a /width being accumulated so absurdly long digit strings stay out of range
// deterministically (any value above 255 is rejected anyway).
function widthCap(bits: number): number {
  return bits > 1000 ? 1000 : bits;
}

// netPtonV4 is inet_net_pton_ipv4 (inet input, IPv4): -1 on any error.
export function netPtonV4(src: Cstr, dst: Uint8Array): number {
  let i = 0;
  const next = (): number => src.at(i++);
  let n = 0;
  let size = 4;
  let ch = 0;
  for (;;) {
    ch = next();
    if (!isDigit(ch)) break;
    let tmp = 0;
    for (;;) {
      tmp = tmp * 10 + (ch - C0);
      if (tmp > 255) return -1;
      ch = next();
      if (ch === 0 || !isDigit(ch)) break;
    }
    if (size === 0) return -1;
    size--;
    dst[n++] = tmp;
    if (ch === 0 || ch === SLASH) break;
    if (ch !== DOT) return -1;
  }
  let bits = -1;
  if (ch === SLASH && isDigit(src.at(i)) && n > 0) {
    ch = next();
    bits = 0;
    for (;;) {
      bits = widthCap(bits * 10 + (ch - C0));
      ch = next();
      if (ch === 0 || !isDigit(ch)) break;
    }
    if (ch !== 0) return -1;
    if (bits > 32) return -1;
  }
  if (ch !== 0) return -1;
  if (bits === -1) {
    if (n === 4) bits = 32;
    else return -1;
  }
  if (n === 0) return -1;
  if (Math.trunc(bits / 8) > n) return -1;
  for (; n < 4; n++) dst[n] = 0;
  return bits;
}

// cidrPtonV4 is inet_cidr_pton_ipv4 (cidr input, IPv4, size 4): -1 on any error.
export function cidrPtonV4(src: Cstr, dst: Uint8Array): number {
  let i = 0;
  const next = (): number => src.at(i++);
  let n = 0;
  let size = 4;
  let ch = next();
  if (ch === C0 && (src.at(i) === 0x78 || src.at(i) === 0x58) && hexVal(src.at(i + 1)) >= 0) {
    // Hexadecimal: eat the nybble string.
    let dirty = 0;
    let tmp = 0;
    i++; // skip x or X
    for (;;) {
      ch = next();
      const h = hexVal(ch);
      if (ch === 0 || h < 0) break;
      tmp = dirty === 0 ? h : (tmp << 4) | h;
      dirty++;
      if (dirty === 2) {
        if (size <= 0) return -1;
        size--;
        dst[n++] = tmp & 0xff;
        dirty = 0;
      }
    }
    if (dirty !== 0) {
      if (size <= 0) return -1;
      size--;
      dst[n++] = (tmp << 4) & 0xff;
    }
    return cidrV4Width(src, i, ch, dst, n, size);
  }
  if (!isDigit(ch)) return -1;
  // Decimal: eat the dotted digit string.
  for (;;) {
    let tmp = 0;
    for (;;) {
      tmp = tmp * 10 + (ch - C0);
      if (tmp > 255) return -1;
      ch = next();
      if (ch === 0 || !isDigit(ch)) break;
    }
    if (size <= 0) return -1;
    size--;
    dst[n++] = tmp;
    if (ch === 0 || ch === SLASH) break;
    if (ch !== DOT) return -1;
    ch = next();
    if (!isDigit(ch)) return -1;
  }
  return cidrV4Width(src, i, ch, dst, n, size);
}

// cidrV4Width finishes inet_cidr_pton_ipv4 after the address: the /width, the classful default, and
// the zero extension.
function cidrV4Width(
  src: Cstr,
  i: number,
  ch: number,
  dst: Uint8Array,
  n: number,
  size: number,
): number {
  const next = (): number => src.at(i++);
  let bits = -1;
  if (ch === SLASH && isDigit(src.at(i)) && n > 0) {
    ch = next();
    bits = 0;
    for (;;) {
      bits = widthCap(bits * 10 + (ch - C0));
      ch = next();
      if (ch === 0 || !isDigit(ch)) break;
    }
    if (ch !== 0) return -1;
    if (bits > 32) return -1;
  }
  if (ch !== 0) return -1;
  if (n === 0) return -1;
  if (bits === -1) {
    const d0 = dst[0]!;
    if (d0 >= 240)
      bits = 32; // class E
    else if (d0 >= 224)
      bits = 8; // class D
    else if (d0 >= 192)
      bits = 24; // class C
    else if (d0 >= 128)
      bits = 16; // class B
    else bits = 8; // class A
    if (bits < n * 8) bits = n * 8;
    if (bits === 8 && d0 === 224) bits = 4;
  }
  while (bits > n * 8) {
    if (size <= 0) return -1;
    size--;
    dst[n++] = 0;
  }
  return bits;
}

// getbits is inet_net_pton.c's getbits: a /width of at most 128 with no leading zeros; -1 on error.
function getbits(src: Cstr): number {
  let val = 0;
  let n = 0;
  for (let i = 0; ; i++) {
    const ch = src.at(i);
    if (ch === 0) break;
    if (!isDigit(ch)) return -1;
    if (n !== 0 && val === 0) return -1; // no leading zeros
    n++;
    val = val * 10 + (ch - C0);
    if (val > 128) return -1;
  }
  if (n === 0) return -1;
  return val;
}

// getv4 is inet_net_pton.c's getv4: an embedded dotted quad (and optional /width) in IPv6 input.
// Returns false on error; a /width is reported through setBits.
function getv4(src: Cstr, dst: Uint8Array, setBits: (b: number) => void): boolean {
  let val = 0;
  let n = 0;
  let o = 0;
  for (let i = 0; ; i++) {
    const ch = src.at(i);
    if (ch === 0) break;
    if (isDigit(ch)) {
      if (n !== 0 && val === 0) return false; // no leading zeros
      n++;
      val = val * 10 + (ch - C0);
      if (val > 255) return false;
      continue;
    }
    if (ch === DOT || ch === SLASH) {
      if (o > 3) return false; // too many octets
      dst[o++] = val;
      if (ch === SLASH) {
        const b = getbits(src.from(i + 1));
        if (b < 0) return false;
        setBits(b);
        return true;
      }
      val = 0;
      n = 0;
      continue;
    }
    return false;
  }
  if (n === 0) return false;
  if (o > 3) return false;
  dst[o] = val;
  return true;
}

// cidrPtonV6 is inet_cidr_pton_ipv6 (inet and cidr input, IPv6): -1 on any error.
export function cidrPtonV6(src: Cstr, dst: Uint8Array): number {
  const tmp = new Uint8Array(16);
  let tp = 0;
  const endp = 16;
  let colonp = -1;
  let i = 0;
  if (src.at(0) === COLON) {
    i = 1;
    if (src.at(1) !== COLON) return -1;
  }
  let curtok = i;
  let sawXdigit = false;
  let val = 0;
  let digits = 0;
  let bits = -1;
  for (;;) {
    const ch = src.at(i);
    i++;
    if (ch === 0) break;
    const h = hexVal(ch);
    if (h >= 0) {
      val = (val << 4) | h;
      digits++;
      if (digits > 4) return -1;
      sawXdigit = true;
      continue;
    }
    if (ch === COLON) {
      curtok = i;
      if (!sawXdigit) {
        if (colonp >= 0) return -1;
        colonp = tp;
        continue;
      } else if (src.at(i) === 0) {
        return -1;
      }
      if (tp + 2 > endp) return -1;
      tmp[tp] = (val >> 8) & 0xff;
      tmp[tp + 1] = val & 0xff;
      tp += 2;
      sawXdigit = false;
      digits = 0;
      val = 0;
      continue;
    }
    if (
      ch === DOT &&
      tp + 4 <= endp &&
      getv4(src.from(curtok), tmp.subarray(tp), (b) => {
        bits = b;
      })
    ) {
      tp += 4;
      sawXdigit = false;
      break;
    }
    if (ch === SLASH) {
      const b = getbits(src.from(i));
      if (b >= 0) {
        bits = b;
        break;
      }
    }
    return -1;
  }
  if (sawXdigit) {
    if (tp + 2 > endp) return -1;
    tmp[tp] = (val >> 8) & 0xff;
    tmp[tp + 1] = val & 0xff;
    tp += 2;
  }
  if (bits === -1) bits = 128;
  if (colonp >= 0) {
    const n = tp - colonp;
    if (tp === endp) return -1;
    for (let k = 1; k <= n; k++) {
      tmp[endp - k] = tmp[colonp + n - k]!;
      tmp[colonp + n - k] = 0;
    }
    tp = endp;
  }
  if (tp !== endp) return -1;
  dst.set(tmp);
  return bits;
}

// addressOK is network.c's addressOK: no bit set right of the mask.
export function addressOK(a: Uint8Array, bits: number): boolean {
  const maxbits = a.length * 8;
  if (bits === maxbits) return true;
  let b = Math.trunc(bits / 8);
  let mask = 0xff;
  if (bits !== 0) mask = mask >> (bits % 8);
  for (; b < a.length; b++) {
    if ((a[b]! & mask) !== 0) return false;
    mask = 0xff;
  }
  return true;
}

// netNtop is pg_inet_net_ntop: inet output (the mask omitted when it is the whole address).
export function netNtop(family: number, ip: Uint8Array, bits: number): string {
  if (family === FAMILY_V4) {
    let s = `${ip[0]}.${ip[1]}.${ip[2]}.${ip[3]}`;
    if (bits !== 32) s += `/${bits}`;
    return s;
  }
  const words = [0, 0, 0, 0, 0, 0, 0, 0];
  for (let k = 0; k < 16; k++) words[k >> 1]! |= ip[k]! << ((1 - (k % 2)) * 8);
  let bestBase = -1;
  let bestLen = 0;
  let curBase = -1;
  let curLen = 0;
  for (let k = 0; k < 8; k++) {
    if (words[k] === 0) {
      if (curBase === -1) {
        curBase = k;
        curLen = 1;
      } else {
        curLen++;
      }
    } else if (curBase !== -1) {
      if (bestBase === -1 || curLen > bestLen) {
        bestBase = curBase;
        bestLen = curLen;
      }
      curBase = -1;
    }
  }
  if (curBase !== -1 && (bestBase === -1 || curLen > bestLen)) {
    bestBase = curBase;
    bestLen = curLen;
  }
  if (bestBase !== -1 && bestLen < 2) bestBase = -1;
  let s = "";
  for (let k = 0; k < 8; k++) {
    if (bestBase !== -1 && k >= bestBase && k < bestBase + bestLen) {
      if (k === bestBase) s += ":";
      continue;
    }
    if (k !== 0) s += ":";
    if (
      k === 6 &&
      bestBase === 0 &&
      (bestLen === 6 ||
        (bestLen === 7 && words[7] !== 0x0001) ||
        (bestLen === 5 && words[5] === 0xffff))
    ) {
      s += `${ip[12]}.${ip[13]}.${ip[14]}.${ip[15]}`;
      break;
    }
    s += words[k]!.toString(16);
  }
  if (bestBase !== -1 && bestBase + bestLen === 8) s += ":";
  if (bits !== -1 && bits !== 128) s += `/${bits}`;
  return s;
}

// cidrNtop is pg_inet_cidr_ntop: abbrev(cidr), which prints only the network's significant part.
export function cidrNtop(family: number, ip: Uint8Array, bits: number): string {
  let s = "";
  if (family === FAMILY_V4) {
    if (bits === 0) s += "0";
    let k = 0;
    for (let b = Math.trunc(bits / 8); b > 0; b--) {
      s += String(ip[k++]);
      if (b > 1) s += ".";
    }
    const b = bits % 8;
    if (b > 0) {
      if (s.length > 0) s += ".";
      const m = ((1 << b) - 1) << (8 - b);
      s += String(ip[k]! & m);
    }
    return `${s}/${bits}`;
  }
  if (bits === 0) {
    s += "::";
  } else {
    const sb = new Uint8Array(16);
    const p = Math.trunc((bits + 7) / 8);
    sb.set(ip.subarray(0, p));
    const rb = bits % 8;
    if (rb !== 0) sb[p - 1]! &= (0xff << (8 - rb)) & 0xff;
    let words = Math.trunc((bits + 15) / 16);
    if (words === 1) words = 2;
    let zeroS = 0;
    let zeroL = 0;
    let tmpS = 0;
    let tmpL = 0;
    for (let k = 0; k < words * 2; k += 2) {
      if ((sb[k]! | sb[k + 1]!) === 0) {
        if (tmpL === 0) tmpS = k / 2;
        tmpL++;
      } else if (tmpL !== 0 && zeroL < tmpL) {
        zeroS = tmpS;
        zeroL = tmpL;
        tmpL = 0;
      }
    }
    if (tmpL !== 0 && zeroL < tmpL) {
      zeroS = tmpS;
      zeroL = tmpL;
    }
    const isV4 =
      zeroL !== words &&
      zeroS === 0 &&
      (zeroL === 6 ||
        (zeroL === 5 && sb[10] === 0xff && sb[11] === 0xff) ||
        (zeroL === 7 && sb[14] !== 0 && sb[15] !== 1));
    let si = 0;
    for (let w = 0; w < words; w++) {
      if (zeroL !== 0 && w >= zeroS && w < zeroS + zeroL) {
        if (w === zeroS) s += ":";
        if (w === words - 1) s += ":";
        si += 2;
        continue;
      }
      if (isV4 && w > 5) {
        s += w === 6 ? ":" : ".";
        s += String(sb[si++]);
        if (w !== 7 || bits > 120) {
          s += ".";
          s += String(sb[si++]);
        }
      } else {
        if (s.length > 0) s += ":";
        s += (sb[si]! * 256 + sb[si + 1]!).toString(16);
        si += 2;
      }
    }
  }
  return `${s}/${bits}`;
}

// bitncmp is network.c's bitncmp: compare the first n bits of l and r.
export function bitncmp(l: Uint8Array, r: Uint8Array, n: number): number {
  const b = Math.trunc(n / 8);
  for (let k = 0; k < b; k++) {
    if (l[k] !== r[k]) return l[k]! > r[k]! ? 1 : -1;
  }
  if (n % 8 === 0) return 0;
  let lb = l[b]!;
  let rb = r[b]!;
  for (let k = n % 8; k > 0; k--) {
    const lh = (lb & 0x80) !== 0;
    const rh = (rb & 0x80) !== 0;
    if (lh !== rh) return lh ? 1 : -1;
    lb <<= 1;
    rb <<= 1;
  }
  return 0;
}

// bitncommon is network.c's bitncommon: how many leading bits of the first n l and r share.
export function bitncommon(l: Uint8Array, r: Uint8Array, n: number): number {
  let nbits = n % 8;
  let b = 0;
  for (; b < Math.trunc(n / 8); b++) {
    if (l[b] !== r[b]) {
      nbits = 7;
      break;
    }
  }
  if (nbits !== 0) {
    const diff = l[b]! ^ r[b]!;
    while (diff >> (8 - nbits) !== 0) nbits--;
  }
  return 8 * b + nbits;
}
