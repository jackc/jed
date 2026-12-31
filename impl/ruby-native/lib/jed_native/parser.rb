# frozen_string_literal: true

require_relative 'source_position'
require_relative 'lexer'

module JedNative
  # A handwritten recursive-descent / precedence-climbing parser. ASTs are plain
  # hashes tagged by :kind. Operators keep their SQL spelling in :op. Type names
  # are canonical strings; optional modifiers live in :type_mod.
  #
  # SELECT :from contains its leading relations; :joins contains authored joins
  # {kind: :inner/:left/:right/:full/:cross, relation:, on:, using:, natural:}.
  # A relation is :table {name:, database:, alias:, columns:}, :subquery {query:,
  # alias:, columns:}, :function {expr:, alias:, columns:}, or :join_group.
  # :with is [{name:, columns:, query:, materialized: nil/true/false, search:,
  # cycle:}]; :recursive belongs to the statement containing the WITH.
  # :set_operation nodes have :op, :all, :left, :right; ORDER/LIMIT attach to the whole node.
  # Function :over is a window name or {base:, partition_by:, order_by:, frame:}.
  class Parser
    MAX_EXPR_DEPTH = 256
    LABEL_STOPS = %w[array as char character create day except fetch filter for from grant group having hour intersect into isnull limit minute month notnull offset on order over overlaps precision returning second to union varying where window with within without year].to_h { |word| [word, true] }.freeze
    RELATION_STOPS = %w[as cross except fetch full group having inner intersect join left limit natural offset on order outer returning right union using where window].to_h { |word| [word, true] }.freeze
    PRECEDENCE = {
      'or' => 10, 'and' => 20,
      '=' => 30, '<>' => 30, '<' => 30, '>' => 30, '<=' => 30, '>=' => 30,
      '~' => 30, '~*' => 30, '!~' => 30, '!~*' => 30,
      '||' => 40, '@>' => 40, '<@' => 40, '&&' => 40,
      '<<' => 40, '>>' => 40, '&<' => 40, '&>' => 40, '-|-' => 40,
      '->' => 40, '->>' => 40, '#>' => 40, '#>>' => 40,
      '?' => 40, '?|' => 40, '?&' => 40, '#-' => 40, '@?' => 40, '@@' => 40,
      '+' => 50, '-' => 50, '*' => 60, '/' => 60, '%' => 60, '^' => 62
    }.freeze
    POSTFIXES = ['::', 'collate', '[', '.'].freeze
    TYPE_ALIASES = {
      'smallint' => 'i16', 'int2' => 'i16', 'int' => 'i32', 'integer' => 'i32', 'int4' => 'i32',
      'bigint' => 'i64', 'int8' => 'i64', 'numeric' => 'decimal', 'bool' => 'boolean',
      'real' => 'f32', 'float4' => 'f32', 'float8' => 'f64', 'double precision' => 'f64',
      'character varying' => 'varchar', 'character' => 'char',
      'timestamp with time zone' => 'timestamptz', 'timestamp without time zone' => 'timestamp',
      'time without time zone' => 'time',
      'int4range' => 'i32range', 'int8range' => 'i64range'
    }.freeze

    # With `positions`, the tokens of column references, of fields of a bare name,
    # and of a query's relations and stars are recorded for a definition's edits.
    #
    # `places` are the character positions of the tokens in the statement that a host wrote: `:own` when
    # `sql` is that statement (error-fields.md §10). Stored text has none.
    def initialize(sql, positions: false, places: nil)
      lexer = Lexer.new(sql)
      @tokens = lexer.tokens
      @places = places == :own ? SourcePosition.of_tokens(sql, @tokens) : places
      @index = 0
      @depth = 0
      @positions = positions
      @column_tokens = []
      @field_tokens = []
      compute_parenthesized_queries
    rescue Error => error
      error.position = SourcePosition.character(sql, lexer.error_offset) if places == :own && lexer&.error_offset && !error.sqlstate.start_with?('54')
      raise
    end

    attr_reader :column_tokens, :field_tokens

    def tokens = @tokens[0...-1]

    # The statements of a script, which ';' separates.
    def parse
      statements = []
      placing do
        until current.kind == :eof
          next if accept(';')
          statements << normalize_select_into(statement)
          syntax('unexpected trailing token') unless current.kind == :eof || accept(';')
        end
      end
      statements
    end

    # A single statement has no terminator (grammar.ebnf).
    def parse_statement
      placing do
        parsed = normalize_select_into(statement)
        syntax('unexpected trailing token') unless current.kind == :eof
        parsed
      end
    end

    def placing
      yield
    rescue Error => error
      # The parser never goes back, so the current token is the furthest one it has read.
      error.position ||= @places[@index] if @places && !error.placed && !error.sqlstate.start_with?('54')
      raise
    end

    # A collation is named by a quoted identifier alone (grammar.ebnf).
    def collation_name
      name = advance
      reject('42601', 'expected a quoted collation name after COLLATE') unless name.kind == :identifier
      name.value
    end

    # COLLATE leaves a bare NULL without a type.
    def collated(value, at)
      name = collation_name
      return value.merge(collations: [*value[:collations], name]) if value[:kind] == :literal && value[:value].nil?
      placed({ kind: :collate, expr: value, name: name }, at)
    end

    # Useful for stored expressions whose grammar is independent of a statement.
    def parse_expression
      value = expression
      syntax('unexpected trailing token') unless current.kind == :eof
      value
    end

    private

    # The node, written at the token `index`.
    def placed(node, index, **parts)
      return node unless @places
      SourcePosition.mark(node, index && @places[index], **parts.transform_values { |value| value.is_a?(Array) ? value.map { |at| at && @places[at] } : value == true || value && @places[value] })
    end

    # The expression the block parses, as a stored definition holds it.
    def written
      start = @index
      WrittenExpression.new(yield, DefinitionText.render(@tokens[start...@index]))
    end

    def normalize_select_into(node)
      return node.merge(statement: normalize_select_into(node[:statement])) if node[:kind] == :explain
      query = node[:kind] == :create_view ? node[:query] : node
      leftmost = query
      leftmost = leftmost[:left] while leftmost && %i[setop set_operation].include?(leftmost[:kind])
      sites = []
      visit = lambda do |value|
        case value
        when Array then value.each { |child| visit.call(child) }
        when Hash
          next if value[:kind] == :literal
          sites << value if value[:kind] == :select && value[:into]
          value.each_value { |child| visit.call(child) }
        end
      end
      visit.call(node)
      return node if sites.empty?
      unless %i[select setop set_operation create_view].include?(node[:kind]) && sites.length == 1 && sites.first.equal?(leftmost)
        site = sites.find { |select| !select.equal?(leftmost) } || sites.first
        raise Error.new('42601', 'INTO is only allowed on the leftmost top-level SELECT', position: SourcePosition.of(site[:into]))
      end
      if node[:kind] == :create_view
        raise Error.new('0A000', 'SELECT INTO is not allowed in a view', position: SourcePosition.of(leftmost[:into]))
      end
      target = leftmost.delete(:into)
      target.merge(kind: :create_table, query: node, columns: [], constraints: [])
    end

    def current
      @tokens[@index]
    end

    def token(offset = 0)
      @tokens[@index + offset] || @tokens[-1]
    end

    def at?(value, offset = 0)
      candidate = token(offset)
      (candidate.kind == :word || candidate.kind == :symbol) && candidate.value == value
    end

    def accept(value)
      return false unless at?(value)
      @index += 1
      true
    end

    def expect(value)
      syntax("expected #{value}") unless accept(value)
    end

    def advance
      result = current
      @index += 1
      result
    end

    def identifier
      syntax('expected identifier') unless identifier_token?
      advance.value
    end

    def identifier_token?(offset = 0)
      [:word, :identifier].include?(token(offset).kind)
    end

    def syntax(message)
      value = current.kind == :eof ? 'end of input' : current.value.inspect
      raise Error.new('42601', "#{message} at #{value} (byte #{current.offset + 1})")
    end

    def unsupported(message)
      raise Error.new('0A000', message)
    end

    # An error in what the statement means, which no token has.
    def semantic(sqlstate, message, **fields)
      raise Error.new(sqlstate, message, placed: true, **fields)
    end

    # An error found in the token just read, before the next one is examined.
    def reject(sqlstate, message)
      raise Error.new(sqlstate, message, position: @places && @places[@index - 1])
    end

    # The depth counter of cost.md §7.
    def deepen(depth)
      @depth = depth
      @depth_peak = [@depth_peak || 0, depth].max
      raise Error.new('54001', 'statement too complex: nesting depth exceeds 256') if depth > MAX_EXPR_DEPTH
    end

    def nested
      base = @depth
      deepen(base + 1)
      yield
    ensure
      @depth = base
    end

    def separated
      result = [yield]
      result << yield while accept(',')
      result
    end

    # TABLE and ONLY are keywords only when a name follows (grammar.md §65).
    def truncate_statement
      expect('truncate')
      advance if at?('table') && identifier_token?(1)
      targets = separated do
        advance if at?('only') && identifier_token?(1)
        start = @index
        name, database = qualified_name
        accept('*')
        placed({ name: name, database: database }, start)
      end
      restart = accept('restart')
      expect('identity') if restart || accept('continue')
      cascade = accept('cascade')
      accept('restrict') unless cascade
      { kind: :truncate, name: targets.first[:name], database: targets.first[:database], names: targets.map { |target| target[:name] },
        targets: targets, restart_identity: restart, cascade: cascade }
    end

    def name_list
      expect('(')
      places = []
      names = separated do
        places << @index
        identifier
      end
      expect(')')
      placed(names, nil, names: places)
    end

    def qualified_name
      first = identifier
      accept('.') ? [identifier, first] : [first, nil]
    end

    def if_exists
      return false unless at?('if') && at?('exists', 1)
      @index += 2
      true
    end

    def if_not_exists
      return false unless at?('if') && at?('not', 1) && at?('exists', 2)
      @index += 3
      true
    end

    def statement
      return with_statement if at?('with')
      return query if at?('select') || at?('values') || at?('(')
      case current.value
      when 'create' then create_statement
      when 'drop' then drop_statement
      when 'alter' then alter_statement
      when 'insert' then insert_statement
      when 'update' then update_statement
      when 'delete' then delete_statement
      when 'merge' then merge_statement
      when 'begin', 'start' then begin_statement
      when 'commit', 'end'
        advance
        accept('transaction') || accept('work')
        { kind: :commit }
      when 'rollback', 'abort'
        advance
        accept('transaction') || accept('work')
        if accept('to')
          accept('savepoint')
          { kind: :rollback_to, name: identifier }
        else
          { kind: :rollback }
        end
      when 'savepoint'
        advance
        { kind: :savepoint, name: identifier }
      when 'release'
        advance
        accept('savepoint') if identifier_token?(1)
        { kind: :release, name: identifier }
      when 'analyze'
        advance
        name, database = qualified_name
        { kind: :analyze, table: name, database: database, columns: at?('(') ? name_list : nil }
      when 'explain' then explain_statement
      when 'reindex' then reindex_statement
      when 'refresh' then refresh_statement
      when 'truncate' then truncate_statement
      else
        syntax('expected SQL statement')
      end
    end

    def begin_statement
      if accept('start')
        expect('transaction')
      else
        expect('begin')
        accept('transaction') || accept('work')
      end
      mode = nil
      if accept('read')
        mode = accept('only') ? :read_only : (expect('write'); :read_write)
      end
      { kind: :begin, mode: mode, read_only: mode == :read_only }
    end

    def explain_statement
      expect('explain')
      options = { analyze: false, verbose: false, costs: true, lane: false }
      if accept('analyze')
        options[:analyze] = true
      elsif at?('(') && !query_start?(1)
        advance
        seen = {}
        separated do
          option = identifier.to_sym
          reject('42601', 'unknown or repeated EXPLAIN option') unless options.key?(option) && !seen[option]
          seen[option] = true
          options[option] = boolean_option
        end
        expect(')')
      end
      unless %w[select values ( with insert update delete merge create].any? { |word| at?(word) }
        syntax('EXPLAIN requires a query or data-modifying statement')
      end
      start = @index
      body = statement
      supported = %i[select set_operation values insert update delete merge create_matview].include?(body[:kind]) || body[:kind] == :create_table && body[:query]
      raise Error.new('42601', 'EXPLAIN requires a query or data-modifying statement', position: @places && @places[start]) unless supported
      { kind: :explain, statement: body, **options }
    end

    def boolean_option
      return true if accept('true') || accept('on')
      return false if accept('false') || accept('off')
      true
    end

    def reindex_statement
      expect('reindex')
      options = {}
      if accept('(')
        separated do
          key = identifier
          reject('0A000', 'REINDEX TABLESPACE is not supported') if key == 'tablespace'
          reject('42601', 'unknown REINDEX option') unless %w[verbose concurrently].include?(key)
          value = boolean_option
          if current.kind == :string || current.kind == :integer
            text = advance.value.to_s.downcase
            reject('42601', 'invalid boolean option') unless %w[true false on off 1 0].include?(text)
            value = %w[true on 1].include?(text)
          end
          options[key.to_sym] = value
        end
        expect(')')
      end
      object = identifier
      reject('0A000', 'REINDEX SCHEMA is not supported') if object == 'schema'
      reject('42601', 'expected INDEX, TABLE, DATABASE or SYSTEM') unless %w[index table database system].include?(object)
      options[:concurrently] = true if at?('concurrently') && (identifier_token?(1) || %w[database system].include?(object)) && accept('concurrently')
      name, database = identifier_token? ? qualified_name : [nil, nil]
      syntax('expected REINDEX target') if name.nil? && %w[index table].include?(object)
      { kind: :reindex, object: object.to_sym, name: name, database: database, options: options }
    end

    def with_statement
      expect('with')
      recursive = accept('recursive')
      definitions = separated do
        name = identifier
        columns = at?('(') ? name_list : nil
        expect('as')
        materialized = nil
        if accept('not')
          expect('materialized')
          materialized = false
        elsif accept('materialized')
          materialized = true
        end
        expect('(')
        body = nested { with_body }
        expect(')')
        cte = { name: name, columns: columns, query: body, materialized: materialized }
        clause = @index
        if accept('search')
          order = identifier
          reject('42601', 'expected DEPTH or BREADTH') unless %w[depth breadth].include?(order)
          expect('first')
          expect('by')
          keys = separated { identifier }
          expect('set')
          cte[:search] = placed({ order: order, columns: keys, column: identifier }, clause)
        end
        if accept('cycle')
          keys = separated { identifier }
          expect('set')
          mark = identifier
          yes = literal(true, 'boolean')
          no = literal(false, 'boolean')
          if accept('to')
            yes = cycle_mark
            expect('default')
            no = cycle_mark
          end
          expect('using')
          cte[:cycle] = placed({ columns: keys, mark: mark, value: yes, default: no, path: identifier }, clause)
        end
        cte
      end
      body = with_body
      syntax('multiple WITH clauses') if body[:with]
      body.merge(with: definitions, recursive: recursive)
    end

    # What a WITH list may precede or hold: a query or a data-modifying statement.
    def with_body
      return statement if %w[select values ( with insert update delete merge].any? { |word| at?(word) }
      syntax('expected SELECT, VALUES, INSERT, UPDATE, DELETE or MERGE')
    end

    def query
      previous_peak, query_base = @depth_peak, @depth
      @depth_peak = @depth
      result = set_expression(0)
      terms = nil
      if accept('order')
        expect('by')
        terms = separated { order_term }
      end
      limits = row_limits
      # A parenthesized query may already have the clauses that follow it.
      syntax('multiple ORDER BY clauses') if terms && result[:order_by] && !result[:order_by].empty?
      syntax('multiple LIMIT clauses') if limits.key?(:limit) && result[:limit]
      syntax('multiple OFFSET clauses') if limits.key?(:offset) && result[:offset]
      if terms
        terms.each { |term| resolve_collated_alias(term, result[:columns]) } if result[:kind] == :select
        result[:order_by] = terms
      end
      result.update(limits)
      result.merge(native_query_base: ParseDepth.new(query_base), native_depth: ParseDepth.new(@depth_peak - query_base))
    ensure
      @depth_peak = [previous_peak || 0, @depth_peak || 0].max
    end

    # LIMIT, OFFSET and FETCH in any order (grammar.md §9). ALL and NULL store
    # a nil count, so the key, not its value, detects a repeated clause.
    def row_limits
      limits = {}
      loop do
        if at?('limit') || at?('fetch')
          syntax('duplicate LIMIT clause') if limits.key?(:limit)
          limits[:limit] = if accept('limit')
                             accept('all') ? nil : row_count('2201W', 'LIMIT')
                           else
                             fetch_first
                           end
        elsif at?('offset')
          syntax('duplicate OFFSET clause') if limits.key?(:offset)
          advance
          limits[:offset] = row_count('2201X', 'OFFSET')
          accept('row') || accept('rows')
        else
          return limits
        end
      end
    end

    # FETCH {FIRST | NEXT} [count] {ROW | ROWS} ONLY is LIMIT count.
    def fetch_first
      expect('fetch')
      syntax('FETCH must be followed by FIRST or NEXT') unless accept('first') || accept('next')
      count = at?('row') || at?('rows') ? integer_literal(1) : row_count('2201W', 'LIMIT')
      syntax('expected ROW or ROWS') unless accept('row') || accept('rows')
      if accept('with')
        at?('ties') ? unsupported('WITH TIES is not supported') : expect('ties')
      end
      expect('only')
      count
    end

    def row_count(negative_code, clause)
      return nil if accept('null')
      return { kind: :param, index: advance.value } if current.kind == :param
      negative = accept('-')
      syntax('expected an integer count') unless current.kind == :integer
      value = advance.value
      value = -value if negative
      reject('22003', 'value out of range: count exceeds the maximum signed 64-bit value') if value > 9_223_372_036_854_775_807
      reject(negative_code, "#{clause} must not be negative") if value.negative?
      integer_literal(value)
    end

    def set_expression(minimum)
      left = if accept('(')
               body = nested { at?('with') ? with_statement : query }
               expect(')')
               body
             elsif at?('values')
               values_query
             else
               select_query
             end
      base = @depth
      rung, chain = nil, 0
      while %w[union intersect except].any? { |word| at?(word) }
        precedence = at?('intersect') ? 2 : 1
        break if precedence < minimum
        op = advance.value
        all = accept('all')
        accept('distinct') unless all
        chain = 0 unless precedence == rung
        rung = precedence
        deepen(base + (chain += 1))
        right = set_expression(precedence + 1)
        left = { kind: :set_operation, op: op, all: all, left: left, right: right }
      end
      left
    ensure
      @depth = base if base
    end

    def select_query
      expect('select')
      distinct = at?('distinct') && !at?('from', 1) && token(1).kind != :eof && accept('distinct')
      distinct_on = nil
      if distinct && at?('on') && at?('(', 1)
        accept('on')
        advance if at?(')', 1)
        distinct_on = at?(')') ? syntax('DISTINCT ON requires at least one expression') : parenthesized_expressions
      end
      result = { kind: :select, columns: select_items, from: [], joins: [], distinct: distinct,
                 group_by: [], order_by: [], windows: {} }
      result[:distinct_on] = distinct_on if distinct_on
      into = @index
      if accept('into')
        temporary = !at?('.', 1) && (accept('temp') || accept('temporary'))
        unsupported('UNLOGGED tables are not supported') if at?('unlogged') && (at?('table', 1) || identifier_token?(1))
        accept('table')
        name, database = qualified_name
        result[:into] = placed({ name: name, database: database, temporary: temporary }, into)
      end
      result[:from], result[:joins] = from_clause if accept('from')
      result[:where] = expression if accept('where')
      if accept('group')
        expect('by')
        result[:group_by] = separated { group_item }
      end
      result[:having] = expression if accept('having')
      if accept('window')
        separated do
          name = identifier
          expect('as')
          expect('(')
          semantic('42P20', "window \"#{name}\" is already defined") if result[:windows].key?(name)
          result[:windows][name] = window_definition
          expect(')')
        end
      end
      result
    end

    def values_query
      expect('values')
      # Only the VALUES that an INSERT itself starts with has DEFAULT slots.
      insert_source, @insert_source = @insert_source, false
      result = { kind: :values, rows: separated { parenthesized_expressions { value_slot } }, order_by: [] }
      reject_default_slots(result) unless insert_source
      result
    end

    def select_items
      separated do
        expr = star_item || expression
        syntax('a star projection cannot have an alias') if expr[:kind] == :star && (at?('as') || alias_available?(LABEL_STOPS))
        explicit = accept('as')
        name = identifier if explicit || alias_available?(LABEL_STOPS)
        { expr: expr, alias: name }
      end
    end

    # `*` and `t.*` are select-list items only (grammar.md §15).
    def star_item
      if at?('*')
        @index += 1
        return placed(spanned({ kind: :star }, @index - 1), @index - 1)
      end
      return unless identifier_token? && at?('.', 1) && at?('*', 2)
      table = identifier
      @index += 2
      placed(spanned({ kind: :star, table: table }, @index - 3), @index - 3)
    end

    def spanned(star, start)
      star[:span] = [start, @index] if @positions
      star
    end

    # A bare name keeps naming an output column under an explicit COLLATE
    # (grammar.md §10).
    def resolve_collated_alias(term, items)
      key = term[:expr]
      return unless key[:kind] == :collate && key[:expr][:kind] == :column && !key[:expr][:table]
      item = items.find { |candidate| candidate[:alias] == key[:expr][:name] }
      return unless item
      term[:expr] = key.merge(expr: Marshal.load(Marshal.dump(item[:expr])))
    end

    def alias_available?(stops)
      current.kind == :identifier || (current.kind == :word && !stops[current.value] && @index != @ending_clause)
    end

    def from_clause
      relations = []
      joins = []
      loop do
        relations << table_reference
        joins.concat(join_clauses.map { |join| join.merge(from_index: relations.length - 1) })
        break unless accept(',')
      end
      [relations, joins]
    end

    def table_reference
      lateral = accept('lateral')
      start = @index
      if accept('(')
        relation = if query_start?
                     { kind: :subquery, query: nested { at?('with') ? with_statement : query } }
                   else
                     syntax('LATERAL requires a subquery or a function call') if lateral
                     first, joins = nested { [table_reference, join_clauses] }
                     syntax('parenthesized FROM requires a joined table') if joins.empty? && first[:kind] != :join_group
                     { kind: :join_group, from: [first], joins: joins.map { |join| join.merge(from_index: 0) } }
                   end
        expect(')')
      else
        name, database = qualified_name
        relation = if at?('(')
                     syntax('table function names cannot be qualified') if database
                     { kind: :function, expr: placed(function_call(name, false, table: true), start) }
                   else
                     syntax('LATERAL requires a subquery or a function call') if lateral
                     placed({ kind: :table, name: name, database: database }, start)
                   end
      end
      relation[:lateral] = lateral
      relation[:native_ref_depth] = ParseDepth.new(@depth + 1) if relation[:kind] == :table
      relation[:name_at] = @index - 1 if @positions && relation[:kind] == :table
      if relation[:kind] == :function && at?('with') && at?('ordinality', 1)
        advance
        syntax('WITH ORDINALITY is not supported')
      end
      explicit = accept('as')
      if explicit && at?('(')
        relation[:definitions] = relation_column_definitions
      elsif explicit || alias_available?(RELATION_STOPS)
        relation[:alias_at] = @index if @positions
        relation[:alias] = identifier
        if at?('(')
          if relation[:kind] == :function && identifier_token?(1) && identifier_token?(2)
            relation[:definitions] = relation_column_definitions
          else
            expect('(')
            open = @index - 1
            relation[:columns] = separated { identifier }
            relation[:columns_at] = [open, @index] if @positions
            expect(')')
          end
        end
      end
      relation[:alias] ||= 'json_table' if relation[:kind] == :function && relation[:expr][:kind] == :json_table
      relation
    end

    def relation_column_definitions
      expect('(')
      definitions = separated do
        name = identifier
        type, modifier = type_name
        { name: name, type: type, type_mod: modifier }
      end
      expect(')')
      definitions
    end

    def join_clauses
      joins = []
      while %w[join inner left right full cross natural].any? { |word| at?(word) }
        natural = accept('natural')
        syntax('NATURAL CROSS JOIN is not valid') if natural && at?('cross')
        kind = :inner
        if %w[inner left right full cross].any? { |word| at?(word) }
          kind = advance.value.to_sym
          accept('outer') if %i[left right full].include?(kind)
        end
        expect('join')
        relation = table_reference
        join = { kind: kind, relation: relation, natural: natural }
        # An ON after a CROSS or NATURAL join is the enclosing join's or MERGE's.
        unless kind == :cross || natural
          if accept('on') then join[:on] = expression
          elsif accept('using') then join[:using] = name_list
          else syntax('JOIN requires ON or USING')
          end
        end
        joins << join
      end
      joins
    end

    def group_item
      return grouping_form if grouping_form?
      items = group_set
      items.length == 1 ? items.first : { kind: :grouping_sets, sets: [items] }
    end

    def grouping_form? = %w[rollup cube].any? { |word| at?(word) } && at?('(', 1) || at?('grouping') && at?('sets', 1)

    # GROUPING SETS takes other forms among its sets, each for all the sets it stands for.
    def grouping_form
      kind = at?('grouping') ? :grouping_sets : advance.value.to_sym
      @index += 2 if kind == :grouping_sets
      expect('(')
      sets = separated { kind == :grouping_sets && grouping_form? ? nested { grouping_form } : group_set }
      expect(')')
      { kind: kind, sets: sets }
    end

    # A grouping term is the empty set `()` or one expression; a bare row
    # constructor term is a column group of its members (aggregates.md §15).
    def group_set
      if at?('(') && at?(')', 1)
        @index += 2
        return []
      end
      value = expression
      SourcePosition.bare_row?(value) ? value[:args] : [value]
    end

    def order_term
      expr = expression
      direction = accept('desc') ? :desc : (accept('asc'); :asc)
      nulls = nil
      if accept('nulls')
        nulls = accept('first') ? :first : (expect('last'); :last)
      end
      { expr: expr, direction: direction, desc: direction == :desc, nulls: nulls }
    end

    def window_definition
      result = { partition_by: [], order_by: [] }
      result[:base] = identifier if identifier_token? && !%w[partition order rows range groups].any? { |word| at?(word) }
      if accept('partition')
        expect('by')
        result[:partition_by] = separated { expression }
      end
      if accept('order')
        expect('by')
        result[:order_by] = separated { order_term }
      end
      if %w[rows range groups].any? { |word| at?(word) }
        frame = { mode: advance.value.to_sym }
        if accept('between')
          frame[:start] = frame_bound
          expect('and')
          frame[:end] = frame_bound
        else
          frame[:start] = frame_bound
          frame[:end] = { kind: :current_row }
          if frame[:start][:direction] == :following
            reject('42P20', frame[:start][:kind] == :unbounded ? 'frame start cannot be UNBOUNDED FOLLOWING' :
                                                                 'frame starting from following row cannot end with current row')
          end
        end
        if accept('exclude')
          frame[:exclude] = if accept('current')
                              expect('row')
                              :current_row
                            elsif accept('no')
                              expect('others')
                              :no_others
                            else
                              choice = identifier.to_sym
                              reject('42601', 'expected CURRENT ROW, GROUP, TIES or NO OTHERS') unless %i[group ties].include?(choice)
                              choice
                            end
        end
        result[:frame] = frame
      end
      result
    end

    def frame_bound
      if accept('unbounded')
        direction = identifier
        reject('42601', 'expected PRECEDING or FOLLOWING') unless %w[preceding following].include?(direction)
        { kind: :unbounded, direction: direction.to_sym }
      elsif accept('current')
        expect('row')
        { kind: :current_row }
      else
        value = expression(31)
        direction = identifier
        reject('42601', 'expected PRECEDING or FOLLOWING') unless %w[preceding following].include?(direction)
        { kind: :offset, value: value, direction: direction.to_sym }
      end
    end

    def query_start?(offset = 0)
      at?('select', offset) || (at?('values', offset) && at?('(', offset + 1)) || at?('with', offset) || @paren_queries[@index + offset]
    end

    def compute_parenthesized_queries
      closes = {}
      stack = []
      @tokens.each_with_index do |item, index|
        next unless item.kind == :symbol
        stack << index if item.value == '('
        closes[stack.pop] = index if item.value == ')' && !stack.empty?
      end
      @paren_queries = {}
      (@tokens.length - 1).downto(0) do |index|
        next unless closes[index]
        inner = @tokens[index + 1]
        direct = inner.kind == :word && (inner.value == 'select' || inner.value == 'with' || (inner.value == 'values' && @tokens[index + 2].value == '('))
        following = @tokens[closes[index] + 1]
        continuation = following && ((following.kind == :symbol && following.value == ')') || (following.kind == :word && %w[union intersect except order limit offset fetch].include?(following.value)))
        @paren_queries[index] = (direct || @paren_queries[index + 1]) && continuation
      end
    end

    def literal(value, type, untyped = false)
      { kind: :literal, value: value, type: type, untyped: untyped }
    end

    def string_literal(untyped = false)
      start = @index
      placed(literal(advance.value, 'text', untyped), start)
    end

    MAX_IN_LIST_EXPANSION = 1_048_576

    # A number, string, TRUE, FALSE, NULL or typed literal, with no sign (grammar.ebnf).
    def cycle_mark
      syntax('CYCLE marks must be unsigned constants') if %w[- + ( cast].any? { |token| at?(token) }
      value = primary
      constant = value[:kind] == :literal || value[:kind] == :cast && value.dig(:expr, :kind) == :literal
      syntax('CYCLE marks must be unsigned constants') if !constant || at?('::')
      value
    end

    # A whole expression is one level; an operand, which binds at least as
    # tightly as `minimum`, adds none.
    def expression(minimum = 0) = minimum.zero? ? nested { operators(0) } : operators(minimum)

    # Each operator of a chain at one precedence adds a level, and a chain of
    # tighter ones before it has ended.
    def operators(minimum)
      base = @depth
      start = @index
      left = prefix(minimum)
      @depth = base
      rung, chain = nil, 0
      compared = false
      loop do
        if minimum <= 30 && (at?('is') || at?('between') || at?('in') || at?('like') || at?('ilike') || similar_to?(0) ||
                              (at?('not') && (%w[in between like ilike].any? { |word| at?(word, 1) } || similar_to?(1))))
          if compared && (compared == :distinct || !boolean_test?)
            # IS that begins no predicate is a label.
            break if at?('is') && %w[not null distinct json true false unknown].none? { |word| at?(word, 1) }
            advance if at?('is')
            syntax('comparison predicates cannot be chained')
          end
          @left_tokens = @index - start
          chain = rung == 30 ? chain + 1 : 0
          rung = 30
          deepen(base + chain)
          at = @index
          left = placed(predicate(left), at)
          compared = left[:kind] == :binary && left[:op].end_with?('distinct from') ? :distinct : true
        elsif minimum <= 65 && at?('at') && at?('time', 1) && at?('zone', 2)
          at = @index
          @index += 3
          chain = 0 unless rung == 65
          rung = 65
          deepen(base + (chain += 1))
          right = expression(66)
          left = placed({ kind: :call, name: 'timezone', args: [right, left], at_time_zone: true }, at)
        else
          op = current.kind == :word || current.kind == :symbol ? current.value : nil
          precedence = PRECEDENCE[op]
          precedence ||= 40 if generic_operator?
          break unless precedence && precedence >= minimum
          syntax('comparison operators cannot be chained') if precedence == 30 && compared
          compared = precedence == 30 if precedence <= 30
          chain = rung == precedence ? chain + 1 : (precedence == 30 ? 0 : 1)
          rung = precedence
          deepen(base + chain)
          at = @index
          advance
          if %w[= <> != < <= > >=].include?(op) && %w[any some all].any? { |word| at?(word) }
            quantifier = advance.value
            expect('(')
            right = query_start? ? { kind: :subquery, query: nested { at?('with') ? with_statement : query } } : expression
            expect(')')
            left = { kind: :quantified, op: op, left: left, right: right, quantifier: quantifier == 'some' ? 'any' : quantifier }
            placed(left, at)
          else
            right = expression(precedence + 1)
            left = placed({ kind: :binary, op: op, left: left, right: right }, at)
          end
        end
      end
      left
    ensure
      @depth = base
    end

    def boolean_test?
      at?('is') && %w[true false unknown].any? { |word| at?(word, at?('not', 1) ? 2 : 1) }
    end

    # A WITH that no UNIQUE follows belongs to the statement, as in WITH NO DATA.
    def unique_keys_clause? = (at?('with') || at?('without')) && at?('unique', 1)

    def similar_to?(offset) = at?('similar', offset) && at?('to', offset + 1)

    def predicate(left)
      if accept('is')
        negated = accept('not')
        if accept('distinct')
          expect('from')
          return { kind: :binary, op: negated ? 'is not distinct from' : 'is distinct from', left: left, right: expression(31) }
        end
        if accept('json')
          json_kind = %w[value scalar object array].any? { |word| at?(word) } ? advance.value : 'value'
          unique = nil
          if unique_keys_clause?
            advance
            unique = @tokens[@index - 1].value == 'with'
            expect('unique')
            accept('keys')
          end
          return { kind: :is_json, expr: left, negated: negated, json_kind: json_kind, unique: unique }
        end
        if %w[null true false unknown].any? { |word| at?(word) }
          target = advance.value
          return { kind: :unary, op: "is #{negated ? 'not ' : ''}#{target}", expr: left }
        end
        syntax('expected NULL, DISTINCT, boolean or JSON after IS')
      end
      at = @index
      negated = accept('not')
      if accept('in')
        expect('(')
        if query_start?
          node = { kind: :in, expr: left, query: nested { at?('with') ? with_statement : query }, negated: negated }
        else
          left_tokens = @left_tokens || 1
          values = separated { expression(31) }
          # Each element's `x = v` copies the left operand: its tokens times
          # the elements is bounded (cost.md §7f, MAX_IN_LIST_EXPANSION).
          if values.length > 1 && left_tokens * values.length > MAX_IN_LIST_EXPANSION
            raise Error.new('54001', 'statement too complex: IN list expansion exceeds 1048576')
          end
          node = in_list_node(left, values, negated, at)
        end
        expect(')')
        node
      elsif accept('between')
        low = expression(31)
        expect('and')
        high = expression(31)
        between_node(left, low, high, negated, at)
      elsif similar_to?(0)
        # SIMILAR TO keeps its own node so stored text round-trips; resolution
        # desugars it to `~ similar_to_escape(p [, e])` (regex.md §8f.2).
        @index += 2
        right = expression(31)
        escape = accept('escape') ? expression(31) : nil
        { kind: :binary, op: negated ? 'not similar to' : 'similar to', left: left, right: right, escape: escape }
      else
        op = accept('ilike') ? 'ilike' : (expect('like'); 'like')
        right = expression(31)
        escape = accept('escape') ? expression(31) : nil
        { kind: :binary, op: negated ? "not #{op}" : op, left: left, right: right, escape: escape }
      end
    end

    def generic_operator?
      current.kind == :symbol && Lexer::OPERATOR_BYTES[current.value.getbyte(0)] &&
        !%w[+ - * / % ^ = <> < > <= >= =>].include?(current.value)
    end

    def integer_literal(value)
      return literal(value.to_s, 'decimal', true).merge(integer_magnitude: true) unless value.bit_length < 64
      literal(value, value.bit_length < 32 ? 'i32' : 'i64', true)
    end

    def prefix(minimum)
      start = @index
      if generic_operator?
        return placed({ kind: :unary, op: advance.value, expr: nested { expression(41) } }, start)
      end
      # NOT is looser than a comparison, so in an operand of one it is a name (grammar.ebnf not_expr).
      if (at?('-') || at?('not') && minimum <= 25) && !at?('.', 1)
        op = advance.value
        if op == '-' && %i[integer decimal].include?(current.kind) && at?('[', 1)
          advance
          syntax('a signed number has no elements')
        end
        number = %i[integer decimal].include?(current.kind)
        value = if op == 'not' then nested { expression(25) }
                elsif number && !at?('::', 1) then expression(70)
                else nested { expression(70) }
                end
        if op == '-' && value[:kind] == :literal && %w[i32 i64 decimal].include?(value[:type])
          if value[:type] == 'decimal' && !value[:integer_magnitude]
            text = value[:value]
            folded = literal(text.start_with?('-') ? text[1..] : "-#{text}", 'decimal', true)
          else
            folded = integer_literal(-value[:value].to_i)
          end
          folded = SourcePosition.expression(folded) unless number
          return placed(folded, start)
        end
        return placed({ kind: :unary, op: op, expr: value }, start)
      end
      # Only a parenthesized base, and a field of one, has fields (grammar.ebnf postfix).
      fields = at?('(')
      value = primary
      loop do
        break syntax('field access needs a parenthesized base') if at?('.') && !fields
        break unless POSTFIXES.include?(current.value) && at?(current.value)
        deepen(@depth + 1)
        fields = at?('.')
        at = @index
        if accept('::')
          type, modifier = cast_type
          value = placed({ kind: :cast, expr: value, type: type, type_mod: modifier }, at, type: at + 1)
        elsif accept('collate')
          value = collated(value, at)
        elsif accept('[')
          specs = []
          loop do
            low = at?(':') ? nil : expression
            slice = accept(':')
            high = slice && !at?(']') ? expression : nil
            expect(']')
            specs << { index: slice ? nil : low, low: slice ? low : nil, high: high, slice: slice }
            break unless accept('[')
          end
          value = { kind: :subscript, expr: value, specs: specs }
        else
          syntax('a row field base needs an enclosing pair of parentheses') if SourcePosition.unenclosed_row?(value)
          advance
          if accept('*')
            value = spanned({ kind: :field_star, expr: value }, start)
          else
            @field_tokens << [@column_tokens.last.last, @index] if @positions && value[:kind] == :column && !value[:table]
            value = { kind: :field, expr: value, name: identifier }
          end
        end
      end
      value
    end

    def primary
      start = @index
      value = primary_expression
      # A nested expression in parentheses keeps its own place.
      return value if !@places || SourcePosition.of(value)
      value[:kind] == :cast ? placed(value, start, type: start) : placed(value, start)
    end

    def primary_expression
      start = @index
      case current.kind
      when :integer
        value = advance.value
        return integer_literal(value)
      when :decimal then return literal(advance.value, 'decimal', true)
      when :string then return literal(advance.value, 'text', true)
      when :param then return { kind: :param, index: advance.value }
      end
      if accept('(')
        if query_start?
          value = { kind: :subquery, query: nested { at?('with') ? with_statement : query } }
        else
          value = expression
          if accept(',')
            value = SourcePosition.bare_row({ kind: :row, args: [value] + separated { expression } })
          elsif value[:kind] == :row
            SourcePosition.enclosed_row(value)
          end
        end
        expect(')')
        return SourcePosition.expression(value)
      end
      syntax('expected expression') unless identifier_token?
      # Qualification wins over keyword meaning: null.x is a column reference.
      if at?('.', 1)
        table = identifier
        expect('.')
        name = identifier
        syntax('a column reference has at most one qualifier') if at?('.')
        @column_tokens << [@index - 3, @index - 1] if @positions
        return { kind: :column, name: name, table: table }
      end
      quoted = current.kind == :identifier
      name = advance.value
      unless quoted
        case name
        when 'null' then return literal(nil, 'null')
        when 'true' then return literal(true, 'boolean')
        when 'false' then return literal(false, 'boolean')
        when 'current_timestamp', 'localtimestamp', 'localtime'
          call = { kind: :call, name: name == 'current_timestamp' ? 'now' : name, args: [] }
          return call unless at?('(')
          # CURRENT_TIMESTAMP(p) / LOCALTIMESTAMP(p) / LOCALTIME(p): the clock cast to the type(p).
          if token(1).kind == :integer && at?(')', 2)
            advance
            precision = [advance.value, 6].min
            expect(')')
            type = { 'current_timestamp' => 'timestamptz', 'localtimestamp' => 'timestamp', 'localtime' => 'time' }.fetch(name)
            return { kind: :cast, expr: call, type: type, type_mod: { precision: precision, scale: nil } }
          end
        when 'current_time'
          reject('0A000', 'CURRENT_TIME returns time with time zone, which is not supported')
        when 'current_date'
          return { kind: :call, name: name, args: [] } unless at?('(')
        when 'case' then return case_expression(start)
        when 'exists'
          if at?('(') && query_start?(1)
            advance
            body = nested { at?('with') ? with_statement : query }
            expect(')')
            return { kind: :exists, query: body }
          end
        when 'array'
          if accept('[')
            args = at?(']') ? [] : separated { expression }
            expect(']')
            return { kind: :array, args: args }
          elsif at?('(') && query_start?(1)
            advance
            body = nested { at?('with') ? with_statement : query }
            expect(')')
            return { kind: :array_query, query: body }
          end
        when 'cast'
          expect('(')
          expr = expression
          expect('as')
          type_start = @index
          type, modifier = cast_type
          expect(')')
          return placed({ kind: :cast, expr: expr, type: type, type_mod: modifier }, start, type: type_start, keyword: true)
        when 'extract'
          if accept('(')
            field = current.kind == :string ? advance.value : identifier
            expect('from')
            expr = expression
            expect(')')
            return { kind: :call, name: 'extract', args: [literal(field, 'text'), expr] }
          end
        end
      end
      name = 'double precision' if !quoted && name == 'double' && accept('precision')
      if !quoted && %w[timestamp time].include?(name) && (at?('with') || at?('without')) && at?('time', 1) && at?('zone', 2)
        zone = advance.value
        expect('time')
        expect('zone')
        name = "#{name} #{zone} time zone"
      end
      # TIMESTAMP(p) WITH[OUT] TIME ZONE '…' / TIME(p) WITHOUT TIME ZONE '…' (grammar.md §36).
      if !quoted && %w[timestamp time].include?(name) && at?('(') && token(1).kind == :integer && at?(')', 2) &&
         (at?('with', 3) || at?('without', 3)) && at?('time', 4) && at?('zone', 5)
        expect('(')
        precision = advance.value
        expect(')')
        zone = advance.value
        advance
        advance
        full = "#{name} #{zone} time zone"
        reject_timetz(full)
        syntax('expected a string literal') unless current.kind == :string
        return { kind: :cast, expr: string_literal, type: TYPE_ALIASES.fetch(full, full),
                 type_mod: { precision: [precision, 6].min, scale: nil } }
      end
      reject_timetz(name, quoted) if current.kind == :string
      name = 'character varying' if !quoted && name == 'character' && accept('varying')
      # char / character / nchar / national char[acter] (bpchar.md §1): a typed literal without a
      # length is the unbounded bpchar; with one it is char(n).
      if !quoted && name == 'national' && (at?('char') || at?('character'))
        advance
        name = 'nchar'
      end
      if !quoted && %w[char character nchar].include?(name)
        name = accept('varying') ? 'character varying' : 'bpchar'
      end
      if current.kind == :string && (quoted || !PgKeywords::RESERVED.key?(name))
        value = { kind: :cast, expr: string_literal(true), type: TYPE_ALIASES.fetch(name, name), type_mod: nil, typed_literal: true }
        value[:type_mod] = interval_modifier if name == 'interval' && interval_field?
        return value
      end
      return typmod_literal(name) if at?('(') && (quoted || !PgKeywords::RESERVED.key?(name)) && typmod_literal?(name)
      syntax("expected a string literal after #{name}") if !quoted && name.include?(' ')
      return function_call(name, quoted) if at?('(')
      @column_tokens << [nil, @index - 1] if @positions
      { kind: :column, name: name }
    end

    # type ( int [, int] ) 'string' is CAST('string' AS type(p[, s]))
    # (grammar.md §36); anything else after name( is a function call.
    def typmod_literal?(name = nil)
      identifiers = !builtin_type_word?(name)
      offset = 1
      loop do
        if at?('-', offset) && token(offset + 1).kind == :integer
          offset += 2
        elsif token(offset).kind == :integer || identifiers && identifier_token?(offset)
          offset += 1
        else
          return false
        end
        break unless at?(',', offset)
        offset += 1
      end
      return false unless at?(')', offset)
      offset += 1
      if %w[timestamp time].include?(name) && (at?('with', offset) || at?('without', offset))
        # TIMESTAMP(p) WITH|WITHOUT TIME ZONE 'string' (grammar.md §36)
        return at?('time', offset + 1) && at?('zone', offset + 2) && token(offset + 3).kind == :string
      end
      token(offset).kind == :string
    end

    def typmod_literal(name)
      expect('(')
      modifier = modifier_list(name)
      if %w[timestamp time].include?(name) && (at?('with') || at?('without'))
        zone = advance.value
        expect('time')
        expect('zone')
        name = "#{name} #{zone} time zone"
      end
      type = TYPE_ALIASES.fetch(name, name)
      modifier[:precision] = [modifier[:precision], 6].min if type == 'interval'
      value = { kind: :cast, expr: string_literal(true), type: type, type_mod: modifier }
      syntax('no interval qualifier follows a precision') if type == 'interval' && interval_field?
      value
    end

    def case_expression(start)
      operand = at?('when') ? nil : expression
      branches = []
      whens = []
      while at?('when')
        whens << @index
        advance
        condition = expression
        expect('then')
        branches << [condition, expression]
      end
      syntax('CASE requires WHEN') if branches.empty?
      fallback = accept('else') ? expression : literal(nil, 'null')
      expect('end')
      # Each branch computes an aggregate, window or subquery operand of its own.
      if repeated_subject?(operand)
        branches = branches.zip(whens).map do |(condition, value), at|
          [placed({ kind: :binary, op: '=', left: Marshal.load(Marshal.dump(operand)), right: condition }, at), value]
        end
        operand = nil
      end
      placed({ kind: :case, operand: operand, branches: branches, else: fallback }, start, whens: whens)
    end

    def parenthesized_expressions
      expect('(')
      starts = []
      values = separated do
        starts << @index
        block_given? ? yield : expression
      end
      expect(')')
      placed(values, nil, slots: starts)
    end

    # DEFAULT is a word like any other, so it names a column unless it is the
    # whole value (grammar.md §16).
    def value_slot
      if %i[integer decimal string].include?(current.kind) && (at?(',', 1) || at?(')', 1))
        return nested { primary }
      end
      return expression unless at?('default') && (token(1).kind == :eof || [',', ')', ';', 'from', 'where', 'returning', 'when'].any? { |stop| at?(stop, 1) })
      start = @index
      advance
      placed({ kind: :default }, start)
    end

    # TRIM([BOTH | LEADING | TRAILING] [chars] [FROM] s [, more]) is btrim,
    # ltrim or rtrim with chars as the last argument (grammar.md §67).
    def trim_call
      name = accept('both') ? 'btrim' : (accept('leading') ? 'ltrim' : (accept('trailing') ? 'rtrim' : 'btrim'))
      characters = nil
      args = []
      unless at?('from')
        first = expression
        at?('from') ? characters = first : args << first
      end
      if args.empty?
        expect('from')
        args << expression
      end
      args << expression while accept(',')
      expect(')')
      args << characters if characters
      { kind: :call, name: name, args: args, distinct: false }
    end

    # A call in FROM takes its arguments alone: no DISTINCT, ORDER BY, FILTER or OVER.
    def function_call(name, quoted, table: false)
      expect('(')
      return trim_call if !quoted && name == 'trim'
      return json_special(name) if !quoted && (table ? name == 'json_table' : %w[json json_value json_query json_exists json_table].include?(name))
      if !quoted && name == 'position'
        substring = expression(31)
        expect('in')
        string = expression(31)
        expect(')')
        return { kind: :call, name: name, args: [string, substring] }
      end
      return keyword_call(name) if !quoted && %w[coalesce greatest least nullif].include?(name)
      record = !quoted && name == 'row'
      syntax('expected expression') if record && at?('distinct')
      distinct = !table && accept('distinct')
      syntax('DISTINCT requires an argument') if distinct && (at?(')') || at?('*'))
      args = []
      names = []
      variadic = false
      order = []
      unless at?(')')
        loop do
          if accept('variadic')
            variadic = true
          end
          arg_name = nil
          if identifier_token? && at?('=>', 1)
            arg_name = identifier
            advance
          end
          syntax('positional argument follows named argument') if !arg_name && names.any?
          semantic('42601', 'duplicate named argument') if arg_name && names.include?(arg_name)
          syntax('star must be the only function argument') if at?('*') && (!args.empty? || arg_name || variadic)
          syntax('expected expression') if at?('*') && record
          arg = accept('*') ? { kind: :star } : expression
          syntax('star must be the only function argument') if arg[:kind] == :star && !at?(')')
          args << arg
          names << arg_name
          if !quoted && args.length == 1 && name == 'substring' && accept('similar')
            # SUBSTRING(x SIMILAR p ESCAPE e) is substring(x, p, e); ESCAPE is required.
            pattern = expression
            expect('escape')
            escape = expression
            expect(')')
            return { kind: :call, name: name, args: [arg, pattern, escape] }
          elsif !quoted && args.length == 1 && name == 'substring' && (at?('from') || at?('for'))
            start = literal(1, 'i64', true)
            count = nil
            if accept('from')
              start = expression
              count = expression if accept('for')
            else
              expect('for')
              count = expression
              start = expression if accept('from')
            end
            expect(')')
            return { kind: :call, name: name, args: count ? [arg, start, count] : [arg, start] }
          elsif !quoted && args.length == 1 && name == 'overlay' && accept('placing')
            replacement = expression
            expect('from')
            start = expression
            count = accept('for') ? expression : nil
            expect(')')
            return { kind: :call, name: name, args: count ? [arg, replacement, start, count] : [arg, replacement, start] }
          end
          break unless accept(',')
          reject('42601', 'VARIADIC argument must be last') if variadic
        end
        if !record && !table && accept('order')
          syntax('ORDER BY cannot follow aggregate *') if args.any? { |arg| arg[:kind] == :star }
          expect('by')
          order = separated { order_term }
        end
      end
      expect(')')
      if record
        return { kind: :row, args: args }
      end
      result = { kind: :call, name: name, args: args, distinct: distinct }
      result[:arg_names] = names if names.any?
      result[:variadic] = true if variadic
      result[:order_by] = order unless order.empty?
      return result if table
      if at?('within')
        syntax('WITHIN GROUP cannot combine with argument ORDER BY') unless order.empty?
        semantic('42601', 'WITHIN GROUP cannot combine with DISTINCT') if distinct
        advance
        expect('group')
        expect('(')
        expect('order')
        expect('by')
        result[:within_group] = separated { order_term }
        expect(')')
      end
      if accept('filter')
        expect('(')
        expect('where')
        result[:filter] = expression
        expect(')')
      end
      if accept('over')
        if accept('(')
          result[:over] = window_definition
          expect(')')
        else
          result[:over] = identifier
        end
      end
      if !quoted && name == 'grouping'
        semantic('42601', 'invalid arguments for GROUPING') if args.empty? || args.any? { |arg| arg[:kind] == :star }
        semantic('42601', 'invalid modifier for GROUPING') if distinct || variadic || names.any? || result[:filter] || result[:over] || result[:within_group] || !order.empty?
      end
      result
    end

    # COALESCE, GREATEST, LEAST and NULLIF are grammar, not functions: they take expressions only.
    def keyword_call(name)
      args = if name == 'nullif'
               first = expression
               expect(',')
               [first, expression]
             else
               separated { expression }
             end
      expect(')')
      syntax("#{name.upcase} is not a function") if %w[within filter over].any? { |word| at?(word) }
      { kind: :call, name: name, args: args, distinct: false }
    end

    # The type of a column's SET TYPE, with its canonical text.
    def written_type_name
      start = @index
      type, modifier = type_name
      { type: type, type_mod: modifier, type_text: DefinitionText.render(@tokens[start...@index]) }
    end

    # `record` names no type that a cast can produce (json-table.md §1).
    def cast_type
      start = @index
      type, modifier = type_name
      if type.delete_suffix('[]') == 'record'
        raise Error.new('42704', "type \"#{type}\" does not exist", position: @places && @places[start])
      end
      [type, modifier]
    end

    def type_name
      quoted = current.kind == :identifier
      name = identifier
      if !quoted && name == 'double' && accept('precision')
        name = 'double precision'
      elsif !quoted && name == 'character' && accept('varying')
        name = 'character varying'
      end
      if !quoted && name == 'national' && (at?('char') || at?('character'))
        advance
        name = 'nchar'
      end
      bare_char = false
      if !quoted && %w[char character nchar].include?(name)
        if accept('varying')
          name = 'character varying'
        else
          name = 'bpchar'
          bare_char = true
        end
      end
      modifier = nil
      if accept('(')
        modifier = modifier_list(name)
        semantic('42601', "#{name} takes exactly one type modifier (a length)") if modifier[:scale] && ['text', 'bpchar', 'varchar', 'character varying'].include?(name)
      end
      # bare char / character / nchar means length 1 in every type position (bpchar.md §1)
      modifier = { precision: 1, scale: nil } if bare_char && modifier.nil?
      if %w[timestamp time].include?(name) && (at?('with') || at?('without')) && at?('time', 1) && at?('zone', 2)
        zone = advance.value
        @index += 2
        name = "#{name} #{zone} time zone"
      end
      syntax('no interval qualifier follows a precision') if name == 'interval' && modifier && interval_field?
      modifier = (modifier || {}).merge(interval_modifier) if name == 'interval' && interval_field?
      reject_timetz(name, quoted)
      name = TYPE_ALIASES.fetch(name, name)
      if accept('array')
        array_bound(required: true) if accept('[')
        name += '[]'
      elsif at?('[')
        array_bound(required: false) while accept('[')
        name += '[]'
      end
      [name, modifier]
    end

    def array_bound(required:)
      if required || !at?(']')
        syntax('invalid array bound') unless current.kind == :integer && current.value.between?(0, 2_147_483_647)
        advance
      end
      expect(']')
    end

    # time with time zone is not a jed type (time.md): every spelling is 0A000.
    def reject_timetz(name, quoted = false)
      return if quoted
      reject('0A000', 'type time with time zone is not supported') if ['time with time zone', 'timetz'].include?(name)
    end

    def interval_field?
      %w[year month day hour minute second].any? { |word| at?(word) }
    end

    INTERVAL_RANGES = { 'year' => %w[month], 'day' => %w[hour minute second], 'hour' => %w[minute second], 'minute' => %w[second] }.freeze

    def interval_modifier
      first = identifier
      last = nil
      if accept('to')
        syntax('invalid interval field range') unless INTERVAL_RANGES.fetch(first, []).any? { |word| at?(word) }
        last = identifier
      end
      precision = nil
      syntax('only SECOND takes a precision') if at?('(') && (last || first) != 'second'
      if accept('(')
        precision = signed_integer
        expect(')')
      end
      { fields: last ? "#{first} to #{last}" : first, precision: precision }
    end

    MAX_TYPE_MODIFIERS = 32

    def builtin_type_word?(name)
      TYPE_ALIASES.key?(name) || Types::BUILTIN_NAMES.include?(name) || name == 'record'
    end

    # The modifier list after '(' (grammar.md §6). A built-in type keeps the
    # precision and scale it understands; any other type keeps every argument
    # in :args, an identifier as a String.
    UNSIGNED_MODIFIERS = %w[time timestamp timestamptz interval text varchar bpchar].push('character varying').freeze

    def modifier_list(name)
      args = [modifier_argument(name)]
      while accept(',')
        if args.length == MAX_TYPE_MODIFIERS
          raise Error.new('54000', "too many type modifiers (maximum #{MAX_TYPE_MODIFIERS})")
        end
        args << modifier_argument(name)
      end
      expect(')')
      return { args: args } unless builtin_type_word?(name)
      semantic('42601', "type #{name} takes at most two type modifiers") if args.length > 2
      semantic('42601', "type #{name} takes one precision") if args.length > 1 && %w[time timestamp timestamptz interval].include?(name)
      semantic('42601', "a modifier of type #{name} must not be negative") if args[0].negative? && UNSIGNED_MODIFIERS.include?(name)
      { precision: args[0], scale: args[1] }
    end

    # A type modifier argument: an integer, optionally with a leading '-' (grammar.md §14), or for a
    # type that is not built in an identifier; a '+' is not a simple constant.
    def modifier_argument(name)
      return identifier if identifier_token? && !builtin_type_word?(name)
      Types.check_integer(typmod_integer)
    end

    def typmod_integer
      syntax('type modifiers must be simple constants or identifiers') if at?('+')
      signed_integer
    end

    def signed_integer
      negative = accept('-')
      syntax('expected integer') unless current.kind == :integer
      value = advance.value
      negative ? -value : value
    end

    def create_statement
      expect('create')
      # OR REPLACE and MATERIALIZED are words of the statements that take them, and names elsewhere.
      if at?('or')
        offset = at?('temp', 2) || at?('temporary', 2) ? 3 : 2
        syntax('expected CREATE OR REPLACE FUNCTION, AGGREGATE or VIEW') unless at?('replace', 1) && %w[function aggregate view recursive].any? { |word| at?(word, offset) }
      end
      syntax('expected VIEW after MATERIALIZED') if at?('materialized') && !at?('view', 1)
      replace = false
      if accept('or')
        expect('replace')
        replace = true
      end
      if at?('aggregate')
        raise Error.new('0A000', 'CREATE OR REPLACE AGGREGATE is not supported', position: @places && @places[@index - 2]) if replace
        advance
        return create_aggregate_statement
      end
      return cast_statement(false) if !replace && accept('cast')
      return create_operator_statement if !replace && accept('operator')
      return create_function_statement(replace) if accept('function')
      temporary = accept('temp') || accept('temporary')
      if accept('unlogged')
        reject('0A000', at?('materialized') ? 'materialized views cannot be unlogged' : 'UNLOGGED tables are not supported')
      end
      unique = accept('unique')
      syntax('expected VIEW after RECURSIVE') if at?('recursive') && !at?('view', 1)
      recursive = accept('recursive')
      if at?('materialized')
        syntax('expected TABLE, INDEX, SEQUENCE, TYPE or VIEW') if replace || temporary || unique || recursive
        advance
        return create_materialized_view
      end
      # Each modifier belongs to the objects that take it (grammar.ebnf).
      allowed = unique ? %w[index] : temporary ? %w[table view] : nil
      syntax("expected #{allowed.map(&:upcase).join(' or ')}") if allowed && allowed.none? { |word| at?(word) }
      if accept('table')
        create_table(temporary)
      elsif accept('index')
        create_index(unique)
      elsif accept('sequence')
        skip = if_not_exists
        name = identifier
        options = sequence_options
        semantic('42601', 'SEQUENCE NAME is only allowed in an identity definition') if options.key?(:name)
        { kind: :create_sequence, name: name, if_not_exists: skip, options: options }
      elsif accept('type')
        name = identifier
        expect('as')
        expect('(')
        fields = separated do
          field = identifier
          type, modifier = type_name
          nullable = true
          if accept('not')
            expect('null')
            nullable = false
          end
          { name: field, type: type, type_mod: modifier, nullable: nullable }
        end
        expect(')')
        { kind: :create_type, name: name, fields: fields }
      elsif accept('view')
        skip = !replace && if_not_exists
        name, database = qualified_name
        columns = at?('(') ? name_list : nil
        syntax('recursive view requires a column list') if recursive && !columns
        options = accept('with') ? option_list : {}
        expect('as')
        start = @index
        body = definition_query(%w[check option], [%w[local], %w[cascaded]])
        definition = DefinitionText.render(@tokens[start...@index])
        definition_places = @places[start..@index] if @places
        check = nil
        if accept('with')
          check = accept('local') ? :local : (accept('cascaded'); :cascaded)
          expect('check')
          expect('option')
        end
        { kind: :create_view, name: name, database: database, columns: columns, query: body, definition: SourcePosition.mark(definition, nil, tokens: definition_places),
          temporary: temporary, replace: replace, recursive: recursive, if_not_exists: skip,
          options: options, check_option: check }
      else
        syntax('expected TABLE, INDEX, SEQUENCE, TYPE or VIEW')
      end
    end

    # CREATE MATERIALIZED VIEW [IF NOT EXISTS] name [(cols)] AS query [WITH [NO] DATA]
    # (materialized-views.md §1).
    def create_materialized_view
      expect('view')
      skip = if_not_exists
      name, database = qualified_name
      columns = at?('(') ? name_list : nil
      syntax('storage parameters are not supported') if at?('with') || at?('using') || at?('tablespace')
      expect('as')
      start = @index
      body = definition_query(%w[data], [%w[no]])
      definition = DefinitionText.render(@tokens[start...@index])
      definition_places = @places[start..@index] if @places
      with_data = true
      if accept('with')
        with_data = !accept('no')
        expect('data')
      end
      { kind: :create_matview, name: name, database: database, columns: columns, query: body, definition: SourcePosition.mark(definition, nil, tokens: definition_places),
        if_not_exists: skip, with_no_data: !with_data }
    end

    # The query of a statement that may end with a clause WITH [option] words. That WITH is no alias
    # of the query's last relation.
    def definition_query(words, options)
      finish = (@index...@tokens.length).find { |index| @tokens[index].kind == :eof || @tokens[index].kind == :symbol && @tokens[index].value == ';' }
      @ending_clause = [[], *options].map { |option| ['with', *option, *words] }.filter_map do |clause|
        start = finish - clause.length
        start if start > @index && clause.each_with_index.all? { |word, offset| @tokens[start + offset].kind == :word && @tokens[start + offset].value == word }
      end.first
      at?('with') ? with_statement : query
    ensure
      @ending_clause = nil
    end

    # REFRESH MATERIALIZED VIEW [CONCURRENTLY] name [WITH [NO] DATA]
    def refresh_statement
      expect('refresh')
      expect('materialized')
      expect('view')
      concurrently = accept('concurrently')
      name, database = qualified_name
      with_data = true
      if accept('with')
        with_data = !accept('no')
        expect('data')
      end
      { kind: :refresh_matview, name: name, database: database, concurrently: concurrently, with_no_data: !with_data }
    end

    # The renamed columns of CREATE TABLE ... AS: names only, before AS or ON COMMIT.
    def table_names_ahead?
      offset = 1
      while identifier_token?(offset)
        return at?('as', offset + 2) || at?('on', offset + 2) if at?(')', offset + 1)
        return false unless at?(',', offset + 1)
        offset += 2
      end
      false
    end

    def create_table(temporary)
      skip = if_not_exists
      name, database = qualified_name
      result = { kind: :create_table, name: name, database: database, temporary: temporary,
                 if_not_exists: skip, columns: [], constraints: [] }
      if at?('(')
        if table_names_ahead?
          result[:column_names] = name_list
        else
          expect('(')
          separated do
            if table_constraint_start? && !(at?('constraint') && at?('primary', 2))
              result[:constraints] << table_constraint
            else
              result[:columns] << column_definition
            end
          end
          expect(')')
        end
      end
      result[:on_commit] = on_commit if at?('on')
      if accept('as')
        result[:query] = definition_query(%w[data], [%w[no]])
        result[:with_data] = true
        if accept('with')
          result[:with_data] = !accept('no')
          result[:with_no_data] = !result[:with_data]
          expect('data')
        end
      elsif result[:columns].empty?
        syntax('expected table definition or AS query')
      end
      result
    end

    def on_commit
      expect('on')
      expect('commit')
      return :drop if accept('drop')
      action = accept('delete') ? :delete_rows : (expect('preserve'); :preserve_rows)
      expect('rows')
      action
    end

    def table_constraint_start?
      (at?('constraint') && identifier_token?(1) && %w[primary unique check foreign exclude].any? { |word| at?(word, 2) }) || (at?('primary') && at?('key', 1)) ||
        (at?('foreign') && at?('key', 1)) ||
        (at?('check') && at?('(', 1)) || (at?('unique') && at?('(', 1)) ||
        (at?('exclude') && (at?('using', 1) || at?('(', 1)))
    end

    def table_constraint
      definition_order = @index
      name = accept('constraint') ? identifier : nil
      result = if accept('primary')
                 expect('key')
                 { kind: :primary_key, columns: name_list }
               elsif accept('unique')
                 { kind: :unique, columns: name_list }
               elsif accept('check')
                 expect('(')
                 expr = written { expression }
                 expect(')')
                 { kind: :check, expr: expr }
               elsif accept('foreign')
                 expect('key')
                 columns = name_list
                 references.merge(kind: :foreign_key, columns: columns)
               elsif accept('exclude')
                 method = accept('using') ? identifier : 'btree'
                 expect('(')
                 elements = separated do
                   start = @index
                   column = placed({ kind: :column, name: identifier }, start)
                   opclass = identifier if identifier_token? && !at?('with')
                   expect('with')
                   { expr: column, op: advance.value, opclass: opclass }
                 end
                 expect(')')
                 predicate = nil
                 if accept('where')
                   expect('(')
                   predicate = written { expression }
                   expect(')')
                 end
                 { kind: :exclude, method: method, elements: elements, where: predicate }
               else
                 syntax('expected table constraint')
               end
      result[:name] = name
      result[:definition_order] = definition_order
      result
    end

    def column_definition
      name = identifier
      column_type = @index
      type, modifier = type_name
      column = placed({ name: name, type: type, type_mod: modifier, nullable: true, primary_key: false,
                        constraints: [] }, column_type)
      loop do
        definition_order = @index
        if at?('constraint')
          # Only these constraints take a name (grammar.ebnf column_constraint).
          break unless %w[check unique references].any? { |word| at?(word, 2) }
          advance
          constraint_name = identifier
        else
          constraint_name = nil
        end
        if accept('primary')
          expect('key')
          column[:primary_key] = true
          column[:nullable] = false
        elsif accept('not')
          expect('null')
          column[:nullable] = false
        elsif accept('default')
          generation_conflict(column, 'both default and generation expression') if column[:generated]
          semantic('42601', 'multiple defaults or identity clauses') if column[:default] || column[:identity] || %w[smallserial serial bigserial serial2 serial4 serial8].include?(type)
          column[:default] = written { expression }
        elsif accept('unique')
          column[:constraints] << { kind: :unique, columns: [name], name: constraint_name, definition_order: definition_order }
        elsif accept('check')
          expect('(')
          column[:constraints] << { kind: :check, expr: written { expression }, name: constraint_name, definition_order: definition_order }
          expect(')')
        elsif at?('references')
          column[:constraints] << references.merge(kind: :foreign_key, columns: [name], name: constraint_name, definition_order: definition_order)
        elsif accept('collate')
          column[:collation] = collation_name
        elsif at?('generated') && generation_clause?
          generation_definition(column)
        elsif accept('generated')
          generation_conflict(column, 'both identity and generation expression') if column[:generated]
          semantic('42601', 'multiple defaults or identity clauses') if column[:identity] || column[:default] || %w[smallserial serial bigserial serial2 serial4 serial8].include?(type)
          column[:identity] = identity_definition
        else
          break
        end
      end
      column
    end

    # An aggregate, window call or subquery in the BETWEEN subject is two of them, each run
    # and charged as in the written-out `x >= lo AND x <= hi` (grammar.md §21), so
    # it is written out here, where they are collected from the tree.
    def between_node(left, low, high, negated, at)
      return { kind: :between, expr: left, low: low, high: high, negated: negated } unless repeated_subject?(left)
      body = placed({ kind: :binary, op: 'and', left: placed({ kind: :binary, op: '>=', left: left, right: low }, at),
                      right: placed({ kind: :binary, op: '<=', left: Marshal.load(Marshal.dump(left)), right: high }, at) }, at)
      negated ? { kind: :unary, op: 'not', expr: body } : body
    end

    # The same for the subject of IN: `x = a OR x = b`.
    def in_list_node(left, values, negated, at)
      return { kind: :in, expr: left, values: values, negated: negated } unless values.length > 1 && repeated_subject?(left)
      equalities = values.each_with_index.map do |value, index|
        subject = index.zero? ? left : Marshal.load(Marshal.dump(left))
        placed({ kind: :binary, op: '=', left: subject, right: value }, at)
      end
      body = equalities.reduce { |chain, equality| placed({ kind: :binary, op: 'or', left: chain, right: equality }, at) }
      negated ? { kind: :unary, op: 'not', expr: body } : body
    end

    def repeated_subject?(node)
      case node
      when Array then node.any? { |child| repeated_subject?(child) }
      when Hash
        return true if node[:query]
        return true if node[:kind] == :call && (node[:over] || Functions.aggregate_call?(node))
        node.each_value.any? { |child| repeated_subject?(child) }
      else false
      end
    end

    # GENERATED { ALWAYS | BY DEFAULT } AS ( expr ) [ STORED | VIRTUAL ]
    # (generated-columns.md §1); GENERATED ... AS IDENTITY is the identity form.
    def generation_clause?
      offset = at?('always', 1) ? 2 : (at?('by', 1) && at?('default', 2) ? 3 : nil)
      offset && at?('as', offset) && at?('(', offset + 1)
    end

    def generation_definition(column)
      expect('generated')
      always = accept('always')
      unless always
        expect('by')
        expect('default')
      end
      expect('as')
      raise Error.new('42601', 'for a generated column, GENERATED ALWAYS must be specified') unless always
      expect('(')
      expr = written { expression }
      expect(')')
      generation_conflict(column, 'multiple generation clauses specified') if column[:generated]
      generation_conflict(column, 'both default and generation expression') if column[:default]
      generation_conflict(column, 'both identity and generation expression') if column[:identity]
      # The bare form is VIRTUAL, PostgreSQL 18's default (generated-columns.md §1).
      stored = accept('stored')
      accept('virtual') unless stored
      column[:generated] = expr
      column[:virtual] = true unless stored
    end

    def generation_conflict(column, message)
      raise Error.new('42601', "#{message} specified for column \"#{column[:name]}\"")
    end

    def references
      expect('references')
      table, database = qualified_name
      result = { table: table, database: database, ref_columns: at?('(') ? name_list : nil,
                 match: :simple, on_delete: :no_action, on_update: :no_action }
      if accept('match')
        result[:match] = identifier.to_sym
        reject('42601', 'expected FULL, PARTIAL or SIMPLE') unless %i[full partial simple].include?(result[:match])
        reject('0A000', 'MATCH PARTIAL is not implemented') if result[:match] == :partial
      end
      while accept('on')
        action = identifier
        reject('42601', 'expected UPDATE or DELETE') unless %w[update delete].include?(action)
        behavior = if accept('no')
                     expect('action')
                     :no_action
                   elsif accept('set')
                     accept('null') ? :set_null : (expect('default'); :set_default)
                   else
                     identifier.to_sym
                   end
        result["on_#{action}".to_sym] = behavior
      end
      result
    end

    def identity_definition
      mode = if accept('always')
               :always
             else
               expect('by')
               expect('default')
               :by_default
             end
      expect('as')
      expect('identity')
      options = {}
      if accept('(')
        options = sequence_options
        expect(')')
      end
      { mode: mode, options: options }
    end

    # A parenthesized expression, a function call or a column (indexes.md §1).
    def index_expression
      if accept('(')
        value = written { expression }
        expect(')')
      elsif at?('(', 1)
        value = written { primary }
      else
        value = { kind: :column, name: identifier }
      end
      value[:kind] == :column ? {}.merge(value) : value
    end

    def create_index(unique)
      skip = if_not_exists
      # ON is not reserved: only `ON word (` or `ON word USING` is the unnamed form (grammar.md §30).
      name = at?('on') && identifier_token?(1) && (at?('(', 2) || at?('using', 2)) && !skip ? nil : identifier
      expect('on')
      table, database = qualified_name
      method = accept('using') ? identifier : 'btree'
      expect('(')
      elements = separated do
        expr = index_expression
        opclass = identifier if identifier_token? && !%w[asc desc nulls].any? { |word| at?(word) }
        direction_explicit = at?('desc') || at?('asc')
        direction = accept('desc') ? :desc : (accept('asc'); :asc)
        nulls = nil
        nulls = accept('first') ? :first : (expect('last'); :last) if accept('nulls')
        element = { expr: expr, direction: direction, direction_explicit: direction_explicit, nulls: nulls }
        element[:opclass] = opclass if opclass
        element
      end
      expect(')')
      where = accept('where') ? written { expression } : nil
      { kind: :create_index, name: name, table: table, database: database, unique: unique,
        if_not_exists: skip, method: method, elements: elements, columns: elements.map { |item| item[:expr][:name] },
        where: where }
    end

    # RESTART belongs to the ALTER forms only (sequences.md §15).
    def sequence_options(restart: false, limit: nil)
      options = {}
      until options.length == limit
        break if at?('restart') && !restart
        key = { 'as' => :type, 'sequence' => :name }[current.value]
        key ||= token(1).value.to_sym if at?('no') && token(1).kind == :word
        key ||= current.value.to_sym if %w[increment minvalue maxvalue start restart cache cycle].include?(current.value)
        syntax('duplicate sequence option') if key && options.key?(key)
        if accept('as')
          options[:type], = type_name
        elsif accept('increment')
          accept('by')
          options[:increment] = signed_integer
        elsif accept('minvalue')
          options[:minvalue] = signed_integer
        elsif accept('maxvalue')
          options[:maxvalue] = signed_integer
        elsif accept('start')
          accept('with')
          options[:start] = signed_integer
        elsif accept('restart')
          options[:restart] = accept('with') || current.kind == :integer || at?('-') || at?('+') ? signed_integer : true
        elsif accept('cache')
          options[:cache] = signed_integer
        elsif accept('cycle')
          options[:cycle] = true
        elsif accept('no')
          syntax('expected MINVALUE, MAXVALUE or CYCLE') unless current.kind == :word
          key = identifier
          reject('42601', 'expected MINVALUE, MAXVALUE or CYCLE') unless %w[minvalue maxvalue cycle].include?(key)
          options[key.to_sym] = key == 'cycle' ? false : nil
        elsif accept('sequence')
          expect('name')
          options[:name] = identifier
        else
          break
        end
      end
      options
    end

    def option_list
      expect('(')
      options = {}
      separated do
        name = identifier
        semantic('22023', 'option specified more than once') if options.key?(name)
        value = true
        if accept('=')
          syntax('expected an option value') unless %i[integer string word identifier decimal].include?(current.kind) || at?('-')
          value = current.kind == :integer || at?('-') ? signed_integer : advance.value
        end
        options[name] = value
      end
      expect(')')
      options
    end

    ALTER_OBJECTS = %w[table view sequence type domain function operator aggregate].freeze
    DROP_OBJECTS = %w[table index view sequence type domain function operator aggregate cast].freeze

    def drop_statement
      expect('drop')
      syntax('expected TABLE, INDEX, VIEW, SEQUENCE or TYPE') unless DROP_OBJECTS.any? { |word| at?(word) } || at?('materialized') && at?('view', 1)
      return drop_aggregate_statement if accept('aggregate')
      return drop_operator_statement if accept('operator')
      return cast_statement(true) if accept('cast')
      return drop_function_statement if accept('function')
      object = identifier
      if object == 'materialized'
        expect('view')
        object = 'matview'
      end
      skip = if_exists
      targets = separated do
        name, database = %w[index view matview].include?(object) ? qualified_name : identifier
        syntax('DROP TYPE takes one name') if object == 'type' && at?(',')
        { name: name, database: database, object: object.to_sym }
      end
      cascade = accept('cascade')
      accept('restrict') unless cascade
      { kind: "drop_#{object}".to_sym, name: targets.first[:name], database: targets.first[:database],
        names: targets.map { |target| target[:name] }, targets: targets, if_exists: skip, cascade: cascade }
    end

    def alter_statement
      syntax('expected an object to ALTER') unless ALTER_OBJECTS.any? { |word| at?(word, 1) } || at?('materialized', 1) && at?('view', 2)
      expect('alter')
      reject('0A000', 'ALTER OPERATOR is not supported') if at?('operator')
      reject('0A000', 'ALTER AGGREGATE is not supported') if at?('aggregate')
      return alter_function_statement if accept('function')
      object = identifier
      if object == 'materialized'
        expect('view')
        object = 'matview'
      end
      skip = if_exists
      name, database = object == 'sequence' ? identifier : qualified_name
      result = { kind: "alter_#{object}".to_sym, name: name, table: name, database: database, if_exists: skip }
      if accept('rename')
        if accept('to')
          return result.merge(action: :rename, new_name: identifier)
        end
        constraint = accept('constraint')
        accept('column') unless constraint
        old = identifier
        expect('to')
        return result.merge(action: constraint ? :rename_constraint : :rename_column, column: old, new_name: identifier)
      end
      if object == 'sequence'
        unsupported('this ALTER SEQUENCE action is not supported') if %w[owned owner set].any? { |word| at?(word) }
        options = sequence_options(restart: true)
        semantic('42601', 'SEQUENCE NAME is only allowed in an identity definition') if options.key?(:name)
        syntax('expected a sequence option') if options.empty?
        return result.merge(options: options)
      end
      # The other ALTER MATERIALIZED VIEW actions change objects jed does not
      # have (materialized-views.md §9).
      unsupported('this ALTER MATERIALIZED VIEW action is not supported') if object == 'matview'
      syntax('expected TABLE, VIEW or SEQUENCE') unless %w[table view].include?(object)
      result[:actions] = separated do
        unsupported('ALTER OWNER and SET SCHEMA are not supported') if at?('owner') || at?('set') && at?('schema', 1)
        if accept('add')
          if table_constraint_start?
            { kind: :add_constraint, constraint: table_constraint }
          else
            accept('column')
            absent = if_not_exists
            { kind: :add_column, column: column_definition, if_not_exists: absent }
          end
        elsif accept('drop')
          if accept('constraint')
            absent = if_exists
            target = identifier
            cascade = accept('cascade')
            accept('restrict') unless cascade
            { kind: :drop_constraint, name: target, if_exists: absent, cascade: cascade }
          elsif accept('primary')
            expect('key')
            cascade = accept('cascade')
            accept('restrict') unless cascade
            { kind: :drop_primary_key, cascade: cascade }
          else
            accept('column')
            absent = if_exists
            target = identifier
            cascade = accept('cascade')
            accept('restrict') unless cascade
            { kind: :drop_column, column: target, if_exists: absent, cascade: cascade }
          end
        elsif accept('alter')
          accept('column')
          target = identifier
          action = alter_column_action.merge(column: target)
          if at?('set') || at?('restart')
            actions = [action]
            seen = identity_option_keys(action)
            while at?('set') || at?('restart')
              option = at?('set') && !at?('generated', 1) ? @index + 1 : @index
              actions << alter_column_action.merge(column: target)
              keys = identity_option_keys(actions.last)
              if keys.any? { |key| seen.include?(key) }
                raise Error.new('42601', 'duplicate identity option', position: @places && @places[option])
              end
              seen += keys
            end
            { kind: :alter_identity, column: target, actions: actions }
          else
            action
          end
        elsif accept('set')
          { kind: :set_options, options: option_list }
        elsif accept('reset')
          { kind: :reset_options, options: name_list }
        else
          syntax('expected ALTER action')
        end
      end
      result
    end

    def identity_option_keys(action)
      action[:kind] == :set_generated ? [:generated] : (action[:options] || {}).keys
    end

    def alter_column_action
      if accept('set')
        if accept('default')
          { kind: :set_default, expr: written { expression } }
        elsif accept('not')
          expect('null')
          { kind: :set_not_null }
        elsif accept('data')
          expect('type')
          { kind: :set_type, **written_type_name, using: accept('using') ? expression : nil }
        elsif accept('expression')
          expect('as')
          expect('(')
          expr = written { expression }
          expect(')')
          { kind: :set_expression, expr: expr }
        elsif accept('generated')
          mode = accept('always') ? :always : (expect('by'); expect('default'); :by_default)
          { kind: :set_generated, mode: mode }
        else
          syntax('invalid identity sequence option') if %w[as restart sequence owned].any? { |word| at?(word) }
          options = sequence_options(limit: 1)
          syntax('invalid identity sequence option') if options.empty? || (options.keys & %i[type name]).any?
          { kind: :set_identity_options, options: options }
        end
      elsif accept('drop')
        if accept('default')
          { kind: :drop_default }
        elsif accept('not')
          expect('null')
          { kind: :drop_not_null }
        elsif accept('identity')
          { kind: :drop_identity, if_exists: if_exists }
        elsif accept('expression')
          { kind: :drop_expression, if_exists: if_exists }
        else
          syntax('expected DEFAULT, NOT NULL or IDENTITY')
        end
      elsif accept('type')
        { kind: :set_type, **written_type_name, using: accept('using') ? expression : nil }
      elsif accept('add')
        expect('generated')
        { kind: :add_identity, identity: identity_definition }
      elsif accept('restart')
        value = accept('with') || current.kind == :integer || at?('-') || at?('+') ? signed_integer : true
        { kind: :set_identity_options, options: { restart: value } }
      else
        syntax('expected column alteration')
      end
    end

    def insert_statement
      expect('insert')
      expect('into')
      target = @index
      table, database = qualified_name
      table_alias = accept('as') ? identifier : nil
      columns = at?('(') && (!query_start?(1) || (identifier_token?(1) && (at?(',', 2) || at?(')', 2)))) ? name_list : nil
      overriding = nil
      if accept('overriding')
        overriding = identifier
        expect('value')
      end
      result = { kind: :insert, table: table, database: database, alias: table_alias,
                 columns: columns, overriding: overriding }
      if at?('default')
        syntax('DEFAULT VALUES takes no column list or OVERRIDING clause') if columns || overriding
        advance
        expect('values')
        result[:rows] = [[]]
        result[:default_values] = true
      else
        source = @index
        source += 1 while at?('(', source - @index)
        @insert_source = at?('values', source - @index)
        body = at?('with') ? with_statement : query
        if body[:kind] == :values && (body[:order_by] || []).empty? && !body[:limit] && !body[:offset] && !body[:with]
          result[:rows] = body[:rows]
        else
          reject_default_slots(body)
          result[:query] = body
        end
      end
      if accept('on')
        expect('conflict')
        conflict = {}
        if at?('(')
          expect('(')
          conflict[:elements] = separated do
            expr = index_expression
            expr = { kind: :collate, expr: expr, name: collation_name } if accept('collate')
            expr = expr.merge(opclass: identifier) if identifier_token? && !%w[asc desc nulls].include?(current.value)
            expr = expr.merge(direction: advance.value) if at?('asc') || at?('desc')
            if accept('nulls')
              syntax('expected FIRST or LAST') unless at?('first') || at?('last')
              expr = expr.merge(nulls: advance.value)
            end
            expr
          end
          expect(')')
          conflict[:columns] = conflict[:elements].map { |expr| expr[:name] }
          conflict[:predicate] = expression if accept('where')
        elsif accept('on')
          expect('constraint')
          conflict[:constraint] = identifier
        end
        expect('do')
        if accept('nothing')
          conflict[:action] = :nothing
        else
          expect('update')
          expect('set')
          conflict[:action] = :update
          conflict[:assignments] = assignments
          conflict[:where] = expression if accept('where')
        end
        result[:on_conflict] = conflict
      end
      parse_returning(result)
      placed(result, target)
    end

    # DEFAULT stands for a column only in the VALUES of the INSERT itself.
    def reject_default_slots(node)
      return node[:left] && [node[:left], node[:right]].each { |arm| reject_default_slots(arm) } unless node[:kind] == :values
      slot = node[:rows].flatten(1).find { |value| value[:kind] == :default }
      raise Error.new('42601', 'DEFAULT is only allowed in an INSERT VALUES slot', position: SourcePosition.of(slot)) if slot
    end

    def assignments
      separated do
        start = @index
        column = identifier
        fields = []
        fields << identifier while accept('.')
        expect('=')
        value = { column: column, expr: value_slot }
        value[:field] = fields.first unless fields.empty?
        placed(value, start)
      end
    end

    def target_alias(clause = nil)
      return identifier if accept('as')
      identifier if alias_available?(RELATION_STOPS) && !(clause && at?(clause) && current.kind == :word)
    end

    def update_statement
      expect('update')
      target = @index
      table, database = qualified_name
      table_alias = target_alias('set')
      expect('set')
      result = placed({ kind: :update, table: table, database: database, alias: table_alias, assignments: assignments }, target)
      return joined_write(result) if accept('from')
      result[:where] = expression if accept('where')
      parse_returning(result)
      result
    end

    def delete_statement
      expect('delete')
      expect('from')
      target = @index
      table, database = qualified_name
      table_alias = target_alias
      result = placed({ kind: :delete, table: table, database: database, alias: table_alias }, target)
      return joined_write(result) if accept('using')
      result[:where] = expression if accept('where')
      parse_returning(result)
      result
    end

    def parse_returning(result)
      return unless accept('returning')
      if at?('with') && at?('(', 1) && %w[old new].include?(token(2).value) && at?('as', 3)
        advance
        expect('(')
        result[:returning_aliases] = {}
        separated do
          kind = identifier
          reject('42601', 'expected OLD or NEW') unless %w[old new].include?(kind)
          reject('42601', "#{kind.upcase} cannot be specified multiple times") if result[:returning_aliases].key?(kind.to_sym)
          expect('as')
          name = identifier
          semantic('42712', 'duplicate RETURNING relation alias') if result[:returning_aliases].value?(name)
          result[:returning_aliases][kind.to_sym] = name
        end
        expect(')')
      end
      result[:returning] = select_items
    end

    def json_special(name)
      context = expression
      format = json_format
      if name == 'json'
        unique = nil
        if unique_keys_clause?
          advance
          unique = @tokens[@index - 1].value == 'with'
          expect('unique')
          accept('keys')
        end
        expect(')')
        return { kind: :json_constructor, expr: context, format_json: format, unique: unique }
      end
      expect(',')
      path = expression
      path_name = name == 'json_table' && accept('as') ? identifier : nil
      passing = json_passing
      result = { kind: name.to_sym, context: context, path: path, path_name: path_name,
                 format_json: format, passing: passing }
      if name == 'json_table'
        expect('columns')
        result[:columns] = json_table_columns
      else
        if name != 'json_exists' && accept('returning')
          result[:returning], result[:type_mod] = type_name
          syntax('RETURNING takes no array type') if result[:returning].end_with?('[]')
          json_format
        end
        result.merge!(json_wrapper) if name == 'json_query'
        result.merge!(json_behaviors)
      end
      expect(')')
      result
    end

    def json_format
      return nil unless accept('format')
      expect('json')
      return true unless accept('encoding')
      encoding = identifier
      reject('22023', 'unrecognized JSON encoding') unless %w[utf8 utf16 utf32].include?(encoding.downcase)
      encoding
    end

    def json_passing
      return [] unless accept('passing')
      separated do
        expr = expression
        format = json_format
        expect('as')
        { name: identifier, expr: expr, format_json: format }
      end
    end

    def json_wrapper
      result = { wrapper: :without, keep_quotes: true }
      if accept('with')
        result[:wrapper] = accept('conditional') ? :conditional : (accept('unconditional'); :unconditional)
        accept('array')
        expect('wrapper')
      elsif accept('without')
        accept('array')
        expect('wrapper')
      end
      if accept('keep') || accept('omit')
        result[:keep_quotes] = @tokens[@index - 1].value == 'keep'
        expect('quotes')
        if accept('on')
          expect('scalar')
          expect('string')
        end
      end
      result
    end

    def json_behaviors
      result = {}
      while %w[error null true false unknown empty default].any? { |word| at?(word) }
        kind = advance.value.to_sym
        value = nil
        if kind == :default
          value = expression
        elsif kind == :empty
          kind = accept('object') ? :empty_object : (accept('array'); :empty_array)
        end
        expect('on')
        target = identifier
        syntax('expected EMPTY or ERROR') unless %w[empty error].include?(target)
        key = "on_#{target}".to_sym
        syntax('duplicate JSON behavior') if result.key?(key)
        result[key] = { kind: kind, default: value }
      end
      result
    end

    def json_table_columns
      nested do
        expect('(')
        columns = separated do
          if accept('nested')
            accept('path')
            syntax('expected JSON path string') unless current.kind == :string
            path = advance.value
            name = accept('as') ? identifier : nil
            expect('columns')
            { kind: :nested, path: path, name: name, columns: json_table_columns }
          else
            name = identifier
            if accept('for')
              expect('ordinality')
              { kind: :ordinality, name: name }
            else
              type, modifier = type_name
              exists = accept('exists')
              format = json_format
              path = nil
              if accept('path')
                syntax('expected JSON path string') unless current.kind == :string
                path = advance.value
              end
              { kind: exists ? :exists : :regular, name: name, type: type, type_mod: modifier,
                format_json: format, path: path, **json_wrapper, **json_behaviors }
            end
          end
        end
        expect(')')
        columns
      end
    end
  end
end
