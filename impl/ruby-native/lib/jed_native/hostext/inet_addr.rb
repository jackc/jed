# frozen_string_literal: true

# The address layer of the example inet extension: PostgreSQL's inet_net_pton.c, inet_net_ntop.c and
# inet_cidr_ntop.c, ported line for line (from impl/ts/src/hostext/inet_addr.ts, itself a port of
# impl/go/hostext/inet/addr.go) so every quirk of the text forms PostgreSQL accepts and prints
# carries over (spec/design/host-types.md §11). Bit and byte arithmetic only — no library parsing.
#
# Addresses are Arrays of byte Integers; bodies are binary (ASCII-8BIT) Strings.

module JedNative
  module HostExt
    module InetAddr
      FAMILY_V4 = 0x04
      FAMILY_V6 = 0x06

      # Addr is one decoded inet/cidr value: family, mask length and the full address (16 bytes; an
      # IPv4 address uses the first 4).
      class Addr
        attr_accessor :family, :bits, :ip

        def initialize
          @family = 0
          @bits = 0
          @ip = Array.new(16, 0)
        end

        # size is the address length in bytes.
        def size
          @family == FAMILY_V4 ? 4 : 16
        end

        # maxbits is the address length in bits.
        def maxbits
          size * 8
        end

        # bytes returns (a copy of) the address bytes.
        def bytes
          @ip[0, size]
        end

        # copy returns an independent copy.
        def copy
          a = Addr.new
          a.family = @family
          a.bits = @bits
          a.ip = @ip.dup
          a
        end

        # body encodes the canonical body `family ‖ network ‖ bits ‖ address` (host-types.md §11),
        # whose byte order is PostgreSQL's network_cmp order.
        def body
          b = bytes
          ([@family] + InetAddr.mask_bytes(b, @bits) + [@bits] + b).pack("C*")
        end
      end

      # Cstr reads UTF-8 bytes as the NUL-terminated C string the PostgreSQL routines walk: past the
      # end it reads 0.
      class Cstr
        attr_reader :b, :off

        def initialize(b, off = 0)
          @b = b
          @off = off
        end

        def at(i)
          k = @off + i
          k < @b.length ? @b[k] : 0
        end

        def from(i)
          Cstr.new(@b, @off + i)
        end
      end

      C0 = 0x30
      DOT = 0x2e
      SLASH = 0x2f
      COLON = 0x3a

      module_function

      # decode reads a canonical body; nil for a body the input never produces.
      def decode(body)
        return nil if body.nil? || body.empty?

        raw = body.bytes
        a = Addr.new
        a.family = raw[0]
        n = if a.family == FAMILY_V4 then 4
            elsif a.family == FAMILY_V6 then 16
            else return nil
            end
        return nil if raw.length != 2 + (2 * n)

        a.bits = raw[1 + n]
        return nil if a.bits > n * 8

        raw[(2 + n)..].each_with_index { |v, k| a.ip[k] = v }
        a
      end

      # mask_bytes returns b with every bit past the first bits cleared.
      def mask_bytes(b, bits)
        out = Array.new(b.length, 0)
        b.each_with_index do |v, i|
          if bits >= 8
            out[i] = v
            bits -= 8
          elsif bits.positive?
            out[i] = v & (0xff << (8 - bits)) & 0xff
            bits = 0
          end
        end
        out
      end

      def digit?(c)
        c >= C0 && c <= 0x39
      end

      # hex_val is the value of a hex digit, or -1.
      def hex_val(c)
        return c - C0 if c >= C0 && c <= 0x39
        return c - 0x61 + 10 if c >= 0x61 && c <= 0x66
        return c - 0x41 + 10 if c >= 0x41 && c <= 0x46

        -1
      end

      # width_cap saturates a /width being accumulated so absurdly long digit strings stay out of
      # range deterministically (any value above 255 is rejected anyway).
      def width_cap(bits)
        bits > 1000 ? 1000 : bits
      end

      # net_pton_v4 is inet_net_pton_ipv4 (inet input, IPv4): -1 on any error. Writes dst[0, 4].
      def net_pton_v4(src, dst)
        i = 0
        n = 0
        size = 4
        ch = 0
        loop do
          ch = src.at(i)
          i += 1
          break unless digit?(ch)

          tmp = 0
          loop do
            tmp = (tmp * 10) + (ch - C0)
            return -1 if tmp > 255

            ch = src.at(i)
            i += 1
            break if ch.zero? || !digit?(ch)
          end
          return -1 if size.zero?

          size -= 1
          dst[n] = tmp
          n += 1
          break if ch.zero? || ch == SLASH
          return -1 if ch != DOT
        end
        bits = -1
        if ch == SLASH && digit?(src.at(i)) && n.positive?
          ch = src.at(i)
          i += 1
          bits = 0
          loop do
            bits = width_cap((bits * 10) + (ch - C0))
            ch = src.at(i)
            i += 1
            break if ch.zero? || !digit?(ch)
          end
          return -1 if ch != 0
          return -1 if bits > 32
        end
        return -1 if ch != 0

        if bits == -1
          return -1 unless n == 4

          bits = 32
        end
        return -1 if n.zero?
        return -1 if bits / 8 > n

        while n < 4
          dst[n] = 0
          n += 1
        end
        bits
      end

      # cidr_pton_v4 is inet_cidr_pton_ipv4 (cidr input, IPv4, size 4): -1 on any error. Writes
      # dst[0, 4].
      def cidr_pton_v4(src, dst)
        i = 0
        n = 0
        size = 4
        ch = src.at(i)
        i += 1
        if ch == C0 && (src.at(i) == 0x78 || src.at(i) == 0x58) && hex_val(src.at(i + 1)) >= 0
          # Hexadecimal: eat the nybble string.
          dirty = 0
          tmp = 0
          i += 1 # skip x or X
          loop do
            ch = src.at(i)
            i += 1
            h = hex_val(ch)
            break if ch.zero? || h.negative?

            tmp = dirty.zero? ? h : ((tmp << 4) | h)
            dirty += 1
            next unless dirty == 2
            return -1 if size <= 0

            size -= 1
            dst[n] = tmp & 0xff
            n += 1
            dirty = 0
          end
          if dirty != 0
            return -1 if size <= 0

            size -= 1
            dst[n] = (tmp << 4) & 0xff
            n += 1
          end
          return cidr_v4_width(src, i, ch, dst, n, size)
        end
        return -1 unless digit?(ch)

        # Decimal: eat the dotted digit string.
        loop do
          tmp = 0
          loop do
            tmp = (tmp * 10) + (ch - C0)
            return -1 if tmp > 255

            ch = src.at(i)
            i += 1
            break if ch.zero? || !digit?(ch)
          end
          return -1 if size <= 0

          size -= 1
          dst[n] = tmp
          n += 1
          break if ch.zero? || ch == SLASH
          return -1 if ch != DOT

          ch = src.at(i)
          i += 1
          return -1 unless digit?(ch)
        end
        cidr_v4_width(src, i, ch, dst, n, size)
      end

      # cidr_v4_width finishes inet_cidr_pton_ipv4 after the address: the /width, the classful
      # default, and the zero extension.
      def cidr_v4_width(src, i, ch, dst, n, size)
        bits = -1
        if ch == SLASH && digit?(src.at(i)) && n.positive?
          ch = src.at(i)
          i += 1
          bits = 0
          loop do
            bits = width_cap((bits * 10) + (ch - C0))
            ch = src.at(i)
            i += 1
            break if ch.zero? || !digit?(ch)
          end
          return -1 if ch != 0
          return -1 if bits > 32
        end
        return -1 if ch != 0
        return -1 if n.zero?

        if bits == -1
          d0 = dst[0]
          bits = if d0 >= 240 then 32 # class E
                 elsif d0 >= 224 then 8 # class D
                 elsif d0 >= 192 then 24 # class C
                 elsif d0 >= 128 then 16 # class B
                 else 8 # class A
                 end
          bits = n * 8 if bits < n * 8
          bits = 4 if bits == 8 && d0 == 224
        end
        while bits > n * 8
          return -1 if size <= 0

          size -= 1
          dst[n] = 0
          n += 1
        end
        bits
      end

      # getbits is inet_net_pton.c's getbits: a /width of at most 128 with no leading zeros; -1 on
      # error.
      def getbits(src)
        val = 0
        n = 0
        i = 0
        loop do
          ch = src.at(i)
          i += 1
          break if ch.zero?
          return -1 unless digit?(ch)
          return -1 if n != 0 && val.zero? # no leading zeros

          n += 1
          val = (val * 10) + (ch - C0)
          return -1 if val > 128
        end
        return -1 if n.zero?

        val
      end

      # getv4 is inet_net_pton.c's getv4: an embedded dotted quad (and optional /width) in IPv6
      # input, written to dst[off, 4]. Returns [ok, bits], bits the /width or nil when there is none.
      def getv4(src, dst, off)
        val = 0
        n = 0
        o = 0
        i = 0
        loop do
          ch = src.at(i)
          break if ch.zero?

          if digit?(ch)
            return [false, nil] if n != 0 && val.zero? # no leading zeros

            n += 1
            val = (val * 10) + (ch - C0)
            return [false, nil] if val > 255

            i += 1
            next
          end
          return [false, nil] unless ch == DOT || ch == SLASH
          return [false, nil] if o > 3 # too many octets

          dst[off + o] = val
          o += 1
          if ch == SLASH
            b = getbits(src.from(i + 1))
            return [false, nil] if b.negative?

            return [true, b]
          end
          val = 0
          n = 0
          i += 1
        end
        return [false, nil] if n.zero?
        return [false, nil] if o > 3

        dst[off + o] = val
        [true, nil]
      end

      # cidr_pton_v6 is inet_cidr_pton_ipv6 (inet and cidr input, IPv6): -1 on any error. Writes
      # dst[0, 16] on success.
      def cidr_pton_v6(src, dst)
        tmp = Array.new(16, 0)
        tp = 0
        endp = 16
        colonp = -1
        i = 0
        if src.at(0) == COLON
          i = 1
          return -1 if src.at(1) != COLON
        end
        curtok = i
        saw_xdigit = false
        val = 0
        digits = 0
        bits = -1
        loop do
          ch = src.at(i)
          i += 1
          break if ch.zero?

          h = hex_val(ch)
          if h >= 0
            val = (val << 4) | h
            digits += 1
            return -1 if digits > 4

            saw_xdigit = true
            next
          end
          if ch == COLON
            curtok = i
            unless saw_xdigit
              return -1 if colonp >= 0

              colonp = tp
              next
            end
            return -1 if src.at(i).zero?
            return -1 if tp + 2 > endp

            tmp[tp] = (val >> 8) & 0xff
            tmp[tp + 1] = val & 0xff
            tp += 2
            saw_xdigit = false
            digits = 0
            val = 0
            next
          end
          if ch == DOT && tp + 4 <= endp
            ok, b = getv4(src.from(curtok), tmp, tp)
            if ok
              bits = b unless b.nil?
              tp += 4
              saw_xdigit = false
              break
            end
          end
          if ch == SLASH
            b = getbits(src.from(i))
            if b >= 0
              bits = b
              break
            end
          end
          return -1
        end
        if saw_xdigit
          return -1 if tp + 2 > endp

          tmp[tp] = (val >> 8) & 0xff
          tmp[tp + 1] = val & 0xff
          tp += 2
        end
        bits = 128 if bits == -1
        if colonp >= 0
          n = tp - colonp
          return -1 if tp == endp

          (1..n).each do |k|
            tmp[endp - k] = tmp[colonp + n - k]
            tmp[colonp + n - k] = 0
          end
          tp = endp
        end
        return -1 if tp != endp

        16.times { |k| dst[k] = tmp[k] }
        bits
      end

      # address_ok? is network.c's addressOK: no bit set right of the mask.
      def address_ok?(a, bits)
        maxbits = a.length * 8
        return true if bits == maxbits

        b = bits / 8
        mask = 0xff
        mask >>= (bits % 8) if bits != 0
        while b < a.length
          return false if (a[b] & mask) != 0

          mask = 0xff
          b += 1
        end
        true
      end

      # net_ntop is pg_inet_net_ntop: inet output (the mask omitted when it is the whole address).
      def net_ntop(family, ip, bits)
        if family == FAMILY_V4
          s = +"#{ip[0]}.#{ip[1]}.#{ip[2]}.#{ip[3]}"
          s << "/#{bits}" if bits != 32
          return s
        end
        words = Array.new(8, 0)
        16.times { |k| words[k >> 1] |= ip[k] << ((1 - (k % 2)) * 8) }
        best_base = -1
        best_len = 0
        cur_base = -1
        cur_len = 0
        8.times do |k|
          if words[k].zero?
            if cur_base == -1
              cur_base = k
              cur_len = 1
            else
              cur_len += 1
            end
          elsif cur_base != -1
            if best_base == -1 || cur_len > best_len
              best_base = cur_base
              best_len = cur_len
            end
            cur_base = -1
          end
        end
        if cur_base != -1 && (best_base == -1 || cur_len > best_len)
          best_base = cur_base
          best_len = cur_len
        end
        best_base = -1 if best_base != -1 && best_len < 2
        s = +""
        8.times do |k|
          if best_base != -1 && k >= best_base && k < best_base + best_len
            s << ":" if k == best_base
            next
          end
          s << ":" if k != 0
          if k == 6 && best_base.zero? &&
             (best_len == 6 ||
              (best_len == 7 && words[7] != 0x0001) ||
              (best_len == 5 && words[5] == 0xffff))
            s << "#{ip[12]}.#{ip[13]}.#{ip[14]}.#{ip[15]}"
            break
          end
          s << words[k].to_s(16)
        end
        s << ":" if best_base != -1 && best_base + best_len == 8
        s << "/#{bits}" if bits != -1 && bits != 128
        s
      end

      # cidr_ntop is pg_inet_cidr_ntop: abbrev(cidr), which prints only the network's significant
      # part.
      def cidr_ntop(family, ip, bits)
        s = +""
        if family == FAMILY_V4
          s << "0" if bits.zero?
          k = 0
          b = bits / 8
          while b.positive?
            s << ip[k].to_s
            k += 1
            s << "." if b > 1
            b -= 1
          end
          b = bits % 8
          if b.positive?
            s << "." unless s.empty?
            m = ((1 << b) - 1) << (8 - b)
            s << (ip[k] & m).to_s
          end
          return "#{s}/#{bits}"
        end
        if bits.zero?
          s << "::"
        else
          sb = Array.new(16, 0)
          p = (bits + 7) / 8
          p.times { |k| sb[k] = ip[k] }
          rb = bits % 8
          sb[p - 1] &= (0xff << (8 - rb)) & 0xff if rb != 0
          words = (bits + 15) / 16
          words = 2 if words == 1
          zero_s = 0
          zero_l = 0
          tmp_s = 0
          tmp_l = 0
          k = 0
          while k < words * 2
            if (sb[k] | sb[k + 1]).zero?
              tmp_s = k / 2 if tmp_l.zero?
              tmp_l += 1
            elsif tmp_l != 0 && zero_l < tmp_l
              zero_s = tmp_s
              zero_l = tmp_l
              tmp_l = 0
            end
            k += 2
          end
          if tmp_l != 0 && zero_l < tmp_l
            zero_s = tmp_s
            zero_l = tmp_l
          end
          is_v4 = zero_l != words && zero_s.zero? &&
                  (zero_l == 6 ||
                   (zero_l == 5 && sb[10] == 0xff && sb[11] == 0xff) ||
                   (zero_l == 7 && sb[14] != 0 && sb[15] != 1))
          si = 0
          words.times do |w|
            if zero_l != 0 && w >= zero_s && w < zero_s + zero_l
              s << ":" if w == zero_s
              s << ":" if w == words - 1
              si += 2
              next
            end
            if is_v4 && w > 5
              s << (w == 6 ? ":" : ".")
              s << sb[si].to_s
              si += 1
              if w != 7 || bits > 120
                s << "."
                s << sb[si].to_s
                si += 1
              end
            else
              s << ":" unless s.empty?
              s << ((sb[si] * 256) + sb[si + 1]).to_s(16)
              si += 2
            end
          end
        end
        "#{s}/#{bits}"
      end

      # bitncmp is network.c's bitncmp: compare the first n bits of l and r.
      def bitncmp(l, r, n)
        b = n / 8
        b.times do |k|
          return(l[k] > r[k] ? 1 : -1) if l[k] != r[k]
        end
        return 0 if (n % 8).zero?

        lb = l[b]
        rb = r[b]
        k = n % 8
        while k.positive?
          lh = (lb & 0x80) != 0
          rh = (rb & 0x80) != 0
          return(lh ? 1 : -1) if lh != rh

          lb <<= 1
          rb <<= 1
          k -= 1
        end
        0
      end

      # bitncommon is network.c's bitncommon: how many leading bits of the first n l and r share.
      def bitncommon(l, r, n)
        nbits = n % 8
        b = 0
        while b < n / 8
          if l[b] != r[b]
            nbits = 7
            break
          end
          b += 1
        end
        if nbits != 0
          diff = l[b] ^ r[b]
          nbits -= 1 while (diff >> (8 - nbits)) != 0
        end
        (8 * b) + nbits
      end
    end
  end
end
