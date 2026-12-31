# frozen_string_literal: true

module JedNative
  # Query shape is immutable within a catalog version. Reuse it across the
  # pushdown passes, and execute long single-input chains with an explicit stack.
  module DeepQueries
    def run(statement, params = [])
      @kept.query_shape_cache = {}.compare_by_identity
      super
    ensure
      @kept.query_shape_cache = nil
    end

    def view_query_columns(query, ctes = nil, outer = [])
      depth = @underway.query_metadata_depth || 0
      if depth >= 16
        @underway.query_metadata_depth = 0
        return Fiber.new { view_query_columns(query, ctes, outer) }.resume
      end
      @underway.query_metadata_depth = depth + 1
      return super unless @kept.query_shape_cache
      scope = [ctes || @ctes.transform_values(&:columns), outer]
      cached = (@kept.query_shape_cache[query] ||= {})
      return cached[scope].map(&:dup) if cached.key?(scope)
      result = super
      cached[scope] = result.map(&:dup)
      result
    ensure
      @underway.query_metadata_depth = depth
    end

    # A view read from a file keeps no column types (views.md §3). Its body reads nothing around the
    # reference, so one derivation serves the statement.
    def view_schema(view)
      return super if view[:schema]
      with_query_shapes do
        cached = (@kept.query_shape_cache[view] ||= {})
        (cached[:schema] ||= planning_scope(ctes: {}, outer: []) { super(view) }).map(&:dup)
      end
    end

    private

    # A cursor plans outside +run+. Without shapes to reuse, each level of a nested body resolves the
    # one below it twice.
    def with_query_shapes
      return yield if @kept.query_shape_cache
      begin
        @kept.query_shape_cache = {}.compare_by_identity
        yield
      ensure
        @kept.query_shape_cache = nil
      end
    end
  end
  Engine.prepend(DeepQueries)
end
