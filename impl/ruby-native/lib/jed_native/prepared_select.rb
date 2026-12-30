# frozen_string_literal: true

module JedNative
  # What a plan may be kept across executions with: the state it was resolved
  # under, and the expressions whose resolution reads nothing else.
  module PreparedSelect
    CACHE_ENTRIES = 64
    STATEFUL_FUNCTIONS = %w[nextval currval setval lastval now
                            current_date current_time localtime localtimestamp
                            clock_timestamp uuidv4 gen_random_uuid uuidv7 random].freeze

    private

    # A catalog change can replace a bound overload without changing the table
    # or the prepared statement.
    def read_plan_context
      [@types, @enums, @domains, @stored_definitions, @environment, timezone, default_collation]
    end

    def cacheable_expression?(node, host: false)
      return true unless node
      case node[:kind]
      when :literal, :column, :param, :star then true
      when :cast, :unary then cacheable_expression?(node[:expr], host: host)
      when :binary then cacheable_expression?(node[:left], host: host) && cacheable_expression?(node[:right], host: host)
      when :call
        !STATEFUL_FUNCTIONS.include?(node[:name]) && !node[:over] && !node[:filter] && !node[:within_group] && !Functions.aggregate?(node[:name]) && (node[:args] || []).all? { |arg| cacheable_expression?(arg, host: host) }
      else false
      end
    end
  end
  Engine.prepend(PreparedSelect)
end
