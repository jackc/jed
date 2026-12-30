# frozen_string_literal: true

module JedNative
  # Query shape is immutable within a catalog version. Reuse it across the
  # pushdown passes, and execute long single-input chains with an explicit stack.
  module DeepQueries
    def run(statement, params = [])
      @native_query_shape_cache = {}.compare_by_identity
      super
    ensure
      @native_query_shape_cache = nil
    end

    def view_query_columns(query, ctes = nil, outer = [])
      depth = @native_query_metadata_depth || 0
      if depth >= 16
        @native_query_metadata_depth = 0
        return Fiber.new { view_query_columns(query, ctes, outer) }.resume
      end
      @native_query_metadata_depth = depth + 1
      return super unless @native_query_shape_cache
      scope = [ctes || @ctes.transform_values(&:columns), outer]
      cached = (@native_query_shape_cache[query] ||= {})
      return cached[scope].map(&:dup) if cached.key?(scope)
      result = super
      cached[scope] = result.map(&:dup)
      result
    ensure
      @native_query_metadata_depth = depth
    end

    # A view read from a file keeps no column types (views.md §3). Its body reads nothing around the
    # reference, so one derivation serves the statement.
    def view_schema(view)
      return super if view[:schema]
      derive = -> { planning_scope(ctes: {}, outer: []) { super(view) } }
      return derive.call unless @native_query_shape_cache
      cached = (@native_query_shape_cache[view] ||= {})
      (cached[:schema] ||= derive.call).map(&:dup)
    end
  end
  Engine.prepend(DeepQueries)
end
