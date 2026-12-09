# frozen_string_literal: true

# jed's test extension of layout classes (spec/design/host-types.md §11.1): a host type of every
# class, the two varbytes kinds (custom key, not comparable), a string-category type with an implicit
# cast to text, typmods with and without a class rule, functions, casts, an operator, lane kernels
# and aggregates. A port of impl/ts/src/hostext/layouts.ts (itself a port of impl/go/hostext/layouts).
#
#   env = JedNative::HostExt::Layouts.register(env)

module JedNative
  module HostExt
    module Layouts
      COMPONENT_ID = "jed.example/layouts"
      I64_MIN = -(1 << 63)
      I64_MAX = (1 << 63) - 1

      module_function

      def input_error = ArgumentError.new("invalid input")

      def ord_input(text)
        raise input_error unless text.start_with?("#")
        rest = text[1..]
        digits = rest.start_with?("-") ? rest[1..] : rest
        raise input_error if digits.empty? || !digits.match?(/\A[0-9]+\z/)
        n = rest.to_i
        raise input_error unless n.between?(I64_MIN, I64_MAX)
        n
      end

      def ord_output(v) = "##{v}"

      def flag_input(text)
        return true if text == "yes"
        return false if text == "no"
        raise input_error
      end

      def flag_output(v) = v ? "yes" : "no"

      def hex_input(n)
        lambda do |text|
          raise input_error unless text.bytesize == 2 * n && text.match?(/\A[0-9a-fA-F]*\z/)
          [text].pack("H*")
        end
      end

      def hex_output(body) = body.unpack1("H*")
      def text_input(text) = text.b
      def text_output(body) = body.dup.force_encoding(Encoding::UTF_8)

      def icase_key(body) = body.b.tr("A-Z", "a-z")

      def one_modifier(mods, lo, hi, message)
        raise JedNative::Error.new("22023", message) if mods.length != 1 || mods[0] < lo || mods[0] > hi
        mods[0]
      end

      def paren_typmod_out(typmod) = "(#{typmod})"

      def bounded_apply(body, n, explicit)
        chars = 0
        cut = body.bytesize
        body.each_byte.with_index do |byte, i|
          next if byte & 0xc0 == 0x80
          if chars == n
            cut = i
            break
          end
          chars += 1
        end
        return body if cut == body.bytesize
        raise JedNative::Error.new("22001", "value too long for type bounded(#{n})") unless explicit
        body.byteslice(0, cut)
      end

      def tag_input(text)
        raise input_error unless text.each_char.all? { |c| c.ord.between?(0x20, 0x7e) }
        text.b
      end

      def tag_apply(body, n, explicit)
        return body + (" " * (n - body.bytesize)).b if body.bytesize <= n
        if !explicit && body.byteslice(n..).each_byte.any? { |byte| byte != 0x20 }
          raise JedNative::Error.new("22001", "value too long for type tag(#{n})")
        end
        body.byteslice(0, n)
      end

      def scaled_apply(v, p, _explicit)
        limit = 10**p
        raise JedNative::Error.new("22003", "value out of range for type scaled(#{p})") if v <= -limit || v >= limit
        v
      end

      def scaled_class(p)
        return "int16" if p <= 4
        return "int32" if p <= 9
        "int64"
      end

      def step64_apply(v, n, _explicit) = v - (v.remainder(n))

      def int_arg(v) = v.is_a?(Integer) ? v : 0
      def host_int(v) = v.is_a?(JedNative::HostValue) && v.int ? v.int : 0
      def bool_arg(v) = v == true
      def host_bool(v) = v.is_a?(JedNative::HostValue) && v.bool == true
      def host_body(v) = v.is_a?(JedNative::HostValue) && v.body ? v.body.dup : "".b

      def ord_sum(a, b)
        s = a + b
        raise JedNative::Error.new("22003", "ord64 out of range") unless s.between?(I64_MIN, I64_MAX)
        s
      end

      def component_of(name, args) = "#{COMPONENT_ID}/#{name}(#{args.join(',')})"

      Fn = Struct.new(:name, :args, :result, :kernel)

      def functions
        fs = []
        add = ->(name, args, result, kernel) { fs << Fn.new(name, args, result, kernel) }
        %w[ord16 ord32 ord64].each do |name|
          add.call(name, ["i64"], name, ->(a) { JedNative::HostValue.int(name, int_arg(a)) })
          add.call("ord_value", [name], "i64", ->(a) { host_int(a) })
        end
        add.call("ord_add", %w[ord64 i64], "ord64", lambda do |a, b|
          JedNative::HostValue.int("ord64", ord_sum(host_int(a), int_arg(b)))
        end)
        %w[hex3 hex8 hex16].each do |name|
          add.call(name, ["bytea"], name, ->(a) { JedNative::HostValue.new(name, a.is_a?(String) ? a.b : "".b) })
          add.call("hex_bytes", [name], "bytea", ->(a) { JedNative::Bytea.new(host_body(a)) })
        end
        add.call("label_text", ["label"], "text", ->(a) { text_output(host_body(a)) })
        add.call("step64", ["i64"], "step64", ->(a) { JedNative::HostValue.int("step64", int_arg(a)) })
        add.call("step_value", ["step64"], "i64", ->(a) { host_int(a) })
        add.call("flag", ["bool"], "flag", ->(a) { JedNative::HostValue.bool("flag", bool_arg(a)) })
        add.call("flag_value", ["flag"], "bool", ->(a) { host_bool(a) })
        # flag_from_int and ord_from_bool build their result in another class's form (the engine's 22000).
        add.call("flag_from_int", ["i64"], "flag", ->(a) { JedNative::HostValue.int("flag", int_arg(a)) })
        add.call("ord_from_bool", ["bool"], "ord64", ->(a) { JedNative::HostValue.bool("ord64", bool_arg(a)) })
        add.call("bool_to_decimal", ["bool"], "decimal", ->(a) { JedNative::Decimal.parse(bool_arg(a) ? 1 : 0) })
        add.call("i16_to_bool", ["i16"], "bool", ->(a) { int_arg(a) != 0 })
        add.call("json_size", ["json"], "i64", ->(a) { a.to_s.bytesize })
        add.call("jsonb_count", ["jsonb"], "i64", lambda do |a|
          value = a.respond_to?(:value) ? a.value : a
          value.is_a?(Hash) || value.is_a?(Array) ? value.length : 0
        end)
        add.call("path_size", ["jsonpath"], "i64", ->(a) { a.to_s.bytesize })
        fs
      end

      LaneFailure = JedNative::HostLaneError

      def lane_fail(index, code, message) = LaneFailure.new(index, JedNative::Error.new(code, message))

      # The lane-kernel functions: each kernel receives one Ruby Array per argument (Integers, Floats,
      # true/false, or binary Strings for the bytes classes) and fills out[i] for every row.
      def lane_functions
        [
          Fn.new("lane_scale", %w[i64 i32], "i64", lambda do |args, out|
            a, b = args
            a.each_index do |i|
              product = a[i] * b[i]
              raise lane_fail(i, "22003", "lane_scale out of range") unless product.between?(I64_MIN, I64_MAX)
              out[i] = product
            end
          end),
          Fn.new("lane_ord", ["ord16"], "i16", lambda do |args, out|
            args[0].each_with_index do |v, i|
              raise lane_fail(i, "22003", "lane_ord out of range") if v == -32_768
              out[i] = -v
            end
          end),
          Fn.new("lane_flip", ["hex8"], "hex8", lambda do |args, out|
            args[0].each_with_index { |body, i| out[i] = body.reverse }
          end),
          Fn.new("lane_tag", %w[label bool], "label", lambda do |args, out|
            bodies, flags = args
            bodies.each_with_index do |body, i|
              out[i] = flags[i] ? body.b.tr("a-z", "A-Z") : body.b.tr("A-Z", "a-z")
            end
          end),
          Fn.new("lane_flag_not", ["flag"], "flag", lambda do |args, out|
            args[0].each_with_index { |v, i| out[i] = !v }
          end),
          Fn.new("lane_ratio", %w[f32 f64], "f64", lambda do |args, out|
            a, b = args
            a.each_index do |i|
              raise lane_fail(i, "22012", "division by zero") if b[i].zero?
              out[i] = a[i].to_f / b[i]
            end
          end)
        ]
      end

      def aggregates
        ord_step = ->(state, args) { JedNative::HostValue.int("ord64", ord_sum(host_int(state), host_int(args[0]))) }
        specs = [
          { name: "ord_sum", args: ["ord64"], state: "ord64", result: "ord64", step: ord_step },
          { name: "sum", args: ["ord32"], state: "ord64", result: "ord64", step: ord_step,
            initial: JedNative::HostValue.int("ord64", 0) },
          { name: "lane_sumsq", args: ["i64"], state: "i64", result: "i64", initial: 0,
            lane_step: lambda do |state, args|
              acc = int_arg(state)
              args[0].each_with_index do |v, i|
                square = v * v
                raise lane_fail(i, "22003", "lane_sumsq out of range") if square > I64_MAX
                acc += square
                raise lane_fail(i, "22003", "lane_sumsq out of range") if acc > I64_MAX
              end
              acc
            end },
          { name: "hex_xor", args: ["hex8"], state: "hex8", result: "hex8",
            lane_step: lambda do |state, args|
              acc = host_body(state).bytes
              args[0].each { |body| body.each_byte.with_index { |byte, k| acc[k] ^= byte } }
              JedNative::HostValue.new("hex8", acc.pack("C*"))
            end },
          { name: "label_join", args: ["label"], state: "label", result: "text", order_dependent: true,
            initial: JedNative::HostValue.new("label", "".b),
            step: lambda do |state, args|
              acc = host_body(state)
              add = host_body(args[0])
              JedNative::HostValue.new("label", acc.empty? ? add : acc + ",".b + add)
            end,
            final: ->(state) { "[#{text_output(host_body(state))}]" } },
          { name: "sum_until_neg", args: ["i64"], state: "i64", result: "i64", initial: 0,
            step: lambda do |state, args|
              v = int_arg(args[0])
              next nil if v.negative?
              s = int_arg(state) + v
              raise JedNative::Error.new("22003", "sum_until_neg out of range") if s > I64_MAX
              s
            end }
        ]
        specs.map { |spec| JedNative::HostAggregate.new(**spec, component_id: component_of(spec[:name], spec[:args])) }
      end

      def register(env)
        [%w[ord16 int16], %w[ord32 int32], %w[ord64 int64]].each do |name, cls|
          env = env.register_type(JedNative::HostType.new(name, COMPONENT_ID, layout: cls,
                                                          input: ->(t) { ord_input(t) }, output: ->(v) { ord_output(v) }))
        end
        [["hex3", 3], ["hex8", 8], ["hex16", 16]].each do |name, n|
          env = env.register_type(JedNative::HostType.new(name, COMPONENT_ID, layout: "bytes(#{n})",
                                                          input: hex_input(n), output: ->(b) { hex_output(b) }))
        end
        text_in = ->(t) { text_input(t) }
        text_out = ->(b) { text_output(b) }
        env = env.register_type(JedNative::HostType.new("icase", COMPONENT_ID, input: text_in, output: text_out,
                                                        key: ->(b) { icase_key(b) }))
        env = env.register_type(JedNative::HostType.new("opaque", COMPONENT_ID, input: text_in, output: text_out,
                                                        comparable: false))
        env = env.register_type(JedNative::HostType.new("label", COMPONENT_ID, input: text_in, output: text_out,
                                                        category: "S"))
        env = env.register_type(JedNative::HostType.new(
                                  "bounded", COMPONENT_ID, input: text_in, output: text_out,
                                  typmod: { in: ->(m) { one_modifier(m, 1, 1000, "length for type bounded must be between 1 and 1000") },
                                            out: ->(t) { paren_typmod_out(t) }, apply: ->(b, n, e) { bounded_apply(b, n, e) } }
                                ))
        env = env.register_type(JedNative::HostType.new(
                                  "step64", COMPONENT_ID, layout: "int64",
                                  input: ->(t) { ord_input(t) }, output: ->(v) { ord_output(v) },
                                  typmod: { in: ->(m) { one_modifier(m, 1, 1_000_000, "step for type step64 must be between 1 and 1000000") },
                                            out: ->(t) { paren_typmod_out(t) }, apply: ->(v, n, e) { step64_apply(v, n, e) } }
                                ))
        env = env.register_type(JedNative::HostType.new("flag", COMPONENT_ID, layout: "bool",
                                                        input: ->(t) { flag_input(t) }, output: ->(v) { flag_output(v) }))
        env = env.register_type(JedNative::HostType.new(
                                  "tag", COMPONENT_ID, input: ->(t) { tag_input(t) }, output: text_out,
                                  typmod: { in: ->(m) { one_modifier(m, 1, 255, "length for type tag must be between 1 and 255") },
                                            out: ->(t) { paren_typmod_out(t) }, apply: ->(b, n, e) { tag_apply(b, n, e) },
                                            class_of: ->(n) { "bytes(#{n})" } }
                                ))
        env = env.register_type(JedNative::HostType.new(
                                  "scaled", COMPONENT_ID, layout: "int64",
                                  input: ->(t) { ord_input(t) }, output: ->(v) { ord_output(v) },
                                  typmod: { in: ->(m) { one_modifier(m, 1, 18, "precision for type scaled must be between 1 and 18") },
                                            out: ->(t) { paren_typmod_out(t) }, apply: ->(v, p, e) { scaled_apply(v, p, e) },
                                            class_of: ->(p) { scaled_class(p) } }
                                ))
        functions.each do |f|
          env = env.register_function(name: f.name, args: f.args, returns: f.result, kernel: f.kernel,
                                      volatility: :immutable, cross_core: true, component_id: component_of(f.name, f.args))
        end
        env = env.register_cast("i64", "ord64", "ord64", :assignment)
        env = env.register_cast("ord64", "i64", "ord_value", :explicit)
        env = env.register_cast("label", "text", "label_text", :implicit)
        env = env.register_operator("+", "ord_add", "ord64", "i64")
        env = env.register_cast("i64", "step64", "step64", :assignment)
        env = env.register_cast("step64", "i64", "step_value", :explicit)
        env = env.register_cast("bool", "flag", "flag", :assignment)
        env = env.register_cast("flag", "bool", "flag_value", :explicit)
        env = env.register_cast("bool", "decimal", "bool_to_decimal", :explicit)
        env = env.register_cast("i16", "bool", "i16_to_bool", :assignment)
        lane_functions.each do |f|
          env = env.register_function(name: f.name, args: f.args, returns: f.result, lane_kernel: f.kernel,
                                      volatility: :immutable, cross_core: true, component_id: component_of(f.name, f.args))
        end
        aggregates.each { |aggregate| env = env.register_aggregate(aggregate) }
        env
      end
    end
  end
end
