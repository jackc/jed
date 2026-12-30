# frozen_string_literal: true

module JedNative
  # The built-in functions that a call reaches with its signature resolved and its NULLs decided.
  # Each is a method, so a call costs one table lookup however many functions there are.
  module BuiltinFunctions
    BUILTINS = {
      'coalesce' => :builtin_coalesce, 'nullif' => :builtin_nullif, 'greatest' => :builtin_greatest,
      'least' => :builtin_least, 'num_nulls' => :builtin_num_nulls, 'num_nonnulls' => :builtin_num_nonnulls,
      'abs' => :builtin_abs, 'sign' => :builtin_sign, 'round' => :builtin_round, 'trunc' => :builtin_trunc,
      'ceil' => :builtin_ceil, 'ceiling' => :builtin_ceil, 'floor' => :builtin_floor, 'mod' => :builtin_mod,
      'div' => :builtin_div, 'scale' => :builtin_scale, 'min_scale' => :builtin_min_scale,
      'trim_scale' => :builtin_trim_scale, 'gcd' => :builtin_gcd, 'lcm' => :builtin_gcd,
      'width_bucket' => :builtin_width_bucket, 'factorial' => :builtin_factorial, 'pi' => :builtin_pi,
      'degrees' => :builtin_angle, 'radians' => :builtin_angle, 'sqrt' => :builtin_math, 'exp' => :builtin_math,
      'ln' => :builtin_math, 'log' => :builtin_math, 'log10' => :builtin_math, 'pow' => :builtin_math,
      'power' => :builtin_math, 'sin' => :builtin_trigonometry, 'cos' => :builtin_trigonometry, 'tan' => :builtin_trigonometry, 'asin' => :builtin_trigonometry,
      'acos' => :builtin_trigonometry, 'atan' => :builtin_trigonometry, 'atan2' => :builtin_trigonometry, 'sinh' => :builtin_trigonometry,
      'cosh' => :builtin_trigonometry, 'tanh' => :builtin_trigonometry, 'asinh' => :builtin_trigonometry, 'acosh' => :builtin_trigonometry,
      'atanh' => :builtin_trigonometry, 'cbrt' => :builtin_trigonometry, 'cot' => :builtin_cot, 'length' => :builtin_length,
      'char_length' => :builtin_length, 'character_length' => :builtin_length, 'octet_length' => :builtin_octet_length,
      'bit_length' => :builtin_bit_length, 'ascii' => :builtin_ascii, 'chr' => :builtin_chr, 'lower' => :builtin_lower,
      'upper' => :builtin_upper, 'initcap' => :builtin_initcap, 'substr' => :builtin_substr, 'substring' => :builtin_substr,
      'left' => :builtin_left, 'right' => :builtin_right, 'strpos' => :builtin_strpos, 'position' => :builtin_strpos,
      'starts_with' => :builtin_starts_with, 'reverse' => :builtin_reverse, 'translate' => :builtin_translate,
      'ltrim' => :builtin_trim, 'rtrim' => :builtin_trim, 'btrim' => :builtin_trim, 'trim' => :builtin_trim,
      'split_part' => :builtin_split_part, 'quote_ident' => :builtin_quote_ident, 'quote_literal' => :builtin_quote_literal,
      'quote_nullable' => :builtin_quote_literal, 'to_hex' => :builtin_to_hex, 'encode' => :builtin_encode,
      'decode' => :builtin_decode, 'get_byte' => :builtin_get_byte, 'set_byte' => :builtin_set_byte,
      'get_bit' => :builtin_bit, 'set_bit' => :builtin_bit, 'md5' => :builtin_digest, 'sha224' => :builtin_digest,
      'sha256' => :builtin_digest, 'sha384' => :builtin_digest, 'sha512' => :builtin_digest, 'like' => :builtin_like,
      'ilike' => :builtin_like, 'like_escape' => :builtin_like_escape, 'similar_to_escape' => :builtin_similar_to_escape,
      'array_append' => :builtin_array_append, 'array_prepend' => :builtin_array_prepend, 'array_cat' => :builtin_array_cat,
      'cardinality' => :builtin_cardinality, 'array_ndims' => :builtin_array_ndims, 'array_length' => :builtin_array_length,
      'array_lower' => :builtin_array_lower, 'array_upper' => :builtin_array_upper, 'array_dims' => :builtin_array_dims,
      'array_position' => :builtin_array_position, 'array_positions' => :builtin_array_positions,
      'array_remove' => :builtin_array_remove, 'string_to_array' => :builtin_string_to_array, 'unnest' => :builtin_unnest,
      'generate_series' => :builtin_generate_series, 'i32range' => :builtin_range, 'int4range' => :builtin_range,
      'i64range' => :builtin_range, 'int8range' => :builtin_range, 'numrange' => :builtin_range,
      'tsrange' => :builtin_range, 'tstzrange' => :builtin_range, 'daterange' => :builtin_range,
      'isempty' => :builtin_isempty, 'lower_inc' => :builtin_lower_inc, 'upper_inc' => :builtin_upper_inc,
      'lower_inf' => :builtin_lower_inf, 'upper_inf' => :builtin_upper_inf, 'range_merge' => :builtin_range_merge,
      'now' => :builtin_clock, 'current_timestamp' => :builtin_clock, 'transaction_timestamp' => :builtin_clock,
      'statement_timestamp' => :builtin_clock, 'clock_timestamp' => :builtin_clock, 'current_date' => :builtin_clock,
      'make_date' => :builtin_make_date, 'make_interval' => :builtin_make_interval, 'justify_days' => :builtin_justify,
      'justify_hours' => :builtin_justify, 'justify_interval' => :builtin_justify, 'extract' => :builtin_extract,
      'date_part' => :builtin_extract, 'date_trunc' => :builtin_date_trunc, 'age' => :builtin_age,
      'to_timestamp' => :builtin_to_timestamp, 'to_number' => :builtin_to_number, 'to_date' => :builtin_to_date,
      'to_char' => :builtin_to_char, 'uuid_extract_version' => :builtin_uuid_extract_version,
      'uuid_extract_timestamp' => :builtin_uuid_extract_timestamp, 'uuidv4' => :builtin_uuidv4, 'uuidv7' => :builtin_uuidv4,
      'gen_random_uuid' => :builtin_uuidv4, 'nextval' => :builtin_sequence, 'currval' => :builtin_sequence,
      'lastval' => :builtin_sequence, 'setval' => :builtin_sequence, 'to_json' => :builtin_to_json,
      'to_jsonb' => :builtin_to_json, 'array_to_json' => :builtin_to_json, 'row_to_json' => :builtin_to_json,
      'json_scalar' => :builtin_to_json, 'json_build_array' => :builtin_json_build_array,
      'jsonb_build_array' => :builtin_json_build_array, 'json_build_object' => :builtin_json_build_object,
      'jsonb_build_object' => :builtin_json_build_object, 'json_typeof' => :builtin_json_typeof,
      'jsonb_typeof' => :builtin_json_typeof, 'json_array_length' => :builtin_json_array_length,
      'jsonb_array_length' => :builtin_json_array_length, 'json_object_keys' => :builtin_json_object_keys,
      'jsonb_object_keys' => :builtin_json_object_keys, 'json_array_elements' => :builtin_json_array_elements,
      'jsonb_array_elements' => :builtin_json_array_elements, 'json_array_elements_text' => :builtin_json_array_elements,
      'jsonb_array_elements_text' => :builtin_json_array_elements, 'json_each' => :builtin_json_each,
      'jsonb_each' => :builtin_json_each, 'json_each_text' => :builtin_json_each, 'jsonb_each_text' => :builtin_json_each,
      'json_strip_nulls' => :builtin_json_strip_nulls, 'jsonb_strip_nulls' => :builtin_json_strip_nulls,
      'json_serialize' => :builtin_json_serialize
    }.freeze

    def builtin_coalesce(_name, args, _context, _arg_types)
      args.find { |v| !v.nil? }
    end

    def builtin_nullif(_name, args, _context, _arg_types)
      a, b = args
      Types.sql_equal?(a, b) ? nil : a
    end

    def builtin_greatest(_name, args, _context, _arg_types)
      args.compact.max { |x, y| Types.compare(x, y) }
    end

    def builtin_least(_name, args, _context, _arg_types)
      args.compact.min { |x, y| Types.compare(x, y) }
    end

    def builtin_num_nulls(_name, args, _context, _arg_types)
      args.count(nil)
    end

    def builtin_num_nonnulls(_name, args, _context, _arg_types)
      args.length - args.count(nil)
    end

    def builtin_abs(_name, args, _context, arg_types)
      a = args[0]
      Types::INTEGER_BITS.key?(arg_types&.first) ? Types.check_integer(a.abs, arg_types.first) : a.abs
    end

    def builtin_sign(_name, args, _context, _arg_types)
      a = args[0]
      raise Error.new('42883', 'sign does not accept integer arguments') if a.is_a?(Integer)
      a.is_a?(Decimal) ? Decimal.new(a <=> 0) : a.nan? ? 0.0 : (a <=> 0).to_f
    end

    def builtin_round(_name, args, _context, _arg_types)
      a, b = args
      a.is_a?(Decimal) || a.is_a?(Integer) ? Decimal.parse(a).round(b || 0) : round_float(a, b || 0)
    end

    def builtin_trunc(_name, args, _context, _arg_types)
      a, b = args
      a.is_a?(Decimal) ? a.trunc(b || 0) : whole_float(a, &:truncate)
    end

    def builtin_ceil(_name, args, _context, _arg_types)
      a = args[0]
      a.is_a?(Decimal) ? a.ceil : whole_float(a, &:ceil)
    end

    def builtin_floor(_name, args, _context, _arg_types)
      a = args[0]
      a.is_a?(Decimal) ? a.floor : whole_float(a, &:floor)
    end

    def builtin_mod(_name, args, _context, _arg_types)
      a, b = args
      Types.binary('%', a, b)
    end

    def builtin_div(_name, args, _context, _arg_types)
      a, b = args
      Decimal.parse(a).quotient(Decimal.parse(b))
    end

    def builtin_scale(_name, args, _context, _arg_types)
      a = args[0]
      Decimal.parse(a).scale
    end

    def builtin_min_scale(_name, args, _context, _arg_types)
      a = args[0]
      Decimal.parse(a).trim_scale.scale
    end

    def builtin_trim_scale(_name, args, _context, _arg_types)
      a = args[0]
      Decimal.parse(a).trim_scale
    end

    def builtin_gcd(name, args, _context, arg_types)
      a, b = args
      if a.is_a?(Decimal) || b.is_a?(Decimal)
        a, b = Decimal.parse(a), Decimal.parse(b)
        scale = [a.scale, b.scale].max
        x, y = a.round(scale).coefficient, b.round(scale).coefficient
        Decimal.new(name == 'gcd' ? x.gcd(y) : x.lcm(y), scale)
      else
        Types.check_integer(name == 'gcd' ? a.gcd(b) : a.lcm(b), return_type(name, arg_types || %w[i64 i64]))
      end
    end

    def builtin_width_bucket(_name, args, _context, _arg_types)
      a, b, c, d = args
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
    end

    def builtin_factorial(_name, args, context, _arg_types)
      a = args[0]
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
    end

    def builtin_pi(_name, _args, _context, _arg_types)
      Math::PI
    end

    def builtin_angle(name, args, _context, _arg_types)
      a = args[0]
      value = name == 'degrees' ? a.to_f / (Math::PI / 180.0) : a.to_f * (Math::PI / 180.0)
      Types.out_of_range('f64') if a.finite? && value.infinite?
      raise Error.new('22003', 'float underflow') if a.finite? && value.zero? && !a.zero?
      value
    end

    def builtin_math(name, args, context, _arg_types)
      math(name, args, context: context)
    end

    def builtin_trigonometry(name, args, _context, _arg_types)
      a = args[0]
      raise Error.new('22003', 'float out of range') if %w[sin cos tan].include?(name) && a.infinite?
      Math.public_send(name, *args.map(&:to_f))
    end

    def builtin_cot(_name, args, _context, _arg_types)
      a = args[0]
      raise Error.new('22003', 'float out of range') if a.infinite?
      1.0 / Math.tan(a.to_f)
    end

    def builtin_length(_name, args, _context, _arg_types)
      a = args[0]
      a.length
    end

    def builtin_octet_length(_name, args, _context, _arg_types)
      a = args[0]
      a.bytesize
    end

    def builtin_bit_length(_name, args, _context, _arg_types)
      a = args[0]
      a.bytesize * 8
    end

    def builtin_ascii(_name, args, _context, _arg_types)
      a = args[0]
      a.empty? ? 0 : a.ord
    end

    def builtin_chr(_name, args, _context, _arg_types)
      a = args[0]
      raise Error.new('54000', 'null character not permitted') if a.zero?
      raise Error.new('22023', 'requested character too small') if a.negative?
      raise Error.new('54000', 'requested character too large') if a > 0x10ffff || (0xd800..0xdfff).cover?(a)
      a.chr(Encoding::UTF_8)
    end

    def builtin_lower(_name, args, _context, _arg_types)
      a = args[0]
      a.is_a?(RangeValue) ? a.lower : a.tr('A-Z', 'a-z')
    end

    def builtin_upper(_name, args, _context, _arg_types)
      a = args[0]
      a.is_a?(RangeValue) ? a.upper : a.tr('a-z', 'A-Z')
    end

    def builtin_initcap(_name, args, _context, _arg_types)
      a = args[0]
      beginning = true
      a.each_char.map do |char|
        if /[A-Za-z0-9]/.match?(char)
          next_char = beginning ? char.tr('a-z', 'A-Z') : char.tr('A-Z', 'a-z')
          beginning = false
          next_char
        else beginning = true; char
        end
      end.join
    end

    def builtin_substr(_name, args, _context, _arg_types)
      a, b, c = args
      raise Error.new('0A000', 'regular expression substring is not implemented in Ruby experiment') if b.is_a?(String)
      raise Error.new('22011', 'negative substring length not allowed') if c && c.negative?
      start = [b, 1].max - 1
      length = c ? [b + c - 1 - start, 0].max : a.length
      result = a[start, length] || a[0, 0]
      a.is_a?(Bytea) ? Bytea.new(result) : result
    end

    def builtin_left(_name, args, _context, _arg_types)
      a, b = args
      a[0, b.negative? ? [a.length + b, 0].max : b] || ''
    end

    def builtin_right(_name, args, _context, _arg_types)
      a, b = args
      n = b.negative? ? [a.length + b, 0].max : [b, a.length].min
      n.zero? ? '' : a[-n, n]
    end

    def builtin_strpos(_name, args, _context, _arg_types)
      a, b = args
      (a.index(b) || -1) + 1
    end

    def builtin_starts_with(_name, args, _context, _arg_types)
      a, b = args
      a.start_with?(b)
    end

    def builtin_reverse(_name, args, _context, _arg_types)
      a = args[0]
      a.reverse
    end

    def builtin_translate(_name, args, _context, _arg_types)
      a, b, c = args
      mapping = {}
      source, target = b.chars, c.chars
      source.each_with_index { |char, i| mapping[char] = target[i] unless mapping.key?(char) }
      a.each_char.map { |char| mapping.key?(char) ? mapping[char].to_s : char }.join
    end

    def builtin_trim(name, args, _context, _arg_types)
      a, b = args
      chars = (b || ' ').chars
      start, finish = 0, a.length
      start += 1 while name != 'rtrim' && start < finish && chars.include?(a[start])
      finish -= 1 while name != 'ltrim' && finish > start && chars.include?(a[finish - 1])
      result = a[start...finish]
      a.is_a?(Bytea) ? Bytea.new(result) : result
    end

    def builtin_split_part(_name, args, _context, _arg_types)
      a, b, c = args
      raise Error.new('22023', 'field position must not be zero') if c.zero?
      parts = b.empty? ? [a] : a.split(b, -1)
      parts[c.positive? ? c - 1 : c] || ''
    end

    def builtin_quote_ident(_name, args, _context, _arg_types)
      a = args[0]
      a.match?(/\A[a-z_][a-z0-9_]*\z/) && !PgKeywords::QUOTED.key?(a) ? a : SQLRender.identifier(a)
    end

    def builtin_quote_literal(_name, args, _context, _arg_types)
      a = args[0]
      a.nil? ? 'NULL' : quote_literal(Types.format(a))
    end

    def builtin_to_hex(_name, args, _context, _arg_types)
      a = args[0]
      (a.negative? ? a & 0xffffffffffffffff : a).to_s(16)
    end

    def builtin_encode(_name, args, _context, _arg_types)
      a, b = args
      encode(a, b)
    end

    def builtin_decode(_name, args, _context, _arg_types)
      a, b = args
      decode(a, b)
    end

    def builtin_get_byte(_name, args, _context, _arg_types)
      a, b = args
      raise Error.new('2202E', 'index out of valid range') unless (0...a.bytesize).cover?(b)
      a.getbyte(b)
    end

    def builtin_set_byte(_name, args, _context, _arg_types)
      a, b, c = args
      raise Error.new('2202E', 'index out of valid range') unless (0...a.bytesize).cover?(b)
      result = Bytea.new(a); result.setbyte(b, c & 255); result
    end

    def builtin_bit(name, args, _context, _arg_types)
      a, b, c = args
      raise Error.new('2202E', 'index out of valid range') unless (0...(a.bytesize * 8)).cover?(b)
      byte, bit = b.divmod(8)
      return (a.getbyte(byte) >> bit) & 1 if name == 'get_bit'
      raise Error.new('22023', 'new bit must be 0 or 1') unless c == 0 || c == 1
      result = Bytea.new(a); result.setbyte(byte, (a.getbyte(byte) & ~(1 << bit)) | (c << bit)); result
    end

    def builtin_digest(name, args, _context, _arg_types)
      a = args[0]
      digest = OpenSSL::Digest.new(name.upcase)
      name == 'md5' ? digest.hexdigest(a) : Bytea.new(digest.digest(a))
    end

    def builtin_like(name, args, context, _arg_types)
      a, b, c = args
      like(a, b, escape: c || '\\', insensitive: name == 'ilike', context: context)
    end

    def builtin_like_escape(_name, args, _context, _arg_types)
      a, b = args
      like_escape(a, b)
    end

    def builtin_similar_to_escape(_name, args, _context, _arg_types)
      a, b = args
      Similar.translate(a, args.length > 1 ? b : nil)
    end

    def builtin_array_append(_name, args, _context, _arg_types)
      a, b = args
      raise Error.new('22000', 'argument must be empty or one-dimensional array') if a && a.dimensions.length > 1
      array_extend(a, (a || []) + [b])
    end

    def builtin_array_prepend(_name, args, _context, _arg_types)
      a, b = args
      raise Error.new('22000', 'argument must be empty or one-dimensional array') if b && b.dimensions.length > 1
      array_extend(b, [a] + (b || []), front: true)
    end

    def builtin_array_cat(_name, args, _context, _arg_types)
      a, b = args
      array_concat(a, b)
    end

    def builtin_cardinality(_name, args, _context, _arg_types)
      a = args[0]
      a.length
    end

    def builtin_array_ndims(_name, args, _context, _arg_types)
      a = args[0]
      a.empty? ? nil : a.dimensions.length
    end

    def builtin_array_length(_name, args, _context, _arg_types)
      a, b = args
      b.positive? ? a.dimensions[b - 1] : nil
    end

    def builtin_array_lower(_name, args, _context, _arg_types)
      a, b = args
      b.positive? ? a.lower_bounds[b - 1] : nil
    end

    def builtin_array_upper(_name, args, _context, _arg_types)
      a, b = args
      b.positive? && a.dimensions[b - 1] ? a.lower_bounds[b - 1] + a.dimensions[b - 1] - 1 : nil
    end

    def builtin_array_dims(_name, args, _context, _arg_types)
      a = args[0]
      a.empty? ? nil : a.dimensions.each_with_index.map { |dim, i| "[#{a.lower_bounds[i]}:#{a.lower_bounds[i] + dim - 1}]" }.join
    end

    def builtin_array_position(_name, args, _context, _arg_types)
      a, b, c = args
      return nil if a.nil?
      start = c.nil? ? lower_bound(a) : c
      index = a.each_index.find { |i| i + lower_bound(a) >= start && Types.compare(a[i], b).zero? }
      index ? index + lower_bound(a) : nil
    end

    def builtin_array_positions(_name, args, _context, _arg_types)
      a, b = args
      return nil if a.nil?
      ArrayValue.new(a.each_index.filter_map { |i| i + lower_bound(a) if Types.compare(a[i], b).zero? }, element_type: 'i32')
    end

    def builtin_array_remove(_name, args, _context, _arg_types)
      a, b = args
      a.nil? ? nil : array(a.reject { |v| Types.compare(v, b).zero? }, a)
    end

    def builtin_string_to_array(_name, args, _context, _arg_types)
      a, b, c = args
      return nil if a.nil?
      values = a.empty? ? [] : b.nil? ? a.chars : b.empty? ? [a] : a.split(b, -1)
      ArrayValue.new(values.map { |v| !c.nil? && v == c ? nil : v }, element_type: 'text')
    end

    def builtin_unnest(_name, args, _context, _arg_types)
      a = args[0]
      a.to_a
    end

    def builtin_generate_series(_name, args, context, _arg_types)
      series(args, context)
    end

    def builtin_range(name, args, _context, _arg_types)
      a, b, c = args
      raise Error.new('22000', 'range bound flags must not be NULL') if args.length == 3 && c.nil?
      raise Error.new('42601', 'invalid range bound flags') if c && !%w[[] [) (] ()].include?(c)
      RangeValue.new(a, b, c || '[)', element_type: Types::RANGES.fetch(Types.normalize(name)))
    end

    def builtin_isempty(_name, args, _context, _arg_types)
      a = args[0]
      a.empty
    end

    def builtin_lower_inc(_name, args, _context, _arg_types)
      a = args[0]
      a.lower_inc
    end

    def builtin_upper_inc(_name, args, _context, _arg_types)
      a = args[0]
      a.upper_inc
    end

    def builtin_lower_inf(_name, args, _context, _arg_types)
      a = args[0]
      !a.empty && a.lower.nil?
    end

    def builtin_upper_inf(_name, args, _context, _arg_types)
      a = args[0]
      !a.empty && a.upper.nil?
    end

    def builtin_range_merge(_name, args, _context, _arg_types)
      a, b = args
      range_set('merge', a, b)
    end

    def builtin_clock(name, _args, context, _arg_types)
      raise Error.new('0A000', 'clock functions require an injected clock') unless context && context.respond_to?(:clock_value)
      value = context.clock_value(name)
      name == 'current_date' ? Types.cast(value, 'date') : value
    end

    def builtin_make_date(_name, args, _context, _arg_types)
      a, b, c = args
      raise Error.new('22008', 'date year cannot be zero') if a.zero?
      DateValue.from_parts(a.negative? ? a + 1 : a, b, c)
    end

    def builtin_make_interval(_name, args, _context, _arg_types)
      values = args + [0] * (7 - args.length)
      IntervalValue.new(values[0] * 12 + values[1], values[2] * 7 + values[3], (values[4] * 3600 + values[5] * 60) * 1_000_000 + (Decimal.parse(values[6]) * 1_000_000).round.coefficient)
    end

    def builtin_justify(name, args, _context, _arg_types)
      a = args[0]
      justify(a, name)
    end

    def builtin_extract(name, args, _context, _arg_types)
      a, b = args
      extract(a, b, float: name == 'date_part')
    end

    def builtin_date_trunc(_name, args, _context, _arg_types)
      a, b = args
      date_trunc(a, b)
    end

    def builtin_age(_name, args, _context, _arg_types)
      a, b = args
      raise Error.new('0A000', 'age requires two timestamps in the Ruby experiment') unless b
      age(a, b)
    end

    def builtin_to_timestamp(_name, args, context, _arg_types)
      a, b = args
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
    end

    def builtin_to_number(_name, args, context, _arg_types)
      a, b = args
      NumberFormatting.to_number(a, b, context: context)
    end

    def builtin_to_date(_name, args, context, _arg_types)
      a, b = args
      DateFormatting.from_text(a, b, date: true, context: context)
    end

    def builtin_to_char(_name, _args, _context, _arg_types)
      raise Error.new('0A000', 'format template functions are not implemented in the Ruby experiment')
    end

    def builtin_uuid_extract_version(_name, args, _context, _arg_types)
      a = args[0]
      (a[19].to_i(16) & 12) == 8 ? a[14].to_i(16) : nil
    end

    def builtin_uuid_extract_timestamp(_name, args, _context, _arg_types)
      a = args[0]
      return nil unless (a[19].to_i(16) & 12) == 8
      version = a[14].to_i(16)
      hex = a.delete('-')
      if version == 7
        TimestampValue.new(hex[0, 12].to_i(16) * 1000, zoned: true)
      elsif version == 1
        ticks = ((hex[12, 4].to_i(16) & 0xfff) << 48) | (hex[8, 4].to_i(16) << 32) | hex[0, 8].to_i(16)
        TimestampValue.new((ticks - 122_192_928_000_000_000).div(10), zoned: true)
      end
    end

    def builtin_uuidv4(name, args, context, _arg_types)
      raise Error.new('0A000', 'UUID generators require an injected entropy source') unless context && context.respond_to?(:uuid_value)
      context.uuid_value(name, args[0])
    end

    def builtin_sequence(name, args, context, _arg_types)
      raise Error.new('0A000', 'sequence state is unavailable') unless context && context.respond_to?(:sequence_value)
      context.sequence_value(name, args)
    end

    def builtin_to_json(name, args, _context, _arg_types)
      a = args[0]
      return nil if a.nil?
      JsonValue.from_ruby(a, binary: name == 'to_jsonb')
    end

    def builtin_json_build_array(name, args, _context, _arg_types)
      JsonValue.from_ruby(args, binary: name.start_with?('jsonb'))
    end

    def builtin_json_build_object(name, args, _context, _arg_types)
      raise Error.new('22023', 'argument list must have even number of elements') unless args.length.even?
      object = {}
      args.each_slice(2) do |key, value|
        raise Error.new('22023', 'JSON object key must not be null') if key.nil?
        object[Types.format(key)] = JsonValue.from_ruby(value).value
      end
      JsonValue.new(object, binary: name.start_with?('jsonb'))
    end

    def builtin_json_typeof(_name, args, _context, _arg_types)
      a = args[0]
      a.type_name
    end

    def builtin_json_array_length(_name, args, _context, _arg_types)
      a = args[0]
      raise Error.new('22023', 'cannot get array length of a non-array') unless a.value.is_a?(Array)
      a.value.length
    end

    def builtin_json_object_keys(_name, args, _context, _arg_types)
      a = args[0]
      raise Error.new('22023', 'cannot call object_keys on a non-object') unless a.value.is_a?(Hash)
      a.value.keys.sort_by { |k| [k.bytesize, k.b] }
    end

    def builtin_json_array_elements(name, args, _context, _arg_types)
      a = args[0]
      raise Error.new('22023', 'cannot extract elements from a scalar') unless a.value.is_a?(Array)
      a.value.map { |v| wrapped = JsonValue.new(v, binary: a.binary); name.end_with?('_text') ? wrapped.text : wrapped }
    end

    def builtin_json_each(name, args, _context, _arg_types)
      a = args[0]
      raise Error.new('22023', 'cannot call each on a non-object') unless a.value.is_a?(Hash)
      a.value.keys.sort_by { |k| [k.bytesize, k.b] }.map { |k| v = JsonValue.new(a.value[k], binary: a.binary); [k, name.end_with?('_text') ? v.text : v] }
    end

    def builtin_json_strip_nulls(_name, args, _context, _arg_types)
      a = args[0]
      a.without_nulls
    end

    def builtin_json_serialize(_name, args, _context, _arg_types)
      a = args[0]
      a.to_s
    end
  end
  Functions.singleton_class.include(BuiltinFunctions)
end
