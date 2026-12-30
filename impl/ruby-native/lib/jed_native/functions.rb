# frozen_string_literal: true

require_relative 'types'
require_relative 'json_value'
require_relative 'json_parser'
require_relative 'pg_keywords'
require_relative 'decimal_math'
require_relative 'function_catalog'
require 'openssl'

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

    AGGREGATES = %w[count sum avg min max bool_and bool_or every bit_and bit_or bit_xor array_agg string_agg json_agg jsonb_agg json_agg_strict jsonb_agg_strict variance var_samp var_pop stddev stddev_samp stddev_pop corr covar_pop covar_samp regr_avgx regr_avgy regr_count regr_intercept regr_r2 regr_slope regr_sxx regr_sxy regr_syy].freeze
    WINDOWS = %w[row_number rank dense_rank percent_rank cume_dist ntile lag lead first_value last_value nth_value].freeze
    NULL_TOLERANT = %w[coalesce nullif greatest least concat concat_ws num_nulls num_nonnulls array_append array_prepend array_cat array_remove array_replace array_position array_positions array_to_string string_to_array json_build_array jsonb_build_array json_build_object jsonb_build_object json_scalar to_json to_jsonb array_to_json row_to_json i32range i64range int4range int8range numrange tsrange tstzrange daterange format quote_nullable].freeze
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
    # Why a call reached no function. Patterns stay out of the case above, which Ruby answers with
    # one lookup only while every branch is a literal.
    def unavailable(name)
      if name.start_with?('regexp_') || name == 'regex_match' || name == 'regex_imatch'
        Error.new('0A000', 'bounded regular expressions are not implemented in the Ruby experiment')
      elsif name.start_with?('json_path_', 'jsonb_path_') || %w[json_exists json_value json_query].include?(name)
        Error.new('0A000', 'SQL/JSON path is not implemented in the Ruby experiment')
      else Error.new('42883', "function #{name} does not exist in the experimental Ruby core")
      end
    end
    def call(name, args, context: nil, arg_types: nil)
      name = name.to_s.downcase
      types = arg_types || args.map { |v| Types.infer(v) }
      if %w[div gcd lcm].include?(name)
        return_type(name, types)
      else
        resolve_signature(name, types)
      end
      return nil if !NULL_TOLERANT.include?(name) && args.any?(&:nil?)
      a, b, c, d = args
      case name
      when 'coalesce' then args.find { |v| !v.nil? }
      when 'nullif' then Types.sql_equal?(a, b) ? nil : a
      when 'greatest' then args.compact.max { |x, y| Types.compare(x, y) }
      when 'least' then args.compact.min { |x, y| Types.compare(x, y) }
      when 'num_nulls' then args.count(nil)
      when 'num_nonnulls' then args.length - args.count(nil)
      when 'abs' then Types::INTEGER_BITS.key?(arg_types&.first) ? Types.check_integer(a.abs, arg_types.first) : a.abs
      when 'sign'
        raise Error.new('42883', 'sign does not accept integer arguments') if a.is_a?(Integer)
        a.is_a?(Decimal) ? Decimal.new(a <=> 0) : a.nan? ? 0.0 : (a <=> 0).to_f
      when 'round' then a.is_a?(Decimal) || a.is_a?(Integer) ? Decimal.parse(a).round(b || 0) : round_float(a, b || 0)
      when 'trunc' then a.is_a?(Decimal) ? a.trunc(b || 0) : whole_float(a, &:truncate)
      when 'ceil', 'ceiling' then a.is_a?(Decimal) ? a.ceil : whole_float(a, &:ceil)
      when 'floor' then a.is_a?(Decimal) ? a.floor : whole_float(a, &:floor)
      when 'mod' then Types.binary('%', a, b)
      when 'div' then Decimal.parse(a).quotient(Decimal.parse(b))
      when 'scale' then Decimal.parse(a).scale
      when 'min_scale' then Decimal.parse(a).trim_scale.scale
      when 'trim_scale' then Decimal.parse(a).trim_scale
      when 'gcd', 'lcm'
        if a.is_a?(Decimal) || b.is_a?(Decimal)
          a, b = Decimal.parse(a), Decimal.parse(b)
          scale = [a.scale, b.scale].max
          x, y = a.round(scale).coefficient, b.round(scale).coefficient
          Decimal.new(name == 'gcd' ? x.gcd(y) : x.lcm(y), scale)
        else
          Types.check_integer(name == 'gcd' ? a.gcd(b) : a.lcm(b), return_type(name, arg_types || %w[i64 i64]))
        end
      when 'width_bucket'
        count = d
        raise Error.new('2201G', 'invalid argument for width_bucket') unless count.is_a?(Integer) && count.positive? && Types.compare(b, c) != 0 && !(a.is_a?(Float) && (a.nan? || !b.finite? || !c.finite?))
        descending = Types.compare(b, c).positive?
        return 0 if descending ? Types.compare(a, b).positive? : Types.compare(a, b).negative?
        below = if descending ? Types.compare(a, c) <= 0 : Types.compare(a, c) >= 0
          count
        elsif a.is_a?(Float)
          ratio = (c - b).infinite? ? (a / 2 - b / 2) / (c / 2 - b / 2) : (a - b) / (c - b)
          (ratio * count).floor
        else
          ratio = (Decimal.parse(a).to_r - Decimal.parse(b).to_r) / (Decimal.parse(c).to_r - Decimal.parse(b).to_r)
          (ratio * count).floor
        end
        Types.check_integer(below + 1, 'i32')
      when 'factorial'
        raise Error.new('22003', 'factorial of a negative number is undefined') if a.negative?
        product, digits, limit = 1, 1, 10
        2.upto(a) do |factor|
          context&.charge_checked(((digits + 3) / 4) * ((factor.to_s.length + 3) / 4) - 1)
          product *= factor
          while product >= limit
            digits += 1
            limit *= 10
          end
          Types.out_of_range('decimal') if digits > Decimal::MAX_DIGITS
        end
        Decimal.new(product)
      when 'pi' then Math::PI
      when 'degrees', 'radians'
        value = name == 'degrees' ? a.to_f / (Math::PI / 180.0) : a.to_f * (Math::PI / 180.0)
        Types.out_of_range('f64') if a.finite? && value.infinite?
        raise Error.new('22003', 'float underflow') if a.finite? && value.zero? && !a.zero?
        value
      when 'sqrt', 'exp', 'ln', 'log', 'log10', 'pow', 'power'
        math(name, args, context: context)
      when 'sin', 'cos', 'tan', 'asin', 'acos', 'atan', 'atan2', 'sinh', 'cosh', 'tanh', 'asinh', 'acosh', 'atanh', 'cbrt'
        raise Error.new('22003', 'float out of range') if %w[sin cos tan].include?(name) && a.infinite?
        Math.public_send(name, *args.map(&:to_f))
      when 'cot'
        raise Error.new('22003', 'float out of range') if a.infinite?
        1.0 / Math.tan(a.to_f)
      when 'length', 'char_length', 'character_length' then a.length
      when 'octet_length' then a.bytesize
      when 'bit_length' then a.bytesize * 8
      when 'ascii' then a.empty? ? 0 : a.ord
      when 'chr'
        raise Error.new('54000', 'null character not permitted') if a.zero?
        raise Error.new('22023', 'requested character too small') if a.negative?
        raise Error.new('54000', 'requested character too large') if a > 0x10ffff || (0xd800..0xdfff).cover?(a)
        a.chr(Encoding::UTF_8)
      when 'lower' then a.is_a?(RangeValue) ? a.lower : a.tr('A-Z', 'a-z')
      when 'upper' then a.is_a?(RangeValue) ? a.upper : a.tr('a-z', 'A-Z')
      when 'initcap'
        beginning = true
        a.each_char.map do |char|
          if /[A-Za-z0-9]/.match?(char)
            next_char = beginning ? char.tr('a-z', 'A-Z') : char.tr('A-Z', 'a-z')
            beginning = false
            next_char
          else beginning = true; char
          end
        end.join
      when 'substr', 'substring'
        raise Error.new('0A000', 'regular expression substring is not implemented in Ruby experiment') if b.is_a?(String)
        raise Error.new('22011', 'negative substring length not allowed') if c && c.negative?
        start = [b, 1].max - 1
        length = c ? [b + c - 1 - start, 0].max : a.length
        result = a[start, length] || a[0, 0]
        a.is_a?(Bytea) ? Bytea.new(result) : result
      when 'left' then a[0, b.negative? ? [a.length + b, 0].max : b] || ''
      when 'right'
        n = b.negative? ? [a.length + b, 0].max : [b, a.length].min
        n.zero? ? '' : a[-n, n]
      when 'strpos', 'position' then (a.index(b) || -1) + 1
      when 'starts_with' then a.start_with?(b)
      when 'reverse' then a.reverse
      when 'repeat'
        count = [b, 0].max
        context&.charge_checked(a.bytesize)
        reserve(context, a.bytesize * count)
        a * count
      when 'replace'
        return a if b.empty?
        matches = a.scan(b).length
        reserve(context, a.bytesize + a.bytesize + matches * (c.bytesize - b.bytesize))
        a.gsub(b, c)
      when 'translate'
        mapping = {}
        source, target = b.chars, c.chars
        source.each_with_index { |char, i| mapping[char] = target[i] unless mapping.key?(char) }
        a.each_char.map { |char| mapping.key?(char) ? mapping[char].to_s : char }.join
      when 'ltrim', 'rtrim', 'btrim', 'trim'
        chars = (b || ' ').chars
        start, finish = 0, a.length
        start += 1 while name != 'rtrim' && start < finish && chars.include?(a[start])
        finish -= 1 while name != 'ltrim' && finish > start && chars.include?(a[finish - 1])
        result = a[start...finish]
        a.is_a?(Bytea) ? Bytea.new(result) : result
      when 'lpad', 'rpad'
        n, fill = [b, 0].max, c || ' '
        return a[0, n] if n <= a.length || fill.empty?
        count = n - a.length
        reserve(context, a.bytesize + fill.bytesize + a.bytesize + (count.div(fill.length) + 1) * fill.bytesize)
        pad = (fill * (count.div(fill.length) + 1))[0, count]
        name == 'lpad' ? pad + a : a + pad
      when 'split_part'
        raise Error.new('22023', 'field position must not be zero') if c.zero?
        parts = b.empty? ? [a] : a.split(b, -1)
        parts[c.positive? ? c - 1 : c] || ''
      when 'concat' then args.compact.map { |v| Types.format(v) }.join
      when 'concat_ws' then a.nil? ? nil : args[1..].compact.map { |v| Types.format(v) }.join(a)
      when 'overlay'
        raise Error.new('22011', 'negative substring length not allowed') if c <= 0
        length = d || b.length
        tail = Types.check_integer(c + length, 'i32')
        (a[0, c - 1] || a) + b + (a[[tail - 1, 0].max..] || '')
      when 'quote_ident' then a.match?(/\A[a-z_][a-z0-9_]*\z/) && !PgKeywords::QUOTED.key?(a) ? a : SQLRender.identifier(a)
      when 'quote_literal', 'quote_nullable' then a.nil? ? 'NULL' : quote_literal(Types.format(a))
      when 'format' then sql_format(a, args[1..])
      when 'to_hex' then (a.negative? ? a & 0xffffffffffffffff : a).to_s(16)
      when 'encode' then encode(a, b)
      when 'decode' then decode(a, b)
      when 'get_byte'
        raise Error.new('2202E', 'index out of valid range') unless (0...a.bytesize).cover?(b)
        a.getbyte(b)
      when 'set_byte'
        raise Error.new('2202E', 'index out of valid range') unless (0...a.bytesize).cover?(b)
        result = Bytea.new(a); result.setbyte(b, c & 255); result
      when 'get_bit', 'set_bit'
        raise Error.new('2202E', 'index out of valid range') unless (0...(a.bytesize * 8)).cover?(b)
        byte, bit = b.divmod(8)
        return (a.getbyte(byte) >> bit) & 1 if name == 'get_bit'
        raise Error.new('22023', 'new bit must be 0 or 1') unless c == 0 || c == 1
        result = Bytea.new(a); result.setbyte(byte, (a.getbyte(byte) & ~(1 << bit)) | (c << bit)); result
      when 'md5', 'sha224', 'sha256', 'sha384', 'sha512'
        digest = OpenSSL::Digest.new(name.upcase)
        name == 'md5' ? digest.hexdigest(a) : Bytea.new(digest.digest(a))
      when 'like', 'ilike' then like(a, b, escape: c || '\\', insensitive: name == 'ilike', context: context)
      when 'like_escape' then like_escape(a, b)
      when 'similar_to_escape' then Similar.translate(a, args.length > 1 ? b : nil)
      when 'array_append'
        raise Error.new('22000', 'argument must be empty or one-dimensional array') if a && a.dimensions.length > 1
        array_extend(a, (a || []) + [b])
      when 'array_prepend'
        raise Error.new('22000', 'argument must be empty or one-dimensional array') if b && b.dimensions.length > 1
        array_extend(b, [a] + (b || []), front: true)
      when 'array_cat' then array_concat(a, b)
      when 'cardinality' then a.length
      when 'array_ndims' then a.empty? ? nil : a.dimensions.length
      when 'array_length' then b.positive? ? a.dimensions[b - 1] : nil
      when 'array_lower' then b.positive? ? a.lower_bounds[b - 1] : nil
      when 'array_upper' then b.positive? && a.dimensions[b - 1] ? a.lower_bounds[b - 1] + a.dimensions[b - 1] - 1 : nil
      when 'array_dims' then a.empty? ? nil : a.dimensions.each_with_index.map { |dim, i| "[#{a.lower_bounds[i]}:#{a.lower_bounds[i] + dim - 1}]" }.join
      when 'array_position'
        return nil if a.nil?
        start = c.nil? ? lower_bound(a) : c
        index = a.each_index.find { |i| i + lower_bound(a) >= start && Types.compare(a[i], b).zero? }
        index ? index + lower_bound(a) : nil
      when 'array_positions'
        return nil if a.nil?
        ArrayValue.new(a.each_index.filter_map { |i| i + lower_bound(a) if Types.compare(a[i], b).zero? }, element_type: 'i32')
      when 'array_remove' then a.nil? ? nil : array(a.reject { |v| Types.compare(v, b).zero? }, a)
      when 'array_replace'
        return nil if a.nil?
        result = a.map { |v| Types.compare(v, b).zero? ? c : v }
        reserve(context, result.sum { |v| Types.format(v).bytesize })
        array(result, a)
      when 'array_to_string' then a.nil? || b.nil? ? nil : a.filter_map { |v| v.nil? ? c : Types.format(v) }.join(b)
      when 'string_to_array'
        return nil if a.nil?
        values = a.empty? ? [] : b.nil? ? a.chars : b.empty? ? [a] : a.split(b, -1)
        ArrayValue.new(values.map { |v| !c.nil? && v == c ? nil : v }, element_type: 'text')
      when 'unnest' then a.to_a
      when 'generate_series' then series(args, context)
      when 'i32range', 'int4range', 'i64range', 'int8range', 'numrange', 'tsrange', 'tstzrange', 'daterange'
        raise Error.new('22000', 'range bound flags must not be NULL') if args.length == 3 && c.nil?
        raise Error.new('42601', 'invalid range bound flags') if c && !%w[[] [) (] ()].include?(c)
        RangeValue.new(a, b, c || '[)', element_type: Types::RANGES.fetch(Types.normalize(name)))
      when 'isempty' then a.empty
      when 'lower_inc' then a.lower_inc
      when 'upper_inc' then a.upper_inc
      when 'lower_inf' then !a.empty && a.lower.nil?
      when 'upper_inf' then !a.empty && a.upper.nil?
      when 'range_merge' then range_set('merge', a, b)
      when 'now', 'current_timestamp', 'transaction_timestamp', 'statement_timestamp', 'clock_timestamp', 'current_date'
        raise Error.new('0A000', 'clock functions require an injected clock') unless context && context.respond_to?(:clock_value)
        value = context.clock_value(name)
        name == 'current_date' ? Types.cast(value, 'date') : value
      when 'make_date'
        raise Error.new('22008', 'date year cannot be zero') if a.zero?
        DateValue.from_parts(a.negative? ? a + 1 : a, b, c)
      when 'make_interval'
        values = args + [0] * (7 - args.length)
        IntervalValue.new(values[0] * 12 + values[1], values[2] * 7 + values[3], (values[4] * 3600 + values[5] * 60) * 1_000_000 + (Decimal.parse(values[6]) * 1_000_000).round.coefficient)
      when 'justify_days', 'justify_hours', 'justify_interval' then justify(a, name)
      when 'extract', 'date_part' then extract(a, b, float: name == 'date_part')
      when 'date_trunc' then date_trunc(a, b)
      when 'age'
        raise Error.new('0A000', 'age requires two timestamps in the Ruby experiment') unless b
        age(a, b)
      when 'to_timestamp'
        return DateFormatting.from_text(a, b, context: context) if b
        raise Error.new('22008', 'timestamp cannot be NaN') if a.nan?
        return TimestampValue.new(a, zoned: true) if a.infinite?
        relative = (a - 946_684_800.0) * 1_000_000
        raise Error.new('22008', 'timestamp is out of range') unless relative.finite? && relative >= -(2**63) && relative < 2**63
        floor = relative.floor
        difference = relative - floor
        rounded = difference < 0.5 ? floor : difference > 0.5 ? floor + 1 : floor.even? ? floor : floor + 1
        micros = rounded + 946_684_800_000_000
        raise Error.new('22008', 'timestamp is out of range') unless micros.between?(-(2**63) + 1, 2**63 - 2)
        TimestampValue.new(micros, zoned: true)
      when 'to_number' then NumberFormatting.to_number(a, b, context: context)
      when 'to_date' then DateFormatting.from_text(a, b, date: true, context: context)
      when 'to_char'
        raise Error.new('0A000', 'format template functions are not implemented in the Ruby experiment')
      when 'uuid_extract_version' then (a[19].to_i(16) & 12) == 8 ? a[14].to_i(16) : nil
      when 'uuid_extract_timestamp'
        return nil unless (a[19].to_i(16) & 12) == 8
        version = a[14].to_i(16)
        hex = a.delete('-')
        if version == 7
          TimestampValue.new(hex[0, 12].to_i(16) * 1000, zoned: true)
        elsif version == 1
          ticks = ((hex[12, 4].to_i(16) & 0xfff) << 48) | (hex[8, 4].to_i(16) << 32) | hex[0, 8].to_i(16)
          TimestampValue.new((ticks - 122_192_928_000_000_000).div(10), zoned: true)
        end
      when 'uuidv4', 'uuidv7', 'gen_random_uuid'
        raise Error.new('0A000', 'UUID generators require an injected entropy source') unless context && context.respond_to?(:uuid_value)
        context.uuid_value(name, args[0])
      when 'nextval', 'currval', 'lastval', 'setval'
        raise Error.new('0A000', 'sequence state is unavailable') unless context && context.respond_to?(:sequence_value)
        context.sequence_value(name, args)
      when 'to_json', 'to_jsonb', 'array_to_json', 'row_to_json', 'json_scalar'
        return nil if a.nil?
        JsonValue.from_ruby(a, binary: name == 'to_jsonb')
      when 'json_build_array', 'jsonb_build_array' then JsonValue.from_ruby(args, binary: name.start_with?('jsonb'))
      when 'json_build_object', 'jsonb_build_object'
        raise Error.new('22023', 'argument list must have even number of elements') unless args.length.even?
        object = {}
        args.each_slice(2) do |key, value|
          raise Error.new('22023', 'JSON object key must not be null') if key.nil?
          object[Types.format(key)] = JsonValue.from_ruby(value).value
        end
        JsonValue.new(object, binary: name.start_with?('jsonb'))
      when 'json_typeof', 'jsonb_typeof' then a.type_name
      when 'json_array_length', 'jsonb_array_length'
        raise Error.new('22023', 'cannot get array length of a non-array') unless a.value.is_a?(Array)
        a.value.length
      when 'json_object_keys', 'jsonb_object_keys'
        raise Error.new('22023', 'cannot call object_keys on a non-object') unless a.value.is_a?(Hash)
        a.value.keys.sort_by { |k| [k.bytesize, k.b] }
      when 'json_array_elements', 'jsonb_array_elements', 'json_array_elements_text', 'jsonb_array_elements_text'
        raise Error.new('22023', 'cannot extract elements from a scalar') unless a.value.is_a?(Array)
        a.value.map { |v| wrapped = JsonValue.new(v, binary: a.binary); name.end_with?('_text') ? wrapped.text : wrapped }
      when 'json_each', 'jsonb_each', 'json_each_text', 'jsonb_each_text'
        raise Error.new('22023', 'cannot call each on a non-object') unless a.value.is_a?(Hash)
        a.value.keys.sort_by { |k| [k.bytesize, k.b] }.map { |k| v = JsonValue.new(a.value[k], binary: a.binary); [k, name.end_with?('_text') ? v.text : v] }
      when 'jsonb_pretty'
        rendered = a.pretty
        reserve(context, a.to_s.bytesize + rendered.bytesize)
        rendered
      when 'json_strip_nulls', 'jsonb_strip_nulls' then a.without_nulls
      when 'json_serialize' then a.to_s
      else raise unavailable(name)
      end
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
