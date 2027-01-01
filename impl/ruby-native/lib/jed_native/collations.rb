# frozen_string_literal: true

require_relative 'unicode_data'

module JedNative
  # A label is +lone+ when no other collation is loaded: no value can meet a different one, so an
  # expression does not put it on its values.
  CollationLabel = Struct.new(:name, :explicit, :conflict, :table, :default, :none, :location, :lone, keyword_init: true) do
    # The same collation, brought by the expression at this position of the statement.
    def at(position) = self.class.new(**to_h, location: position).freeze
  end

  module CollationRules
    IMPLICIT_HINT = 'You can choose the collation by applying the COLLATE clause to one or both expressions.'
    INDETERMINATE_HINT = 'Use the COLLATE clause to set the collation explicitly.'

    module_function

    def indeterminate(message = 'indeterminate collation') = Error.new('42P22', message, hint: INDETERMINATE_HINT)

    # Two implicit collations that conflict where one is needed, or a value that has none.
    def undetermined(label, message)
      return indeterminate(message) unless label.conflict
      Error.new('42P21', message, hint: IMPLICIT_HINT, position: label.location, placed: true)
    end

    def combine(labels)
      labels = labels.compact
      return nil if labels.empty?
      explicit = labels.select(&:explicit)
      if !explicit.empty?
        other = explicit.find { |label| label.name != explicit.first.name }
        raise Error.new('42P21', 'explicit collation mismatch', position: other.location, placed: true) if other
        return explicit.first
      end
      present = labels.reject(&:none)
      return labels.first if present.empty?
      labels = present
      labels = labels.reject(&:default) if labels.any? { |label| !label.default }
      # The conflict is where the second collation came from.
      second = labels.find { |label| label.conflict || label.name != labels.first.name }
      return CollationLabel.new(conflict: true, location: second.location).freeze if second
      labels.first
    end
    def label(value)
      return value.collation_label if value.is_a?(CollatedText) || value.is_a?(CollatedBpchar)
      return combine(value.map { |item| label(item) }) if value.is_a?(Array)
      nil
    end
    def wrap(value, label)
      return value unless label
      if value.is_a?(Bpchar)
        CollatedBpchar.new(value, label)
      elsif value.is_a?(ArrayValue) && value.element_type == 'bpchar'
        ArrayValue.new(value.map { |item| item && CollatedBpchar.new(item, label) }, element_type: 'bpchar', dimensions: value.dimensions, lower_bounds: value.lower_bounds)
      elsif value.is_a?(String) && !value.is_a?(Bytea) && !value.is_a?(UUID) && !value.is_a?(EnumValue)
        CollatedText.new(value, label)
      elsif value.is_a?(ArrayValue) && value.element_type == 'text'
        ArrayValue.new(value.map { |item| item && CollatedText.new(item, label) }, element_type: 'text', dimensions: value.dimensions, lower_bounds: value.lower_bounds)
      else value
      end
    end
  end

  # This transient string keeps expression metadata across materialized rows.
  # SQL equality and stored bytes remain exactly ordinary UTF-8 string bytes.
  class CollatedText < String
    attr_reader :collation_label
    def initialize(text, label)
      super(text)
      @collation_label = label
    end
  end

  module CollationComparison
    def compare(left, right)
      if left.is_a?(CollatedText) && right.is_a?(String) || right.is_a?(CollatedText) && left.is_a?(String)
        label = CollationRules.combine([CollationRules.label(left), CollationRules.label(right)])
        if label
          raise CollationRules.indeterminate if label.conflict || label.none
          return label.table.sort_key(left) <=> label.table.sort_key(right) if label.table
        end
      end
      super
    end
  end
  Types.singleton_class.prepend(CollationComparison)

  module UnicodeFunctions
    # The bounds of a range have the names of the case functions.
    def call_fold_case(name, args, context, types)
      text = args.first
      return nil if text.nil?
      return call_builtin(name, args, context, types) unless text.is_a?(String)
      return context.fold_case(text, name == 'upper' ? :upper : :lower) if context
      name == 'upper' ? text.tr('a-z', 'A-Z') : text.tr('A-Z', 'a-z')
    end
    def like(text, pattern, escape: '\\', insensitive: false, context: nil)
      if insensitive && context
        text = context.fold_case(text, :lower, simple: true)
        pattern = context.fold_case(pattern, :lower, simple: true)
        insensitive = false
      end
      super
    end
  end
  Functions.singleton_class.prepend(UnicodeFunctions)

  module Collations
    def default_collation = @default_collation || 'C'
    def default_collation=(name)
      resolve_collation(name)
      @native_select_plans&.clear if default_collation != name
      @default_collation = name.dup.freeze
    end
    def environment = @environment ||= Environment.new

    def resolve_collation(name)
      return nil if name == 'C'
      environment.collations[name] || raise(Error.new('42704', "collation #{name} is not loaded"))
    end

    def fold_case(text, direction, simple: false)
      properties = environment.unicode_properties
      return properties.fold(text, direction, simple: simple) if properties
      direction == :upper ? text.upcase(:ascii) : text.downcase(:ascii)
    end

    def collatable_type?(type) = %w[text text[] bpchar bpchar[]].include?(type)
    def table_columns(table, name = table[:name])
      super.each_with_index.map { |column, index| column.merge(collation: table[:columns][index][:collation]) }
    end
    def collation_label(name, explicit: false, default: false)
      CollationLabel.new(name: name, explicit: explicit, conflict: false, default: default, table: resolve_collation(name), lone: labeled_collations? ? nil : true).freeze
    end

    # What orders text that no column and no COLLATE gives a collation: its bytes, unless a value beside
    # it has one. The default of the database is for the columns it creates.
    def undeclared_collation = collation_label('C', default: true)

    def create_table(statement)
      if statement[:columns]
        statement = statement.merge(columns: statement[:columns].map do |column|
          collatable_type?(Types.normalize(column[:type])) && !column[:collation] ? column.merge(collation: default_collation) : column
        end)
      end
      (statement[:columns] || []).each do |column|
        validate_column_collation(column) if column[:collation]
      end
      super
    end

    def validate_column_collation(column)
      type = Types.normalize(Sequences::SERIAL_TYPES[column[:type]] || column[:type])
      raise Error.new('42804', "collations are not supported by type #{type}") unless collatable_type?(type)
      resolve_collation(column[:collation])
    end

    def compile(node, columns)
      node[:kind] == :collate ? collate_expression(node, columns) : label_expression(node, columns, super)
    end

    def collate_expression(node, columns)
      operand = compile(node[:expr], columns)
      raise Error.new('42804', "collations are not supported by type #{operand.type}") unless collatable_type?(operand.type) || %w[null unknown].include?(operand.type)
      operand.type = 'text' if %w[null unknown].include?(operand.type)
      under_collation(operand, collation_label(node[:name], explicit: true))
    end

    # An operand that its place converts to text, or to char(n), hands on the collation it has.
    def converted_text(operand, type, extra: nil)
      expression = Expression.new(kind: :cast, type: type, args: [operand], extra: extra)
      expression.collation = operand.collation if collatable_type?(operand.type) && collatable_type?(type)
      expression
    end

    def under_collation(operand, label)
      expression = Expression.new(kind: :collate, type: operand.type, args: [operand], value: label)
      expression.collation = label
      expression
    end

    def label_expression(node, columns, expression)
      if node[:collations]
        expression.collation = node[:collations].map { |name| collation_label(name, explicit: true) }.last
        return expression
      end
      # A cast to the operand's own type is the operand, which keeps its label.
      return expression if node[:kind] == :cast && expression.kind != :cast && expression.instance_variable_get(:@native_collation)
      if expression.kind == :binary && expression.value.include?('like') && !expression.args.all? { |arg| %w[text bpchar null unknown].include?(arg.type) }
        raise Error.new('42883', 'LIKE operands must be text')
      end
      if expression.kind == :column
        column = columns[expression.value]
        label = column[:collation_label] || (collation_label(column[:collation] || 'C') if collatable_type?(expression.type))
      elsif expression.kind == :outer
        column = @outer[-1 - expression.value[0]][0][expression.value[1]]
        label = column[:collation_label] || (collation_label(column[:collation]) if column[:collation])
      elsif %i[initplan query_value].include?(expression.kind) && collatable_type?(expression.type) && @environment && !@environment.collations.empty?
        # A subquery's value carries its column's collation.
        label = view_query_columns(expression.value, nil, outer_columns(columns)).first&.dig(:collation_label)
      else
        children = if expression.kind == :case
          expression.args[1].map(&:last) + [expression.args[2]]
        else
          expression.args.is_a?(Array) ? expression.args.flatten.select { |item| item.is_a?(Expression) } : []
        end
        children = expression.extra[:aggregate_order].map(&:first) if expression.kind == :call && expression.extra&.dig(:within_group)
        children = children.compact
        label = expression.instance_variable_get(:@native_collation) if expression.kind == :domain_check
        label ||= combine_collations(node, columns, children)
        label ||= CollationRules.label(expression.value) if expression.kind == :literal
        label ||= undeclared_collation if expression.kind == :literal && collatable_type?(expression.type)
      end
      label = undeclared_collation if expression.kind == :cast && expression.extra&.dig(:type_mod) && label&.none
      if expression.kind == :binary && expression.value != '||' && label
        raise CollationRules.indeterminate if label.conflict
        # A bare NULL is no text, so a comparison with one is under no collation.
        label = nil if expression.args.any? { |operand| operand.type == 'null' }
      end
      expression.collation = label if label
      if expression.kind == :call && %w[greatest least nullif min max width_bucket].include?(expression.value) && (label&.conflict || label&.none)
        raise CollationRules.indeterminate
      end
      expression
    end

    # Resolves the expressions of an index: of them only a column, COLLATE and || hand on a collation,
    # so that stored keys and members never change their meaning (collation.md §1).
    def with_storage_collations
      previous, @underway.storage_collations = @underway.storage_collations, true
      yield
    ensure
      @underway.storage_collations = previous
    end

    def stored_expression(node, expression)
      return expression if !labeled_collations? || !collatable_type?(expression.type) || expression.kind == :literal
      return expression if %i[column collate resolved_expression].include?(node[:kind]) || node[:kind] == :binary && node[:op] == '||'
      under_collation(expression, undeclared_collation)
    end

    # An operand that is no text has no collation to hand on, whatever it compared itself.
    def combine_collations(node, columns, children)
      CollationRules.combine(children.filter_map { |child| child.instance_variable_get(:@native_collation) if collatable_type?(child.type) })
    rescue Error => error
      # A runtime label has no location, so the statement's own text is asked where the mismatch is.
      query_expression_collation(node, columns, {}, ParameterBindings.new(self, nil)) unless error.position || node[:kind] == :resolved_expression
      raise error
    end

    def cast_value(value, type, source_type: nil)
      return value if type == 'text' && value.is_a?(CollatedText)
      super(value, type, source_type: source_type)
    end

    def evaluate_collate(expression, row, group = nil)
      CollationRules.wrap(evaluate(expression.args[0], row, group), expression.value)
    end

    def evaluate_like(expression, row, group = nil)
      charge_checked
      left = text_operand(expression.args[0], expression.collation, row, group)
      right = text_operand(expression.args[1], expression.collation, row, group)
      return nil if left.nil? || right.nil?
      operator = expression.value
      answer = Functions.like(left, right, insensitive: operator.end_with?('ilike'), context: self)
      operator.start_with?('not ') ? !answer : answer
    end

    def evaluate_text_equality(expression, row, group = nil)
      charge_checked
      left = text_operand(expression.args[0], expression.collation, row, group)
      right = text_operand(expression.args[1], expression.collation, row, group)
      return nil if left.nil? || right.nil?
      CollationRules.combine([CollationRules.label(left), CollationRules.label(right)]) unless expression.collation
      scalar_work(expression.value, left, right)
      answer = left == right
      expression.value == '=' ? answer : !answer
    end

    # An operand of a text comparison. Under the only collation there is, a labeled operand is
    # read as its bytes at once: a label, a string class, or methods that its value brings do not
    # count. A parameter has no label and keeps them.
    def text_operand(operand, label, row, group)
      value = evaluate(operand, row, group)
      return value if value.nil? || !label&.lone || !operand.collation
      value.instance_of?(String) ? String.new(value) : CollationRules.wrap(value, operand.collation)
    end

    def evaluate_text_ordering(expression, row, group = nil)
      charge_checked
      left = text_operand(expression.args[0], expression.collation, row, group)
      right = text_operand(expression.args[1], expression.collation, row, group)
      return nil if left.nil? || right.nil?
      label = expression.collation || CollationRules.combine([CollationRules.label(left), CollationRules.label(right)])
      raise CollationRules.indeterminate if label&.conflict || label&.none
      if label&.table
        charge_checked(collation_comparison_points(left, right))
        left, right = CollationRules.wrap(left, label), CollationRules.wrap(right, label)
      else
        scalar_work(expression.value, left, right)
      end
      return Types.binary(expression.value, left, right, type: expression.type) unless left.instance_of?(String) && right.instance_of?(String)
      ordered?(expression.value, left <=> right)
    end

    def collation_points(value)
      return value.length if value.is_a?(String)
      # A bpchar's sort key is built from its stripped text (bpchar.md §4).
      return value.stripped.length if value.is_a?(Bpchar)
      return value.sum { |item| collation_points(item) } if value.is_a?(Array)
      0
    end

    def collation_comparison_points(left, right)
      return collation_points(left) + collation_points(right) unless left.is_a?(Array) && right.is_a?(Array)
      cost = 0
      left.zip(right).take([left.length, right.length].min).each do |a, b|
        break if a.nil? || b.nil?
        cost += collation_comparison_points(a, b)
        break unless Types.compare(a, b).zero?
      end
      cost
    end

    # The code points an ordering comparison of two collated values decorates.
    # False when no collation orders them, so the pair is charged by length.
    def charge_collated_ordering(left, right)
      return false if left.nil? || right.nil?
      return false unless left.is_a?(CollatedText) || right.is_a?(CollatedText) || left.is_a?(CollatedBpchar) || right.is_a?(CollatedBpchar) || left.is_a?(ArrayValue)
      return false unless CollationRules.combine([CollationRules.label(left), CollationRules.label(right)])&.table
      points = collation_comparison_points(left, right)
      charge_checked(points) if points.positive?
      true
    end

    def order_compare(left, right, order)
      return super if left.is_a?(Integer) && right.is_a?(Integer)
      unless left.nil? || right.nil?
        left_label, right_label = CollationRules.label(left), CollationRules.label(right)
        if left_label || right_label
          label = CollationRules.combine([left_label, right_label])
          raise CollationRules.undetermined(label, 'indeterminate collation') if label.conflict || label.none
        end
      end
      super
    end
  end
  Engine.prepend(Collations)
end
