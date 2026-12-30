# frozen_string_literal: true

require_relative "inet_addr"

# jed's worked example of a host type extension: PostgreSQL's inet and cidr network address types,
# with their functions, operators, casts and a GiST operator class, built only on the public
# host-type surface (spec/design/host-types.md §11). A port of impl/ts/src/hostext/inet.ts (itself a
# port of impl/go/hostext/inet): identical bodies, outputs, errors and GiST bounds.
#
# Register it on an environment before opening a database that uses it:
#
#   env = JedNative::HostExt::Inet.register(env)

module JedNative
  module HostExt
    module Inet
      # COMPONENT_ID is the component identity recorded for both types and every function.
      COMPONENT_ID = "jed.example/inet"

      # NETWORK_OPS are the five containment/overlap operators and the functions behind them.
      NETWORK_OPS = [
        ["<<", "network_sub"],
        ["<<=", "network_subeq"],
        [">>", "network_sup"],
        [">>=", "network_supeq"],
        ["&&", "network_overlap"]
      ].freeze

      A = InetAddr
      Addr = InetAddr::Addr
      I64_MOD = 1 << 64
      I64_HALF = 1 << 63

      Fn = Struct.new(:name, :args, :result, :kernel)

      module_function

      # register adds the inet and cidr types, their functions, casts, operators and the inet_ops
      # GiST operator class to env, returning the new environment. Raises when a registration is
      # rejected.
      def register(env) = env.component(COMPONENT_ID) { |scoped| register_all(scoped) }

      def register_all(env)
        # Both types are of PostgreSQL's network category I, and inet is its preferred type
        # (host-types.md §2.4, §11).
        env = env.register_type(JedNative::HostType.new(
                                  "inet", COMPONENT_ID,
                                  input: ->(text) { input(text, false) },
                                  output: ->(body) { output(body, false) },
                                  category: "I", preferred: true
                                ))
        env = env.register_type(JedNative::HostType.new(
                                  "cidr", COMPONENT_ID,
                                  input: ->(text) { input(text, true) },
                                  output: ->(body) { output(body, true) },
                                  category: "I", preferred: false
                                ))
        functions.each do |f|
          env = env.register_function(
            name: f.name, args: f.args, returns: f.result, volatility: :immutable, cross_core: true,
            component_id: "#{COMPONENT_ID}/#{f.name}(#{f.args.join(',')})", kernel: f.kernel
          )
        end
        [
          ["cidr", "inet", "inet", :implicit],
          ["inet", "cidr", "cidr", :assignment],
          ["inet", "text", "text", :explicit],
          ["cidr", "text", "text", :explicit]
        ].each do |source, target, function, context|
          env = env.register_cast(source, target, function, context)
        end
        # The later of a pair declares its commutator, which registration then links both ways.
        reverse = { "<<" => ">>", ">>" => "<<", "<<=" => ">>=", ">>=" => "<<=", "&&" => "&&" }
        [%w[inet inet], %w[cidr inet], %w[inet cidr], %w[cidr cidr]].each do |left, right|
          NETWORK_OPS.each do |symbol, fn|
            partner = reverse.fetch(symbol)
            linked = env.host.operators_for(partner).any? { |op| op.args == [right, left] } || partner == symbol && left == right
            env = env.register_operator(symbol, fn, left, right, commutator: linked ? partner : nil)
          end
        end
        [
          ["+", "inetpl", "inet", "i64"],
          ["+", "int8pl_inet", "i64", "inet"],
          ["-", "inetmi_int8", "inet", "i64"],
          ["-", "inetmi", "inet", "inet"]
        ].each do |symbol, fn, left, right|
          env = env.register_operator(symbol, fn, left, right, commutator: fn == "int8pl_inet" ? "+" : nil)
        end
        %w[inet cidr].each do |t|
          operators = []
          %w[inet cidr].each do |right|
            NETWORK_OPS.each { |symbol, _| operators << [symbol, right] }
          end
          env = env.register_gist_opclass(t, JedNative::HostGistOpclass.new(
                                               name: "inet_ops", operators: operators, canonical_union: true,
                                               leaf_key: ->(body) { leaf_key(body) },
                                               union: ->(x, y) { union(x, y) },
                                               consistent: ->(bound, symbol, query) { consistent(bound, symbol, query) }
                                             ))
        end
        env
      end

      # ---- input / output -------------------------------------------------------------------------

      # input is network_in.
      def input(text, is_cidr)
        typ = is_cidr ? "cidr" : "inet"
        src = InetAddr::Cstr.new(text.b.bytes)
        a = Addr.new
        if text.include?(":")
          a.family = InetAddr::FAMILY_V6
          bits = A.cidr_pton_v6(src, a.ip)
        else
          a.family = InetAddr::FAMILY_V4
          bits = is_cidr ? A.cidr_pton_v4(src, a.ip) : A.net_pton_v4(src, a.ip)
        end
        if bits.negative? || bits > a.maxbits
          raise JedNative::Error.new("22P02", "invalid input syntax for type #{typ}: \"#{text}\"")
        end
        # Detail (TS/Go): "Value has bits set to right of mask."
        raise JedNative::Error.new("22P02", "invalid cidr value: \"#{text}\"") if is_cidr && !A.address_ok?(a.bytes, bits)

        a.bits = bits
        a.body
      end

      # output is network_out.
      def output(body, is_cidr)
        a = A.decode(body)
        return +"" if a.nil?

        s = A.net_ntop(a.family, a.bytes, a.bits)
        s += "/#{a.bits}" if is_cidr && !s.include?("/")
        s
      end

      # ---- GiST opclass ---------------------------------------------------------------------------

      # A bound is `family ‖ bits ‖ prefix`: the leading bits shared by every network under it, its
      # bytes masked past bits. Family 0 (with bits 0) covers both families (host-types.md §11).

      EMPTY_BOUND = [0, 0].pack("C*").freeze

      # leaf_key is a row's bound: its own network.
      def leaf_key(body)
        a = A.decode(body)
        return EMPTY_BOUND.dup if a.nil?

        bound_of(a.family, a.bits, a.bytes)
      end

      def bound_of(family, bits, ip)
        n = (bits + 7) / 8
        ([family, bits] + A.mask_bytes(ip[0, n], bits)).pack("C*")
      end

      # union keeps the prefix two bounds share.
      def union(x, y)
        xb = x.bytes
        yb = y.bytes
        return EMPTY_BOUND.dup if xb.length < 2 || yb.length < 2 || xb[0].zero? || yb[0].zero? || xb[0] != yb[0]

        n = [xb[1], yb[1]].min
        n = A.bitncommon(padded(xb[2..], n), padded(yb[2..], n), n)
        bound_of(xb[0], n, padded(xb[2..], n))
      end

      # padded returns p extended with zero bytes to hold bits bits.
      def padded(p, bits)
        need = (bits + 7) / 8
        return p if p.length >= need

        p + Array.new(need - p.length, 0)
      end

      # consistent reports whether a row under bound could satisfy `row SYMBOL query` for any of the
      # five operators: same family, and bound and query agree on their first min(bound bits, query
      # bits) bits.
      def consistent(bound, _symbol, query)
        bb = bound.bytes
        return true if bb.length < 2 || bb[0].zero?
        return true unless query.respond_to?(:body) && !query.body.nil?

        q = A.decode(query.body)
        return true if q.nil?
        return false if bb[0] != q.family

        n = [bb[1], q.bits].min
        A.bitncmp(padded(bb[2..], n), q.bytes, n).zero?
      end

      # ---- functions --------------------------------------------------------------------------------

      # The SQL functions, ported from PostgreSQL's network.c. Every function is strict (jed never
      # passes a NULL to a host kernel), immutable and cross-core.

      # arg decodes a host argument (always a well-formed inet or cidr body).
      def arg(v)
        body = v.respond_to?(:body) ? v.body : nil
        (body.nil? ? nil : A.decode(body)) || Addr.new
      end

      def host_of(typ, a)
        JedNative::HostValue.new(typ, a.body)
      end

      # as_int64 wraps an Integer to a signed 64-bit two's-complement value (BigInt.asIntN(64, x)).
      def as_int64(x)
        x &= I64_MOD - 1
        x >= I64_HALF ? x - I64_MOD : x
      end

      # bool_op wraps a family-checked binary predicate: different families are never related.
      def bool_op(f)
        lambda do |x, y|
          a = arg(x)
          b = arg(y)
          next false if a.family != b.family

          f.call(a, b)
        end
      end

      # set_masklen is cidr_set_masklen_internal: the address masked to bits.
      def set_masklen(a, bits)
        d = Addr.new
        d.family = a.family
        d.bits = bits
        A.mask_bytes(a.bytes, bits).each_with_index { |v, k| d.ip[k] = v }
        d
      end

      def out_of_range
        JedNative::Error.new("22003", "result is out of range")
      end

      # inetpl is internal_inetpl: the address plus addend, keeping the mask length. addend is an
      # i64.
      def inetpl(a, addend)
        d = a.copy
        carry = 0
        (a.size - 1).downto(0) do |k|
          carry = a.ip[k] + (addend & 0xff) + carry
          d.ip[k] = carry & 0xff
          carry >>= 8
          # addend &^= 0xff; addend /= 0x100 — an arithmetic shift of the two's complement i64.
          addend >>= 8
        end
        raise out_of_range unless (addend.zero? && carry.zero?) || (addend == -1 && carry == 1)

        host_of("inet", d)
      end

      # inetmi is network.c's inetmi: the difference of two addresses as an i64.
      def inetmi(a, b)
        if a.family != b.family
          raise JedNative::Error.new("22023", "cannot subtract inet values of different sizes")
        end

        res = 0
        carry = 1
        byte_n = 0
        (a.size - 1).downto(0) do |k|
          carry = a.ip[k] + (~b.ip[k] & 0xff) + carry
          lobyte = carry & 0xff
          if byte_n < 8
            res = as_int64(res | (lobyte << (byte_n * 8)))
          elsif (res.negative? && lobyte != 0xff) || (!res.negative? && lobyte != 0)
            raise out_of_range
          end
          carry >>= 8
          byte_n += 1
        end
        res = as_int64(res | (-1 << (byte_n * 8))) if carry.zero? && byte_n < 8
        res
      end

      def functions
        fs = []
        add = ->(name, args, result, kernel) { fs << Fn.new(name, args, result, kernel) }
        %w[inet cidr].each do |t|
          cidr = t == "cidr"
          add.call("abbrev", [t], "text", lambda { |x|
            a = arg(x)
            cidr ? A.cidr_ntop(a.family, a.bytes, a.bits) : A.net_ntop(a.family, a.bytes, a.bits)
          })
          # text: network_show — the whole address, always with /bits.
          add.call("text", [t], "text", lambda { |x|
            a = arg(x)
            "#{A.net_ntop(a.family, a.bytes, a.maxbits)}/#{a.bits}"
          })
          add.call("set_masklen", [t, "i32"], t, lambda { |x, len|
            a = arg(x)
            bits = len
            bits = a.maxbits if bits == -1
            if bits.negative? || bits > a.maxbits
              raise JedNative::Error.new("22023", "invalid mask length: #{bits}")
            end
            next host_of("cidr", set_masklen(a, bits)) if cidr

            a.bits = bits
            host_of("inet", a)
          })
        end
        add.call("broadcast", ["inet"], "inet", lambda { |x|
          a = arg(x)
          bits = a.bits
          a.size.times do |k|
            if bits >= 8
              mask = 0
              bits -= 8
            elsif bits.zero?
              mask = 0xff
            else
              mask = 0xff >> bits
              bits = 0
            end
            a.ip[k] |= mask
          end
          host_of("inet", a)
        })
        add.call("family", ["inet"], "i32", ->(x) { arg(x).family == InetAddr::FAMILY_V4 ? 4 : 6 })
        # host: the whole address, never a mask.
        add.call("host", ["inet"], "text", lambda { |x|
          a = arg(x)
          A.net_ntop(a.family, a.bytes, a.maxbits)
        })
        add.call("hostmask", ["inet"], "inet", lambda { |x|
          a = arg(x)
          d = Addr.new
          d.family = a.family
          bits = a.maxbits - a.bits
          k = a.size - 1
          while bits.positive?
            if bits >= 8
              d.ip[k] = 0xff
              bits -= 8
            else
              d.ip[k] = 0xff >> (8 - bits)
              bits = 0
            end
            k -= 1
          end
          d.bits = a.maxbits
          host_of("inet", d)
        })
        add.call("netmask", ["inet"], "inet", lambda { |x|
          a = arg(x)
          d = Addr.new
          d.family = a.family
          bits = a.bits
          k = 0
          while bits.positive?
            if bits >= 8
              d.ip[k] = 0xff
              bits -= 8
            else
              d.ip[k] = (0xff << (8 - bits)) & 0xff
              bits = 0
            end
            k += 1
          end
          d.bits = a.maxbits
          host_of("inet", d)
        })
        add.call("masklen", ["inet"], "i32", ->(x) { arg(x).bits })
        add.call("network", ["inet"], "cidr", lambda { |x|
          a = arg(x)
          host_of("cidr", set_masklen(a, a.bits))
        })
        add.call("inet_merge", %w[inet inet], "cidr", lambda { |x, y|
          a = arg(x)
          b = arg(y)
          if a.family != b.family
            raise JedNative::Error.new("22023", "cannot merge addresses from different families")
          end

          n = [a.bits, b.bits].min
          host_of("cidr", set_masklen(a, A.bitncommon(a.bytes, b.bytes, n)))
        })
        add.call("inet_same_family", %w[inet inet], "boolean", lambda { |x, y|
          arg(x).family == arg(y).family
        })
        # The cast functions: cidr(inet) is inet_to_cidr; inet(cidr) relabels (PostgreSQL's binary
        # coercion), since a cidr's body is already a valid inet body.
        add.call("cidr", ["inet"], "cidr", lambda { |x|
          a = arg(x)
          host_of("cidr", set_masklen(a, a.bits))
        })
        add.call("inet", ["cidr"], "inet", lambda { |x|
          body = x.respond_to?(:body) ? x.body : nil
          JedNative::HostValue.new("inet", body || "".b)
        })
        # The operator functions, over every inet/cidr operand pair so a cidr column is indexable
        # without a cast.
        %w[inet cidr].each do |l|
          %w[inet cidr].each do |r|
            add.call("network_sub", [l, r], "boolean",
                     bool_op(->(a, b) { a.bits > b.bits && A.bitncmp(a.bytes, b.bytes, b.bits).zero? }))
            add.call("network_subeq", [l, r], "boolean",
                     bool_op(->(a, b) { a.bits >= b.bits && A.bitncmp(a.bytes, b.bytes, b.bits).zero? }))
            add.call("network_sup", [l, r], "boolean",
                     bool_op(->(a, b) { a.bits < b.bits && A.bitncmp(a.bytes, b.bytes, a.bits).zero? }))
            add.call("network_supeq", [l, r], "boolean",
                     bool_op(->(a, b) { a.bits <= b.bits && A.bitncmp(a.bytes, b.bytes, a.bits).zero? }))
            add.call("network_overlap", [l, r], "boolean",
                     bool_op(->(a, b) { A.bitncmp(a.bytes, b.bytes, [a.bits, b.bits].min).zero? }))
          end
        end
        add.call("inetpl", %w[inet i64], "inet", ->(x, n) { inetpl(arg(x), n) })
        add.call("int8pl_inet", %w[i64 inet], "inet", ->(n, x) { inetpl(arg(x), n) })
        # PostgreSQL negates in two's complement: -minimum is minimum.
        add.call("inetmi_int8", %w[inet i64], "inet", ->(x, n) { inetpl(arg(x), as_int64(-n)) })
        add.call("inetmi", %w[inet inet], "i64", ->(x, y) { inetmi(arg(x), arg(y)) })
        fs
      end
    end
  end
end
