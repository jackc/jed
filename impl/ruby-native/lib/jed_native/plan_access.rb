# frozen_string_literal: true

module JedNative
  # One way to read a base table (indexes.md §5, estimator.md §9.1). Bounds hold
  # expressions over the table's own columns; an earlier join input's column
  # appears as an `:outer` expression marked `native_sibling`.
  class PlanAccess
    # One key column fixed by equalities; `ranges` are its other bounds.
    Equality = Struct.new(:key, :column, :type, :sources, :ranges)
    Range = Struct.new(:key, :column, :type, :terms)
    # One disjunct of a key's interval set: comparisons, and an array or
    # subquery whose elements are points.
    Interval = Struct.new(:terms, :array)
    Member = Struct.new(:key, :column, :type, :intervals, :source, :clip, :point)

    RANKS = { primary: 0, secondary: 1, gist: 2, gin: 3, primary_interval: 4, secondary_interval: 5, full: 6 }.freeze
    INDEX_KINDS = %i[secondary secondary_interval].freeze

    attr_reader :kind, :name, :equalities, :range, :members, :key_count, :bound, :unique, :partial
    attr_accessor :count_only, :fold_column, :covered, :endpoint, :source_on

    def initialize(kind, name: nil, equalities: [], range: nil, members: nil, key_count: 0, bound: nil, unique: false, partial: nil)
      @kind = kind
      @name = name
      @equalities = equalities
      @range = range
      @members = members
      @key_count = key_count
      @bound = bound
      @unique = unique
      @partial = partial
    end

    FULL = new(:full).freeze

    def full? = @kind == :full
    def index? = INDEX_KINDS.include?(@kind)
    def interval_set? = !@members.nil?
    def rank = [RANKS.fetch(@kind), @name.to_s.b]

    # Rows arrive in storage-key order.
    def storage_order? = !index?

    # Every key column is fixed to one value.
    def point?
      @kind == :primary && @equalities.length == @key_count && @range.nil?
    end

    def terms
      @equalities.flat_map { |equality| equality.sources.map(&:term) + equality.ranges.map(&:term) } + (@range ? @range.terms.map(&:term) : [])
    end
  end

  # The access paths a predicate opens on one table.
  module PlanAccessPaths
    MAX_KEY_SET_PROBES = 65_536
    # A global column that is neither the table's own nor a readable sibling.
    FOREIGN_COLUMN = 1 << 40

    Source = Struct.new(:expression, :term)

    # The predicate as the table sees it: own columns renumbered from zero,
    # readable sibling columns as outer values, others unmatchable.
    def localize(expression, table, siblings = nil)
      cache = @localized[[table.offset, table.columns.length, siblings]] ||= {}.compare_by_identity
      localize_node(expression, table, siblings, cache)
    end

    # A subtree that reads no moved column keeps its identity.
    def localize_node(node, table, siblings, cache)
      return node.map { |item| localize_node(item, table, siblings, cache) } if node.is_a?(Array)
      return node unless node.is_a?(Expression)
      return cache[node] if cache.key?(node)

      cache[node] = if node.kind == :column
        localize_column(node, table, siblings)
      elsif node.args.nil? || node.args.empty?
        node
      else
        chain = node.kind == :binary && %w[and or].include?(node.value)
        localize_chain(node, table, siblings, cache) if chain
        args = node.args.map { |argument| localize_node(argument, table, siblings, cache) }
        same_items?(args, node.args) ? node : node.dup.tap { |copy| copy.args = args }
      end
    end

    # A long AND or OR chain is a deep left spine: visit it from the bottom.
    def localize_chain(node, table, siblings, cache)
      spine = []
      link = node.args[0]
      while link.kind == :binary && link.value == node.value && !cache.key?(link)
        spine << link
        link = link.args[0]
      end
      spine.reverse_each { |part| localize_node(part, table, siblings, cache) } if spine.length > 1
    end

    def same_items?(left, right)
      left.each_with_index.all? do |item, index|
        item.equal?(right[index]) || item.is_a?(Array) && right[index].is_a?(Array) && item.length == right[index].length && same_items?(item, right[index])
      end
    end

    def localize_column(node, table, siblings)
      local = table.local(node.value)
      return node if local == node.value

      copy = node.dup
      if local
        copy.value = local
      elsif siblings&.any? { |range| range.cover?(node.value) }
        copy.kind = :outer
        copy.value = [0, node.value]
        copy.extra = (node.extra.is_a?(Hash) ? node.extra : {}).merge(native_sibling: true)
      else
        copy.value = FOREIGN_COLUMN + node.value
      end
      copy
    end

    # Key bounds ----------------------------------------------------------

    def seekable_type?(type) = type == 'bpchar' || @engine.send(:tuple_scalar_key?, type)

    def column_expression(table, ordinal)
      Expression.new(kind: :column, type: table.column_type(ordinal), value: ordinal)
    end

    # The key collation a bound must compare under; :none when it may not be used.
    def key_collation(table, ordinal)
      name = table.columns[ordinal][:collation]
      return '' if name.nil? || name == 'C'

      table.stored[:collation_skew].to_a.include?(name) ? :none : name
    end

    # A bare NULL is no text, so a comparison with one is under no collation.
    def comparison_collation(expression)
      return '' if expression.kind == :binary && expression.args.any? { |operand| operand.type == 'null' }

      label = expression.instance_variable_get(:@native_collation)
      name = label&.name
      name.nil? || name == 'C' ? '' : name
    end

    # [operator, source] when a comparison bounds the key by a constant.
    def bound_term(expression, key, type, collation)
      shape = shape(expression)
      return nil unless shape.kind == :compare && shape.op != '<>'
      return nil if text_type?(type) && comparison_collation(expression) != collation && !(shape.op == '=' && key.kind != :column)

      if same?(key, shape.lhs) && constant_source?(shape.rhs, type)
        PlanSelectivity::BoundTerm.new(shape.op, shape.rhs, expression)
      elsif same?(key, shape.rhs) && constant_source?(shape.lhs, type)
        PlanSelectivity::BoundTerm.new(PlanShape::FLIPPED[shape.op], shape.lhs, expression)
      end
    end

    def text_type?(type) = %w[text bpchar].include?(type)

    def constant_source?(expression, type)
      shape = shape(expression)
      case shape.kind
      when :param, :null, :outer, :sibling then true
      when :const
        return false if expression.extra.is_a?(Hash) && expression.extra[:subquery_origin]

        shape.type == type || integer_type?(shape.type) && integer_type?(type) || PlanFacts::FLOAT_TYPES.include?(shape.type) && PlanFacts::FLOAT_TYPES.include?(type)
      else false
      end
    end

    # `key < $1 + 1`: the parameter's offset stays a bound on an integer key.
    def offset_term(expression, key, type)
      shape = shape(expression)
      return nil unless shape.kind == :compare && %w[< <= > >=].include?(shape.op) && integer_type?(type)

      operand, source, operator = shape.lhs, shape.rhs, shape.op
      operand, source, operator = source, operand, PlanShape::FLIPPED[operator] if same?(key, source)
      return nil unless same?(key, operand) && source.type == type

      arithmetic = shape(source)
      return nil unless arithmetic.kind == :arithmetic && %w[+ -].include?(arithmetic.op)
      return nil unless shape(arithmetic.lhs).kind == :param && shape(arithmetic.rhs).kind == :const && arithmetic.rhs.value.is_a?(Integer)

      PlanSelectivity::BoundTerm.new(operator, source, expression)
    end

    # Equalities on a prefix of the keys, then bounds on the next one.
    # `keys` is [[key expression, column ordinal or nil, collation or :none]].
    def key_prefix(terms, keys, offsets: false)
      equalities = []
      keys.each do |key, column, collation|
        type = key.type
        break if collation == :none || !seekable_type?(type)

        sources = []
        ranges = []
        terms.each do |term|
          bound = bound_term(term, key, type, collation)
          bound ||= offset_term(term, key, type) if offsets
          next unless bound

          bound.op == '=' ? sources << Source.new(bound.source, term) : ranges << bound
        end
        if sources.empty?
          return [equalities, ranges.empty? ? nil : PlanAccess::Range.new(key, column, type, ranges)]
        end

        equalities << PlanAccess::Equality.new(key, column, type, sources, offsets ? ranges : [])
      end
      [equalities, nil]
    end

    def primary_keys(table)
      table.primary_key.map { |ordinal| [column_expression(table, ordinal), ordinal, key_collation(table, ordinal)] }
    end

    def index_keys(table, metadata)
      metadata[:expressions].each_with_index.map do |key, position|
        collation = if key.kind == :column
          key_collation(table, key.value)
        else
          name = metadata[:collations]&.[](position)
          name.nil? || name == 'C' ? '' : :none
        end
        [key, key.kind == :column ? key.value : nil, collation]
      end
    end

    # The index's keys when all of them are declared as plain columns.
    def index_columns(metadata)
      metadata[:columns].include?(nil) ? nil : metadata[:columns]
    end

    def secondary_indexes(table)
      (table.stored[:native_secondary_metadata] || {}).sort_by { |name, _| name.b }
    end

    def unique_index?(metadata) = !!metadata[:definition][:unique]

    def primary_access(table, terms)
      keys = primary_keys(table)
      return nil if keys.empty?

      equalities, range = key_prefix(terms, keys, offsets: true)
      return nil if equalities.empty? && range.nil?

      PlanAccess.new(:primary, equalities: equalities, range: range, key_count: keys.length, unique: true)
    end

    def secondary_access(table, name, metadata, terms)
      equalities, range = key_prefix(terms, index_keys(table, metadata))
      return nil if equalities.empty? && range.nil? || !skippable?(metadata[:expressions].drop(equalities.length))

      PlanAccess.new(:secondary, name: name, equalities: equalities, range: range, key_count: metadata[:expressions].length,
                                 unique: unique_index?(metadata), partial: metadata[:predicate])
    end

    # Interval sets -------------------------------------------------------

    # In a tuple an equality makes the member a point, which a set of ranges
    # would not be. The ranges still clip a key's only column.
    def key_members(table, terms, columns, primary: false)
      members = []
      columns.each do |ordinal|
        type = table.column_type(ordinal)
        collation = key_collation(table, ordinal)
        break if collation == :none || !seekable_type?(type)

        key = column_expression(table, ordinal)
        intervals = source = nil
        terms.each do |term|
          next unless %i[or in_list quantified subquery initplan].include?(shape(term).kind)

          intervals = interval_union(term, key, type, collation)
          next unless intervals

          source = term
          break
        end
        clip = terms.filter_map { |term| bound_term(term, key, type, collation) unless term.equal?(source) }
        equality = clip.any? { |term| term.op == '=' }
        points = intervals && point_intervals?(intervals)
        intervals = source = nil if equality && !points && !(primary && columns.length == 1)
        member = PlanAccess::Member.new(key, ordinal, type, intervals, source, clip, equality || points || false)
        if member.point
          members << member
          next
        end
        members << member if intervals || !clip.empty?
        break
      end
      members.any?(&:intervals) ? members : nil
    end

    def point_intervals?(intervals)
      intervals.all? { |interval| interval.array || !interval.terms.empty? && interval.terms.all? { |term| term.op == '=' } }
    end

    # A disjunction whose every branch bounds the key, or nil.
    def interval_union(expression, key, type, collation)
      disjuncts(expression).map do |branch|
        array = point_array(branch, key, type, collation)
        next PlanAccess::Interval.new([], array) if array

        terms = []
        conjuncts(branch).each do |part|
          if (term = bound_term(part, key, type, collation))
            terms << term
          elsif array.nil? && (array = point_array(part, key, type, collation))
            next
          else
            return nil
          end
        end
        PlanAccess::Interval.new(terms, array)
      end
    end

    # The array or subquery of `key = ANY (...)` whose elements are key points.
    def point_array(expression, key, type, collation)
      shape = shape(expression)
      case shape.kind
      when :initplan
        return nil unless %i[in quantified].include?(shape.value) && shape.lhs && same?(key, shape.lhs)
        return nil if expression.extra[:row_value] || !member_types?(type, expression.extra[:field_types]&.first)

        usable = shape.value == :in ? !shape.negated && collation == '' : shape.op == '=' && !shape.all && comparison_collation(expression) == collation
        usable ? expression : nil
      when :quantified
        return nil unless shape.op == '=' && !shape.all && same?(key, shape.lhs)
        return nil if text_type?(type) && comparison_collation(expression) != collation

        point_array_source?(shape.rhs, type) ? shape.rhs : nil
      end
    end

    # A subquery's integer or decimal value meets a float key as an f64 (float.md §6).
    def member_types?(type, element)
      point_types?(type, element) || PlanFacts::FLOAT_TYPES.include?(type) && (integer_type?(element) || element == 'decimal')
    end

    def point_types?(type, element)
      return false unless element
      return true if type == element || type == 'text' && element == 'unknown'
      return PlanFacts::FLOAT_TYPES.include?(element) if PlanFacts::FLOAT_TYPES.include?(type)

      numeric = ->(name) { integer_type?(name) || name == 'decimal' }
      numeric.call(type) && numeric.call(element)
    end

    def point_array_source?(array, type)
      shape = shape(array)
      element = array.type.to_s.delete_suffix('[]')
      case shape.kind
      when :null then true
      when :param, :const, :outer, :sibling then point_types?(type, element)
      when :array
        exact = element == type || integer_type?(type) && shape.args.all? { |item| shape(item).kind == :null || shape(item).kind == :const && item.value.is_a?(Integer) }
        exact && shape.args.all? { |item| constant_source?(item, type) }
      else false
      end
    end

    def primary_interval_access(table, terms)
      columns = table.primary_key
      members = columns.empty? ? nil : key_members(table, terms, columns, primary: true)
      members && PlanAccess.new(:primary_interval, members: members, key_count: columns.length, unique: true)
    end

    # A walk passes over the entry's columns after its bound by their encoded
    # lengths; jsonb has none.
    def skippable?(keys) = keys.none? { |key| %w[json jsonb jsonpath record].include?(key.type) }

    def secondary_interval_access(table, name, metadata, terms)
      columns = index_columns(metadata)
      members = columns && key_members(table, terms, columns)
      return nil unless members

      lead = members.first
      return nil if !skippable?([lead.key]) && !(lead.intervals && point_intervals?(lead.intervals) && lead.intervals.none? { |interval| interval.array && shape(interval.array).kind == :initplan })

      free = members.each_index.find { |index| index.positive? && (members[index].intervals || !members[index].point) } || members.length
      return nil unless skippable?(metadata[:expressions].drop(free))

      PlanAccess.new(:secondary_interval, name: name, members: members, key_count: columns.length,
                                          unique: unique_index?(metadata), partial: metadata[:predicate])
    end

    # Inventories ---------------------------------------------------------

    def implied?(predicate, terms) = @engine.planning_answer(:partial_predicate_implied?, predicate, terms)

    # Every access path a filter opens, in tie-break order.
    def access_paths(filter, table, partial_scans: false)
      return [PlanAccess::FULL] if filter.nil? || table.attachment?

      terms = conjuncts(localize(filter, table))
      paths = [PlanAccess::FULL]
      paths << primary_access(table, terms) << primary_interval_access(table, terms)
      secondary_indexes(table).each do |name, metadata|
        next if metadata[:predicate] && !implied?(metadata[:predicate], terms)

        bound = secondary_access(table, name, metadata, terms)
        if bound.nil? && partial_scans && metadata[:predicate] && skippable?(metadata[:expressions]) && index_keys(table, metadata).none? { |_, _, collation| collation == :none }
          bound = PlanAccess.new(:secondary, name: name, key_count: metadata[:expressions].length, unique: unique_index?(metadata), partial: metadata[:predicate])
        end
        paths << bound << secondary_interval_access(table, name, metadata, terms)
      end
      unless (table.stored[:native_auxiliary_indexes] || {}).empty?
        @engine.send(:auxiliary_scan_bounds, table.stored, conjunction(terms)).each do |bound|
          next if table.nullable && bound[:kind] == 'gist' && !plain_auxiliary?(table, bound)

          paths << auxiliary_access(table, bound)
        end
      end
      paths.compact.sort_by(&:rank)
    end

    # Join probes ---------------------------------------------------------

    def sibling?(expression) = shape(expression).kind == :sibling

    def reads_sibling?(expression)
      @engine.send(:expression_nodes, expression).any? { |node| sibling?(node) }
    end

    def member_probes?(member)
      sources = member.clip.map(&:source) + (member.intervals || []).flat_map { |interval| interval.terms.map(&:source) + array_sources(interval.array) }
      sources.any? { |source| sibling?(source) }
    end

    def array_sources(array)
      return [] unless array

      shape(array).kind == :array ? shape(array).args : [array]
    end

    # A partial index serves a probe when ON alone implies its predicate, or
    # when ON and WHERE do and a NULL-extended row could not satisfy it.
    def probe_admissible?(predicate, on, where)
      predicate.nil? || implied?(predicate, on) || rejects_null?(predicate) && implied?(predicate, on + where)
    end

    def rejects_null?(predicate)
      shape = shape(predicate)
      bare = ->(operand) { operand && shape(operand).kind == :column }
      case shape.kind
      when :and then rejects_null?(shape.lhs) || rejects_null?(shape.rhs)
      when :or then rejects_null?(shape.lhs) && rejects_null?(shape.rhs)
      when :in_list then disjuncts(predicate).all? { |part| rejects_null?(part) }
      when :compare then bare.call(shape.lhs) || bare.call(shape.rhs)
      when :is_null then shape.negated && bare.call(shape.lhs)
      when :column then true
      when :not then bare.call(shape.lhs)
      when :quantified then !shape.all && bare.call(shape.lhs)
      when :like, :regex then bare.call(shape.lhs)
      else false
      end
    end

    # The bounds a join opens on `table` from columns of relations already
    # joined (`siblings`, ranges of input-row slots), in tie-break order.
    # `trapping` tells that some ON clause may raise.
    def probe_paths(on, where, table, siblings, trapping:)
      return [] if table.attachment?

      on = conjuncts(on && localize(on, table, siblings))
      where = conjuncts(where && localize(where, table, siblings))
      terms = on + where
      paths = [primary_access(table, terms)].compact.select { |access| prefix_probes?(access) }
      paths.concat([primary_interval_access(table, terms)].compact.select { |access| access.members.any? { |member| member_probes?(member) } })
      secondary_indexes(table).each do |name, metadata|
        next unless index_columns(metadata) && probe_admissible?(metadata[:predicate], on, where)

        paths << secondary_probe(table, name, metadata, terms)
        set = secondary_interval_access(table, name, metadata, terms)
        paths << set if set&.members&.any? { |member| member_probes?(member) }
      end
      (table.stored[:native_auxiliary_indexes] || {}).sort_by { |name, _| name.b }.each do |name, metadata|
        paths << auxiliary_probe(table, name, metadata, on, where, trapping)
      end
      paths.compact.sort_by.with_index { |access, index| [access.rank, index] }
    end

    def prefix_probes?(access)
      sources = access.equalities.flat_map { |equality| equality.sources.map(&:expression) + equality.ranges.map(&:source) }
      sources.concat(access.range.terms.map(&:source)) if access.range
      sources.any? { |source| sibling?(source) }
    end

    # A probe reads the entries of one value of the index's first column.
    def secondary_probe(table, name, metadata, terms)
      key = index_keys(table, metadata).first
      return nil unless skippable?(metadata[:expressions].drop(1))

      equality = key_prefix(terms, [key]).first.first
      return nil unless equality&.sources&.any? { |source| sibling?(source.expression) }

      PlanAccess.new(:secondary, name: name, equalities: [equality], key_count: metadata[:expressions].length,
                                 unique: unique_index?(metadata), partial: metadata[:predicate])
    end

    def auxiliary_probe(table, name, metadata, on, where, trapping)
      gist = metadata[:kind] == 'gist'
      opclass = metadata[:opclasses]&.first
      host = gist && opclass && opclass[:kind] == :host
      return nil if gist && metadata[:expressions].length != 1
      return nil unless probe_admissible?(metadata[:predicate], on, host && trapping ? [] : where)

      groups = gist && metadata[:expressions].first.kind != :column && table.nullable ? [on] : [on, where]
      metadata[:expressions].each_with_index do |key, position|
        groups.each_with_index do |terms, group|
          next if host && group == 1 && trapping

          terms.each do |term|
            next if host && !terms.all? { |other| other.equal?(term) || @engine.send(:gist_safe_neighbor?, other) }

            match = host ? @engine.send(:host_gist_term, term, key, opclass[:opclass]) : @engine.send(:auxiliary_term, term, key, metadata[:kind])
            next unless match && (gist && !host ? sibling?(match.last) : reads_sibling?(match.last))

            bound = { kind: metadata[:kind], name: name, arms: [[position, *match]] }
            return PlanAccess.new(gist ? :gist : :gin, name: name, bound: bound, partial: metadata[:predicate])
          end
        end
      end
      nil
    end

    def plain_auxiliary?(table, bound)
      table.stored[:native_auxiliary_indexes][bound[:name]][:expressions].all? { |key| key.kind == :column }
    end

    def auxiliary_access(table, bound)
      partial = table.stored[:native_auxiliary_indexes][bound[:name]][:predicate]
      PlanAccess.new(bound[:kind].to_sym, name: bound[:label] || bound[:name], bound: bound, partial: partial)
    end
  end
end
