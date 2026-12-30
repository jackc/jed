# frozen_string_literal: true

module JedNative
  # Compiles a block over one base table into a method that runs over typed columns (column_batch.rb),
  # one run of at most 256 rows per call: its filter, then its projection, its whole-table fold or its
  # grouped fold, in one loop with integer locals (ruby-runtime-compilation.md "Column programs").
  #
  # The method counts what it owes instead of paying for each node. A node costs the same whatever its
  # value is, so each branch counts the rows that reach it, and only work that depends on a value's size
  # is added up row by row. The method returns nil at a row whose value would raise a SQL error; the
  # caller then discards the run, and the ordinary lanes find the error and what it accrued.
  class ColumnProgram < CompiledExpression
    class Kernel < CompiledExpression::Kernel; end

    class Program < CompiledExpression::Program
      def materialize = materialize_with(Kernel, '(jed column program)')
    end

    # An emitted value: the local or constant that holds it, its form, a decimal's scale and most
    # digits, and whether it can be NULL. `raw` names the column slot of a value that may still be in
    # storage.
    Value = Struct.new(:code, :form, :scale, :digits, :nullable, :raw, keyword_init: true)

    # How an aggregate folds: `op` is :count_star, :count, :sum, :average, :minimum or :maximum;
    # `slots` are where its running values are in the state.
    Fold = Struct.new(:op, :form, :scale, :digits, :slots, :type, :call, :argument, keyword_init: true) do
      # What its slots start from: a count at zero, any other value without one.
      def openings = %i[count count_star].include?(op) ? [0] : [nil, 0].first(slots.length)
    end

    # The state a kernel keeps between calls: what its filter and its folds owe beside the rows
    # themselves, the rows it kept, then the slots of the folds. In a grouped fold each slot is an array
    # over the groups.
    FILTERING, FOLDING, KEPT, SLOTS = 0, 1, 2, 3

    # Decimal sums in one group never have more digits than their input and this many.
    SUM_DIGITS = 20
    MAX_DIGITS = 256
    GROUP_DIGITS = 4
    INTEGER_DIGITS = { 'i16' => 5, 'i32' => 10, 'i64' => 19 }.freeze
    TEMPORAL = %w[date time timestamp timestamptz].freeze
    LIKE_CALLS = { exact: '==', prefix: 'start_with?', suffix: 'end_with?', contains: 'include?' }.freeze
    CHARACTER_COUNTS = %w[length char_length character_length].freeze

    # Base-10000 digit groups of a coefficient's magnitude (cost.md §3 "decimal_work").
    def self.groups(magnitude)
      return 1 if magnitude < 10_000
      return 2 if magnitude < 100_000_000
      (magnitude.to_s.length + 3) / GROUP_DIGITS
    end

    # What hashing `bytes` bytes of a key costs.
    def self.hash_work(bytes) = bytes <= 8 ? bytes : 8 + (bytes - 1) / 8

    # `columns` are the definitions of the table's columns. `dense` leaves out every NULL test of a
    # column and of an input. Answers the program and its layout, or nil.
    # A `priced` projection also tells what was owed when each row left, and the slot it came from.
    # `sort` is for a scan that feeds a sort, whose output is an Array for the slots of the rows and one for
    # each key. `existence` holds the plan's hashed EXISTS nodes with their joins.
    def self.prepare(columns, types:, dense:, filter: nil, outputs: nil, keys: nil, folds: nil, priced: false, sort: nil, existence: nil)
      new(types, columns, dense, existence).prepare(filter, outputs, keys, folds, priced, sort)
    rescue Unsupported
      nil
    end

    # The keys of a sort, whose bytes each row pays for. They go out when the sort `holds` its rows. With
    # `cutoff` the first key of a row is held against the last row the sort keeps so far. The kernel takes
    # three values for it: whether a NULL goes on; whether every other value does, or nil where that takes
    # a comparison; and the bound. A value as good as the bound goes on where later keys may still decide,
    # which `equal` says.
    Sort = Struct.new(:keys, :holds, :cutoff, :descending, :equal, keyword_init: true)

    # `ordinals` are the columns a program reads, in the order it takes them, and `inputs` the expressions
    # it takes the values of.
    Layout = Struct.new(:program, :ordinals, :inputs, :key_scales, keyword_init: true)

    def initialize(types, columns, dense, existence = nil)
      super(types)
      @columns, @dense, @existence = columns, dense, existence
      @lookups = []
      @ordinals, @inputs, @constants = [], [], []
      @segments = []
      @scopes = [{}]
      @names = 0
      @work = 'work'
    end

    def prepare(filter, outputs, keys, folds, priced = false, sort = nil)
      line("def call(columns, first, last, inputs, state, #{priced ? 'prices' : sort&.cutoff ? 'cutoff' : 'groups'}, output)")
      @indent += 1
      prologue = @lines.length
      line('pool = @pool')
      line('work = 0')
      line('folding = 0') if folds
      line('row = first - 1')
      line('final = last - 1')
      load_folds(keys, folds) if folds
      load_sort(sort) if sort&.holds
      line('while row < final')
      @indent += 1
      line('row += 1')
      open_segment('(last - first)')
      filter.is_a?(Array) ? emit_steps(filter) : emit_filter(filter) if filter
      kept = @segments.last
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
      line("state[#{FOLDING}] += #{['folding', *charges(folding)].join(' + ')}") if folds
      line("state[#{KEPT}] += #{kept[:count]}")
      line('true')
      @indent -= 1
      line('end')
      settle_segments(prologue)
      load_operands(prologue)
      Layout.new(program: Program.new(@lines.join, @node_count, @pool), ordinals: @ordinals.freeze, inputs: @inputs.freeze, key_scales: @key_scales)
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
      when 'f64' then :float
      when 'decimal' then :decimal
      else raise Unsupported
      end
    end

    # Forms -----------------------------------------------------------------------

    def value(expression, depth = 1)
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
      when :query_membership then membership(expression, depth)
      when :query_value then existence(expression)
      else raise Unsupported
      end
    end

    # A value that is in memory whatever its size.
    def loaded(expression, depth = 1)
      read = value(expression, depth)
      return read unless read.raw
      key = [:loaded, read.raw]
      known = @scopes.reverse_each.find { |scope| scope[key] }
      return known[key] if known
      line("#{read.code} = #{read.code}.value unless #{read.code}.nil? || #{read.code}.instance_of?(::String)") unless @dense
      @scopes.last[key] = read.dup.tap { |copy| copy.raw = nil }
    end

    def column(expression)
      ordinal = expression.value
      raise Unsupported unless ordinal.is_a?(Integer) && ordinal.between?(0, @columns.length - 1)
      known = @scopes.reverse_each.find { |scope| scope[ordinal] }
      return known[ordinal] if known
      definition = @columns[ordinal]
      form = ColumnForms.of(definition)
      raise Unsupported unless form && form == form_of(expression.type) && definition[:type] != 'f32'
      slot = @ordinals.index(ordinal) || (@ordinals << ordinal).length - 1
      code = local("column#{slot}[row]")
      digits = form == :decimal ? ColumnForms.precision(definition) : INTEGER_DIGITS[definition[:type]]
      @scopes.last[ordinal] = Value.new(code: code, form: form, scale: form == :decimal ? ColumnForms.fixed_scale(definition) : 0, digits: digits,
                                        nullable: !@dense, raw: (slot if form == :text))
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
      raise Unsupported if form == :decimal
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
      line("table#{index} = #{name}.table")
      line("return if table#{index}.nil?")
      line("length#{index} = #{name}.length")
      line("absent#{index} = #{name}.absent?")
      @indent -= 1
      line('end')
      index
    end

    # IN over the rows of a subquery. The value is compared with each row up to the first equal one.
    def membership(expression, depth)
      raise Unsupported unless ColumnLookups.membership?(expression)
      owe
      operand = loaded(expression.args.first, depth + 1)
      index = lookup(expression)
      name = local('nil')
      negated = expression.extra[:negated] ? true : false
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
      index = lookup(expression)
      keys = join.outer.each_with_index.map do |slot, part|
        read = loaded(Expression.new(kind: :column, type: @columns[slot][:type], value: slot))
        blocks = widths[part] ? (widths[part] + 3) / 4 : "(#{read.code}.bytesize + 5) / 4"
        if blocks.is_a?(Integer) && (blocks == 1 || !read.nullable) then owe(blocks * CostSchedule::HASH_PROBE)
        else line("#{@work} += #{"#{read.code}.nil? ? 1 : " if read.nullable}#{blocks}")
        end
        read.code
      end
      found = "table#{index}.key?(#{keys.length == 1 ? keys[0] : "[#{keys.join(', ')}]"})"
      Value.new(code: local("#{'!' if expression.extra[:negated]}#{found}"), form: :boolean, nullable: false)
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
      operand = loaded(expression.args.first, depth + 1)
      return operand if source == target && target != 'decimal' && form_of(target) != :integer
      if INTEGER_DIGITS.key?(source) && INTEGER_DIGITS.key?(target)
        return operand.dup if INTEGER_DIGITS[source] <= INTEGER_DIGITS[target]
        name = strict(operand) do |result|
          assign(result, operand.code).tap { |code| in_range(code, target) }
        end
        return Value.new(code: name, form: :integer, scale: 0, digits: INTEGER_DIGITS[target], nullable: operand.nullable)
      end
      raise Unsupported unless target == 'decimal' && (source == 'decimal' || INTEGER_DIGITS.key?(source))
      decimal(operand)
    end

    def unary(expression, depth)
      operator, argument = expression.value, expression.args.first
      owe
      case operator
      when 'is null', 'is not null', 'is unknown', 'is not unknown'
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
          when :decimal then assign(result, "-#{operand.code}")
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
      left, right = expression.args.map { |argument| loaded(argument, depth + 1) }
      if COMPARISONS.key?(operator)
        same_types!(*expression.args.map(&:type), left, right)
        name = strict(left, right) { |result| compare(result, operator, left, right) }
        return Value.new(code: name, form: :boolean, nullable: nullable?(left, right))
      end
      return decimal_arithmetic(operator, decimal(left), decimal(right)) if expression.type == 'decimal'
      raise Unsupported unless expression.extra.is_a?(Hash) && expression.extra[:integer_kernel]
      type = expression.type
      integer!(left, type)
      integer!(right, type)
      name = strict(left, right) { |result| integer_arithmetic(result, operator, left.code, right.code, type) }
      Value.new(code: name, form: :integer, scale: 0, digits: INTEGER_DIGITS[type], nullable: nullable?(left, right))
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
      result = loaded(expression, depth + 1)
      result = decimal(result) if type == 'decimal'
      raise Unsupported unless result.form == form_of(type) && result.scale.to_i == (results.compact.first || result).scale.to_i
      raise Unsupported if TEMPORAL.include?(type) && expression.type != type
      line("#{name} = #{result.code}")
      results << result
    end

    # What a value that comes from one of several branches is known to be.
    def merged(name, results, type)
      present = results.compact
      raise Unsupported if present.empty?
      raise Unsupported if INTEGER_DIGITS.key?(type) && present.any? { |result| result.digits.nil? || result.digits > INTEGER_DIGITS[type] }
      Value.new(code: name, form: present.first.form, scale: present.first.scale, digits: present.filter_map(&:digits).max,
                nullable: results.include?(nil) || nullable?(*present))
    end

    def call(expression, depth)
      extra = expression.extra || {}
      name, arguments = expression.value, expression.args
      raise Unsupported if extra[:over] || extra[:filter] || extra[:filter_expr] || extra[:distinct] || extra[:within_group] || !(extra[:order_by] || []).empty?
      owe
      return coalesce(expression, depth) if name == 'coalesce'
      return character_count(arguments.first, depth) if CHARACTER_COUNTS.include?(name) && arguments.length == 1
      type = expression.type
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

    # Each kept row as an Array of the engine's values, or its slot alone for :slots.
    def emit_output(expressions)
      return line('output << row') if expressions == :slots
      raise Unsupported if expressions.length > MAX_NODES
      values = expressions.map do |expression|
        label = expression.kind == :collate ? expression.value : expression.collation
        label = nil if expression.kind != :collate && label&.lone
        expression = expression.args.first while expression.kind == :collate
        read = loaded(expression)
        type = expression.type
        if read.form == :decimal
          made = "::JedNative::Decimal.new(#{read.code}, #{read.scale}, check: false)"
        elsif TEMPORAL.include?(type)
          made = "::JedNative::Types.from_storage_value(#{constant(type)}, #{read.code})"
        elsif read.form == :text && label
          # Text takes its collation with it.
          made = "::JedNative::CollatedText.new(#{read.code}, #{constant(label)})"
        else next read.code
        end
        read.nullable ? "(#{read.code}.nil? ? nil : #{made})" : made
      end
      line("output << [#{values.join(', ')}]")
    end

    # Sort keys ---------------------------------------------------------------------------

    def load_sort(sort)
      line('absent, present, bound = cutoff') if sort.cutoff
      line("slots, #{sort.keys.each_index.map { |index| "keys#{index}" }.join(', ')} = output")
    end

    # Every row pays for its keys, whether the sort keeps it or not.
    def emit_sort_keys(sort)
      values = sort.keys.map do |key|
        loaded(key).tap { |read| key_work(read) }
      end
      return unless sort.holds
      emit_cutoff(values.first, sort) if sort.cutoff
      line('slots << row')
      values.each_with_index { |read, index| line("keys#{index} << #{read.code}") }
    end

    # Text pays for its bytes and a decimal for its digit groups.
    def key_work(read)
      return unless %i[text decimal].include?(read.form)
      guarded(read) do
        next line("#{@work} += #{read.code}.bytesize") if read.form == :text
        size, group = magnitude(read.code), MemorySchedule::DECIMAL_GROUP
        line("#{@work} += #{size} < 10000 ? #{group} : ::JedNative::ColumnProgram.groups(#{size}) * #{group} if #{size} > 0")
      end
    end

    def emit_cutoff(read, sort)
      test = "(present.nil? ? #{read.code} #{sort.descending ? '>' : '<'}#{'=' if sort.equal} bound : present)"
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
      emit_keys(keys, folds.flat_map(&:openings)) if keys
      folds.each { |fold| emit_fold(fold, keys ? '[group]' : '') }
    end

    # Finds the row's group, or opens it. Several keys are numbered one by one: each pair of numbers so
    # far has a number of its own, and that of the last is the group's.
    def emit_keys(keys, openings)
      values = keys.map do |key|
        read = loaded(key)
        raise Unsupported if read.form == :float || read.form == :text && key.kind != :column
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
      @indent -= 1
      line('end')
    end

    # What hashing one key value costs. Only text and decimals have a payload.
    def hash_work(read)
      case read.form
      when :text
        guarded(read) do
          size = local("#{read.code}.bytesize")
          line("#{@work} += #{size} <= 8 ? #{size} : 8 + (#{size} - 1) / 8")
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

    def emit_fold(fold, at)
      first, second = fold.slots.map { |slot| "slot#{slot}#{at}" }
      return line("#{first} += 1") if fold.op == :count_star
      read = fold.op == :count ? value(fold.argument) : loaded(fold.argument)
      raise Unsupported if read.form == :text && fold.argument.kind != :column
      check_fold(fold, read)
      guarded(read) do
        case fold.op
        when :count then line("#{first} += 1")
        when :sum, :average
          total = local(first)
          if fold.form == :decimal
            emit_decimal_sum(fold, first, total, read)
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
      @indent -= 1
      line('else')
      @indent += 1
      decimal_work([total, nil], [read.code, read.digits])
      line("#{slot} = #{total} + #{read.code}")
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
        @indent -= 1
        line('else')
        @indent += 1
        text_work(extreme, read.code)
        line("#{slot} = #{read.code} if (#{read.code} <=> #{extreme}) #{sign} 0")
        @indent -= 1
        line('end')
      else
        line("return if #{read.code} != #{read.code}") if fold.form == :float
        line("#{slot} = #{read.code} if #{extreme}.nil? || #{read.code} #{sign} #{extreme}")
      end
    end
  end
end
