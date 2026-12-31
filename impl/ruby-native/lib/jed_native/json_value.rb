# frozen_string_literal: true

module JedNative
  # JSON numbers stay exact decimals. This parser and renderer do not use a
  # native JSON extension and never convert a JSON number through Float.
  class JsonValue
    include Comparable
    attr_reader :binary, :source
    # `measured` says that the reader of the value has counted its levels.
    def initialize(value, binary: true, source: nil, measured: false)
      self.class.validate_depth(value) if !measured && (value.is_a?(Hash) || value.is_a?(Array))
      @value, @binary, @source = value, binary, source
      freeze
    end

    # A Symbol stays itself when scratch gives a value back.
    UNREAD = :unread
    private_constant :UNREAD

    # A json whose text was checked when it was written. Most uses need only the text.
    def self.stored(text) = new(UNREAD, binary: false, source: text)
    # The same for a text that was put together from values. Only a deep one has to be read to see its depth.
    def self.written(text) = text.count('[{') <= JsonParser::MAX_DEPTH ? stored(text) : parse(text)
    def unread? = @value.equal?(UNREAD)
    def value = unread? ? JsonParser.new(@source, unicode: false).parse : @value
    def sql_type = @binary ? 'jsonb' : 'json'
    def self.validate_depth(value)
      depth, level = 1, containers(value)
      until level.empty?
        depth += 1
        raise Error.new('54001', "json nesting depth exceeds the maximum of #{JsonParser::MAX_DEPTH}") if depth > JsonParser::MAX_DEPTH
        level = level.flat_map { |node| containers(node) }
      end
    end
    def self.containers(node) = (node.is_a?(Hash) ? node.values : node).select { |child| child.is_a?(Hash) || child.is_a?(Array) }
    def self.parse(text, binary: false)
      text = text.to_s if text.is_a?(self)
      raise Error.new('22P02', 'invalid input syntax for type json') unless text.is_a?(String)
      parser = JsonParser.new(text, unicode: binary)
      new(parser.parse, binary: binary, source: binary ? nil : text, measured: true)
    end
    def self.from_ruby(value, binary: true)
      return new(value.value, binary: binary) if value.is_a?(self)
      data = case value
             when nil, true, false, Decimal, String then value
             when Integer then Decimal.new(value)
             when Bpchar then value.to_s
             when Float then value.finite? ? Decimal.parse(value.to_s) : Types.format(value)
             when CompositeValue
               value.each_with_index.to_h { |item, index| [(value.field_names || [])[index] || "f#{index + 1}", from_ruby(item).value] }
             when Array then value.map { |v| from_ruby(v).value }
             when Hash then value.to_h { |k, v| [k.to_s, from_ruby(v).value] }
             else Types.format(value)
             end
      new(data, binary: binary)
    end
    ESCAPED = /["\\\x00-\x1f]/
    def self.escape(text)
      return "\"#{text}\"" unless text.match?(ESCAPED)
      '"' + text.gsub(ESCAPED) do |char|
        case char
        when '"' then '\\"'
        when '\\' then '\\\\'
        when "\b" then '\\b'
        when "\f" then '\\f'
        when "\n" then '\\n'
        when "\r" then '\\r'
        when "\t" then '\\t'
        else format('\\u%04x', char.ord)
        end
      end + '"'
    end
    def self.render(value, spaces: true, pretty: false, level: 0)
      case value
      when nil then 'null'
      when true then 'true'
      when false then 'false'
      when String then escape(value)
      when Integer, Decimal then value.to_s
      when Array
        return pretty ? "[\n#{' ' * (4 * level)}]" : '[]' if value.empty?
        children = value.map { |v| render(v, spaces: spaces, pretty: pretty, level: level + 1) }
        return "[\n#{' ' * (4 * (level + 1))}#{children.join(",\n" + ' ' * (4 * (level + 1)))}\n#{' ' * (4 * level)}]" if pretty
        '[' + children.join(spaces ? ', ' : ',') + ']'
      when Hash
        return pretty ? "{\n#{' ' * (4 * level)}}" : '{}' if value.empty?
        children = ordered_keys(value).map { |k| escape(k) + (spaces ? ': ' : ':') + render(value[k], spaces: spaces, pretty: pretty, level: level + 1) }
        return "{\n#{' ' * (4 * (level + 1))}#{children.join(",\n" + ' ' * (4 * (level + 1)))}\n#{' ' * (4 * level)}}" if pretty
        '{' + children.join(spaces ? ', ' : ',') + '}'
      else raise Error.new('42804', 'unsupported JSON value')
      end
    end
    # The keys of an object in canonical order: by length, then by their bytes.
    def self.ordered_keys(object)
      keys = object.keys
      return keys if keys.length < 2
      keys.sort! { |a, b| a.bytesize == b.bytesize ? a <=> b : a.bytesize <=> b.bytesize }
    end
    def to_s = @source || self.class.render(value, spaces: @binary)
    def tree
      parser = JsonParser.new(to_s, unicode: false, spans: true)
      parser.parse
      parser.last_tree
    end
    # Every object member that is not null. The text of a json value keeps its member order and its
    # repeated keys.
    def without_nulls
      return self.class.new(self.class.strip_nulls(value)) if @binary
      parser = JsonParser.new(to_s, spans: true)
      parser.parse
      self.class.parse(self.class.strip_null_text(parser.last_tree))
    end
    def self.strip_nulls(value)
      case value
      when Hash then value.compact.transform_values { |member| strip_nulls(member) }
      when Array then value.map { |item| strip_nulls(item) }
      else value
      end
    end
    def self.strip_null_text(node)
      case node[:kind]
      when :object
        members = node[:children].reject { |_key, child| child[:kind] == :scalar && child[:value].nil? }
        "{#{members.map { |key, child| "#{escape(key)}:#{strip_null_text(child)}" }.join(',')}}"
      when :array then "[#{node[:children].map { |child| strip_null_text(child) }.join(',')}]"
      else render(node[:value], spaces: false)
      end
    end
    def decoded_value = @binary ? @value : JsonParser.new(to_s).parse
    def self.payload(value)
      bytes = 0
      case value
      when String then bytes = value.bytesize
      when Decimal then bytes = ColumnProgram.payload(value.coefficient)
      when Hash then value.each { |key, item| bytes += key.bytesize + 32 + payload(item) }
      when Array then value.each { |item| bytes += 32 + payload(item) }
      when Integer then bytes = ColumnProgram.payload(value)
      end
      bytes
    end
    def pretty = self.class.render(value, pretty: true)
    def text = self.class.node_text(value)
    def self.node_text(node) = node.nil? || node.is_a?(String) ? node : render(node)
    def type_name
      case value
      when nil then 'null'
      when true, false then 'boolean'
      when Numeric then 'number'
      when String then 'string'
      when Array then 'array'
      when Hash then 'object'
      end
    end
    def <=>(other)
      return nil unless other.is_a?(JsonValue)
      if value.is_a?(Array) && value.empty? && !other.value.is_a?(Array) && !other.value.is_a?(Hash)
        return -1
      elsif other.value.is_a?(Array) && other.value.empty? && !value.is_a?(Array) && !value.is_a?(Hash)
        return 1
      end
      self.class.compare_nodes(value, other.value)
    end
    def self.node_rank(value)
      case value
      when nil then 0
      when String then 1
      when Numeric then 2
      when true, false then 3
      when Array then 4
      when Hash then 5
      end
    end
    def self.compare_nodes(a, b)
      rank = node_rank(a) <=> node_rank(b)
      return rank unless rank.zero?
      case a
      when nil then 0
      when Hash
        cmp = a.length <=> b.length
        return cmp unless cmp.zero?
        ak = ordered_keys(a)
        bk = ordered_keys(b)
        ak.each_index do |i|
          cmp = (ak[i] <=> bk[i])
          return cmp unless cmp.zero?
          cmp = compare_nodes(a[ak[i]], b[bk[i]])
          return cmp unless cmp.zero?
        end
        0
      when Array
        cmp = a.length <=> b.length
        return cmp unless cmp.zero?
        a.each_index do |i|
          cmp = compare_nodes(a[i], b[i])
          return cmp unless cmp.zero?
        end
        0
      else Types.compare(a, b)
      end
    end
    def self.contains_node?(a, b, top: true, depth: 0)
      # A legal 256-level JSON value must also fit while evaluating on a
      # cursor's smaller VM stack. Containment cannot yield a query row; a
      # fresh stack preserves its short-circuit order without growing Ruby's
      # process-wide Fiber stack setting or changing the JSON depth limit.
      return Fiber.new { contains_node?(a, b, top: top) }.resume if depth >= 24
      if a.is_a?(Hash) && b.is_a?(Hash)
        b.all? { |k, v| a.key?(k) && node_rank(a[k]) == node_rank(v) && contains_node?(a[k], v, top: false, depth: depth + 1) }
      elsif a.is_a?(Array)
        if b.is_a?(Array) then b.all? { |v| a.any? { |u| node_rank(u) == node_rank(v) && contains_node?(u, v, top: false, depth: depth + 1) } }
        else top && a.any? { |u| !u.is_a?(Array) && !u.is_a?(Hash) && compare_nodes(u, b).zero? }
        end
      else compare_nodes(a, b).zero?
      end
    end
    def contains?(other) = self.class.contains_node?(value, other.is_a?(JsonValue) ? other.value : other)
    def concat_json(other)
      rhs = other.value
      result = value.is_a?(Hash) && rhs.is_a?(Hash) ? value.merge(rhs) : (value.is_a?(Array) ? value : [value]) + (rhs.is_a?(Array) ? rhs : [rhs])
      self.class.new(result)
    end
    def operator(op, key)
      return verbatim_operator(op, key) if !@binary && %w[-> ->> #> #>>].include?(op)
      case op
      when '?', '?|', '?&'
        exists = ->(k) { value.is_a?(Hash) ? value.key?(k) : value.is_a?(Array) ? value.include?(k) : value.is_a?(String) && value == k }
        return exists.call(key) if op == '?'
        return op == '?|' ? key.compact.any?(&exists) : key.compact.all?(&exists)
      when '->', '->>', '#>', '#>>'
        node = selected(op, key)
        return nil if ABSENT.equal?(node)
        op.end_with?('>>') ? self.class.node_text(node) : self.class.new(node, binary: @binary, measured: true)
      else raise Error.new('0A000', "JSON operator #{op} not implemented")
      end
    end

    # What an extraction operator selects when there is nothing, which is not a JSON null.
    ABSENT = Object.new.freeze

    # The part of a jsonb value that an extraction operator selects.
    def selected(op, key)
      node = value
      if op == '->' || op == '->>'
        if node.is_a?(Hash) then key.is_a?(String) ? node.fetch(key, ABSENT) : ABSENT
        elsif !key.is_a?(Integer) then ABSENT
        elsif node.is_a?(Array) then key >= -node.length && key < node.length ? node[key] : ABSENT
        else key.zero? || key == -1 ? node : ABSENT
        end
      else
        key.each do |part|
          return ABSENT if part.nil?
          if node.is_a?(Hash)
            node = node.fetch(part) { return ABSENT }
          elsif node.is_a?(Array) && (index = self.class.path_index(part))
            return ABSENT unless index >= -node.length && index < node.length
            node = node[index]
          else return ABSENT
          end
        end
        node
      end
    end
    def eql?(other) = other.is_a?(JsonValue) && self == other
    def hash = value.hash
    def self.path_index(text)
      return nil unless text.is_a?(String) && /\A[ \t\r\n\v\f]*[+-]?\d+\z/.match?(text)
      number = text.to_i
      number.between?(-2_147_483_648, 2_147_483_647) ? number : nil
    end
  end
end
