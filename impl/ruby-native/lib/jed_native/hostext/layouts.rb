# frozen_string_literal: true

# jed's test extension of layout classes (spec/design/host-types.md §11.1): a host type of every
# class, the two varbytes kinds (custom key, not comparable), a string-category type with an implicit
# cast to text, typmods with and without a class rule, functions, casts, an operator, lane kernels
# and aggregates. A port of impl/ts/src/hostext/layouts.ts (itself a port of impl/go/hostext/layouts).
#
#   env = JedNative::HostExt::Layouts.register(env)

require_relative 'layout_codecs'
require_relative 'layout_functions'
require_relative 'layout_signatures'
require_relative 'layout_windows'
require_relative 'layout_sets'
require_relative 'layout_gist'
require_relative 'layout_gin'
require_relative 'layout_aggregates'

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
        add.call("ord_near", %w[ord64 ord64], "boolean", ->(a, b) { (host_int(a) - host_int(b)).abs <= 1 })
        add.call("ord_distance", %w[ord64 ord64], "i64", lambda do |a, b|
          distance = (host_int(a) - host_int(b)).abs
          raise JedNative::Error.new("22003", "ord_distance out of range") if distance > I64_MAX
          distance
        end)
        add.call("ord_plus", %w[ord64 ord64], "ord64", ->(a, b) { HostValue.int("ord64", ord_sum(host_int(a), host_int(b))) })
        add.call("ord_minus", %w[ord64 ord64], "ord64", ->(a, b) { HostValue.int("ord64", ord_sum(host_int(a), -host_int(b))) })
        add.call("ord_quot", %w[ord64 ord64], "ord64", ->(a, b) { HostValue.int("ord64", Types.binary("/", host_int(a), host_int(b), type: "i64")) })
        add.call("ord16_plus", %w[ord16 ord16], "ord16", ->(a, b) { HostValue.int("ord16", ord_sum(host_int(a), host_int(b))) })
        add.call("ord_neg", ["ord64"], "ord64", ->(a) { JedNative::HostValue.int("ord64", ord_sum(0, -host_int(a))) })
        add.call("flag_is", ["flag"], "bool", ->(a) { host_bool(a) })
        add.call("flag_isnt", ["flag"], "bool", ->(a) { !host_bool(a) })
        add.call("hex_not", ["hex8"], "hex8", ->(a) { JedNative::HostValue.new("hex8", host_body(a).bytes.map { |b| b ^ 255 }.pack("C*")) })
        add.call("band64", ["i64"], "band64", ->(a) { JedNative::HostValue.int("band64", int_arg(a)) })
        add.call("band_has", %w[band64 i64], "bool", ->(v, q) { host_int(v).div(10) == int_arg(q) })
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
        add.call("json_size", ["json"], "i64", ->(a) { a.to_s.bytesize })
        add.call("jsonb_count", ["jsonb"], "i64", lambda do |a|
          value = a.respond_to?(:value) ? a.value : a
          value.is_a?(Hash) || value.is_a?(Array) ? value.length : 0
        end)
        add.call("path_size", ["jsonpath"], "i64", ->(a) { a.to_s.bytesize })
        scalar_overloads(add)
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

      # These kernels are bound by the SQL signature. A declaration can
      # refer to a database type whose shape is not known at registration.
      def bind_kernel(definition, resolved, signature)
        name = definition[:kernel]
        args = resolved[:args]
        slot = signature.first
        cost = 1
        volatility = 'immutable'
        result = 'text'
        strict = true
        kernel = case name.delete_prefix("#{COMPONENT_ID}.")
                 when "describe"
                   strict = false
                   if args.size == 1
                     type = slot[:table] ? 'record' : args.first
                     description = if slot[:enum]
                                     "#{type}{#{slot[:enum].join(',')}}"
                                   elsif slot[:component]
                                     "#{type}@#{slot[:component]}"
                                   elsif slot[:fields].is_a?(Array)
                                     "#{type}(#{slot[:fields].map { |f| "#{f[:name]} #{f[:type]}" }.join(', ')})"
                                   elsif type.end_with?('[]')
                                     "#{type}<#{type.delete_suffix('[]')}>"
                                   else
                                     type
                                   end
                     ->(_) { description }
                   end
                 when "later"
                   result = args.first
                   ->(a, b) { Types.compare(a, b).positive? ? a : b } if args.size == 2 && args.uniq.size == 1 && slot[:enum] == %w[sad ok happy]
                 when "prefix_all"
                   ->(p, xs) { p + xs.to_s } if args == %w[text text[]]
                 when "nn_sum"
                   result, strict = 'i64', false
                   ->(a, b) { Types.check_integer(a.to_i + b.to_i) } if args == %w[i64 i64]
                 when "sum_mark3"
                   result, strict = 'i64', false
                   ->(a, b, c) { Types.check_integer(a + b + (c || 1000)) if a && b } if args == %w[i64 i64 i64]
                 when "array_append"
                   result, strict = args.first, false
                   if args.size == 2 && (args == %w[anycompatiblearray anycompatible] || args.first == "#{args.last}[]")
                     ->(a, b) { ArrayValue.new(a.to_a + [b], element_type: args.last) }
                   end
                 when "array_first"
                   result = args.first == 'anycompatiblearray' ? 'anycompatible' : args.first.delete_suffix('[]')
                   ->(a) { a.first } if args.size == 1
                 when "versioned"
                   result = 'i64'
                   ->(v) { v } if args == ['i64']
                 when "label_of"
                   ->(v) { "label:#{v}" } if slot && slot[:enum] == %w[sad ok happy] && args.size == 1
                 when "pair_text"
                   fields = slot && slot[:fields]
                   if fields.is_a?(Array) && fields.map { |f| f.values_at(:name, :type) } == [%w[x i32], %w[y text]] && args.size == 1
                     ->(v) { v.to_s }
                   end
                 when "twice"
                   result = 'i64'
                   ->(v) { v * 2 } if args == ['i32'] && slot[:domain]
                 when "int_sum"
                   result = 'i64'
                   ->(a, b) { ord_sum(a, b) } if args.size == 2 && args.all? { |type| Types::INTEGER_BITS.key?(type) }
                 when "echo"
                   volatility = 'stable'
                   cost = 3
                   ->(v) { v } if args == ['text']
                 end
        unless kernel && resolved[:result] == result && definition[:returns].zero? && (!definition[:params].last&.dig(:variadic) || args.last.end_with?('[]'))
          raise Error.new('22023', "signature does not match kernel #{name}")
        end
        facts = { 'cost' => cost, 'volatility' => volatility, 'strict' => strict, 'traps' => false }
        definition.fetch(:options, {}).each do |key, value|
          raise Error.new('22023', "option #{key} does not match kernel") unless value == facts[key]
        end
        raise Error.new('XX002', 'kernel version changed') unless definition[:version].zero?
        args = args.each_with_index.map { |t, i| signature[i][:table] ? 'record' : t }
        InternalFunction.new(definition[:name], definition: definition, args: args, returns: result, component_id: name,
                             volatility: volatility.to_sym, cost: cost, strict: strict, cross_core: true, &kernel)
      end

      def register(env)
        kernels = %w[label_of pair_text twice int_sum echo later describe prefix_all versioned nn_sum array_append array_first sum_mark3].to_h { |name| ["#{COMPONENT_ID}.#{name}", method(:bind_kernel)] }
        env = env.with(host: env.host.with(kernels: env.host.kernels.merge(kernels)))
        env = register_sets(register_windows(register_widths(register_codecs(env))))
        [%w[ord16 int16], %w[ord32 int32], %w[ord64 int64], %w[band64 int64]].each do |name, cls|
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
                                      traps: !%w[ord_value flag_value].include?(f.name), preserves_equality: f.name == 'ord_value',
                                      volatility: :immutable, cross_core: true, component_id: component_of(f.name, f.args))
        end
        env = env.register_function(name: "ord_heavy", args: ["ord64"], returns: "i64", kernel: ->(a) { host_int(a) },
                                    cost: 25, volatility: :immutable, cross_core: true, component_id: component_of("ord_heavy", ["ord64"]))
        env = env.register_operator("##", "ord_near", "ord64", "ord64", commutator: "##", restrict: :match)
        env = env.register_cast("i64", "ord64", "ord64", :assignment)
        env = env.register_cast("ord64", "i64", "ord_value", :explicit)
        env = env.register_cast("label", "text", "label_text", :implicit)
        env = env.register_operator("+", "ord_add", "ord64", "i64")
        %w[<-> ^].each { |symbol| env = env.register_operator(symbol, "ord_distance", "ord64", "ord64") }
        env = env.register_operator("+", "ord_plus", "ord64", "ord64")
        env = env.register_operator("-", "ord_minus", "ord64", "ord64")
        env = env.register_operator("/", "ord_quot", "ord64", "ord64")
        env = env.register_operator("+", "ord16_plus", "ord16", "ord16")
        env = env.register_prefix_operator("-", "ord_neg", "ord64")
        env = env.register_prefix_operator("~", "hex_not", "hex8")
        env = env.register_prefix_operator("~", "flag_isnt", "flag")
        env = env.register_prefix_operator("!!", "flag_is", "flag")
        env = env.register_cast("i64", "band64", "band64", :assignment)
        %w[~= ~ ~~].each { |symbol| env = env.register_operator(symbol, "band_has", "band64", "i64") }
        env = env.register_cast("i64", "step64", "step64", :assignment)
        env = env.register_cast("step64", "i64", "step_value", :explicit)
        env = env.register_cast("bool", "flag", "flag", :assignment)
        env = env.register_cast("flag", "bool", "flag_value", :explicit)
        lane_functions.each do |f|
          env = env.register_function(name: f.name, args: f.args, returns: f.result, lane_kernel: f.kernel,
                                      volatility: :immutable, cross_core: true, component_id: component_of(f.name, f.args))
        end
        aggregates.each { |aggregate| env = env.register_aggregate(aggregate) }
        env = register_signatures(register_kernel_aggregates(register_context_functions(env)))
        env = register_wordset(register_band_gist(register_transition_aggregates(env)))
        env.register_function(name: 'ord_sum', args: %w[ord64 ord64], returns: 'ord64',
                              component_id: component_of('ord_sum', %w[ord64 ord64]), cross_core: true, volatility: :immutable) do |a, b|
          HostValue.int('ord64', a.int + b.int)
        end
      end
    end
  end
end
