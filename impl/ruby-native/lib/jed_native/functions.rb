# frozen_string_literal: true

require_relative 'types'
require_relative 'json_value'
require_relative 'json_parser'
require_relative 'pg_keywords'
require_relative 'decimal_math'
require_relative 'function_catalog'
autoload :OpenSSL, 'openssl'

module JedNative
  module Functions
    # The types of one call node's arguments. They remember the signature that they selected, so a
    # node resolves its call once and not for every row.
    class ArgumentTypes < Array
      def signature(name)
        return @signature if @name == name
        @signature, @name = yield, name
        @signature
      end
    end

    AGGREGATES = %w[count sum avg min max bool_and bool_or every bit_and bit_or bit_xor array_agg string_agg json_agg jsonb_agg json_agg_strict jsonb_agg_strict variance var_samp var_pop stddev stddev_samp stddev_pop corr covar_pop covar_samp regr_avgx regr_avgy regr_count regr_intercept regr_r2 regr_slope regr_sxx regr_sxy regr_syy].to_h { |name| [name, true] }.freeze
    WINDOWS = %w[row_number rank dense_rank percent_rank cume_dist ntile lag lead first_value last_value nth_value].freeze
    NULL_TOLERANT = %w[coalesce nullif greatest least concat concat_ws num_nulls num_nonnulls array_append array_prepend array_cat array_remove array_replace array_position array_positions array_to_string string_to_array json_build_array jsonb_build_array json_build_object jsonb_build_object json_scalar to_json to_jsonb array_to_json row_to_json i32range i64range int4range int8range numrange tsrange tstzrange daterange format quote_nullable].to_h { |name| [name, true] }.freeze
    INTEGER_RESULTS = %w[length char_length character_length octet_length bit_length ascii strpos position cardinality array_ndims array_length array_lower array_upper array_position num_nulls num_nonnulls scale min_scale get_bit get_byte uuid_extract_version count regr_count row_number rank dense_rank ntile].freeze
    TEXT_RESULTS = %w[lower upper initcap substr substring left right replace translate reverse repeat lpad rpad trim btrim ltrim rtrim split_part concat concat_ws array_to_string format to_char quote_ident quote_literal quote_nullable encode to_hex md5 json_typeof jsonb_typeof jsonb_pretty chr overlay].freeze
    FLOAT_RESULTS = %w[pi degrees radians acos asin atan atan2 acosh asinh atanh cos sin tan cot cosh sinh tanh cbrt corr covar_pop covar_samp regr_avgx regr_avgy regr_intercept regr_r2 regr_slope regr_sxx regr_sxy regr_syy date_part percent_rank cume_dist].freeze
    BOOLEAN_RESULTS = %w[starts_with like ilike like_escape isempty lower_inc upper_inc lower_inf upper_inf bool_and bool_or every jsonb_path_exists jsonb_path_match].freeze
    ESCAPE_BYTES = Array.new(256) do |byte|
      (byte == 92 ? '\\\\' : byte.zero? || byte > 127 ? Kernel.format('\\%03o', byte) : byte.chr).freeze
    end.freeze
    module_function

    # A built-in name keeps its kind (builtin-registration.md D10).
    def check_builtin_kind(name, kind)
      builtin = FunctionCatalog::ROUTINE_KINDS[name]
      builtin ||= 'scalar' if FunctionCatalog::SIGNATURES.key?(name) || FunctionCatalog::HAND_RESOLVED.include?(name) || Types::RANGES.key?(Types.normalize(name))
      raise Error.new('42723', "function \"#{name}\" is a built-in #{builtin} function") if builtin && builtin != kind
    end

    def aggregate?(name) = AGGREGATES.include?(name.to_s.downcase)
    def return_type(name, arg_types)
      name = name.to_s.downcase
      arg_types = arg_types.map { |t| Types.normalize(t) }
      if %w[div gcd lcm].include?(name)
        unless arg_types.length == 2 && arg_types.all? { |type| %w[decimal null unknown].include?(type) || ArgCoercion.cheapest([:typed, type]) { |target| target == 'decimal' } }
          raise Error.new('42883', "function #{name} has incompatible arguments")
        end
        return 'decimal' if name == 'div' || arg_types.include?('decimal')
        integers = arg_types.select { |type| Types::INTEGER_BITS.key?(type) }
        return integers.max_by { |type| Types::INTEGER_BITS.fetch(type) } || 'i64'
      end
      # Two arguments reach neither here: mod is the % operator and width_bucket the array form.
      raise Error.new('42883', "function does not exist: #{name}") if name == 'mod' || name == 'width_bucket' && arg_types.length != 4
      return 'i32' if name == 'width_bucket'
      if name == 'extract'
        unless %w[date time timestamp timestamptz interval unknown null].include?(arg_types[1])
          raise Error.new('42883', "function extract(text, #{arg_types[1]}) does not exist")
        end
        return 'decimal'
      end
      return 'text[]' if name == 'regexp_matches'
      return 'text' if name == 'regexp_split_to_table'
      return JsonPathFunctions.result_type(name) if defined?(JsonPathFunctions) && JsonPathFunctions.function?(name)
      signature = resolve_signature(name, arg_types)
      if signature&.first&.include?('anycompatiblearray')
        elements = signature[0].zip(arg_types).filter_map do |slot, type|
          next unless slot.start_with?('anycompatible') && type != 'unknown'
          raise Error.new('42883', "function #{name} takes no array as an element") if slot == 'anycompatible' && type.end_with?('[]')
          type.delete_suffix('[]')
        end
        begin
          element = elements.reduce('unknown') { |a, b| Types.promote(a, b) }
        rescue Error
          raise Error.new('42883', "function #{name} has incompatible array elements")
        end
        return "#{element}[]" if signature[1] == 'anycompatiblearray'
      end
      if signature && !%w[promoted anycompatiblearray anyelement anyrange].include?(signature[1])
        return signature[1]
      end
      first = arg_types.first || 'unknown'
      return first == 'bytea' ? 'bytea' : 'text' if %w[substr substring overlay string_agg].include?(name)
      return Types::RANGES.fetch(first, 'text') if %w[lower upper].include?(name) && Types::RANGES.key?(first)
      return 'i64' if INTEGER_RESULTS.include?(name)
      return 'text' if TEXT_RESULTS.include?(name)
      return 'f64' if FLOAT_RESULTS.include?(name)
      return 'boolean' if BOOLEAN_RESULTS.include?(name)
      return 'bytea' if %w[decode sha224 sha256 sha384 sha512 set_bit set_byte].include?(name)
      return 'uuid' if %w[uuidv4 uuidv7 gen_random_uuid].include?(name)
      return 'timestamptz' if %w[now current_timestamp transaction_timestamp statement_timestamp clock_timestamp make_timestamptz uuid_extract_timestamp].include?(name)
      return 'timestamp' if name == 'make_timestamp'
      return 'date' if %w[current_date make_date to_date].include?(name)
      return 'interval' if %w[age make_interval justify_days justify_hours justify_interval].include?(name)
      return 'text[]' if name == 'string_to_array'
      return 'i32[]' if name == 'array_positions'
      return arg_types.last if name == 'array_prepend'
      return first.end_with?('[]') ? first : first + '[]' if name == 'array_agg'
      return first.sub(/\[\]\z/, '') if name == 'unnest'
      return 'decimal' if %w[factorial].include?(name)
      return first.start_with?('f') ? first : 'decimal' if name == 'avg'
      return first.start_with?('f') ? 'f64' : 'decimal' if %w[variance var_pop var_samp stddev stddev_pop stddev_samp].include?(name)
      return first == 'i64' ? 'decimal' : first.start_with?('i') ? 'i64' : first if name == 'sum'
      return 'jsonb' if name.start_with?('jsonb_') && !name.end_with?('_text')
      return 'json' if name.start_with?('json_') || %w[to_json array_to_json row_to_json].include?(name)
      return 'jsonb' if name == 'to_jsonb'
      return Types.normalize(name) if Types::RANGES.key?(Types.normalize(name))
      return arg_types.reduce('unknown') { |a, b| Types.promote(a, b) } if %w[coalesce greatest least].include?(name)
      first
    end
    def series_type(types)
      return 'decimal' if types.include?('decimal')
      types.select { |type| Types::INTEGER_BITS.key?(type) }.max_by { |type| Types::INTEGER_BITS[type] } || 'i64'
    end
    def family(type)
      type = Types.base(type)
      return 'integer' if Types::INTEGER_BITS.key?(type)
      return 'float' if %w[f32 f64].include?(type)
      type
    end
    def resolve_signature(name, types)
      signatures = FunctionCatalog::SIGNATURES[name]
      return nil unless signatures
      match = signatures.find do |families, _result, promote, variadic, defaults|
        next false unless variadic ? types.length >= families.length - 1 : types.length.between?(families.length - defaults, families.length)
        types.each_with_index.all? do |type, i|
          expected = families[[i, families.length - 1].min]
          actual = family(type)
          next true if actual == 'unknown' || expected == 'any' || expected == 'anycompatible'
          case expected
          when 'anyarray', 'anycompatiblearray' then type.end_with?('[]')
          when 'anyrange' then Types::RANGES.key?(type)
          else actual == expected || (promote && expected == 'decimal' && actual == 'integer' && types.any? { |t| family(t) == 'decimal' })
          end
        end
      end
      raise Error.new('42883', "function #{name}(#{types.join(', ')}) does not exist") unless match
      match
    end
    # Why a call reached no function.
    def unavailable(name)
      if name.start_with?('regexp_') || name == 'regex_match' || name == 'regex_imatch'
        Error.new('0A000', 'bounded regular expressions are not implemented in the Ruby experiment')
      elsif name.start_with?('json_path_', 'jsonb_path_') || %w[json_exists json_value json_query].include?(name)
        Error.new('0A000', 'SQL/JSON path is not implemented in the Ruby experiment')
      else Error.new('42883', "function #{name} does not exist in the experimental Ruby core")
      end
    end
    # The functions that need more than the builtin's own rule: the session's zone, clock or
    # collation, the work a comparison pays, or the size of a result before it is built.
    CALLS = {
      'make_time' => :call_make_time, 'localtime' => :call_local_clock, 'localtimestamp' => :call_local_clock,
      'array_position' => :call_array_search, 'array_positions' => :call_array_search, 'array_remove' => :call_array_search,
      'lower' => :call_fold_case, 'upper' => :call_fold_case, 'make_timestamp' => :call_make_timestamp, 'age' => :call_age,
      'timezone' => :call_timezone, 'make_timestamptz' => :call_make_timestamptz, 'current_date' => :call_current_date,
      'date_trunc' => :call_date_trunc, 'extract' => :call_date_part, 'date_part' => :call_date_part,
      'greatest' => :call_comparison_fold, 'least' => :call_comparison_fold, 'nullif' => :call_comparison_fold,
      **%w[repeat lpad rpad replace array_replace array_to_string concat concat_ws format overlay jsonb_pretty].to_h { |name| [name, :call_kernel] }
    }.freeze

    def call(name, args, context: nil, arg_types: nil)
      args = bpchar_arguments(name, args) if args.any?(Bpchar)
      handler = CALLS[name]
      handler ? __send__(handler, name, args, context, arg_types) : call_builtin(name, args, context, arg_types)
    end

    def call_builtin(name, args, context, arg_types)
      types = arg_types || args.map { |v| Types.infer(v) }
      if %w[div gcd lcm].include?(name)
        return_type(name, types)
      else
        resolve_signature(name, types)
      end
      return nil if !NULL_TOLERANT.include?(name) && args.any?(&:nil?)
      method = BuiltinFunctions::BUILTINS[name]
      raise unavailable(name) unless method
      __send__(method, name, args, context, arg_types)
    rescue Math::DomainError, FloatDomainError
      raise Error.new('22003', 'argument outside function domain')
    end

    def reserve(context, bytes)
      raise Error.new('54000', 'requested result is too large') if bytes > 1_073_741_823
      raise Error.new('54P04', 'scalar allocation limit exceeded') if bytes > 64 * 1024 * 1024 && !context
      if context
        context.charge_checked(bytes) if context.respond_to?(:charge_checked)
        context.consume_scalar_bytes(bytes) if context.respond_to?(:consume_scalar_bytes)
      end
    end
    def array(values, source)
      ArrayValue.new(values, element_type: source.respond_to?(:element_type) ? source.element_type : nil, lower_bound: source.respond_to?(:lower_bound) ? source.lower_bound : 1, dimensions: source.is_a?(ArrayValue) && values.length == source.length ? source.dimensions : nil, lower_bounds: source.is_a?(ArrayValue) && values.length == source.length ? source.lower_bounds : nil)
    end
    def array_concat(a, b)
      return b if a.nil?
      return a if b.nil?
      return b if a.empty?
      return a if b.empty?
      ad, bd = a.dimensions, b.dimensions
      if ad.length == bd.length
        raise Error.new('2202E', 'cannot concatenate incompatible arrays') unless ad[1..] == bd[1..] && a.lower_bounds[1..] == b.lower_bounds[1..]
        dims = [ad[0] + bd[0]] + ad[1..]
        bounds = a.lower_bounds
      elsif ad.length == bd.length + 1
        raise Error.new('2202E', 'cannot concatenate incompatible arrays') unless ad[1..] == bd && a.lower_bounds[1..] == b.lower_bounds
        dims = [ad[0] + 1] + ad[1..]
        bounds = a.lower_bounds
      elsif bd.length == ad.length + 1
        raise Error.new('2202E', 'cannot concatenate incompatible arrays') unless bd[1..] == ad && b.lower_bounds[1..] == a.lower_bounds
        dims = [bd[0] + 1] + bd[1..]
        bounds = b.lower_bounds
      else raise Error.new('2202E', 'cannot concatenate incompatible arrays')
      end
      ArrayValue.check_shape(dims, bounds, a.length + b.length)
      ArrayValue.new(a + b, element_type: a.element_type, dimensions: dims, lower_bounds: bounds)
    end

    # The new element's subscript is an i32, although a prepend then keeps the
    # lower bound, with no check of the bounds after it (array-functions.md §3.2).
    def array_extend(source, values, front: false)
      return array(values, source) if source.nil? || source.empty?
      lower, length = source.lower_bound, source.length
      if front ? lower - 1 < -2**31 : lower + length > 2**31 - 1
        raise Error.new('22003', 'value out of range for type i32', data_type_name: 'i32')
      end
      if front && lower + length > 2**31 - 1
        raise Error.new('54000', "array size exceeds the maximum allowed (#{ArrayValue::MAX_ELEMENTS})")
      end
      ArrayValue.check_shape([length + 1], [lower], length + 1, front ? ArrayValue::EXISTING_UPPER : ArrayValue::NEW_UPPER)
      array(values, source)
    end
    def lower_bound(value) = value.respond_to?(:lower_bound) ? value.lower_bound : 1
    def like_escape(pattern, escape)
      raise Error.new('22025', 'invalid escape string') unless escape.empty? || escape.length == 1
      return pattern if escape == '\\'
      result, escaped = +'', false
      pattern.each_char do |char|
        if escaped
          result << char
          escaped = false
        elsif !escape.empty? && char == escape
          result << '\\'
          escaped = true
        elsif char == '\\'
          result << '\\\\'
        else
          result << char
        end
      end
      result
    end
    def like(text, pattern, escape: '\\', insensitive: false, context: nil)
      raise Error.new('22025', 'invalid escape string') unless escape.empty? || escape.length == 1
      text = text.tr('A-Z', 'a-z') if insensitive
      pattern = pattern.tr('A-Z', 'a-z') if insensitive
      tokens, escaped = [], false
      pattern.each_char do |char|
        if escaped then tokens << [:literal, char]; escaped = false
        elsif !escape.empty? && char == escape then escaped = true
        elsif char == '%' then tokens << [:many, nil] unless tokens.last&.first == :many
        elsif char == '_' then tokens << [:one, nil]
        else tokens << [:literal, char]
        end
      end
      tokens << [:escape, nil] if escaped
      chars = text.chars
      input = token = 0
      wildcard = retry_input = nil
      while input < chars.length
        kind, literal = tokens[token]
        raise Error.new('22025', 'LIKE pattern must not end with escape character') if kind == :escape
        if kind == :one || kind == :literal && literal == chars[input]
          input += 1
          token += 1
        elsif kind == :many
          wildcard, retry_input = token, input
          token += 1
        elsif wildcard
          retry_input += 1
          input = retry_input
          token = wildcard + 1
        else
          return false
        end
      end
      token += 1 while tokens[token]&.first == :many
      token == tokens.length
    end
    def regex(_pattern, _flags = '') = raise(Error.new('0A000', 'bounded regular expressions are not implemented in the Ruby experiment'))
    def math(name, args, context: nil)
      a, b = args
      return DecimalMath.call(name, args, context: context) if a.is_a?(Decimal) || b.is_a?(Decimal)
      raise Error.new('42883', "function #{name} does not accept integer arguments") if args.all? { |v| v.is_a?(Integer) }
      x, y = a.to_f, b&.to_f
      if %w[pow power].include?(name)
        return 1.0 if y.zero? || x == 1.0
        return Float::NAN if x.nan? || y.nan?
        raise Error.new('2201F', 'zero raised to a negative power is undefined') if x.zero? && y.negative?
        raise Error.new('2201F', 'negative number raised to a non-integer power') if x.negative? && y.finite? && y != y.truncate
      elsif name == 'sqrt'
        raise Error.new('2201F', 'cannot take square root of a negative number') if x < 0
      elsif %w[ln log log10].include?(name)
        raise Error.new('2201E', 'cannot take logarithm of zero or a negative number') if x <= 0 || y && y <= 0
      end
      result = case name
      when 'sqrt' then x.zero? ? x : Math.sqrt(x)
      when 'exp' then Math.exp(x)
      when 'ln' then Math.log(x)
      when 'log10' then Math.log10(x)
      when 'log' then y ? Math.log(y, x) : Math.log10(x)
      else
        if y.infinite?
          x.abs == 1 ? 1.0 : ((x.abs > 1) == y.positive? ? Float::INFINITY : 0.0)
        else x**y
        end
      end
      finite = args.all? { |v| v.to_f.finite? }
      underflow = result.zero? && (name == 'exp' || %w[pow power].include?(name) && !x.zero?)
      Types.out_of_range('f64') if finite && !result.is_a?(Complex) && result.infinite?
      raise Error.new('22003', 'float underflow') if result.is_a?(Complex) || finite && underflow
      result
          end

    # A float rounded to a whole number keeps its sign when the result is zero; NaN and the infinities
    # are unchanged.
    def whole_float(value)
      return value if !value.finite? || value.zero?
      result = (yield value).to_f
      result.zero? && value.negative? ? -0.0 : result
    end

    # Scales by a power of ten and rounds half away from zero (float.md §8).
    def round_float(value, places)
      return value if !value.finite? || places >= 324
      result = if places < -323 then 0.0
               # 10^309 and above exceed a float, so those places round the exact decimal.
               elsif places > 308 then Decimal.from_float(value).round(places).to_f
               else
                 unit = 10.0**places
                 scaled = value * unit
                 scaled.finite? ? scaled.round(half: :up) / unit : value
               end
      negative = value.negative? || (1.0 / value).negative?
      result.zero? && negative ? -0.0 : result
    end

    def quote_literal(text)
      text.include?('\\') ? "E'" + text.gsub('\\') { '\\\\' }.gsub("'", "''") + "'" : "'" + text.gsub("'", "''") + "'"
    end
    def sql_format(template, values)
      raise Error.new('22004', 'null format string') if template.nil?
      next_index = 0
      template.gsub(/%(?:(\d+)\$)?(-)?(\d+)?([sIL%])/) do
        match = Regexp.last_match
        next '%' if match[4] == '%'
        index = match[1] ? match[1].to_i - 1 : next_index
        raise Error.new('22023', 'too few arguments for format') unless index < values.length
        next_index = index + 1
        value = values[index]
        rendered = case match[4]
                   when 's' then value.nil? ? '' : Types.format(value)
                   when 'L' then value.nil? ? 'NULL' : quote_literal(Types.format(value))
                   when 'I'
                     raise Error.new('22004', 'null values cannot be formatted as SQL identifiers') if value.nil?
                     call('quote_ident', [Types.format(value)])
                   end
        width = match[3].to_i
        match[2] ? rendered.ljust(width) : rendered.rjust(width)
      end
    end
    def encode(bytes, format)
      case format.downcase
      when 'hex' then bytes.unpack1('H*')
      when 'base64'
        output = +''
        offset = 0
        while offset + 57 <= bytes.bytesize
          output << [bytes.byteslice(offset, 57)].pack('m0') << "\n"
          offset += 57
        end
        output << [bytes.byteslice(offset..)].pack('m0')
      when 'escape'
        output = +''
        bytes.each_byte { |byte| output << ESCAPE_BYTES[byte] }
        output
      else raise Error.new('22023', 'unrecognized encoding')
      end
    end
    def decode(text, format)
      case format.downcase
when 'hex'
  raise Error.new('22023', 'invalid hexadecimal input') unless /\A(?:[ \t\r\n]*[0-9a-fA-F]{2})*[ \t\r\n]*\z/.match?(text)
  Bytea.new([text.delete(" \t\r\n")].pack('H*'))
      when 'base64'
        alphabet = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/'
        output, buffer, position, ending = +''.b, 0, 0, 0
        text.each_char do |char|
          next if " \t\r\n".include?(char)
          if char == '='
            if ending.zero?
              raise Error.new('22023', 'unexpected base64 padding') unless position == 2 || position == 3
              ending = position - 1
            end
            bits = 0
          else
            bits = alphabet.index(char)
            raise Error.new('22023', 'invalid base64 symbol') unless bits
          end
          buffer = (buffer << 6) | bits
          position += 1
          if position == 4
            output << ((buffer >> 16) & 255)
            output << ((buffer >> 8) & 255) if ending.zero? || ending > 1
            output << (buffer & 255) if ending.zero? || ending > 2
            buffer = position = 0
          end
        end
        raise Error.new('22023', 'invalid base64 end sequence',
                        hint: 'Input data is missing padding, is truncated, or is otherwise corrupted.') unless position.zero?
        Bytea.new(output)
      when 'escape' then Types.escaped_bytes(text)
      else raise Error.new('22023', 'unrecognized encoding')
      end
    end
    # PostgreSQL's range_union_internal, range_minus_internal and range_intersect_internal; 'merge'
    # is the union that spans a gap.
    def range_set(op, a, b)
      if a.empty || b.empty
        return a if op == '-' || op == '*' && a.empty
        return b if op == '*' || a.empty
        return a
      end
      lowers, uppers = a.compare_lower(b), a.compare_upper(b)
      case op
      when '*'
        return a.with_bounds(nil, nil) unless a.overlaps?(b)
        a.with_bounds(lowers >= 0 ? a : b, uppers <= 0 ? a : b)
      when '-'
        return a unless a.overlaps?(b)
        return a.with_bounds(nil, nil) if lowers >= 0 && uppers <= 0
        raise Error.new('22000', 'result of range difference would not be contiguous') if lowers.negative? && uppers.positive?
        lowers.negative? ? a.before(b) : a.after(b)
      else
        raise Error.new('22000', 'result of range union would not be contiguous') if op == '+' && !a.overlaps?(b) && !a.adjacent?(b)
        a.with_bounds(lowers <= 0 ? a : b, uppers >= 0 ? a : b)
      end
    end
    def series(args, context)
      first, last, step = args
      step ||= 1
      raise Error.new('22023', 'step size cannot equal zero') if step.respond_to?(:zero?) && step.zero?
      ascending = step.is_a?(IntervalValue) ? step.span.positive? : step.positive?
      result, value = [], first
      while ascending ? Types.compare(value, last) <= 0 : Types.compare(value, last) >= 0
        context&.charge_checked(1)
        result << value
        raise Error.new('54000', 'series allocation requires a bounded streaming consumer') if result.length > 1_000_000
        value = value.is_a?(TimestampValue) ? Types.datetime_binary('+', value, step) : value + step
      end
      result
    end
    def justify(interval, name)
      months, days, micros = interval.months, interval.days, interval.micros
      if name != 'justify_days'
        whole = micros.negative? ? -(-micros / TimestampValue::DAY) : micros / TimestampValue::DAY
        days += whole
        micros -= whole * TimestampValue::DAY
      end
      if name != 'justify_hours'
        whole = days.negative? ? -(-days / 30) : days / 30
        months += whole
        days -= whole * 30
        sign = days.zero? && name == 'justify_interval' ? micros <=> 0 : days <=> 0
        if months.positive? && sign.negative?
          months -= 1
          days += 30
        elsif months.negative? && sign.positive?
          months += 1
          days -= 30
        end
      end
      if name != 'justify_days'
        if days.positive? && micros.negative?
          days -= 1
          micros += TimestampValue::DAY
        elsif days.negative? && micros.positive?
          days += 1
          micros -= TimestampValue::DAY
        end
      end
      IntervalValue.new(months, days, micros)
    end
    def age(a, b, ordered: false)
      a = TimestampValue.parse(a)
      b = TimestampValue.parse(b)
      return -age(b, a) if !ordered && a < b
      ay, am, ad = DateValue.new(a.micros.div(TimestampValue::DAY)).parts
      by, bm, bd = DateValue.new(b.micros.div(TimestampValue::DAY)).parts
      months, days, micros = (ay - by) * 12 + am - bm, ad - bd, a.micros % TimestampValue::DAY - b.micros % TimestampValue::DAY
      if micros.negative? then days -= 1; micros += TimestampValue::DAY end
      if days.negative?
        months -= 1
        next_month = bm == 12 ? DateValue.from_parts(by + 1, 1, 1) : DateValue.from_parts(by, bm + 1, 1)
        days += next_month.days - DateValue.from_parts(by, bm, 1).days
      end
      IntervalValue.new(months, days, micros)
    end
  end
end
