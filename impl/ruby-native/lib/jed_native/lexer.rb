# frozen_string_literal: true

module JedNative
  # Handwritten SQL scanner. Names are ASCII-folded only when unquoted; token
  # offsets are byte offsets into the original UTF-8 SQL.
  class Lexer
    Token = Struct.new(:kind, :value, :offset)
    MAX_IDENTIFIER_BYTES = 63
    MAX_INTEGER_MAGNITUDE = 1 << 63
    OPERATOR_BYTES = '~!@#^&|`?+-*/%<>='.bytes.to_h { |b| [b, true] }.freeze
    SIGN_KEEPERS = '~!@#^&|`?%'.bytes.freeze
    PUNCTUATION = '(),.[]:;'.freeze
    PUNCTUATION_BY_BYTE = PUNCTUATION.each_char.to_h { |character| [character.ord, character.freeze] }.freeze
    RADIX_BASES = { '0x' => 16, '0o' => 8, '0b' => 2 }.freeze

    def self.operator_symbol?(symbol)
      symbol != "=>" && symbol.bytesize.between?(1, MAX_IDENTIFIER_BYTES) &&
        symbol.each_byte.all? { |byte| OPERATOR_BYTES[byte] } &&
        !symbol.include?('--') && !symbol.include?('/*') &&
        (symbol.bytesize == 1 || !symbol.end_with?('+', '-') ||
          symbol.each_byte.any? { |byte| SIGN_KEEPERS.include?(byte) })
    end

    def initialize(sql)
      @sql = sql.to_s
      raise Error.new('22021', 'invalid UTF-8 in SQL input') unless @sql.dup.force_encoding(Encoding::UTF_8).valid_encoding? && !@sql.include?("\0")
      @length = @sql.bytesize
      @offset = 0
    end

    # Where the lexeme that failed begins, or the escape in it that is wrong.
    attr_reader :error_offset

    def tokens
      result = []
      while @offset < @length
        skip_space
        break if @offset >= @length
        start = @error_offset = @offset
        byte = @sql.getbyte(@offset)
        if (byte == 85 || byte == 117) && @sql.getbyte(@offset + 1) == 38 && [34, 39].include?(@sql.getbyte(@offset + 2))
          @offset += 2
          quote = @sql.getbyte(@offset)
          value = quoted(quote)
          escape = unicode_escape_character
          value = decode_unicode(value, escape, start + 3)
          @error_offset = start
          kind = quote == 34 ? :identifier : :string
          identifier_length(value) if kind == :identifier
          result << Token.new(kind, value, start)
        elsif (byte == 69 || byte == 101) && @sql.getbyte(@offset + 1) == 39
          @offset += 2
          result << Token.new(:string, escape_string_body, start)
        elsif byte == 39 || byte == 34
          value = quoted(byte)
          kind = byte == 34 ? :identifier : :string
          identifier_length(value) if kind == :identifier
          result << Token.new(kind, value, start)
        elsif digit?(byte) || (byte == 46 && digit?(@sql.getbyte(@offset + 1)))
          result << number
        elsif alpha?(byte)
          @offset += 1
          @offset += 1 while alpha?(@sql.getbyte(@offset)) || digit?(@sql.getbyte(@offset))
          value = @sql.byteslice(start, @offset - start).downcase
          identifier_length(value)
          result << Token.new(:word, value, start)
        elsif byte == 36
          @offset += 1
          nstart = @offset
          @offset += 1 while digit?(@sql.getbyte(@offset))
          fail_syntax('expected parameter number after $') if @offset == nstart
          fail_syntax('parameter index must not have a leading zero') if @sql.getbyte(nstart) == 48
          index = @sql.byteslice(nstart, @offset - nstart).to_i
          fail_syntax('parameter index must be between 1 and 65535') unless index.between?(1, 65_535)
          fail_syntax('trailing junk after parameter') if alpha?(@sql.getbyte(@offset))
          result << Token.new(:param, index, start)
        else
          if OPERATOR_BYTES[byte]
            op = operator
            result << Token.new(:symbol, op == '!=' ? '<>' : op, start)
          elsif byte == 58 && @sql.getbyte(@offset + 1) == 58
            @offset += 2
            result << Token.new(:symbol, '::', start)
          elsif (punctuation = PUNCTUATION_BY_BYTE[byte])
            @offset += 1
            result << Token.new(:symbol, punctuation, start)
          else
            fail_syntax("unexpected character '#{@sql.byteslice(@offset, 4).dup.force_encoding(Encoding::UTF_8).scrub('')[0]}'")
          end
        end
      end
      result << Token.new(:eof, nil, @offset)
    end

    private

    # grammar.md §4. A comment ends a run, and trailing signs normally
    # belong to the next operand. Registry contents never affect tokenization.
    def operator
      start = @offset
      keep = false
      while OPERATOR_BYTES[byte = @sql.getbyte(@offset)]
        break if byte == 45 && @sql.getbyte(@offset + 1) == 45 ||
                 byte == 47 && @sql.getbyte(@offset + 1) == 42
        keep ||= SIGN_KEEPERS.include?(byte)
        @offset += 1
      end
      unless keep
        @offset -= 1 while @offset > start + 1 && [43, 45].include?(@sql.getbyte(@offset - 1))
      end
      fail_syntax('operator too long') if @offset - start > 63
      @sql.byteslice(start, @offset - start)
    end

    def alpha?(byte)
      byte && (byte == 95 || byte.between?(65, 90) || byte.between?(97, 122))
    end

    def digit?(byte)
      byte && byte.between?(48, 57)
    end

    def space?(byte)
      byte && (byte == 32 || byte.between?(9, 13))
    end

    def skip_space
      loop do
        @offset += 1 while space?(@sql.getbyte(@offset))
        byte = @sql.getbyte(@offset)
        if byte == 45 && @sql.getbyte(@offset + 1) == 45
          @offset += 2
          @offset += 1 while @offset < @length && @sql.getbyte(@offset) != 10
        elsif byte == 47 && @sql.getbyte(@offset + 1) == 42
          @offset += 2
          @error_offset = @offset - 2
          depth = 1
          until depth.zero?
            fail_syntax('unterminated block comment') if @offset >= @length
            byte = @sql.getbyte(@offset)
            if byte == 47 && @sql.getbyte(@offset + 1) == 42
              depth += 1
              @offset += 2
            elsif byte == 42 && @sql.getbyte(@offset + 1) == 47
              depth -= 1
              @offset += 2
            else
              @offset += 1
            end
          end
        else
          return
        end
      end
    end

    def quoted(quote)
      @offset += 1
      start = @offset
      parts = nil
      loop do
        fail_syntax(quote == 34 ? 'unterminated quoted identifier' : 'unterminated string literal') if @offset >= @length
        if @sql.getbyte(@offset) == quote
          if @sql.getbyte(@offset + 1) == quote
            parts ||= []
            parts << @sql.byteslice(start, @offset - start + 1)
            @offset += 2
            start = @offset
          else
            tail = @sql.byteslice(start, @offset - start)
            @offset += 1
            value = parts ? (parts << tail).join : tail
            fail_syntax('zero-length delimited identifier') if quote == 34 && value.empty?
            fail_syntax('zero byte in SQL literal') if value.include?("\0")
            return value
          end
        else
          @offset += 1
        end
      end
    end

    BACKSLASH_BYTES = { 98 => 8, 102 => 12, 110 => 10, 114 => 13, 116 => 9, 118 => 11 }.freeze

    # The body of an escape string E'...', from the byte after its opening quote
    # (grammar.md §3). Byte escapes may combine into one character, so UTF-8 is
    # checked on the finished body.
    def escape_string_body
      body = +''.b
      byte_escape = false
      high_surrogate = nil
      loop do
        byte = @sql.getbyte(@offset)
        following = @sql.getbyte(@offset + 1)
        if high_surrogate && !(byte == 92 && (following == 117 || following == 85))
          @error_offset = @offset
          fail_syntax('invalid Unicode surrogate pair')
        end
        fail_syntax('unterminated string literal') if byte.nil? || byte == 92 && following.nil?
        if byte == 39
          @offset += 1
          break unless following == 39
          @offset += 1
          body << 39
          next
        end
        if byte != 92
          body << byte
          @offset += 1
          next
        end
        @offset += 2
        if (control = BACKSLASH_BYTES[following])
          body << control
        elsif following.between?(48, 55)
          value = following - 48
          2.times do
            digit = @sql.getbyte(@offset)
            break unless digit&.between?(48, 55)
            value = value * 8 + digit - 48
            @offset += 1
          end
          body << (value & 255)
          byte_escape = true
        elsif following == 120 && radix_digit?(@sql.getbyte(@offset), 16)
          width = radix_digit?(@sql.getbyte(@offset + 1), 16) ? 2 : 1
          body << @sql.byteslice(@offset, width).to_i(16)
          @offset += width
          byte_escape = true
        elsif following == 117 || following == 85
          @error_offset, lexeme = @offset - 2, @error_offset
          point = escaped_code_point(following == 85 ? 8 : 4)
          low = point.between?(0xdc00, 0xdfff)
          fail_syntax('invalid Unicode surrogate pair') if high_surrogate ? !low : low
          if point.between?(0xd800, 0xdbff)
            high_surrogate = point
            @error_offset = lexeme
            next
          end
          if high_surrogate
            point = 0x10000 + ((high_surrogate & 0x3ff) << 10 | point & 0x3ff)
            high_surrogate = nil
          end
          fail_syntax('invalid Unicode escape value') if point.zero? || point > 0x10ffff
          body << [point].pack('U').b
          @error_offset = lexeme
        else
          body << following
        end
      end
      body.force_encoding(Encoding::UTF_8)
      if byte_escape && (!body.valid_encoding? || body.include?("\0"))
        raise Error.new('22021', 'invalid byte sequence for encoding "UTF8"')
      end
      body
    end

    def escaped_code_point(width)
      digits = @sql.byteslice(@offset, width).to_s
      unless digits.bytesize == width && digits.each_byte.all? { |byte| radix_digit?(byte, 16) }
        raise Error.new('22025', 'invalid Unicode escape', hint: 'Unicode escapes must be \\uXXXX or \\UXXXXXXXX.')
      end
      @offset += width
      digits.to_i(16)
    end

    def unicode_escape_character
      saved = @offset
      skip_space
      if @sql.byteslice(@offset, 7)&.downcase == 'uescape' && !alpha?(@sql.getbyte(@offset + 7)) && !digit?(@sql.getbyte(@offset + 7))
        @offset += 7
        skip_space
        @error_offset = @offset
        fail_syntax('UESCAPE must be followed by a simple string literal') unless @sql.getbyte(@offset) == 39
        char = quoted(39)
        fail_syntax('invalid Unicode escape character') unless char.bytesize == 1 && !char.match?(/[0-9a-fA-F+'"\s]/)
        char
      else
        @offset = saved
        '\\'
      end
    end

    # `body` is the byte offset of the body's first character. Like PostgreSQL's, an error's offset
    # counts the bytes of the body with its doubled quotes read as one.
    def decode_unicode(value, escape, body)
      output = +''
      chars = value.each_char.to_a
      index = 0
      pending = nil
      @error_offset = body
      while index < chars.length
        char = chars[index]
        read = index
        if char != escape
          fail_syntax('invalid Unicode surrogate pair') if pending
          output << char
          index += 1
          @error_offset += char.bytesize
          next
        end
        if chars[index + 1] == escape
          fail_syntax('invalid Unicode surrogate pair') if pending
          output << escape
          index += 2
          @error_offset += 2
          next
        end
        width = chars[index + 1] == '+' ? 6 : 4
        index += width == 6 ? 2 : 1
        digits = chars[index, width]&.join
        unless digits && digits.length == width && digits.match?(/\A[0-9A-Fa-f]+\z/)
          raise Error.new('42601', 'invalid Unicode escape', hint: 'Unicode escapes must be \\XXXX or \\+XXXXXX.')
        end
        point = digits.to_i(16)
        index += width
        fail_syntax('invalid Unicode escape value') if point.zero? || point > 0x10ffff
        if pending
          fail_syntax('invalid Unicode surrogate pair') unless point.between?(0xdc00, 0xdfff)
          output << [0x10000 + ((pending - 0xd800) << 10) + point - 0xdc00].pack('U')
          pending = nil
        elsif point.between?(0xd800, 0xdbff)
          pending = point
        elsif point.between?(0xdc00, 0xdfff)
          fail_syntax('invalid Unicode surrogate pair')
        else
          output << [point].pack('U')
        end
        @error_offset += index - read
      end
      fail_syntax('invalid Unicode surrogate pair') if pending
      output
    end

    def number
      start = @offset
      finish = start
      finish += 1 while (byte = @sql.getbyte(finish)) && byte >= 48 && byte <= 57
      # Most numbers are a short run of digits.
      if finish > start && finish - start < 19 && (byte.nil? || byte < 128 && byte != 46 && byte != 95 && !alpha?(byte))
        @offset = finish
        return Token.new(:integer, @sql.byteslice(start, finish - start).to_i, start)
      end
      prefix = @sql.byteslice(@offset, 2)
      if (base = prefix.ascii_only? && RADIX_BASES[prefix.downcase])
        @offset += 2
        digits_start = @offset
        @offset += 1 if @sql.getbyte(@offset) == 95 && radix_digit?(@sql.getbyte(@offset + 1), base)
        scan_digits(base)
        fail_syntax('invalid radix integer') if @offset == digits_start
        numeric_junk!
        value = @sql.byteslice(digits_start, @offset - digits_start).delete('_').to_i(base)
        return Token.new(:decimal, value.to_s, start) if value > MAX_INTEGER_MAGNITUDE
        return Token.new(:integer, value, start)
      end
      scan_digits(10)
      decimal = false
      if @sql.getbyte(@offset) == 46 && @sql.getbyte(@offset + 1) != 46
        decimal = true
        @offset += 1
        scan_digits(10) if digit?(@sql.getbyte(@offset))
      end
      if [69, 101].include?(@sql.getbyte(@offset))
        decimal = true
        @offset += 1
        @offset += 1 if [43, 45].include?(@sql.getbyte(@offset))
        fail_syntax('trailing junk after numeric literal') unless digit?(@sql.getbyte(@offset))
        scan_digits(10)
      end
      numeric_junk!
      text = @sql.byteslice(start, @offset - start).delete('_')
      if decimal
        Token.new(:decimal, text, start)
      else
        digits = text.sub(/\A0+(?=.)/, '')
        return Token.new(:decimal, text, start) if digits.length > 19 || digits.length == 19 && digits > MAX_INTEGER_MAGNITUDE.to_s
        Token.new(:integer, digits.to_i, start)
      end
    end

    def scan_digits(base)
      loop do
        @offset += 1 while (byte = @sql.getbyte(@offset)) && byte >= 48 && byte <= 57 && base == 10
        if radix_digit?(@sql.getbyte(@offset), base)
          @offset += 1
        elsif @sql.getbyte(@offset) == 95 && radix_digit?(@sql.getbyte(@offset + 1), base)
          @offset += 2
        else
          return
        end
      end
    end

    def radix_digit?(byte, base)
      return false unless byte
      value = if byte.between?(48, 57)
                byte - 48
              elsif byte.between?(65, 70)
                byte - 55
              elsif byte.between?(97, 102)
                byte - 87
              else
                base
              end
      value < base
    end

    def numeric_junk!
      byte = @sql.getbyte(@offset)
      fail_syntax('trailing junk after numeric literal') if alpha?(byte) || (byte && byte >= 128)
    end

    def identifier_length(value)
      raise Error.new('42622', 'identifier exceeds maximum length of 63 bytes') if value.bytesize > MAX_IDENTIFIER_BYTES
    end

    def fail_syntax(message)
      raise Error.new('42601', "#{message} at byte #{@offset + 1}")
    end
  end
end
