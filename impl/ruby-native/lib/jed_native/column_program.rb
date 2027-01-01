# frozen_string_literal: true

module JedNative
  # Compiles a block over one base table into a method that runs over typed columns (column_batch.rb),
  # one run of at most 256 rows per call: its filter, then its projection, its whole-table fold or its
  # grouped fold, in one loop with integer locals (ruby-runtime-compilation.md "Column programs").
  #
  # The method counts what it owes instead of paying for each node. A node costs the same whatever its
  # value is, so each branch counts the rows that reach it, and only work that depends on a value's size
  # is added up row by row. The method returns nil at a row whose value would raise a SQL error, or where
  # that work alone reaches a ceiling or the values it computed take up too much; the caller then discards
  # the run, and the ordinary lanes find the error and what it accrued.
  #
  # An expression with no form here, in a block whose expressions leave nothing behind when a run is
  # discarded, is one call of the evaluator over the columns it reads.
  class ColumnProgram < CompiledExpression
    class Kernel < CompiledExpression::Kernel; end

    class Program < CompiledExpression::Program
      def materialize = materialize_with(Kernel, '(jed column program)')
    end

    # An emitted value: the local or constant that holds it, its form, a decimal's scale and most
    # digits, and whether it can be NULL. `raw` names the column slot of a value that may still be in
    # storage. The :engine form is a value as the evaluator gives it, which can only leave the program.
    # `line` is where the result of a branch is assigned.
    Value = Struct.new(:code, :form, :scale, :digits, :nullable, :raw, :line, keyword_init: true)

    # How an aggregate folds: `op` is :count_star, :count, :sum, :average, :minimum or :maximum;
    # `slots` are where its running values are in the state. One with a `filter` pays for each row it takes, where
    # every other owes the same for each row that is kept.
    Fold = Struct.new(:op, :form, :scale, :digits, :slots, :type, :call, :argument, :filter, keyword_init: true) do
      # What its slots start from: a count at zero, any other value without one.
      def openings = %i[count count_star].include?(op) ? [0] : [nil, 0].first(slots.length)

      # How many values scratch keeps of it for a group, and the one that holds them (memory.md §6.6.1).
      def places = 1 + (%i[sum average].include?(op) ? type == 'f64' ? 5 : 2 : 1)
    end

    # The state a kernel keeps between calls: what its filter and its folds owe beside the rows
    # themselves, the rows it kept, then the slots of the folds. In a grouped fold each slot is an array
    # over the groups. A `tracked` one keeps what its groups hold in scratch and the most they held, after each
    # of the :folds of a row or once for all of them at the end of the :rows (memory.md §6.6, §6.6.1).
    # Other programs add up there what the values take up that they built and put out.
    FILTERING, FOLDING, KEPT, HELD, MOST, PASSED, SKIP, SLOTS = 0, 1, 2, 3, 4, 5, 6, 7

    # The largest Integer that Ruby keeps immediate. Rows compare what they owe with the room there is.
    MAX_ROOM = (1 << 62) - 1

    # What a sum of decimals starts from.
    NOTHING = Decimal.new(0)

    # Decimal sums in one group never have more digits than their input and this many.
    SUM_DIGITS = 20
    MAX_DIGITS = 256
    GROUP_DIGITS = 4
    INTEGER_DIGITS = { 'i16' => 5, 'i32' => 10, 'i64' => 19 }.freeze
    TEMPORAL = %w[date time timestamp timestamptz].freeze
    LIKE_CALLS = { exact: '==', prefix: 'start_with?', suffix: 'end_with?', contains: 'include?' }.freeze
    MAX_PLACES = 100
    TEXT_CASES = { 'lower' => :lower, 'upper' => :upper }.freeze
    # Built-in functions that take no context: they charge nothing but their node.
    TEXT_BUILTINS = {
      'substr' => 'builtin_substr', 'left' => 'builtin_left', 'right' => 'builtin_right', 'strpos' => 'builtin_strpos',
      'reverse' => 'builtin_reverse', 'btrim' => 'builtin_trim', 'ltrim' => 'builtin_trim', 'rtrim' => 'builtin_trim',
      'split_part' => 'builtin_split_part'
    }.freeze
    INTEGER_TEXT_FUNCTIONS = %w[strpos].freeze
    TEXT_FUNCTIONS = [*TEXT_CASES.keys, *TEXT_BUILTINS.keys, *ScalarKernels::TEXT].freeze
    CHARACTER_COUNTS = %w[length char_length character_length].freeze

    # Base-10000 digit groups of a coefficient's magnitude (cost.md §3 "decimal_work").
    def self.groups(magnitude)
      return 1 if magnitude < 10_000
      return 2 if magnitude < 100_000_000
      return magnitude < 1_000_000_000_000 ? 3 : 4 if magnitude < 10_000_000_000_000_000
      (magnitude.to_s.length + 3) / GROUP_DIGITS
    end

    # What a decimal of that coefficient holds beside its slot, or NULL.
    def self.payload(coefficient)
      return 0 if coefficient.nil? || coefficient.zero?
      groups(coefficient.abs) * MemorySchedule::DECIMAL_GROUP
    end

    # What hashing `bytes` bytes of a key costs.
    def self.hash_work(bytes) = bytes <= 8 ? bytes : 8 + (bytes - 1) / 8

    # `columns` are the definitions of the table's columns. `dense` leaves out every NULL test of a
    # column and of an input. Answers the program and its layout, or nil.
    # A `priced` projection also tells what was owed when each row left, and the slot it came from.
    # `sort` is for a scan that feeds a sort, whose output is an Array for the slots of the rows and one for
    # each key. `existence` holds the plan's hashed EXISTS nodes with their joins. `stages` are the blocks
    # between the table and the one the other parts belong to. A `measured` program without folds counts the rows
    # of the first of them, and what their values hold beside their slots. With `calls` a part that has no form
    # is left to the evaluator. Only that of a fold may call host functions, since the fold of a run that is
    # given back is an attempt, for whose rows a function may run again (cost.md §6.1).
    def self.prepare(columns, types:, dense:, filter: nil, outputs: nil, keys: nil, folds: nil, priced: false, sort: nil, existence: nil, stages: [], measured: false, calls: false, tracked: false, reverse: false)
      new(types, columns, dense, existence).prepare(filter, outputs, keys, folds, priced, sort, stages, measured, tracked, reverse)
    rescue Unsupported
      begin
        new(types, columns, dense, existence, calls: true, hosts: !folds.nil?).prepare(filter, outputs, keys, folds, priced, sort, stages, measured, tracked, reverse) if calls
      rescue Unsupported
        nil
      end
    end

    # The keys of a sort, whose bytes each row pays for. They go out when the sort `holds` its rows. With
    # `cutoff` the first key of a row is held against the last row the sort keeps so far. The kernel takes
    # three values for it: whether a NULL goes on; whether every other value does, or nil where that takes
    # a comparison; and the bound. A value as good as the bound goes on where later keys may still decide,
    # which `equal` says.
    Sort = Struct.new(:keys, :holds, :cutoff, :descending, :equal, keyword_init: true)

    # A block that filters and projects the rows of the one before it. PASSED counts the rows that one
    # with a LIMIT hands on, and SKIP is how many more one with an OFFSET drops.
    Stage = Struct.new(:filter, :projections, :limited, :skips)

    # `ordinals` are the columns a program reads, in the order it takes them, and `inputs` the expressions
    # it takes the values of. One that needs the `engine`, for a call or for the room there is, takes it after those.
    Layout = Struct.new(:program, :ordinals, :inputs, :key_scales, :engine, keyword_init: true)

    def initialize(types, columns, dense, existence = nil, calls: false, hosts: false)
      super(types)
      @columns, @dense, @existence, @calls, @hosts = columns, dense, existence, calls, hosts
      @lookups = []
      @ordinals, @inputs, @constants = [], [], []
      @segments = []
      @scopes = [{}]
      # What the columns at hand are once a block has projected them, and the most that any block has.
      @passed, @widest = nil, columns.length
      @names = 0
      @work = 'work'
      @roomy = @taken = @joined = false
    end

    def prepare(filter, outputs, keys, folds, priced = false, sort = nil, stages = [], measured = false, tracked = false, reverse = false)
      @tracked, @streamed = tracked, priced
      @holding = outputs && outputs != :slots || sort&.holds
      @staged = !stages.empty?
      line("def call(columns, first, last, inputs, state, #{priced ? 'prices' : sort&.cutoff ? 'cutoff' : 'groups'}, output)")
      @indent += 1
      prologue = @lines.length
      line('pool = @pool')
      line('work = 0')
      line('folding = 0') if folds
      line('keyed = 0') if sort&.holds
      line('held = 0') if measured
      line("held, most = state[#{HELD}], state[#{MOST}]") if @tracked
      line(reverse ? 'row = last' : 'row = first - 1')
      line(reverse ? 'final = first' : 'final = last - 1')
      load_folds(keys, folds) if folds
      load_sort(sort) if sort&.holds
      @grouped = !keys.nil?
      line("while row #{reverse ? '>' : '<'} final")
      @indent += 1
      line("row #{reverse ? '-' : '+'}= 1")
      open_segment('(last - first)')
      stages.each_with_index { |stage, index| emit_stage(stage, measured && index.zero?) }
      filter.is_a?(Array) ? emit_steps(filter) : emit_filter(filter) if filter
      kept = @segment
      kept[:needed] = true
      if folds
        # The rows the filter kept, whose folds are counted apart from it.
        @work = 'folding'
        open_segment(kept[:count])
      end
      emit_sort_keys(sort) if sort
      emit_output(outputs) if outputs
      price = @lines.length
      line('prices') if priced
      emit_folds(keys, folds) if folds
      @indent -= 1
      line('end')
      store_folds(folds) if folds && keys.nil?
      filtering, folding = @segments.partition { |segment| segment[:filter] }
      if priced
        spent = ['work', *charges(filtering)].join(' + ').sub('(last - first)', '(row - first + 1)')
        @lines[price] = "#{'  ' * @indent}  prices << #{spent} << row\n"
      end
      @lookups.each { |lookup| line("#{lookup[:input]}.probed(#{lookup[:segment][:count]})") }
      line("state[#{FILTERING}] += #{['work', *charges(filtering)].join(' + ')}")
      line("state[#{FOLDING}] += #{['folding', *('keyed' if sort&.holds), *charges(folding)].join(' + ')}") if folds
      line("state[#{SLOTS}] += keyed") if sort&.holds
      line("state[#{KEPT}] += #{kept[:count]}")
      line("state[#{PASSED}] += #{@limited[:count]}") if @limited
      line("state[#{SLOTS}] += #{@measured[:count]}") if measured
      line("state[#{SLOTS + 1}] += held") if measured
      line("state[#{HELD}], state[#{MOST}] = held, most") if @tracked
      line("state[#{HELD}] += #{[*('taken' if @taken), *('work' if @joined)].join(' + ')}") if @taken || @joined
      line('true')
      @indent -= 1
      line('end')
      settle_segments(prologue)
      load_operands(prologue)
      insert(prologue + 1, "taken, space = 0, engine.values_room(#{priced ? true : false})") if @taken
      insert(prologue + 1, "room = [engine.cost_headroom, #{@joined ? 'engine.values_room(true)' : MAX_ROOM}].min") if @roomy
      insert(prologue + 1, "cells = ::Array.new(#{@widest})") if @called
      insert(prologue + 1, "engine = inputs[#{@inputs.length}]") if (engine = @called || @roomy || @taken)
      Layout.new(program: Program.new(@lines.join, @node_count, @pool), ordinals: @ordinals.freeze, inputs: @inputs.freeze, key_scales: @key_scales, engine: engine)
    end

    private

    # Charges -----------------------------------------------------------------

    # A stretch of the loop body that runs as a whole. Its rows are counted by a local, or are all the
    # rows of the run.
    def open_segment(count = nil)
      segment = { count: count, weight: 0, line: nil, needed: false, filter: @work == 'work' }
      unless count
        segment[:count] = "reached#{@segments.length}"
        segment[:line] = @lines.length
        line("#{segment[:count]} += 1")
      end
      @segments << segment
      @segment = segment
    end

    def owe(units = 1) = @segment[:weight] += units

    # Ends the run where the work that depends on the sizes of values reaches a ceiling. One value can make
    # the next several times as large, so this cannot wait for the end of the run.
    def stop_at_ceiling
      @roomy = true
      line("return if #{@work} >= room")
    end

    def charges(segments)
      segments.select { |segment| segment[:weight].positive? }.map do |segment|
        segment[:weight] == 1 ? segment[:count] : "#{segment[:count]} * #{segment[:weight]}"
      end
    end

    # Drops the counters nothing reads, and starts the others at zero.
    def settle_segments(prologue)
      counted = @segments.select { |segment| segment[:line] }
      unused, used = counted.partition { |segment| segment[:weight].zero? && !segment[:needed] }
      unused.each { |segment| @lines[segment[:line]] = '' }
      insert(prologue, "#{used.map { |segment| segment[:count] }.join(' = ')} = 0") unless used.empty?
    end

    # A branch of the loop body: values read inside it are unknown outside.
    def branch
      enclosing = @segment
      @scopes << {}
      @indent += 1
      yield
    ensure
      @indent -= 1
      @scopes.pop
      @segment = enclosing
    end

    # The same for a branch whose rows owe their own charges.
    def counted_branch
      branch do
        open_segment
        yield
      end
    end

    # Operands ------------------------------------------------------------------

    # Columns, inputs and constants are locals before the loop starts.
    def load_operands(prologue)
      @constants.each_index { |index| insert(prologue + 1, "constant#{index} = #{@constants[index]}") }
      @inputs.each_index { |index| insert(prologue + 1, "input#{index} = inputs[#{index}]") }
      @ordinals.each_index { |index| insert(prologue + 1, "column#{index} = columns[#{index}]") }
      @lookups.each_index { |index| insert(prologue + 1, "table#{index} = length#{index} = absent#{index} = nil") }
    end

    def insert(position, source)
      value = "    #{source}\n"
      @source_bytes += value.bytesize
      raise Unsupported if @source_bytes > MAX_SOURCE_BYTES
      @lines.insert(position, value)
      @segments.each { |segment| segment[:line] += 1 if segment[:line] && segment[:line] >= position }
    end

    def constant(value)
      @constants << pooled(value)
      "constant#{@constants.length - 1}"
    end

    def local(source)
      name = "value#{@names}"
      @names += 1
      line("#{name} = #{source}")
      name
    end

    def visit(expression, depth)
      raise Unsupported unless expression.is_a?(Expression)
      raise Unsupported if depth > MAX_DEPTH || @node_count >= MAX_NODES
      raise Unsupported if @types.key?(expression.type.to_s)
      raise Unsupported if expression.instance_variable_get(:@native_deep_evaluation) || expression.instance_variable_get(:@native_iterative_arithmetic)
      byte_order!(expression)
      @node_count += 1
    end

    # Only text that compares by its bytes runs here.
    def byte_order!(expression)
      label = expression.instance_variable_get(:@native_collation) or return
      raise Unsupported if label.table || label.conflict || label.none || label.name != 'C'
    end

    def form_of(type)
      case type
      when 'i16', 'i32', 'i64', *TEMPORAL then :integer
      when 'boolean' then :boolean
      when 'text' then :text
      when 'uuid' then :uuid
      when 'f64' then :float
      when 'decimal' then :decimal
      else raise Unsupported
      end
    end

    # Forms -----------------------------------------------------------------------

    def value(expression, depth = 1)
      return plain_column(expression) if plain?(expression)
      # The evaluator, too, takes a column from its typed form.
      return form(expression, depth) if !@calls || expression.is_a?(Expression) && expression.kind == :column
      emitted = emission
      begin
        form(expression, depth)
      rescue Unsupported
        withdraw(emitted)
        evaluated(expression)
      end
    end

    def form(expression, depth)
      visit(expression, depth)
      case expression.kind
      when :column then column(expression)
      when :literal then literal(expression)
      when :param, :outer then input(expression)
      when :collate then value(expression.args.first, depth + 1)
      when :numeric_context then decimal(value(expression.args.first, depth + 1))
      when :cast then cast(expression, depth)
      when :unary then unary(expression, depth)
      when :binary then binary(expression, depth)
      when :call then call(expression, depth)
      when :case then conditional(expression, depth)
      when :regex_operator then pattern_match(expression, depth)
      when :query_membership then membership(expression, depth)
      when :quantified then any_equal(expression)
      when :query_value then existence(expression)
      when :initplan then scalar(expression)
      else raise Unsupported
      end
    end

    # A column that is taken as the evaluator reads it (row_programs.rb).
    def plain?(expression) = expression.is_a?(Expression) && expression.kind == :column && @width.nil? && @columns[expression.value]&.fetch(:plain, false)

    def plain_column(expression)
      ordinal = expression.value
      known = @scopes.reverse_each.find { |scope| scope[ordinal] }
      return known[ordinal] if known
      slot = @ordinals.index(ordinal) || (@ordinals << ordinal).length - 1
      @scopes.last[ordinal] = Value.new(code: local("column#{slot}[row]"), form: :engine, scale: 0, nullable: true)
    end

    # What a part that turns out to have no form has to undo. Its own segments and scopes go; those
    # around it get back what they had.
    def emission
      [@lines.length, @pool.length, @constants.length, @inputs.length, @ordinals.length, @segments.length, @scopes.length, @lookups.length,
       @scopes.last.dup, @segment, @segment[:weight], @source_bytes, @pool_bytes, @node_count, @indent]
    end

    def withdraw(emitted)
      lines, pool, constants, inputs, ordinals, segments, scopes, lookups, scope, @segment, @segment[:weight], @source_bytes, @pool_bytes, @node_count, @indent = emitted
      [[@lines, lines], [@pool, pool], [@constants, constants], [@inputs, inputs], [@ordinals, ordinals], [@segments, segments], [@scopes, scopes], [@lookups, lookups]]
        .each { |list, length| list.slice!(length..) }
      @scopes[-1] = scope
    end

    EVALUATED_FORMS = { 'boolean' => :boolean, 'text' => :text, 'f64' => :float }.merge(INTEGER_DIGITS.transform_values { :integer }).freeze

    # An expression that the evaluator computes from the columns it reads. It charges the meter, which
    # `evaluate_apart` takes back for the program to owe.
    def evaluated(expression)
      raise Unsupported if !expression.is_a?(Expression) || @node_count >= MAX_NODES
      raise Unsupported if ColumnProgram.uncalled?(expression, hosts: @hosts)
      @node_count += 1
      ColumnProgram.columns_read(expression).each { |ordinal| fill_cell(ordinal) }
      code = apart("evaluate_apart(#{pooled(expression)}, cells)")
      form = @types.key?(expression.type.to_s) ? :engine : EVALUATED_FORMS.fetch(expression.type, :engine)
      Value.new(code: code, form: form, scale: 0, digits: INTEGER_DIGITS[expression.type], nullable: true)
    end

    # Calls a method of the engine that tells its charges apart.
    def apart(call)
      code = local(engine_call(call))
      line("#{@work} += engine.apart")
      stop_at_ceiling
      code
    end

    def engine_call(call)
      @called = true
      "engine.#{call}"
    end

    # Puts the engine's value of a column where the evaluator looks for it.
    def fill_cell(ordinal)
      key = [:cell, ordinal]
      return if @scopes.any? { |scope| scope[key] }
      type = @passed ? @passed[ordinal] : @columns[ordinal]&.fetch(:type)
      read = loaded(Expression.new(kind: :column, type: type, value: ordinal), leaving: true)
      made = engine_value(read, type)
      line("cells[#{ordinal}] = #{read.nullable && made != read.code ? "#{read.code}.nil? ? nil : #{made}" : made}")
      @scopes.last[key] = true
    end

    # The engine's value of a typed one that is not NULL.
    def engine_value(read, type)
      return "::JedNative::Decimal.new(#{read.code}, #{read.scale}, check: false)" if read.form == :decimal
      return read.code unless TEMPORAL.include?(type) && read.form == :integer
      case type
      when 'date' then "::JedNative::DateValue.stored(#{read.code})"
      when 'time' then "::JedNative::TimeValue.new(#{read.code})"
      else "::JedNative::TimestampValue.stored(#{read.code}, #{type == 'timestamptz'})"
      end
    end

    # What the evaluator may not be called for: a query, and the host's code.
    UNCALLED_KINDS = %i[initplan query_value query_membership host_call host_cast host_conversion aggregate_lane].freeze

    def self.uncalled?(expression, hosts: false) = nodes(expression).any? { |node| UNCALLED_KINDS.include?(node.kind) && !(hosts && node.kind == :host_call) }

    def self.columns_read(expression) = nodes(expression).filter_map { |node| node.value if node.kind == :column }.uniq

    def self.nodes(expression)
      pending, nodes = [expression], []
      until pending.empty?
        node = pending.pop
        next pending.concat(node) if node.is_a?(Array)
        next unless node.is_a?(Expression)
        nodes << node
        pending.concat(node.args) if node.args
      end
      nodes
    end

    # A value that is in memory whatever its size.
    def loaded(expression, depth = 1, leaving: false)
      read = value(expression, depth)
      if read.form == :engine && !leaving
        raise Unsupported unless TEMPORAL.include?(expression.type) && !@types.key?(expression.type)
        # Only a compiled part needs the typed form.
        code = local("::JedNative::ColumnForms.raw(#{constant(expression.type)}, #{read.code})")
        return Value.new(code: code, form: :integer, scale: 0, nullable: read.nullable)
      end
      return read unless read.raw
      key = [:loaded, read.raw]
      known = @scopes.reverse_each.find { |scope| scope[key] }
      return known[key] if known
      read_stored(read) unless @dense
      @scopes.last[key] = read.dup.tap { |copy| copy.raw = nil }
    end

    # A large value is left in storage until a row needs it. A program whose rows or sort keys leave would hold
    # those of a whole run, where the row lanes read one as its row leaves.
    def read_stored(read)
      line("unless #{read.code}.nil? || #{read.code}.instance_of?(::String)")
      line("  #{read.code} = #{read.code}.value")
      if @holding
        @taken = true
        line("  return if (taken += #{read.code}.bytesize) > #{PlanColumns::RUN_VALUES}")
      end
      line('end')
    end

    def column(expression)
      ordinal = expression.value
      raise Unsupported unless ordinal.is_a?(Integer) && ordinal.between?(0, (@width || @columns.length) - 1)
      known = @scopes.reverse_each.find { |scope| scope[ordinal] }
      return known[ordinal].tap { |read| raise Unsupported unless read.form == :engine || read.form == form_of(expression.type) } if known
      # The column of a stage that has no form.
      raise Unsupported if @width
      definition = @columns[ordinal]
      raise Unsupported unless ColumnForms.of(definition) == form_of(expression.type)
      slot = @ordinals.index(ordinal) || (@ordinals << ordinal).length - 1
      @scopes.last[ordinal] = stored_value(definition, "column#{slot}[row]", nullable: !@dense).tap { |read| read.raw = slot if read.form == :text }
    end

    # A typed value of a stored column.
    def stored_value(definition, code, nullable:)
      form = ColumnForms.of(definition)
      raise Unsupported if form.nil? || definition[:type] == 'f32'
      digits = form == :decimal ? ColumnForms.precision(definition) : INTEGER_DIGITS[definition[:type]]
      Value.new(code: local(code), form: form, scale: form == :decimal ? ColumnForms.fixed_scale(definition) : 0, digits: digits, nullable: nullable)
    end

    def literal(expression)
      form = form_of(expression.type)
      raw = ColumnForms.raw(expression.type, expression.value)
      raise Unsupported if raw.nil?
      scale = form == :decimal ? expression.value.scale : 0
      digits = raw.abs.to_s.length if raw.is_a?(Integer)
      Value.new(code: form == :boolean ? raw.to_s : constant(raw), form: form, scale: scale, digits: digits, nullable: false)
    end

    # A parameter or a column of the query around the block has one value for the whole run.
    def input(expression)
      form = form_of(expression.type)
      # Each block between the table and the last has its own rows around it.
      raise Unsupported if form == :decimal || expression.kind == :outer && @staged
      slot = @inputs.index { |known| known.equal?(expression) } || (@inputs << expression).length - 1
      Value.new(code: "input#{slot}", form: form, scale: 0, digits: INTEGER_DIGITS[expression.type], nullable: !@dense)
    end

    def decimal(operand)
      return operand if operand.form == :decimal
      raise Unsupported unless operand.form == :integer && operand.digits
      operand.dup.tap { |copy| copy.form = :decimal }
    end

    def integer!(operand, type)
      raise Unsupported unless operand.form == :integer && INTEGER_DIGITS.key?(type)
    end

    def nil_test(*operands)
      tests = operands.select(&:nullable).map { |operand| "#{operand.code}.nil?" }.uniq
      tests.join(' || ') unless tests.empty?
    end

    # Runs the block where no operand is NULL, and answers the local it assigns.
    def strict(*operands)
      test = nil_test(*operands)
      return yield(nil) unless test
      name = local('nil')
      line("unless #{test}")
      branch { yield(name) }
      line('end')
      name
    end

    def assign(name, source)
      return local(source) unless name
      line("#{name} = #{source}")
      name
    end

    def nullable?(*operands) = operands.any?(&:nullable)

    # Subqueries ---------------------------------------------------------------------

    # The hash table a subquery leaves (column_lookups.rb), made when the first row needs it. Answers its
    # number among the lookups. A subquery that fails ends the run.
    def lookup(expression)
      index = @lookups.length
      @inputs << expression
      name = "input#{@inputs.length - 1}"
      @segment[:needed] = true
      @lookups << { input: name, segment: @segment }
      line("if table#{index}.nil?")
      @indent += 1
      # An EXISTS notes which row asks for its table.
      line("table#{index} = #{name}.table#{'(row)' if expression.kind == :query_value}")
      line("return if table#{index}.nil?")
      if block_given? then yield(name, index)
      else
        line("length#{index} = #{name}.length")
        line("absent#{index} = #{name}.absent?")
      end
      @indent -= 1
      line('end')
      index
    end

    # The value of a scalar subquery, whose rows charged for it.
    def scalar(expression)
      form = form_of(expression.type)
      raise Unsupported unless scalar?(expression) && %i[integer boolean float].include?(form)
      index = lookup(expression) { |name, number| line("length#{number} = #{name}.value") }
      Value.new(code: "length#{index}", form: form, scale: 0, digits: INTEGER_DIGITS[expression.type], nullable: true)
    end

    def scalar?(expression) = expression.kind == :initplan && !expression.extra[:row_value]

    FLIPPED = { '=' => '=', '<>' => '<>', '!=' => '!=', '<' => '>', '<=' => '>=', '>' => '<', '>=' => '<=' }.freeze

    # A number beside a decimal of a scalar subquery, whose scale is known only once it has run.
    def scalar_comparison(operator, operand, expression)
      raise Unsupported unless scalar?(expression) && (%i[decimal engine].include?(operand.form) || operand.form == :integer && operand.digits)
      return engine_comparison(operator, operand, expression) if operand.form == :engine
      index = lookup(expression) do |name, number|
        line("length#{number}, limit#{number}, groups#{number}, factor#{number} = #{name}.bounds(#{operand.scale})")
      end
      name = local('nil')
      line("unless #{"#{operand.code}.nil? || " if operand.nullable}length#{index}.nil?")
      @indent += 1
      size = magnitude(operand.code)
      line("#{@work} += #{size} <= limit#{index} ? groups#{index} : ::JedNative::ColumnProgram.groups(#{size} * factor#{index}) - 1")
      line("#{name} = #{operand.code} + #{operand.code} #{COMPARISONS.fetch(operator)} length#{index}")
      @indent -= 1
      line('end')
      Value.new(code: name, form: :boolean, nullable: true)
    end

    # The same for one of the engine's decimals.
    def engine_comparison(operator, operand, expression)
      raise Unsupported if @types.key?('decimal')
      index = lookup(expression) { |name, number| line("length#{number} = #{name}.whole") }
      name = local('nil')
      line("unless #{operand.code}.nil? || length#{index}.nil?")
      @indent += 1
      whole_decimal(operand.code)
      line("#{@work} += ::JedNative::ScalarWork.decimal_units('+', #{operand.code}, length#{index}) - 1")
      line("#{name} = (#{operand.code} <=> length#{index}) #{COMPARISONS.fetch(operator)} 0")
      @indent -= 1
      line('end')
      Value.new(code: name, form: :boolean, nullable: true)
    end

    # IN over the rows of a subquery. The value is compared with each row up to the first equal one.
    def membership(expression, depth)
      raise Unsupported unless ColumnLookups.membership?(expression)
      listed(expression, expression.args.first, 1, depth, negated: expression.extra[:negated] ? true : false)
    end

    def any_equal(expression)
      raise Unsupported unless ValueList.any?(expression)
      listed(expression, expression.args.first, 1)
    end

    # Whether the value of `subject` is among those that `expression` lists, for `units` and a comparison with
    # each up to the first equal one.
    def listed(expression, subject, units, depth = 1, negated: false)
      owe(units)
      operand = loaded(subject, depth + 1)
      index = lookup(expression)
      name = local('nil')
      if operand.nullable
        line("if #{operand.code}.nil?")
        @indent += 1
        line("#{@work} += length#{index}")
        line("#{name} = #{negated} if length#{index} == 0")
        @indent -= 1
        line("elsif (position#{index} = table#{index}[#{operand.code}])")
      else
        line("if (position#{index} = table#{index}[#{operand.code}])")
      end
      @indent += 1
      line("#{@work} += position#{index}")
      line("#{name} = #{!negated}")
      @indent -= 1
      line('else')
      @indent += 1
      line("#{@work} += length#{index}")
      line("#{name} = #{negated} unless absent#{index}")
      @indent -= 1
      line('end')
      Value.new(code: name, form: :boolean, nullable: true)
    end

    # An EXISTS the plan answers from a hash of the inner keys. A key with a NULL is not in it.
    def existence(expression)
      join = @existence&.[](expression) or raise Unsupported
      widths = ColumnLookups.key_widths(join, @columns) or raise Unsupported
      owe
      index = join.candidate ? bucket_lookup(join, expression) : lookup(expression)
      keys = join.outer.each_with_index.map do |slot, part|
        read = loaded(Expression.new(kind: :column, type: @columns[slot][:type], value: slot))
        blocks = widths[part] ? (widths[part] + 3) / 4 : "(#{read.code}.bytesize + 5) / 4"
        if blocks.is_a?(Integer) && (blocks == 1 || !read.nullable) then owe(blocks * CostSchedule::HASH_PROBE)
        else line("#{@work} += #{"#{read.code}.nil? ? 1 : " if read.nullable}#{blocks}")
        end
        read.code
      end
      key = keys.length == 1 ? keys[0] : "[#{keys.join(', ')}]"
      found = join.candidate ? bucket_match(join, index, key, keys, widths) : "table#{index}.key?(#{key})"
      Value.new(code: local("#{'!' if expression.extra[:negated]}#{found}"), form: :boolean, nullable: false)
    end

    # The lookup of a join that compares more than the key, with the places of the rows that share a key and the
    # columns to compare.
    def bucket_lookup(join, expression)
      lookup(expression) do |name, index|
        columns = ColumnLookups.compared(join).each_index.map { |number| "inner#{index}_#{number}" }
        line("following#{index}, #{columns.join(', ')} = #{name}.buckets")
      end
    end

    # Whether one of the rows with an equal key passes the other comparisons. Each is paid for up to the first that
    # does, and a ceiling is tested within a long bucket as well.
    def bucket_match(join, index, key, keys, widths)
      steps = ColumnScans::ScanPlan.steps(join.candidate)
      outer = steps.grep(Expression).to_h { |term| [term, loaded(compared_columns(term)[1], leaving: true)] }
      found, position = local('false'), "position#{index}"
      line("#{position} = table#{index}[#{key}]")
      framed = widths.sum { |width| 4 + (width || 2) } + 3
      texts = keys.zip(widths).filter_map { |code, width| "#{code}.bytesize" unless width }
      line("matching#{index} = (#{[framed, *texts].join(' + ')}) / 4 if #{position}") unless texts.empty?
      line("while #{position}")
      branch do
        open_segment
        @segment[:needed] = true
        visited, most = @segment[:count], framed / 4 + ColumnProgram.nodes(join.candidate).length
        texts.empty? ? owe(framed / 4 * CostSchedule::HASH_PROBE) : line("#{@work} += matching#{index}")
        bucket_tests(join, steps, outer, index)
        line("#{found} = true")
        line('break')
        steps.grep(Expression).each do
          @indent -= 1
          line('end')
        end
        @roomy = true
        line("return if #{visited} & #{FoldOrder::CHECKPOINT_ROWS - 1} == 0 && #{@work} + #{visited} * #{most} >= room")
        line("#{position} = following#{index} && following#{index}[#{position}]")
      end
      line('end')
      found
    end

    # Opens a branch for each comparison, which a row enters that has passed those before it.
    def bucket_tests(join, steps, outer, index)
      definitions, slots, inner = join.body.relations.first.stored[:columns], ColumnLookups.compared(join), {}
      steps.each do |step|
        next owe(step) if step.is_a?(Integer)
        slot = compared_columns(step)[0].value
        operand = inner[slot] ||= bucket_value(definitions[slot], "inner#{index}_#{slots.index(slot)}[position#{index}]")
        line("if #{compared(step, operand, outer[step]).code}")
        @indent += 1
        open_segment
      end
    end

    # The columns of the inner and of the outer row that a term compares.
    def compared_columns(term)
      inner, outer = term.args.partition { |argument| argument.kind == :column }
      raise Unsupported unless inner.length == 1 && outer.length == 1 && outer[0].kind == :outer
      slot = outer[0].value[1]
      [inner[0], Expression.new(kind: :column, type: @columns[slot][:type], value: slot)]
    end

    def compared(term, inner, outer)
      visit(term, 1)
      owe
      left, right = term.args[0].kind == :column ? [inner, outer] : [outer, inner]
      [left, right].any? { |operand| operand.form == :engine } ? engine_decimals(term, left, right) : comparison(term, left, right)
    end

    # A value of a row in a bucket, whose column may hold decimals of several scales.
    def bucket_value(definition, code)
      return stored_value(definition, code, nullable: true) unless ColumnForms.free_decimal?(definition)
      Value.new(code: local(code), form: :engine, scale: 0, nullable: true)
    end

    # Arithmetic -------------------------------------------------------------------

    # Leaves the run where a value is outside its integer type. Most values of an i64 are immediate, so
    # the exact bounds are compared only past that range.
    def in_range(name, type)
      bits = Types::INTEGER_BITS.fetch(type)
      minimum, maximum = -(1 << (bits - 1)), (1 << (bits - 1)) - 1
      return line("return if #{name} < #{minimum} || #{name} > #{maximum}") if bits < 64
      line("return if (#{name} > 4611686018427387903 || #{name} < -4611686018427387904) && (#{name} < #{constant(minimum)} || #{name} > #{constant(maximum)})")
    end

    def cast(expression, depth)
      owe
      raise Unsupported if expression.extra.is_a?(Hash) && expression.extra[:type_mod]
      source, target = expression.args.first.type, expression.type
      operand = loaded(expression.args.first, depth + 1, leaving: source == 'decimal' && target == 'text')
      return operand if source == target && target != 'decimal' && form_of(target) != :integer
      return datetime_cast(operand, source, target) if %w[date timestamp].include?(target) || target == 'timestamptz' && source != target
      if target == 'f64' && INTEGER_DIGITS.key?(source)
        return Value.new(code: strict(operand) { |result| assign(result, "#{operand.code}.to_f") }, form: :float, scale: 0, nullable: operand.nullable)
      end
      if INTEGER_DIGITS.key?(source) && INTEGER_DIGITS.key?(target)
        return operand.dup if INTEGER_DIGITS[source] <= INTEGER_DIGITS[target]
        name = strict(operand) do |result|
          assign(result, operand.code).tap { |code| in_range(code, target) }
        end
        return Value.new(code: name, form: :integer, scale: 0, digits: INTEGER_DIGITS[target], nullable: operand.nullable)
      end
      return text_of(operand, source) if target == 'text'
      raise Unsupported unless target == 'decimal' && (source == 'decimal' || INTEGER_DIGITS.key?(source))
      decimal(operand)
    end

    # A value as text. That of a timestamptz is its wall time in the session's zone.
    def text_of(operand, source)
      name = strict(operand) do |result|
        next assign(result, "#{operand.code}.to_s") if INTEGER_DIGITS.key?(source) || source == 'boolean'
        next assign(result, "::JedNative::FloatFormat.render(#{operand.code}, 64)") if source == 'f64'
        raise Unsupported unless %w[decimal date timestamp timestamptz].include?(source)
        value = engine_value(operand, source)
        next assign(result, "#{value}.to_s") unless source == 'timestamptz'
        raise Unsupported unless @calls
        finite(operand.code, MICROS)
        line("#{@work} += 1")
        assign(result, engine_call("render_timestamp(#{value})"))
      end
      Value.new(code: name, form: :text, scale: 0, nullable: operand.nullable)
    end

    def unary(expression, depth)
      operator, argument = expression.value, expression.args.first
      owe
      case operator
      when 'is null', 'is not null', 'is unknown', 'is not unknown'
        # The test of a record asks for its fields.
        raise Unsupported if @types.key?(argument.type) || argument.type == 'record'
        operand = value(argument, depth + 1)
        absent = %w[is\ null is\ unknown].include?(operator)
        code = operand.nullable ? "#{'!' unless absent}#{operand.code}.nil?" : (!absent).to_s
        return Value.new(code: operand.nullable ? local(code) : code, form: :boolean, nullable: false)
      end
      operand = loaded(argument, depth + 1)
      case operator
      when 'not'
        raise Unsupported unless operand.form == :boolean
        name = strict(operand) { |result| assign(result, "!#{operand.code}") }
        Value.new(code: name, form: :boolean, nullable: operand.nullable)
      when 'is true', 'is false', 'is not true', 'is not false'
        raise Unsupported unless operand.form == :boolean
        Value.new(code: local("#{operand.code} #{operator.include?('not') ? '!=' : '=='} #{operator.end_with?('true')}"), form: :boolean, nullable: false)
      when '-'
        name = strict(operand) do |result|
          case operand.form
          when :integer
            raise Unsupported unless INTEGER_DIGITS.key?(expression.type)
            assign(result, "-#{operand.code}").tap { |code| in_range(code, expression.type) }
          when :decimal, :float then assign(result, "-#{operand.code}")
          else raise Unsupported
          end
        end
        operand.dup.tap { |copy| copy.code, copy.raw = name, nil }
      else raise Unsupported
      end
    end

    def binary(expression, depth)
      operator = expression.value
      return logical(expression, depth) if %w[and or].include?(operator)
      owe
      return like(expression, depth) if ['like', 'not like'].include?(operator)
      return concatenate(expression, depth) if operator == '||' && expression.type == 'text'
      return datetime_arithmetic(expression, depth) if expression.args.any? { |argument| %w[date timestamp timestamptz].include?(argument.type) } && !COMPARISONS.key?(operator)
      if FLIPPED.key?(operator) && (side = expression.args.index { |argument| argument.kind == :initplan && argument.type == 'decimal' })
        return scalar_comparison(side == 1 ? operator : FLIPPED[operator], loaded(expression.args[1 - side], depth + 1, leaving: expression.args[1 - side].type == 'decimal'), expression.args[side])
      end
      left, right = expression.args.map { |argument| loaded(argument, depth + 1, leaving: argument.type == 'decimal') }
      return engine_decimals(expression, left, right) if [left, right].any? { |operand| operand.form == :engine }
      return comparison(expression, left, right) if COMPARISONS.key?(operator)
      return decimal_arithmetic(operator, decimal(left), decimal(right)) if expression.type == 'decimal'
      return float_arithmetic(operator, left, right) if expression.type == 'f64'
      raise Unsupported unless expression.extra.is_a?(Hash) && expression.extra[:integer_kernel]
      type = expression.type
      integer!(left, type)
      integer!(right, type)
      name = strict(left, right) { |result| integer_arithmetic(result, operator, left.code, right.code, type) }
      Value.new(code: name, form: :integer, scale: 0, digits: INTEGER_DIGITS[type], nullable: nullable?(left, right))
    end

    def comparison(expression, left, right)
      same_types!(*expression.args.map(&:type), left, right)
      name = strict(left, right) { |result| compare(result, expression.value, left, right) }
      Value.new(code: name, form: :boolean, nullable: nullable?(left, right))
    end

    # A result that is not finite, or that may have lost its last digit, is left to the row lanes.
    def float_arithmetic(operator, left, right)
      raise Unsupported unless %w[+ - * /].include?(operator) && left.form == :float && right.form == :float
      name = strict(left, right) do |result|
        line("return if #{right.code} == 0.0") if operator == '/'
        assign(result, "#{left.code} #{operator} #{right.code}").tap do |code|
          line("return unless #{code}.finite?")
          line("return if #{code} == 0.0 && #{left.code} != 0.0 && #{right.code} != 0.0") if %w[* /].include?(operator)
        end
      end
      Value.new(code: name, form: :float, scale: 0, nullable: nullable?(left, right))
    end

    # The f64 functions: what leaves an operand to the row lanes, and the result.
    FLOAT_FUNCTIONS = {
      'sqrt' => ['%s < 0.0', '%1$s == 0.0 ? %1$s : ::Math.sqrt(%1$s)'], 'ln' => ['%s <= 0.0', '::Math.log(%s)'],
      'log10' => ['%s <= 0.0', '::Math.log10(%s)'], 'exp' => ['!%1$s.finite? || %1$s < -700.0 || %1$s > 700.0', '::Math.exp(%s)'],
      'abs' => [nil, '%s.abs'], 'floor' => [nil, '::JedNative::Functions.whole_float(%s, &:floor)'],
      'ceil' => [nil, '::JedNative::Functions.whole_float(%s, &:ceil)'], 'ceiling' => [nil, '::JedNative::Functions.whole_float(%s, &:ceil)']
    }.freeze

    def float_call(name, arguments, depth)
      operand = loaded(arguments.first, depth + 1)
      raise Unsupported unless operand.form == :float
      refused, result = FLOAT_FUNCTIONS.fetch(name)
      code = strict(operand) do |target|
        line("return if #{format(refused, operand.code)}") if refused
        assign(target, format(result, operand.code))
      end
      Value.new(code: code, form: :float, scale: 0, nullable: operand.nullable)
    end

    # Integers compare with integers, decimals with either, and every other value with its own type.
    def same_types!(left_type, right_type, left, right)
      numbers = [left, right].all? { |operand| operand.form == :decimal || operand.digits }
      raise Unsupported unless numbers || left_type == right_type
    end

    def integer_arithmetic(result, operator, left, right, type)
      case operator
      when '+', '-', '*'
        assign(result, "#{left} #{operator} #{right}").tap { |code| in_range(code, type) }
      when '%', '/'
        line("return if #{right} == 0")
        slow = operator == '%' ? "#{left}.remainder(#{right})" : "(#{left}.abs / #{right}.abs) * (#{left}.negative? != #{right}.negative? ? -1 : 1)"
        code = assign(result, "#{left} >= 0 && #{right} > 0 ? #{left} #{operator} #{right} : #{slow}")
        in_range(code, type) if operator == '/'
        code
      else raise Unsupported
      end
    end

    # Brings a coefficient to a larger scale. A zero counts the digits it gains, which only matters past
    # one group.
    def aligned(operand, scale)
      return operand.code if operand.scale == scale
      raise Unsupported if scale - operand.scale > GROUP_DIGITS
      local("#{operand.code} * #{constant(10**(scale - operand.scale))}")
    end

    # Adds the digit groups that arithmetic or a comparison works on, less the first. `operands` are
    # coefficients and their most digits.
    def decimal_work(left, right, product: false)
      wide = [left, right].select { |_, digits| digits.nil? || digits > GROUP_DIGITS }
      return if wide.empty?
      if product
        counts = [left, right].map { |code, digits| digits && digits <= GROUP_DIGITS ? nil : local(groups_of(code)) }.compact
        return line("#{@work} += #{counts.join(' * ')} - 1")
      end
      size = magnitude(wide[0][0])
      if wide[1]
        other = magnitude(wide[1][0])
        line("#{size} = #{other} if #{other} > #{size}")
      end
      line("#{@work} += #{size} < 100000000 ? 1 : ::JedNative::ColumnProgram.groups(#{size}) - 1 if #{size} >= 10000")
    end

    def magnitude(code) = local("#{code} < 0 ? -#{code} : #{code}")

    def groups_of(code)
      size = magnitude(code)
      "#{size} < 10000 ? 1 : #{size} < 100000000 ? 2 : ::JedNative::ColumnProgram.groups(#{size})"
    end

    def decimal_arithmetic(operator, left, right)
      return quotient(left, right) if operator == '/'
      raise Unsupported unless %w[+ - *].include?(operator)
      scale = operator == '*' ? left.scale + right.scale : [left.scale, right.scale].max
      digits = operator == '*' ? left.digits + right.digits : [left.digits + scale - left.scale, right.digits + scale - right.scale].max + 1
      raise Unsupported if digits > MAX_DIGITS || scale > MAX_DIGITS
      name = strict(left, right) do |result|
        if operator == '*'
          decimal_work([left.code, left.digits], [right.code, right.digits], product: true)
          next assign(result, "#{left.code} * #{right.code}")
        end
        a, b = aligned(left, scale), aligned(right, scale)
        decimal_work([a, left.digits + scale - left.scale], [b, right.digits + scale - right.scale])
        assign(result, "#{a} #{operator} #{b}")
      end
      Value.new(code: name, form: :decimal, scale: scale, digits: digits, nullable: nullable?(left, right))
    end

    # The same, or a comparison, of the engine's decimals, whose scales may differ.
    def engine_decimals(expression, left, right)
      operator = expression.value
      numbers = expression.args.all? { |argument| argument.type == 'decimal' || INTEGER_DIGITS.key?(argument.type) }
      raise Unsupported unless numbers && !@types.key?('decimal') && (COMPARISONS.key?(operator) || %w[+ - *].include?(operator))
      first, second = [left, right].zip(expression.args).map do |operand, argument|
        next operand if operand.form == :engine
        next operand.dup.tap { |copy| copy.code = constant(argument.value && Decimal.parse(argument.value)) } if argument.kind == :literal
        operand.dup.tap { |copy| copy.code = "::JedNative::Decimal.new(#{operand.code}, #{operand.scale}, check: false)" }
      end
      name = strict(left, right) do |result|
        a, b = [first, second].map { |operand| operand.form == :engine || operand.code.start_with?('constant') ? operand.code : local(operand.code) }
        [[a, first], [b, second]].each_with_index { |(code, operand), index| whole_decimal(code) if operand.form == :engine && expression.args[index].kind != :column }
        line("#{@work} += ::JedNative::ScalarWork.decimal_units(#{operator == '*' ? "'*'" : "'+'"}, #{a}, #{b}) - 1")
        stop_at_ceiling
        assign(result, COMPARISONS.key?(operator) ? "(#{a} <=> #{b}) #{COMPARISONS.fetch(operator)} 0" : "#{a} #{operator} #{b}")
      end
      Value.new(code: name, form: COMPARISONS.key?(operator) ? :boolean : :engine, scale: 0, nullable: nullable?(left, right))
    end

    # The scale of a quotient depends on its operands, so it is the engine's value. `digits` bounds its
    # whole digits.
    def quotient(left, right)
      name = strict(left, right) do |result|
        line("return if #{right.code} == 0")
        made = apart("quotient_apart(#{left.code}, #{left.scale}, #{right.code}, #{right.scale})")
        result ? assign(result, made) : made
      end
      Value.new(code: name, form: :engine, scale: 0, digits: left.digits + right.scale, nullable: nullable?(left, right))
    end

    # Comparison -------------------------------------------------------------------

    def compare(result, operator, left, right)
      ruby = COMPARISONS.fetch(operator)
      if left.form == :text
        text_work(left.code, right.code)
        return assign(result, "#{left.code} #{ruby} #{right.code}") if %w[= <> !=].include?(operator)
        return assign(result, "(#{left.code} <=> #{right.code}) #{ruby} 0")
      elsif left.form == :boolean
        raise Unsupported unless %w[= <> !=].include?(operator)
      elsif left.form == :float
        # NaN has a place of its own in the order.
        line("return if #{left.code} != #{left.code} || #{right.code} != #{right.code}")
      elsif [left, right].any? { |operand| operand.form == :decimal }
        scale = [left.scale, right.scale].max
        a, b = aligned(left, scale), aligned(right, scale)
        decimal_work([a, left.digits + scale - left.scale], [b, right.digits + scale - right.scale])
        return assign(result, "#{a} #{ruby} #{b}")
      end
      assign(result, "#{left.code} #{ruby} #{right.code}")
    end

    # A comparison of text costs the characters of the shorter value, less one.
    def text_work(left, right)
      size, other = local("#{left}.length"), local("#{right}.length")
      line("#{size} = #{other} if #{other} < #{size}")
      line("#{@work} += #{size} - 1 if #{size} > 1")
    end

    # Literal patterns without a wildcard in the middle.
    def like(expression, depth)
      left, right = expression.args
      raise Unsupported unless left.type == 'text' && right.type == 'text' && right.kind == :literal
      byte_order!(right)
      shape, literal = literal_like_shape(right.value)
      method = LIKE_CALLS[shape] or raise Unsupported
      subject = loaded(left, depth + 1)
      name = strict(subject) do |result|
        pattern = constant(literal)
        test = shape == :exact ? "#{subject.code} == #{pattern}" : "#{subject.code}.#{method}(#{pattern})"
        assign(result, expression.value == 'like' ? test : "!(#{test})")
      end
      Value.new(code: name, form: :boolean, nullable: subject.nullable)
    end

    # Control flow --------------------------------------------------------------------

    # AND leaves its right side alone where the left is false, OR where it is true.
    def logical(expression, depth)
      list = ValueList.of(expression) if expression.value == 'or'
      return listed(expression, list.column, list.length - 1) if list && list.listed?
      owe
      stop = expression.value == 'and' ? 'false' : 'true'
      left = value(expression.args[0], depth + 1)
      raise Unsupported unless left.form == :boolean
      name = local(stop)
      right = nil
      line("if #{left.code} != #{stop}")
      counted_branch do
        right = value(expression.args[1], depth + 1)
        raise Unsupported unless right.form == :boolean
        if left.nullable
          line("#{name} = #{right.code} == #{stop} ? #{stop} : #{left.code}.nil? ? nil : #{right.code}")
        else
          line("#{name} = #{right.code}")
        end
      end
      line('end')
      Value.new(code: name, form: :boolean, nullable: nullable?(left, right))
    end

    # A stage pays for each row it hands on. What reads its output from here on reads its projections.
    def emit_stage(stage, measured)
      emit_filter(stage.filter) if stage.filter
      if stage.skips
        line("next state[#{SKIP}] -= 1 if state[#{SKIP}] > 0")
        open_segment
      end
      owe
      (@measured = @segment)[:needed] = true if measured
      (@limited = @segment)[:needed] = true if stage.limited
      bound = {}
      stage.projections.each_with_index { |expression, index| bound[index] = projected(expression, measured) }
      @scopes = [bound]
      @passed = stage.projections.map(&:type)
      @width = bound.length
      @widest = [@widest, @width].max
    end

    # The value of a projection. A bare column that no program holds matters only to what reads it.
    def projected(expression, measured)
      return value(expression) if !measured || JoinFootprint::SIZELESS.include?(expression.type)
      loaded(expression).tap { |read| payload_work(read, 'held') }
    rescue Unsupported
      raise if measured || expression.kind != :column
      nil
    end

    # The top AND of a WHERE stops at whatever is not true.
    # A filter in the steps its rows take: what ANDs owe on the way, and the conditions to test.
    def emit_steps(steps) = steps.each { |step| step.is_a?(Integer) ? owe(step) : emit_filter(step) }

    def emit_filter(expression, depth = 1)
      if expression.is_a?(Expression) && expression.instance_variable_defined?(:@native_filter_conjunction)
        visit(expression, depth)
        owe
        return expression.args.each { |argument| emit_filter(argument, depth + 1) }
      end
      test = value(expression, depth)
      raise Unsupported unless test.form == :boolean
      line(test.nullable ? "next unless #{test.code} == true" : "next unless #{test.code}")
      open_segment
    end

    def conditional(expression, depth)
      operand, branches, fallback = expression.args
      raise Unsupported if operand || !branches.is_a?(Array) || branches.empty?
      owe
      name = local('nil')
      results = []
      conditional_branch(name, branches, 0, fallback, results, expression.type, depth)
      merged(name, results, expression.type)
    end

    def conditional_branch(name, branches, index, fallback, results, type, depth)
      return choose(name, fallback, results, type, depth) if index == branches.length
      condition, result = branches[index]
      test = value(condition, depth + 1)
      raise Unsupported unless test.form == :boolean
      line("if #{test.code}")
      counted_branch { choose(name, result, results, type, depth) }
      line('else')
      counted_branch { conditional_branch(name, branches, index + 1, fallback, results, type, depth) }
      line('end')
    end

    def choose(name, expression, results, type, depth)
      return results << nil if expression.nil? || expression.kind == :literal && expression.value.nil?
      result = loaded(expression, depth + 1, leaving: true)
      raise Unsupported if (result.form == :engine || TEMPORAL.include?(type)) && expression.type != type
      result = decimal(result) if type == 'decimal' && result.form == :integer
      raise Unsupported unless result.form == :engine || result.form == form_of(type)
      whole_decimal(result.code) if result.form == :engine && type == 'decimal'
      line("#{name} = #{result.code}")
      results << result.dup.tap { |copy| copy.line = @lines.length - 1 }
    end

    # The evaluator may give an Integer for a decimal.
    def whole_decimal(code) = line("#{code} = ::JedNative::Decimal.new(#{code}) if #{code}.instance_of?(::Integer)")

    # What a value that comes from one of several branches is known to be.
    def merged(name, results, type)
      present = results.compact
      raise Unsupported if present.empty?
      return mixed(name, results, type) if present.any? { |result| result.form == :engine || result.scale.to_i != present.first.scale.to_i }
      raise Unsupported if INTEGER_DIGITS.key?(type) && present.any? { |result| result.digits.nil? || result.digits > INTEGER_DIGITS[type] }
      Value.new(code: name, form: present.first.form, scale: present.first.scale, digits: present.filter_map(&:digits).max,
                nullable: results.include?(nil) || nullable?(*present))
    end

    # Branches that agree on no typed form, as decimals of several scales, assign the engine's values.
    def mixed(name, results, type)
      present = results.compact
      present.each do |result|
        made = engine_value(result, type)
        next if made == result.code
        made = "#{result.code}.nil? ? nil : #{made}" if result.nullable
        @lines[result.line] = "#{@lines[result.line][/\A */]}#{name} = #{made}\n"
        @source_bytes += made.bytesize
      end
      raise Unsupported if @source_bytes > MAX_SOURCE_BYTES
      Value.new(code: name, form: :engine, scale: 0, nullable: results.include?(nil) || nullable?(*present))
    end

    def call(expression, depth)
      extra = expression.extra || {}
      name, arguments = expression.value, expression.args
      raise Unsupported if extra[:over] || extra[:filter] || extra[:filter_expr] || extra[:distinct] || extra[:within_group] || !(extra[:order_by] || []).empty?
      owe
      return coalesce(expression, depth) if name == 'coalesce'
      return character_count(arguments.first, depth) if CHARACTER_COUNTS.include?(name) && arguments.length == 1
      return date_part(expression, depth) if name == 'extract'
      return date_trunc(expression, depth) if name == 'date_trunc'
      return at_time_zone(expression, depth) if name == 'timezone' && arguments.length == 2
      return text_call(name, arguments, depth) if TEXT_FUNCTIONS.include?(name) && arguments.first.type == 'text'
      type = expression.type
      return round(arguments, depth) if name == 'round' && type == 'decimal' && arguments.first.type == 'decimal'
      return float_call(name, arguments, depth) if FLOAT_FUNCTIONS.key?(name) && arguments.length == 1 && type == 'f64' && arguments.first.type == 'f64'
      return null_if(arguments, depth) if name == 'nullif' && arguments.length == 2 && !INTEGER_DIGITS.key?(type)
      raise Unsupported unless INTEGER_FUNCTIONS.include?(name) && arguments.all? { |argument| INTEGER_DIGITS.key?(argument.type) } && INTEGER_DIGITS.key?(type)
      values = arguments.map { |argument| value(argument, depth + 1) }
      integer_call(name, values, arguments.first.type)
    end

    def integer_call(name, values, type)
      first, second = values
      case name
      when 'abs'
        raise Unsupported unless values.length == 1
        code = strict(first) { |result| assign(result, "#{first.code} < 0 ? -#{first.code} : #{first.code}").tap { |value| in_range(value, type) } }
        first.dup.tap { |copy| copy.code = code }
      when 'nullif'
        raise Unsupported unless values.length == 2
        first.dup.tap { |copy| copy.code, copy.nullable = local("#{first.code} == #{second.code} ? nil : #{first.code}"), true }
      when 'greatest', 'least'
        sign = name == 'greatest' ? '>' : '<'
        code = local(first.code)
        nullable = first.nullable
        values.drop(1).each do |value|
          tests = ["#{value.code} #{sign} #{code}"]
          tests[0] = "(#{code}.nil? || #{tests[0]})" if nullable
          tests.unshift("!#{value.code}.nil?") if value.nullable
          line("#{code} = #{value.code} if #{tests.join(' && ')}")
          nullable &&= value.nullable
        end
        Value.new(code: code, form: :integer, scale: 0, digits: values.map(&:digits).max, nullable: nullable)
      end
    end

    # NULL where the values are equal, which costs their comparison.
    def null_if(arguments, depth)
      first, second = arguments.map { |argument| loaded(argument, depth + 1) }
      same_types!(*arguments.map(&:type), first, second)
      raise Unsupported unless %i[decimal text].include?(first.form)
      name = local(first.code)
      equal = strict(first, second) { |result| compare(result, '=', first, second) }
      line("#{name} = nil if #{equal}")
      first.dup.tap { |copy| copy.code, copy.nullable = name, true }
    end

    # Rounding to a fixed number of places gives every value the same scale.
    def round(arguments, depth)
      places = arguments.length == 1 ? 0 : arguments[1].kind == :literal && arguments[1].value
      raise Unsupported unless places.is_a?(Integer) && places.between?(0, MAX_PLACES)
      operand = loaded(arguments.first, depth + 1, leaving: true)
      if operand.form == :engine
        # Of the engine's decimals only a quotient has a known size.
        raise Unsupported unless operand.digits
        digits = operand.digits + places + 1
        raise Unsupported if digits > MAX_DIGITS
        name = strict(operand) { |result| assign(result, "#{operand.code}.round(#{places}).coefficient") }
        return Value.new(code: name, form: :decimal, scale: places, digits: digits, nullable: operand.nullable)
      end
      drop = operand.scale - places
      digits = [operand.digits - drop + 1, 1].max
      raise Unsupported if digits > MAX_DIGITS
      name = strict(operand) do |result|
        next assign(result, "#{operand.code} * #{constant(10**-drop)}") if drop.negative?
        next assign(result, operand.code) if drop.zero?
        unit = constant(10**drop)
        half = constant(10**drop / 2)
        assign(result, "#{operand.code} < 0 ? -((#{half} - #{operand.code}) / #{unit}) : (#{operand.code} + #{half}) / #{unit}")
      end
      Value.new(code: name, form: :decimal, scale: places, digits: digits, nullable: operand.nullable)
    end

    # Functions of text that are NULL for a NULL.
    def text_call(name, arguments, depth)
      raise Unsupported unless @calls
      operands = arguments.map do |argument|
        raise Unsupported unless argument.type == 'text' || INTEGER_DIGITS.key?(argument.type)
        loaded(argument, depth + 1)
      end
      code = strict(*operands) do |result|
        values = operands.map(&:code)
        if TEXT_CASES.key?(name)
          raise Unsupported unless values.length == 1
          assign(result, engine_call("fold_case(#{values[0]}, #{TEXT_CASES[name].inspect})"))
        elsif ScalarKernels::TEXT.include?(name)
          made = apart("kernel_apart(#{constant(name)}, [#{values.join(', ')}])")
          result ? assign(result, made) : made
        else
          assign(result, "::JedNative::Functions.#{TEXT_BUILTINS.fetch(name)}(#{constant(name)}, [#{values.join(', ')}], nil, nil)")
        end
      end
      integer = INTEGER_TEXT_FUNCTIONS.include?(name)
      Value.new(code: code, form: integer ? :integer : :text, scale: 0, digits: (INTEGER_DIGITS['i32'] if integer), nullable: nullable?(*operands))
    end

    # A text and a constant pattern.
    def pattern_match(expression, depth)
      text, pattern = expression.args
      raise Unsupported unless @calls && expression.extra[:program] && pattern.kind == :literal && text.type == 'text'
      owe
      operand = loaded(text, depth + 1)
      code = strict(operand) do |result|
        made = apart("regex_apart(#{pooled(expression)}, #{operand.code})")
        result ? assign(result, made) : made
      end
      Value.new(code: code, form: :boolean, scale: 0, nullable: nullable?(operand))
    end

    def concatenate(expression, depth)
      raise Unsupported if ColumnProgram.columns_read(expression).empty?
      left, right = expression.args.map do |argument|
        raise Unsupported unless argument.type == 'text'
        loaded(argument, depth + 1)
      end
      code = strict(left, right) do |result|
        # The node pays for the text it builds.
        assign(result, "#{left.code} + #{right.code}").tap do |made|
          line("#{@work} += #{made}.bytesize")
          stop_at_ceiling
        end
      end
      Value.new(code: code, form: :text, scale: 0, nullable: nullable?(left, right))
    end

    def character_count(argument, depth)
      raise Unsupported unless argument.type == 'text'
      text = loaded(argument, depth + 1)
      name = strict(text) do |result|
        code = assign(result, "#{text.code}.length")
        size = local("#{text.code}.bytesize")
        line("#{@work} += #{size} / #{CharacterWork::BYTES_PER_BLOCK} + (#{size} - #{code}) / #{CharacterWork::CONTINUATIONS_PER_BLOCK} if #{size} > 7")
        code
      end
      Value.new(code: name, form: :integer, scale: 0, digits: INTEGER_DIGITS['i32'], nullable: text.nullable)
    end

    def coalesce(expression, depth)
      name = local('nil')
      results = []
      coalesce_from(name, expression.args, 0, results, expression.type, depth)
      merged(name, results, expression.type).tap { |result| result.nullable = results.all? { |value| value.nil? || value.nullable } }
    end

    def coalesce_from(name, arguments, index, results, type, depth)
      return if index == arguments.length
      choose(name, arguments[index], results, type, depth)
      return unless results.last.nil? || results.last.nullable
      line("if #{name}.nil?")
      counted_branch { coalesce_from(name, arguments, index + 1, results, type, depth) }
      line('end')
    end

    # Output ------------------------------------------------------------------------------

    # Each kept row as an Array of the engine's values, as the value of a lone expression, or as its slot
    # for :slots.
    def emit_output(expressions)
      return line('output << row') if expressions == :slots
      raise Unsupported if expressions.is_a?(Array) && expressions.length > MAX_NODES
      lone = expressions.is_a?(Expression)
      @made = []
      values = (lone ? [expressions] : expressions).map do |expression|
        next 'nil' unless expression
        label = expression.kind == :collate ? expression.value : expression.collation
        label = nil if expression.kind != :collate && label&.lone
        expression = expression.args.first while expression.kind == :collate
        read = loaded(expression, leaving: true)
        @made << read if built?(expression, read)
        made = engine_value(read, expression.type)
        # Text takes its collation with it.
        made = "::JedNative::CollatedText.new(#{read.code}, #{constant(label)})" if read.form == :text && label
        next made if made == read.code
        read.nullable ? "(#{read.code}.nil? ? nil : #{made})" : made
      end
      line("output << #{lone ? values.first : "[#{values.join(', ')}]"}")
      take_room(@made)
    end

    # Counts what the values that leave this row take up, and ends the run where that is more than there is room for.
    def take_room(made)
      made = made.uniq(&:code)
      return if made.empty?
      @taken = true
      line('if space')
      made.each { |read| line("  taken += #{read.form == :text ? "#{read.code}.bytesize#{" unless #{read.code}.nil?" if read.nullable}" : "engine.value_size(#{read.code})"}") }
      line('  return if taken > space')
      line('end')
    end

    # Whether a value of the output is built here. A column, a constant and a parameter are there already. A text
    # that is put together owes its length, so in a run that streams its work says enough.
    def built?(expression, read)
      return false unless %i[text engine].include?(read.form)
      if @streamed && expression.kind == :binary && expression.value == '||' && read.form == :text
        @joined = true
        return false
      end
      @width || !%i[column literal param outer].include?(expression.kind)
    end

    # Sort keys ---------------------------------------------------------------------------

    def load_sort(sort)
      line('absent, present, bound = cutoff') if sort.cutoff
      line("slots, #{sort.keys.each_index.map { |index| "keys#{index}" }.join(', ')} = output")
    end

    # Every row pays for its keys, whether the sort keeps it or not: text for its bytes and a decimal for its
    # digit groups. A sort that holds its rows counts that apart from the work of computing the keys.
    def emit_sort_keys(sort)
      made = []
      values = sort.keys.map do |key|
        loaded(key).tap do |read|
          payload_work(read, sort.holds ? 'keyed' : @work)
          made << read if built?(key, read)
        end
      end
      return unless sort.holds
      take_room(made)
      emit_cutoff(values.first, sort) if sort.cutoff
      line('slots << row')
      values.each_with_index { |read, index| line("keys#{index} << #{read.code}") }
    end

    # Adds the payload of a value (memory.md §3) to a local.
    def payload_work(read, total)
      return unless %i[text decimal].include?(read.form)
      guarded(read) do
        next line("#{total} += #{read.code}.bytesize") if read.form == :text
        size, group = magnitude(read.code), MemorySchedule::DECIMAL_GROUP
        line("#{total} += #{size} < 10000 ? #{group} : ::JedNative::ColumnProgram.groups(#{size}) * #{group} if #{size} > 0")
      end
    end

    def emit_cutoff(read, sort)
      test = "#{read.code} #{sort.descending ? '>' : '<'}#{'=' if sort.equal} bound"
      # NaN comes after every other value.
      test = "!(#{read.code} <#{'=' unless sort.equal} bound)" if read.form == :float && sort.descending
      test = "(present.nil? ? #{test} : present)"
      line("next unless #{read.nullable ? "(#{read.code}.nil? ? absent : #{test})" : test}")
    end

    # Folds -------------------------------------------------------------------------------

    def load_folds(keys, folds)
      if keys
        line(keys.length == 1 ? 'single = groups.single' : 'opened = groups.opened')
        keys.each_index { |index| line("ids#{index} = groups.ids[#{index}]") } if keys.length > 1
        (1...keys.length).each { |index| line("pairs#{index} = groups.pairs[#{index}]") }
      end
      folds.each { |fold| fold.slots.each { |slot| line("slot#{slot} = state[#{slot}]") } }
    end

    def store_folds(folds)
      folds.each { |fold| fold.slots.each { |slot| line("state[#{slot}] = slot#{slot}") } }
    end

    def emit_folds(keys, folds)
      emit_keys(keys, folds.flat_map(&:openings), folds.sum(&:places)) if keys
      folds.each { |fold| emit_filtered_fold(fold, keys ? '[group]' : '') }
      line('most = held if held > most') if @tracked
    end

    # Finds the row's group, or opens it. Several keys are numbered one by one: each pair of numbers so
    # far has a number of its own, and that of the last is the group's.
    def emit_keys(keys, openings, places)
      values = keys.map do |key|
        read = loaded(key)
        raise Unsupported if read.form == :text && key.kind != :column
        # A Hash tells NaN from NaN and negative zero from zero, which SQL does not: the row operators group them.
        line("return if #{read.code} != #{read.code} || #{read.code}.eql?(-0.0)") if read.form == :float
        hash_work(read)
        read
      end
      @key_scales = values.map(&:scale)
      if values.length == 1
        line("group = single[#{values[0].code}]")
      else
        values.each_with_index do |read, index|
          line("part#{index} = ids#{index}[#{read.code}]")
          line("part#{index} = ids#{index}[#{read.code}] = ids#{index}.length if part#{index}.nil?")
        end
        last = values.length - 1
        (1..last).each do |index|
          line("pair = (part#{index - 1} << 32) | part#{index}")
          next line("group = pairs#{index}[pair]") if index == last
          line("part#{index} = pairs#{index}[pair]")
          line("part#{index} = pairs#{index}[pair] = pairs#{index}.length if part#{index}.nil?")
        end
      end
      line('if group.nil?')
      @indent += 1
      if values.length == 1
        line('group = single.length')
        line("single[#{values[0].code}] = group")
      else
        line('group = opened.length')
        line("opened << [#{values.map(&:code).join(', ')}]")
        line("pairs#{values.length - 1}[pair] = group")
      end
      openings.each_with_index { |opening, index| line("slot#{SLOTS + index} << #{opening.inspect}") }
      if @tracked
        # An entry with the keys, the number of the group, and the running values.
        sizes = values.filter_map { |read| payload_of(read.code, read.form) if %i[text decimal].include?(read.form) }
        line("held += #{[MemorySchedule::ENTRY + (keys.length + 1 + places) * MemorySchedule::VALUE, *sizes].join(' + ')}")
        # Groups that are settled by row keep their keys in a spool as well.
        line("held += #{[MemorySchedule::ROW + keys.length * MemorySchedule::VALUE, *sizes].join(' + ')}") if @tracked == :rows
      end
      @indent -= 1
      line('end')
    end

    # Changes what a group's running value holds. Where each fold settles its own, what the ones before it
    # hold counts even if this one becomes shorter.
    def resized(bytes)
      line('most = held if held > most') if @tracked == :folds
      line("held += #{bytes}")
    end

    # Adds what a decimal sum has come to hold. Most rows leave it as wide as it was.
    def grown(total, before)
      sizes = [total, before].map { |code| magnitude(code) }
      groups = sizes.map { |size| "(#{size} < 10000 ? #{size} == 0 ? 0 : 4 : #{size} < 100000000 ? 8 : ::JedNative::ColumnProgram.groups(#{size}) * #{MemorySchedule::DECIMAL_GROUP})" }
      line("unless #{sizes.map { |size| "#{size} >= 100000000 && #{size} < 1000000000000" }.join(' && ')}")
      branch { resized("#{groups[0]} - #{groups[1]}") }
      line('end')
    end

    # What a value holds beside its slot.
    def payload_of(code, form)
      form == :text ? "(#{code}.nil? ? 0 : #{code}.bytesize)" : "::JedNative::ColumnProgram.payload(#{code})"
    end

    # What hashing one key value costs. Only text and decimals have a payload.
    def hash_work(read)
      case read.form
      when :text
        guarded(read) do
          size = local("#{read.code}.bytesize")
          line("if #{size} <= 8")
          line("  #{@work} += #{size}")
          line('else')
          line("  #{@work} += 8 + (#{size} - 1) / 8")
          stop_at_ceiling
          line('end')
        end
      when :decimal
        guarded(read) do
          size = magnitude(read.code)
          line("if #{size} > 0")
          @indent += 1
          line("#{@work} += #{size} < 10000 ? 4 : #{size} < 100000000 ? 8 : ::JedNative::ColumnProgram.hash_work(::JedNative::ColumnProgram.groups(#{size}) * #{MemorySchedule::DECIMAL_GROUP})")
          @indent -= 1
          line('end')
        end
      end
    end

    # Runs the block where the value is not NULL.
    def guarded(read)
      return yield unless read.nullable
      line("unless #{read.code}.nil?")
      branch { yield }
      line('end')
    end

    def emit_filtered_fold(fold, at)
      return emit_fold(fold, at) unless fold.filter
      accepted = value(fold.filter)
      raise Unsupported unless accepted.form == :boolean
      line("if #{accepted.code}")
      counted_branch do
        owe
        emit_fold(fold, at)
      end
      line('end')
    end

    def emit_fold(fold, at)
      first, second = fold.slots.map { |slot| "slot#{slot}#{at}" }
      return line("#{first} += 1") if fold.op == :count_star
      read = fold.op == :count ? value(fold.argument) : loaded(fold.argument, leaving: true)
      raise Unsupported if read.form == :text && fold.argument.kind != :column
      check_fold(fold, read)
      guarded(read) do
        case fold.op
        when :count then line("#{first} += 1")
        when :sum, :average
          total = local(first)
          if fold.form == :decimal
            emit_decimal_sum(fold, first, total, read)
          elsif fold.form == :varying
            whole_decimal(read.code)
            line("#{total} = ::JedNative::ColumnProgram::NOTHING if #{total}.nil?")
            line("#{@work} += ::JedNative::ScalarWork.decimal_units('+', #{total}, #{read.code}) - 1")
            line("#{first} = #{total}.accumulate(#{read.code})")
            resized("::JedNative::ColumnProgram.payload(#{first}.coefficient) - ::JedNative::ColumnProgram.payload(#{total}.coefficient)") if @tracked
          else
            line("#{first} = #{total}.nil? ? #{fold.form == :float ? '0.0 + ' : ''}#{read.code} : #{total} + #{read.code}")
          end
          line("#{second} += 1") if second
        when :minimum, :maximum then emit_extreme(fold, first, read)
        end
      end
    end

    # Records what the fold of an argument needs to finish, which both variants of a program agree on.
    def check_fold(fold, read)
      return if fold.op == :count
      if read.form == :engine
        # Decimals of several scales, whose group's running value has no known size.
        raise Unsupported unless %i[sum average].include?(fold.op) && fold.argument.type == 'decimal' && !@types.key?('decimal') && !@grouped
        fold.form = :varying
        return
      end
      if %i[sum average].include?(fold.op)
        case fold.type
        when 'decimal' then read = decimal(read)
        when 'i64' then raise Unsupported unless read.form == :integer && read.digits && fold.argument.type != 'i64'
        when 'f64' then raise Unsupported unless read.form == :float
        else raise Unsupported
        end
      elsif read.form == :boolean then raise Unsupported
      end
      fold.form, fold.scale, fold.digits = read.form, read.scale, read.digits
    end

    # The running total starts as a zero of scale zero, whose digits at the input's scale count.
    def emit_decimal_sum(fold, slot, total, read)
      line("if #{total}.nil?")
      @indent += 1
      size = magnitude(read.code)
      opening = (fold.scale + GROUP_DIGITS - 1) / GROUP_DIGITS
      if opening > 1
        line("#{@work} += #{size} < #{constant(10**(GROUP_DIGITS * opening))} ? #{opening - 1} : ::JedNative::ColumnProgram.groups(#{size}) - 1")
      else
        line("#{@work} += #{size} < 100000000 ? 1 : ::JedNative::ColumnProgram.groups(#{size}) - 1 if #{size} >= 10000")
      end
      line("#{slot} = #{read.code}")
      line("held += #{payload_of(read.code, :decimal)}") if @tracked
      @indent -= 1
      line('else')
      @indent += 1
      decimal_work([total, nil], [read.code, read.digits])
      line("#{slot} = #{total} + #{read.code}")
      grown(local(slot), total) if @tracked
      @indent -= 1
      line('end')
    end

    def emit_extreme(fold, slot, read)
      extreme = local(slot)
      sign = fold.op == :minimum ? '<' : '>'
      case fold.form
      when :text
        line("if #{extreme}.nil?")
        @indent += 1
        line("#{slot} = #{read.code}")
        line("held += #{read.code}.bytesize") if @tracked
        @indent -= 1
        line('else')
        @indent += 1
        text_work(extreme, read.code)
        line("if (#{read.code} <=> #{extreme}) #{sign} 0")
        branch { resized("#{read.code}.bytesize - #{extreme}.bytesize") } if @tracked
        line("  #{slot} = #{read.code}")
        line('end')
        @indent -= 1
        line('end')
      else
        line("return if #{read.code} != #{read.code}") if fold.form == :float
        line("if #{extreme}.nil? || #{read.code} #{sign} #{extreme}")
        branch { resized("#{payload_of(read.code, :decimal)} - #{payload_of(extreme, :decimal)}") } if @tracked && fold.form == :decimal
        line("  #{slot} = #{read.code}")
        line('end')
      end
    end
  end
end
