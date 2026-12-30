# frozen_string_literal: true

module JedNative
  # The jsonb_ops query tree follows gin.md §2.2. Extraction only walks the
  # already parsed path; document evaluation remains the residual predicate.
  class JsonPathGin
    def initialize(codec, path, prefix)
      @codec, @strict, @prefix = codec, path.strict, prefix
    end

    def extract(path, operator)
      operator == '@@' ? predicate(path.root, []) : walk(path.root, [], nil)
    end

    def node(mode, parts)
      terms, children = [], []
      parts.compact.each do |part|
        if part[:mode] == mode || part[:children].empty? && part[:terms].length == 1
          terms.concat(part[:terms])
          children.concat(part[:children])
        else
          children << part
        end
      end
      terms = terms.uniq.sort
      return nil if terms.empty? && children.empty?
      return children.first if terms.empty? && children.length == 1
      { mode: mode, terms: terms, children: children }
    end

    def leaf(term) = { mode: :all, terms: [@prefix + term], children: [] }

    def predicate(expression, accessors, negated = false)
      case expression[:kind]
      when :not then predicate(expression[:expr], accessors, !negated)
      when :connective
        mode = (expression[:op] == '&&') != negated ? :all : :any
        parts = [expression[:left], expression[:right]].map { |part| predicate(part, accessors, negated) }
        return nil if mode == :any && parts.any?(&:nil?)
        node(mode, parts)
      when :comparison
        return nil if negated || expression[:op] != '=='
        scalar, path = expression.values_at(:left, :right)
        scalar, path = path, scalar unless scalar[:kind] == :literal
        return nil unless scalar[:kind] == :literal
        walk(path, accessors, scalar)
      when :exists
        walk(expression[:expr], accessors, nil) unless negated
      end
    end

    def walk(expression, enclosing, scalar)
      base = expression[:kind] == :path ? expression[:base] : expression
      return nil unless %i[root current].include?(base[:kind])
      accessors = base[:kind] == :root ? [] : enclosing.dup
      parts = []
      (expression[:steps] || []).each do |step|
        case step[:kind]
        when :filter then parts << predicate(step[:expr], accessors)
        when :member, :members, :descendants, :elements, :subscript then accessors << step
        else return node(:all, parts)
        end
      end
      if scalar
        accessors.reverse_each do |step|
          parts << leaf(@codec.gin_jsonb_framed(1, step[:name])) if step[:kind] == :member
        end
        value = scalar[:value]
        tag = case value
        when nil then [:null]
        when true, false then [:bool, value]
        when String then [:str, value]
        else [:num, value.to_s]
        end
        if value.is_a?(String)
          last = accessors.last&.dig(:kind)
          as_key = @strict && (last.nil? || %i[elements subscript].include?(last))
          either = !@strict || last == :descendants
          if either
            parts << node(:any, [leaf(@codec.gin_jsonb_scalar_term(tag, false)), leaf(@codec.gin_jsonb_scalar_term(tag, true))])
          else
            parts << leaf(@codec.gin_jsonb_scalar_term(tag, as_key))
          end
        else
          parts << leaf(@codec.gin_jsonb_scalar_term(tag, false))
        end
      end
      node(:all, parts)
    end
  end

  module GinQueries
    def auxiliary_term(term, key, kind)
      if kind == 'gin' && key.type == 'jsonb'
        if term.kind == :jsonpath_function && term.extra&.dig(:operator)
          left, right = term.args
          return [term.value == 'jsonb_path_match' ? '@@' : '@?', right] if same_key_expression?(key, left) && scan_constant?(right)
        elsif term.kind == :json_operator && term.value == '<@'
          left, right = term.args
          return ['@>', left] if same_key_expression?(key, right) && scan_constant?(left)
        end
      end
      super
    end

    def gin_query_terms(stored, name, arm)
      position, operator, source = arm
      return super unless %w[@? @@].include?(operator)
      value = scan_constant_value(source)
      return [[], :all] if value.nil?
      path = JsonPathValue.parse(value)
      metadata = stored[:native_auxiliary_indexes][name]
      prefix = metadata[:columns].length > 1 ? [position].pack('C') : ''.b
      tree = JsonPathGin.new(stored[:native_auxiliary_codec], path, prefix).extract(path, operator)
      tree && [tree, :tree]
    end

  end
  Engine.prepend(GinQueries)
end
