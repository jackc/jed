# frozen_string_literal: true

module JedNative
  # An expression as a stored definition holds it: the parsed tree and the
  # canonical text of the tokens it was written as (format.md *Check-expression
  # text*). A tree rebuilt from one is a plain Hash, which has no text.
  class WrittenExpression < Hash
    attr_reader :text

    def initialize(node, text)
      super()
      update(node)
      SourcePosition.keep(node, self)
      @text = text.freeze
    end

    # The same expression with its names bound: it keeps its text.
    def self.bind(node, &)
      bound = SourcePosition.rebuild(node, &)
      node.is_a?(self) ? new(bound, node.text) : bound
    end
  end

  # The canonical text of stored definitions, and the token edits a RENAME makes
  # in it (alter.md §2, views.md §7). Untouched tokens keep their spelling.
  module DefinitionText
    # A larger exponent is out of a decimal's range, which planning reports.
    MAX_EXPONENT = 200_000
    SEQUENCE_FUNCTIONS = %w[nextval currval setval].freeze

    module_function

    def render(tokens) = tokens.map { |token| token_text(token) }.join(' ')

    def token_text(token)
      case token.kind
      when :identifier then SQLRender.identifier(token.value)
      when :string then SQLRender.string(token.value)
      when :decimal then decimal_text(token.value)
      when :param then "$#{token.value}"
      else token.value.to_s
      end
    end

    # The coefficient's digits with the point `scale` digits from the right.
    def decimal_text(written)
      mantissa, exponent = written.downcase.split('e')
      whole, fraction = mantissa.split('.', 2)
      return "#{whole.sub(/\A0+/, '')}." unless fraction || exponent
      digits = whole + fraction.to_s
      scale = fraction.to_s.length - (exponent.to_i.clamp(-MAX_EXPONENT, MAX_EXPONENT))
      return "#{digits}#{'0' * -scale}." if scale <= 0
      digits = digits.rjust(scale, '0')
      "#{digits[0...-scale]}.#{digits[-scale..]}"
    end

    def name(value) = Lexer::Token.new(:identifier, value)
    def symbol(value) = Lexer::Token.new(:symbol, value)

    # A name as SQL text: bare where the lexer reads it back unchanged.
    def quote(name) = name.match?(/\A[a-z_][a-z0-9_]*\z/) ? name : SQLRender.identifier(name)

    # The tokens with some replaced by, and some followed by, others.
    def edit(tokens, replaced: {}, inserted: {})
      render(tokens.each_with_index.flat_map { |token, i| replaced.fetch(i, [token]) + inserted.fetch(i, []) })
    end

    def parse(text)
      parser = Parser.new(text)
      WrittenExpression.new(parser.parse_expression, text)
    end

    # A table's own expression after RENAME COLUMN. `names` are its columns'
    # names before the statement.
    def rename_column(text, table, names, old_name, new_name)
      parser = positioned_expression(text)
      tokens = parser.tokens
      rows = row_fields(parser, table, names)
      columns = parser.column_tokens.filter_map { |qualifier, column| column if qualifier.nil? || tokens[qualifier].value == table }
      renamed = (columns + rows.map(&:last)).select { |i| tokens[i].value == old_name }.to_h { |i| [i, [name(new_name)]] }
      renamed.merge!(unwrapped(rows)) if new_name == table
      edit(tokens, replaced: renamed)
    end

    # A table's own expression after the table's RENAME.
    def rename_table(text, table, names, new_name)
      parser = positioned_expression(text)
      tokens = parser.tokens
      rows = row_fields(parser, table, names)
      qualifiers = parser.column_tokens.filter_map { |qualifier, _| qualifier if qualifier && tokens[qualifier].value == table }
      whole = names.include?(table) ? [] : parser.column_tokens.filter_map { |qualifier, column| column if !qualifier && tokens[column].value == table }
      renamed = (qualifiers + whole).to_h { |i| [i, [name(new_name)]] }
      renamed.merge!(unwrapped(rows)) if names.include?(new_name)
      edit(tokens, replaced: renamed)
    end

    # A definition's text after ALTER SEQUENCE … RENAME: the constant argument of
    # each sequence function for which the block says that it names the sequence.
    def rename_sequence(text, new_name)
      tokens = positioned(text).tokens
      renamed = tokens.each_cons(3).with_index.filter_map do |(function, open, argument), i|
        next unless function.kind == :word && SEQUENCE_FUNCTIONS.include?(function.value) && open.value == '(' && argument.kind == :string
        [i + 2, [Lexer::Token.new(:string, quote(new_name))]] if yield(argument.value)
      end
      renamed.empty? ? text : edit(tokens, replaced: renamed.to_h)
    end

    # A view's text with each `*` it froze written out (views.md §5). `stars`
    # maps a star's token span to the column nodes it stands for.
    def expand_stars(text, stars)
      return text if stars.empty?
      replaced = {}
      stars.each do |(first, last), columns|
        (first...last).each { |i| replaced[i] = [] }
        replaced[first] = columns.flat_map do |column|
          [symbol(','), *(column[:table] ? [name(column[:table]), symbol('.')] : []), name(column[:name])]
        end.drop(1)
      end
      edit(positioned(text).tokens, replaced: replaced)
    end

    # A view's text after a relation it reads was renamed, which keeps its label.
    def rename_relation(text, sources, old_name, new_name)
      replaced = sources.to_h { |source| [source[:name_at], [name(new_name)]] }
      inserted = sources.reject { |source| source[:alias_at] }.to_h { |source| [source[:name_at], [Lexer::Token.new(:word, 'as'), name(old_name)]] }
      edit(positioned(text).tokens, replaced: replaced, inserted: inserted)
    end

    # A view's text after a column of a relation it reads was renamed: each FROM
    # item's alias list reaches the column. `exposed` are the relation's names up
    # to that column before the statement.
    def alias_columns(text, sources, relation, exposed)
      inserted = {}
      sources.each do |source|
        count = (source[:columns] || []).length
        next if count >= exposed.length
        list = exposed.drop(count).flat_map { |column| [symbol(','), name(column)] }
        list.shift if count.zero?
        if count.positive?
          inserted[source[:columns_at].last - 1] = list
        else
          list = [symbol('('), *list, symbol(')')]
          list = [Lexer::Token.new(:word, 'as'), name(relation), *list] unless source[:alias_at]
          inserted[source[:alias_at] || source[:name_at]] = list
        end
      end
      edit(positioned(text).tokens, inserted: inserted)
    end

    # A view's text after a column it does not read was dropped: the column's
    # entry leaves each alias list, with one separating comma.
    def drop_column_alias(text, sources, ordinal)
      replaced = {}
      sources.each do |source|
        count = (source[:columns] || []).length
        next if count <= ordinal
        open, close = source[:columns_at]
        entry = open + 1 + 2 * ordinal
        gone = if count == 1 then (open..close)
               else ordinal.zero? ? [entry, entry + 1] : [entry - 1, entry]
               end
        gone.each { |i| replaced[i] = [] }
      end
      edit(positioned(text).tokens, replaced: replaced)
    end

    def positioned(text) = Parser.new(text, positions: true)
    def positioned_expression(text) = positioned(text).tap(&:parse_expression)

    # Each `( table ) . column`: the table name's and the column's token.
    def row_fields(parser, table, names)
      return [] if names.include?(table)
      parser.field_tokens.select { |base, _| parser.tokens[base].value == table }
    end

    # `( table ) . column` loses its parentheses where the table gets a column of
    # its own name, which a parenthesized name would read.
    def unwrapped(rows)
      rows.each_with_object({}) do |(base, field), replaced|
        (1...field - base - 1).each { |depth| replaced[base - depth] = replaced[base + depth] = [] }
      end
    end
  end
end
