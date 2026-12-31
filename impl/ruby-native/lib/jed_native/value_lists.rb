# frozen_string_literal: true

module JedNative
  # A long run of ORs, which is what `x IN (a, b, …)` resolves to. It is one node for each value deep, so it
  # is evaluated in a loop. Where the arms at its start compare one column with constants or parameters, a
  # lookup finds the first equal value, and the charges follow from its place: one for each OR, and one for
  # each comparison up to it.
  class ValueList
    # Fewer arms than this are evaluated node by node.
    LEAST = 8
    TYPES = [*Types::INTEGER_BITS.keys, 'uuid'].freeze

    # The arms of the run that ends in `expression`, or nil.
    def self.arms(expression)
      arms = []
      while expression.kind == :binary && expression.value == 'or'
        arms << expression.args[1]
        expression = expression.args[0]
      end
      arms.push(expression).reverse if arms.length >= LEAST - 1
    end

    # Kept on the node, once its compilation is over.
    def self.of(expression)
      return expression.value_list unless expression.value_list.nil?
      list = (arms = arms(expression)) && new(arms) || false
      expression.value_list = list unless expression.frozen?
      list
    end

    # Whether the values of `expression`, which has a row's column on the left, equal each other as Ruby
    # objects do and cost nothing beside the comparison.
    def self.plain?(expression, type = expression.args[1].type)
      column = expression.args[0]
      column.kind == :column && TYPES.include?(column.type) &&
        (column.type == type || [column.type, type].all? { |name| Types::INTEGER_BITS.key?(name) })
    end

    # Whether it is `x = ANY (array)` with such values, in an array that is a constant or a parameter.
    def self.any?(expression)
      data, array = expression.extra, expression.args[1]
      data[:op] == '=' && data[:quantifier] == 'any' && value?(array) && array.type.end_with?('[]') && plain?(expression, array.type.delete_suffix('[]'))
    end

    def self.value?(node) = node.kind == :literal || node.kind == :param

    # `count` arms at the start are answered by a lookup. The `rest` are evaluated.
    attr_reader :length, :count, :rest

    def initialize(arms)
      @length = arms.length
      first = arms[0].args&.first
      listed = arms.take_while { |arm| arm.kind == :binary && arm.value == '=' && ValueList.plain?(arm) && ValueList.value?(arm.args[1]) && arm.args[0].value == first.value }
      listed = [] if listed.length < LEAST
      @count = listed.length
      @column = first
      @values = listed.map { |arm| arm.args[1] }
      @rest = arms.drop(@count)
    end

    # Whether a lookup answers all of it.
    def listed? = @rest.empty?
    attr_reader :column

    # Where the values are in the list, which stays the same for constants.
    def members(engine)
      return @members if @members
      members = ColumnLookups.members(@values.map { |value| engine.evaluate(value, []) })
      @members = members if @values.all? { |value| value.kind == :literal }
      members
    end
  end

  module ValueLists
    def evaluate_or_run(expression, row, group = nil)
      list = ValueList.of(expression)
      charge_checked(list.length - 1)
      unknown, arms = false, list.rest
      if list.count.positive?
        if (members = value_members(expression))
          value = row[list.column.value]
          position = members.positions[value] unless value.nil?
          charge_checked(position || list.count)
          return true if position
          unknown = value.nil? || members.absent?
        else
          arms = ValueList.arms(expression)
        end
      end
      arms.each do |arm|
        result = evaluate(arm, row, group)
        return true if result == true
        unknown ||= result.nil?
      end
      unknown ? nil : false
    end

    # `x = ANY (array)` with plain values.
    def evaluate_any_equal(expression, row, _group = nil)
      charge_checked
      members = value_members(expression) or return
      value = row[expression.args[0].value]
      position = members.positions[value] unless value.nil?
      charge_checked(position || members.length)
      position ? true : members.absent? || value.nil? && !members.length.zero? ? nil : false
    end

    # Where the values are that an expression lists, found once for the parameters of a statement. nil when
    # there is no array, or when a parameter in a run of ORs fails, which its own comparison has to report.
    def value_members(expression)
      known = (@underway.listed_members ||= {}.compare_by_identity)[expression]
      return known[1] if known && known[0].equal?(@params)
      members = if expression.kind == :quantified
        values = evaluate(expression.args[1], [])
        ColumnLookups.members(values) if values
      else
        begin
          ValueList.of(expression).members(self)
        rescue Error
          nil
        end
      end
      @underway.listed_members[expression] = [@params, members]
      members
    end
  end
  Engine.include(ValueLists)
end
