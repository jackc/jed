# frozen_string_literal: true

module JedNative
  # PostgreSQL's JSON parser (error-fields.md §9.9.3): the next token is read when the current one is
  # consumed, and a syntax error names the current token. Positions are byte offsets.
  class JsonParser
    MAX_DEPTH = 256
    # Levels read on one VM stack.
    STACK_SLICE = 32
    STRING_RUN = /\G[^"\\\x00-\x1f]+/
    NUMBER = /\G-?(?:0|[1-9][0-9]*)(?:\.[0-9]+|(?!\.))(?:[eE][+-]?[0-9]+|(?![eE]))(?![0-9A-Za-z_\u{80}-\u{10ffff}])/
    # What PostgreSQL reads as one number token before it finds the token malformed.
    NUMBER_RUN = /\G-?(?:0|[1-9][0-9]*)?(?:\.[0-9]*)?(?:[eE][+-]?[0-9]*)?[0-9A-Za-z_\u{80}-\u{10ffff}]*/
    WORD = /\G[0-9A-Za-z_\u{80}-\u{10ffff}]+/
    PUNCTUATION = '{}[],:'.bytes.to_h { |byte| [byte, true] }.freeze
    # What a string holds that the bytes between its quotes do not show, or that it may not hold.
    ENCODED = /[\\\x00-\x1f]/
    # The most digits of a number read byte by byte, which stays an immediate Integer.
    SHORT_DIGITS = 17
    KEYWORDS = { 'true' => true, 'false' => false, 'null' => nil }.freeze
    ESCAPES = { '"' => '"', '\\' => '\\', '/' => '/', 'b' => "\b", 'f' => "\f", 'n' => "\n", 'r' => "\r", 't' => "\t" }.freeze

    attr_reader :last_tree

    # Without +unicode+ a surrogate escape stays as it is written: json_in only checks its form.
    def initialize(text, unicode: true, spans: false)
      @text, @unicode, @spans = text, unicode, spans
      @finish, @depth = 0, 0
    end

    def parse
      unless @spans
        found = catch(:irregular) { plain_text }
        return found.first if found
        @finish, @depth = 0, 0
      end
      advance
      result = value
      expected('end of input') if @token
      result
    end

    private

    # Most texts are well formed, have no escapes and are not deep. Those are read here without tokens, and the
    # value comes in an Array. Any other text is irregular, and the parser below reads it or reports what is wrong.
    def plain_text
      @encoded = @text.match?(ENCODED)
      value = plain_value
      irregular if skip_space
      [value]
    end

    def irregular = throw(:irregular)

    # The next byte that is no space, which stays to be read.
    def skip_space
      byte = @text.getbyte(@finish)
      byte = @text.getbyte(@finish += 1) while byte == 32 || byte == 10 || byte == 13 || byte == 9
      byte
    end

    def plain_value
      byte = skip_space
      case byte
      when 34 then plain_string
      when 123, 91
        irregular if (@depth += 1) >= STACK_SLICE
        @finish += 1
        content = byte == 123 ? plain_object : plain_array
        @finish += 1
        @depth -= 1
        content
      when 45, 48..57
        return @content if short_number(byte)
        start = @finish
        @finish = match(NUMBER) || irregular
        Decimal.parse(@text.byteslice(start, @finish - start))
      else
        start = @finish
        @finish = match(WORD) || irregular
        KEYWORDS.fetch(@text.byteslice(start, @finish - start)) { irregular }
      end
    end

    def plain_object
      content = {}
      byte = skip_space
      return content if byte == 125
      loop do
        irregular unless byte == 34
        name = plain_string
        irregular unless skip_space == 58
        @finish += 1
        content[name] = plain_value
        byte = skip_space
        return content if byte == 125
        irregular unless byte == 44
        @finish += 1
        byte = skip_space
      end
    end

    def plain_array
      content = []
      return content if skip_space == 93
      loop do
        content << plain_value
        byte = skip_space
        return content if byte == 93
        irregular unless byte == 44
        @finish += 1
      end
    end

    def plain_string
      start = @finish + 1
      finish = @text.byteindex('"', start) || irregular
      content = @text.byteslice(start, finish - start)
      irregular if @encoded && content.match?(ENCODED)
      @finish = finish + 1
      content
    end

    def malformed(detail) = raise(Error.new('22P02', 'invalid input syntax for type json', detail: detail))

    def invalid_token(finish) = malformed("Token \"#{@text.byteslice(@start...finish)}\" is invalid.")

    def expected(what)
      malformed('The input string ended unexpectedly.') unless @token
      malformed("Expected #{what}, but found \"#{@text.byteslice(@start...@finish)}\".")
    end

    def match(pattern)
      $~.byteend(0) if @text.byteindex(pattern, @finish)
    end

    # The current token is nil at the end of the input, a punctuation byte, or
    # :string, :number or :word with its value in @content.
    def advance
      byte = @text.getbyte(@finish)
      byte = @text.getbyte(@finish += 1) while byte == 32 || byte == 10 || byte == 13 || byte == 9
      @start = @finish
      if byte.nil? then @token = nil
      elsif byte == 34 then @token = :string; string
      elsif PUNCTUATION.key?(byte)
        @token = byte
        @finish += 1
      elsif byte == 45 || byte.between?(48, 57)
        @token = :number
        return if short_number(byte)
        @content = nil
        @finish = match(NUMBER) || invalid_token(match(NUMBER_RUN))
      else
        finish = match(WORD) or invalid_token(@start + 1)
        word = @text.byteslice(@start...finish)
        invalid_token(finish) unless KEYWORDS.key?(word)
        @token, @content, @finish = :word, KEYWORDS[word], finish
      end
    end

    # Reads a number of a few digits that a delimiter follows. Any other is left to the pattern.
    def short_number(byte)
      negative = byte == 45
      place = first = negative ? @finish + 1 : @finish
      number = 0
      while (byte = @text.getbyte(place)) && byte >= 48 && byte <= 57
        number = number * 10 + byte - 48
        place += 1
        return false if place - first > SHORT_DIGITS
      end
      digits, scale = place - first, 0
      return false if digits.zero? || digits > 1 && @text.getbyte(first) == 48
      if byte == 46
        point = place
        while (byte = @text.getbyte(place += 1)) && byte >= 48 && byte <= 57
          number = number * 10 + byte - 48
          return false if place - first > SHORT_DIGITS
        end
        scale = place - point - 1
        return false if scale.zero?
      end
      return false unless byte.nil? || byte == 44 || byte == 125 || byte == 93 || byte == 32 || byte == 10 || byte == 13 || byte == 9
      @content, @finish = Decimal.new(negative ? -number : number, scale), place
      true
    end

    def value
      return scalar unless @token == 123 || @token == 91
      kind = @token == 123 ? :object : :array
      return HostRegistry.on_new_stack { container(kind) } if @depth.positive? && (@depth % STACK_SLICE).zero?
      container(kind)
    end

    def scalar
      expected('JSON value') unless @token.is_a?(Symbol)
      start, finish, content = @start, @finish, @content
      number = @text.byteslice(start...finish) if @token == :number && content.nil?
      advance
      content = Decimal.parse(number) if number
      record(:scalar, start, finish, content, [])
      content
    end

    def container(kind)
      start = @start
      @depth += 1
      raise Error.new('54001', "json nesting depth exceeds the maximum of #{MAX_DEPTH}") if @depth > MAX_DEPTH
      advance
      children = []
      content = kind == :object ? object(children) : array(children)
      finish = @finish
      advance
      @depth -= 1
      record(kind, start, finish, content, children)
      content
    end

    def object(children)
      content = {}
      if @token == :string
        loop do
          member(content, children)
          break unless @token == 44
          advance
        end
      elsif @token != 125
        expected('string or "}"')
      end
      expected('"," or "}"') unless @token == 125
      content
    end

    def member(content, children)
      expected('string') unless @token == :string
      key, start, finish = @content, @start, @finish
      advance
      expected('":"') unless @token == 58
      advance
      content[key] = value
      children << [key, @last_tree, start, finish] if @spans
    end

    def array(children)
      content = []
      unless @token == 93
        loop do
          content << value
          children << @last_tree if @spans
          break unless @token == 44
          advance
        end
      end
      expected('"," or "]"') unless @token == 93
      content
    end

    def record(kind, start, finish, content, children)
      @last_tree = { start: start, finish: finish, value: content, children: children, kind: kind } if @spans
    end

    def string
      finish = @text.byteindex('"', @start + 1)
      if finish && !(content = @text.byteslice((@start + 1)...finish)).match?(ENCODED)
        @content, @finish = content, finish + 1
        return
      end
      @finish += 1
      output, high = +'', nil
      loop do
        invalid_token(@text.bytesize) if @finish >= @text.bytesize
        escape = @text.getbyte(@finish) == 92
        if escape && @text.getbyte(@finish + 1) == 117
          point = code_unit
          unless @unicode
            output << (point.between?(0xd800, 0xdfff) ? @text.byteslice(@finish - 6, 6) : point.chr(Encoding::UTF_8))
            next
          end
          if point.between?(0xd800, 0xdbff)
            malformed('Unicode high surrogate must not follow a high surrogate.') if high
            high = point
            next
          end
          unpaired_surrogate if point.between?(0xdc00, 0xdfff) != !high.nil?
          point = 0x10000 + ((high - 0xd800) << 10 | point - 0xdc00) if high
          high = nil
          raise Error.new('22P05', 'unsupported Unicode escape sequence', detail: '\u0000 cannot be converted to text.') if point.zero?
          output << point.chr(Encoding::UTF_8)
          next
        end
        invalid_token(@text.bytesize) if escape && @finish + 1 == @text.bytesize
        unpaired_surrogate if high
        if escape
          char = @text.byteslice((@finish + 1)..)[0]
          output << (ESCAPES[char] || malformed("Escape sequence \"\\#{char}\" is invalid."))
          @finish += 2
        elsif (finish = match(STRING_RUN))
          output << @text.byteslice(@finish...finish)
          @finish = finish
        elsif @text.getbyte(@finish) == 34
          @finish += 1
          return @content = output
        else
          malformed(format('Character with value 0x%02x must be escaped.', @text.getbyte(@finish)))
        end
      end
    end

    def unpaired_surrogate = malformed('Unicode low surrogate must follow a high surrogate.')

    def code_unit
      digits = @text.byteslice(@finish + 2, 4)
      malformed('"\u" must be followed by four hexadecimal digits.') if digits.b.match?(/[^0-9a-fA-F]/)
      invalid_token(@text.bytesize) if digits.bytesize < 4
      @finish += 6
      digits.hex
    end
  end
end
