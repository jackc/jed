# frozen_string_literal: true

require_relative 'gin_gather'

module JedNative
  module AuxiliaryScans
    def primary_scan(stored, predicate)
      result = super
      return result unless result.nil?
      bound = auxiliary_scan_bound(stored, predicate)
      return nil unless bound
      execute_auxiliary_scan(stored, bound)
    end

    def execute_auxiliary_scan(stored, bound)
      keys = opclass_keys(stored, bound)
      keys && scan_storage_keys(stored, keys)
    end

    # The candidate storage keys of a GIN or GiST bound, ascending, or nil when
    # its operand asks for every row.
    def opclass_keys(stored, bound)
      bound[:kind].to_s == 'gist' ? gist_candidate_keys(stored, bound) : gin_candidate_keys(stored, bound)
    end

    def gist_candidate_keys(stored, bound)
      name, arms = bound.values_at(:name, :arms)
      metadata = stored[:native_auxiliary_indexes][name]
      values, strategies = Array.new(metadata[:columns].length), Array.new(metadata[:columns].length)
      # Every component's operand is evaluated, in key order, before any
      # degenerate case is decided (gist.md §5.2): a NULL or empty `&&`
      # query gathers nothing; an empty `@>` leaves its column unconstrained.
      evaluated = arms.map { |position, operator, source| [position, operator, scan_constant_value(source)] }
      return [] if evaluated.any? { |_, operator, value| value.nil? || operator == '&&' && value.is_a?(RangeValue) && value.empty }
      evaluated.each do |position, operator, value|
        next if operator == '@>' && value.is_a?(RangeValue) && value.empty
        values[position], strategies[position] = value, operator
      end
      return nil if values.compact.empty?
      candidates = gist_candidates(stored, name, values, strategies)
      candidates && candidates[:keys]
    end

    # The storage keys of a GIN bound's candidates, ascending, or nil when its operand needs the full
    # scan (gin.md §6).
    def gin_candidate_keys(stored, bound)
      name, arms = bound.values_at(:name, :arms)
      if bound[:combined]
        tree = combined_gin_tree(stored, name, arms)
        return nil unless tree
        queries = [[name, tree]]
      else
        names = bound[:arm_names] || Array.new(arms.length, name)
        queries = arms.each_with_index.map do |arm, index|
          terms, mode = gin_query_terms(stored, names[index], arm)
          return nil unless terms
          [names[index], mode == :tree ? terms : { mode: mode, terms: terms, children: [] }]
        end
      end
      # An arm without terms matches nothing.
      queries.reject! { |_, tree| tree[:terms].empty? && tree[:children].empty? }
      return [] if queries.empty?
      gather = GinGather.new(stored[:native_auxiliary_codec]) do |entries|
        units = entries * CostSchedule::GIN_ENTRY
        charge_checked(units) if units >= cost_headroom
      end
      keys = gather.union(queries.map do |index, tree|
        metadata = stored[:native_auxiliary_indexes][index]
        [metadata[:tree], metadata[:height], tree]
      end)
      debit(gather.entries * CostSchedule::GIN_ENTRY)
      debit(gather.pages * CostSchedule::PAGE_READ)
      keys
    end

    # The rows an index names by storage key, each fetched as the scan pulls it.
    def scan_storage_keys(stored, keys)
      height = stored.dig(:native_primary_metadata, :height) || 1
      rows = Enumerator.new do |output|
        (@native_reverse_scan ? keys.reverse_each : keys.each).each do |key|
          row = stored_point(stored, key) || raise(Error.new('XX001', 'index entry references absent row'))
          charge(height + CostSchedule::INDEX_FETCH)
          charge_scan_payload(stored, [row])
          output << row
        end
      end
      @native_stream_scan ? rows : rows.to_a
    end

    # Whether a GIN bound alone answers the query (gin.md §6 "Covering integer-array reads"): its
    # postings are exactly the matches of the whole filter, and their storage keys are the one
    # projected column, an integer primary key.
    def gin_integer_cover?(stored, statement, predicate, projections, bound)
      return false if statement[:distinct] || statement[:distinct_on] || projections.length != 1 || bound[:arms].length != 1
      primary = primary_ordinals(stored)
      return false unless primary.length == 1 && Types::INTEGER_BITS.key?(stored[:columns][primary[0]][:type])
      return false unless projections[0].kind == :column && projections[0].value == primary[0]
      position, operator, source = bound[:arms].first
      type = stored[:native_auxiliary_indexes][bound[:name]][:types][position].to_s
      return false unless type.end_with?('[]') && Types::INTEGER_BITS.key?(type.delete_suffix('[]'))
      filter = PlanShape.of(predicate)
      return filter.kind == :quantified && simple_integer_operand?(source) if operator == 'any'
      return false unless filter.kind == :array_function && ['@>', '&&'].include?(operator)
      operand = PlanShape.of(source)
      return true if %i[const null param].include?(operand.kind)
      # No other expression work may disappear with the recheck.
      operand.kind == :array && operand.args.all? { |element| simple_integer_operand?(element) }
    end

    # An integer or NULL constant, or a parameter bound to one, plainly cast or not.
    def simple_integer_operand?(expression)
      expression = expression.args[0] if expression.kind == :cast && Types::INTEGER_BITS.key?(expression.type)
      return false unless %i[literal param].include?(expression.kind)
      value = expression.kind == :param ? @params[expression.value] : expression.value
      value.nil? || value.is_a?(Integer)
    end

    # The primary keys of a covered GIN scan as rows that hold nothing else, or nil when the operand
    # needs the full scan.
    def covered_gin_rows(stored, bound, reverse: @native_reverse_scan)
      keys = gin_candidate_keys(stored, bound) or return nil
      codec = stored[:native_auxiliary_codec]
      primary = primary_ordinals(stored).first
      width = Types::INTEGER_BITS[stored[:columns][primary][:type]] / 8
      Enumerator.new do |output|
        (reverse ? keys.reverse_each : keys.each).each do |key|
          raise codec.gin_corrupt unless key.bytesize == width
          row = Array.new(stored[:columns].length)
          row[primary] = codec.decode_int(width, key)
          output << row
        end
      end
    end

    # The plan inventory uses this same structural matcher. It reads no rows,
    # evaluates no operands, and keeps their expression identities for execution.
    def auxiliary_scan_bound(stored, predicate)
      auxiliary_scan_bounds(stored, predicate).first
    end

    def auxiliary_scan_bounds(stored, predicate)
      return [] unless predicate
      terms = conjunctions(predicate)
      indexes = stored[:native_auxiliary_indexes] || {}
      bounds = []
      indexes.keys.sort_by { |name| [indexes[name][:kind] == 'gist' ? 0 : 1, name.b] }.each do |name|
        metadata = indexes[name]
        next unless partial_predicate_implied?(metadata[:predicate], terms)
        arms = metadata[:expressions].each_with_index.filter_map do |key, position|
          match = terms.filter_map do |term|
            op = metadata[:opclasses]&.[](position)
            if op && op[:kind] == :host
              next unless terms.all? { |other| other.equal?(term) || gist_safe_neighbor?(other) }
              host_gist_term(term, key, op[:opclass])
            else
              auxiliary_term(term, key, metadata[:kind])
            end
          end.first
          [position, *match] if match
        end
        combined = false
        if metadata[:kind] == 'gin'
          # Accelerable conjuncts on two or more key columns are one combined
          # gather of the AND of their term trees (gin.md §4.4).
          combined = arms.length > 1
          if arms.empty?
            terms.each do |term|
              next unless term.kind == :binary && term.value == 'or'
              disjunctions = disjunction_terms(term)
              metadata[:expressions].each_with_index do |key, position|
                matches = disjunctions.map do |branch|
                  match = conjunctions(branch).filter_map { |part| auxiliary_term(part, key, 'gin') }.first
                  match && [position, *match]
                end
                if matches.all?
                  arms = matches
                  break
                end
              end
              break unless arms.empty?
            end
          end
        end
        next if arms.empty?
        # A row with a NULL key column has no GiST leaf entry, so the bound
        # needs every key column constrained (gist.md §5.2).
        next if metadata[:kind] == 'gist' && arms.length != metadata[:expressions].length
        bound = { kind: metadata[:kind], name: name, arms: arms }
        bound[:combined] = true if combined
        bounds << bound
      end
      if bounds.none? { |bound| bound[:kind] == 'gin' } && (multi = gin_multi_arm_bound(stored, terms))
        bounds << multi
      end
      bounds
    end

    # The multi-arm GIN bound (gin.md §6.3, query.gin_bitmap_or) of a relation
    # with no other GIN candidate: the first OR conjunct whose every disjunct
    # resolves to a GIN (index, key column) — indexes in name byte order, key
    # columns in key order. Each arm gathers through its own index.
    def gin_multi_arm_bound(stored, terms)
      indexes = stored[:native_auxiliary_indexes] || {}
      serving = indexes.keys.select { |name| indexes[name][:kind] == 'gin' }.sort_by(&:b)
      serving.select! { |name| partial_predicate_implied?(indexes[name][:predicate], terms) }
      return nil if serving.empty?
      terms.each do |term|
        next unless term.kind == :binary && term.value == 'or'
        arms, names = [], []
        resolved = disjunction_terms(term).all? do |branch|
          parts = conjunctions(branch)
          serving.any? do |name|
            indexes[name][:expressions].each_with_index.any? do |key, position|
              match = parts.filter_map { |part| auxiliary_term(part, key, 'gin') }.first
              next false unless match
              arms << [position, *match]
              names << name
              true
            end
          end
        end
        next unless resolved && !arms.empty?
        return { kind: 'gin', name: names.first, arms: arms, arm_names: names, label: names.uniq.join(', ') }
      end
      nil
    end

    private

    def auxiliary_row_identity(row) = row.is_a?(PagedRow) ? row.storage_key : row.object_id

    # A combined multi-column gather (gin.md §4.4): each column's terms in key
    # order; a provably-empty column empties the bound, a full-scan-fallback
    # column is left to the residual (nil when every column falls back).
    def combined_gin_tree(stored, name, arms)
      trees = []
      arms.each do |arm|
        prepared = gin_query_terms(stored, name, arm)
        next if prepared.nil?
        terms, mode = prepared
        if mode == :tree
          trees << terms
        else
          return { mode: :any, terms: [], children: [] } if terms.empty?
          trees << { mode: mode, terms: terms.uniq.sort, children: [] }
        end
      end
      return nil if trees.empty?
      gin_tree_node(:all, trees)
    end

    # A normalized term-tree node (gin.md §2.2): same-mode nodes and lone
    # leaves splice in, leaves distinct in byte order, one child is that child.
    def gin_tree_node(mode, parts)
      terms, children = [], []
      parts.each do |part|
        if part[:mode] == mode || part[:children].empty? && part[:terms].length == 1
          terms.concat(part[:terms])
          children.concat(part[:children])
        else
          children << part
        end
      end
      terms = terms.uniq.sort
      return children.first if terms.empty? && children.length == 1
      { mode: mode, terms: terms, children: children }
    end

    # A lossy host probe must not suppress a trap elsewhere, even for
    # rows with NULL keys (host-types.md §7.2).
    def gist_safe_neighbor?(term)
      return true if pushdown_safe?(term)
      return false unless term.kind == :binary && %w[&& @> <@].include?(term.value)
      term.args.all? do |arg|
        next false unless Types::RANGES.key?(arg.type)
        next true if pushdown_safe?(arg)
        next false unless arg.kind == :call && Types.normalize(arg.value) == arg.type
        next false unless arg.args.all? { |value| value.kind == :literal }
        next false if arg.args.take(2).any? { |value| value.value.is_a?(String) }
        Functions.call(arg.value, arg.args.map(&:value)).is_a?(RangeValue)
      end
    rescue Error
      false
    end

    def auxiliary_term(term, key, kind)
      if kind == 'gin' && (op = host_registry.gin[key.type])
        return unless term.kind == :host_call && term.value.strict && term.value.volatility != :volatile
        left, right = term.args
        symbol = term.extra&.dig(:operator)
        return unless right && symbol
        if same_key_expression?(key, right)
          left, right = right, left
          symbol = term.extra[:commutator]
        end
        return unless same_key_expression?(key, left) && op.operators.include?([symbol, right.type]) && scan_constant?(right)
        return [symbol, right]
      end
      if term.kind == :quantified && kind == 'gin' && term.extra[:op] == '=' && term.extra[:quantifier] != 'all'
        left, right = term.args
        return ['any', left] if same_key_expression?(key, right) && scan_constant?(left)
      end
      if kind == 'gist' && (opclass = host_gist_opclass_of(key.type))
        return host_gist_term(term, key, opclass)
      end
      return nil unless %i[binary json_operator].include?(term.kind)
      operator = term.value
      # array_ops contained-by (gin.md §2): `col <@ Q` / `Q @> col` gather Q's
      # elements plus the empty item; `Q <@ col` is `col @> Q`.
      if kind == 'gin' && key.type != 'jsonb' && %w[<@ @>].include?(operator)
        left, right = term.args
        if operator == '<@'
          return ['<@', right] if same_key_expression?(key, left) && scan_constant?(right)
          return ['@>', left] if same_key_expression?(key, right) && scan_constant?(left)
          return nil
        elsif same_key_expression?(key, right) && scan_constant?(left) && !same_key_expression?(key, left)
          return ['<@', left]
        end
      end
      if kind == 'gist' && Types::RANGES.key?(key.type) && %w[&& <@].include?(operator)
        left, right = term.args
        if same_key_expression?(key, right) && Types::RANGES.key?(left.type) && scan_constant?(left)
          return [operator == '<@' ? '@>' : '&&', left]
        end
      end
      allowed = if kind == 'gist'
        Types::RANGES.key?(key.type) ? %w[&& @>] : ['=']
      else
        key.type == 'jsonb' ? %w[@> ? ?| ?&] : %w[@> && =]
      end
      return nil unless allowed.include?(operator)
      left, right = term.args
      left, right = right, left if (operator == '=' || kind == 'gin' && operator == '&&') && same_key_expression?(key, right)
      return nil unless same_key_expression?(key, left) && scan_constant?(right)
      # The element overload `range @> e` stays a full scan (gist.md §5).
      return nil if kind == 'gist' && operator == '@>' && Types::RANGES.key?(key.type) && !Types::RANGES.key?(right.type) && !%w[unknown text null].include?(right.type)
      [operator, right]
    end

    def host_gist_opclass_of(_type) = nil

    def disjunction_terms(expression)
      expression.kind == :binary && expression.value == 'or' ? expression.args.flat_map { |arg| disjunction_terms(arg) } : [expression]
    end

    # A GIN/GiST query operand (gin.md §6/§6.1): a constant, or an expression
    # that also reads outer columns (a correlated subquery's enclosing row, an
    # index-nested-loop's earlier siblings), fixed for one scan opening.
    def scan_constant?(expression)
      scan_constant_tree?(expression)
    end

    # An uncorrelated subquery is a constant operand (an initplan read when
    # the scan opens, cost.md "Subqueries").
    def scan_constant_tree?(value)
      case value
      when Array then value.all? { |child| scan_constant_tree?(child) }
      when Expression
        return true if value.kind == :initplan || value.kind == :outer
        if %i[host_cast host_call].include?(value.kind)
          return value.value.volatility != :volatile && scan_constant_tree?(value.args)
        end
        # UPDATE / DELETE mark the WHERE uncorrelated subqueries before
        # choosing the target access path: one is a constant operand (cost.md
        # "Subqueries", estimator.md §9.3). A SELECT plans before that pass.
        return true if @native_dml_scan && uncorrelated_subquery_operand?(value)
        return constant_expression?(value) unless initplan_inside?(value.args) || expression_nodes(value).any? { |node| node.kind == :outer || @native_dml_scan && uncorrelated_subquery_operand?(node) }
        case value.kind
        when :column, :subquery, :exists, :array_query, :query_compare, :query_value, :query_membership, :row_query_compare, :date_clock, :host_call then false
        when :call
          entries = FunctionCatalog::VOLATILITY[value.value]
          (!entries || entries.all? { |_, volatility| volatility == 'immutable' }) && scan_constant_tree?(value.args)
        else scan_constant_tree?(value.args)
        end
      else true
      end
    end

    def uncorrelated_subquery_operand?(expression)
      return false unless expression.extra.is_a?(Hash) && expression.extra[:subquery_origin]
      expression.kind == :literal || expression.kind == :query_value && !expression.extra[:correlated] && expression.extra[:query_kind] != :exists
    end

    def initplan_inside?(value)
      case value
      when Array then value.any? { |child| initplan_inside?(child) }
      when Expression then value.kind == :initplan || initplan_inside?(value.args)
      else false
      end
    end

    # Term extraction is unmetered, but a subquery first run there still
    # charges the statement (cost.md "Subqueries").
    def scan_constant_value(expression)
      if expression.kind == :gist_probe
        values = expression.args.map { |arg| scan_constant_value(arg) }
        return values unless values.any?(&:nil?)
        return nil
      end
      cost, lifetime, maximum, lifetime_maximum = @cost, @session_cost.total, @max_cost, @lifetime_max_cost
      spent = @native_initplan_spent || 0
      @max_cost, @lifetime_max_cost = 0, 0
      value = evaluate(expression, [])
      @cost, @session_cost.total, @max_cost, @lifetime_max_cost = cost, lifetime, maximum, lifetime_maximum
      cost = nil
      ran = (@native_initplan_spent || 0) - spent
      debit(ran)
      value
    ensure
      @cost, @session_cost.total, @max_cost, @lifetime_max_cost = cost, lifetime, maximum, lifetime_maximum if cost
    end

    def gin_query_terms(stored, name, arm)
      position, operator, source = arm
      value = scan_constant_value(source)
      return [[], :all] if value.nil?
      metadata = stored[:native_auxiliary_indexes][name]
      type = metadata[:types][position]
      if (op = host_registry.gin[type])
        codec = stored[:native_auxiliary_codec]
        raw, mode = op.extract_query.call(operator, value.is_a?(HostValue) ? codec.gin_host_body(value.type_name, value) : value)
        return nil if mode == :everything || (mode == :all && raw.empty?)
        prefix = metadata[:columns].length > 1 ? [position].pack('C') : ''.b
        return [codec.gin_host_terms(raw).map { |term| prefix + term }, mode]
      end
      mode = %w[&& ?|].include?(operator) ? :any : :all
      if type == 'jsonb'
        if operator == '@>'
          terms = gin_terms(stored, name, position, value)
        else
          values = operator == '?' ? [value] : value.compact
          prefix = metadata[:columns].length > 1 ? [position].pack('C') : ''.b
          codec = stored[:native_auxiliary_codec]
          terms = values.map { |key| prefix + codec.gin_jsonb_framed(1, key.b) }.uniq.sort
        end
      else
        element = type.delete_suffix('[]')
        # An anonymous record whose fields are not of the composite's field types keys unlike the
        # stored elements it may equal: gather by the full scan, the residual decides (gin.md §4.6).
        return nil if operator == 'any' && @types[element] && !gin_value_fits?(element, value)
        value = ArrayValue.new([value], element_type: type[0...-2]) if operator == 'any'
        return [[], :all] if operator == '@>' && value.any?(&:nil?)
        # `col = '{}'` gathers the empty item alone (gin.md §2).
        return [[gin_empty_item_term(metadata, position)], :all] if operator == '=' && value.to_a.empty?
        mode = :any if operator == '<@'
        # A boolean FALSE element is a term like any other (filter_map would drop it).
        converted = []
        carrier = codec_array_element(stored[:native_auxiliary_codec], type)
        value.each do |item|
          next if item.nil?
          normalized = exact_gin_element(item, element) if host_class_holds?(carrier, item)
          return [[], :all] if normalized.nil? && mode == :all
          converted << normalized unless normalized.nil?
        end
        value = ArrayValue.new(converted, element_type: element)
        terms = gin_terms(stored, name, position, value)
        # Q's element postings, then the empty item (0x02 sorts after them).
        terms += [gin_empty_item_term(metadata, position)] if operator == '<@'
      end
      return nil if terms.empty? && %w[@> = ?&].include?(operator)
      [terms, mode]
    end

    def gin_empty_item_term(metadata, position)
      prefix = metadata[:columns].length > 1 ? [position].pack('C') : ''.b
      (prefix + SecondaryIndexes::GIN_EMPTY_ITEM).b
    end

    # Whether `value` is exactly of `type` — the kind the column stores, an integer within its width —
    # so its key is that of an equal stored value. NULL fits anywhere.
    def gin_value_fits?(type, value)
      return true if value.nil?

      if (fields = @types[type])
        return false unless value.is_a?(Array) && value.length == fields.length

        return fields.each_with_index.all? { |field, index| gin_value_fits?(field[:type], value[index]) }
      end
      if type.end_with?('[]')
        return value.is_a?(Array) && value.all? { |item| gin_value_fits?(type[0...-2], item) }
      end
      if (bits = Types::INTEGER_BITS[type])
        return value.is_a?(Integer) && value.between?(-(1 << (bits - 1)), (1 << (bits - 1)) - 1)
      end

      case type
      when 'text' then value.is_a?(String) && !value.is_a?(Bytea) && !value.is_a?(EnumValue) && !value.is_a?(UUID)
      when 'decimal' then value.is_a?(Decimal)
      when 'boolean' then value == true || value == false
      when 'f32', 'f64' then value.is_a?(Float)
      when 'bytea' then value.is_a?(Bytea)
      else true
      end
    end

    def codec_array_element(codec, type) = codec.host_codec_type(type.end_with?('[]') ? codec.array_elem(type) : type)

    # Whether the class a class rule stores an element in holds a value of the
    # element's type; one it does not equals no stored element
    # (layout-classes.md §13.7 7i item 6).
    def host_class_holds?(carrier, value)
      return true unless carrier.is_a?(HostStandIn) && value.is_a?(HostValue)
      lane = value.lane
      if (bits = Types::INTEGER_BITS[carrier.to_s]) && lane.is_a?(Integer)
        lane.between?(-(1 << (bits - 1)), (1 << (bits - 1)) - 1)
      elsif lane.is_a?(String) && !%w[bytea jsonb decimal interval].include?(carrier.to_s)
        lane.bytesize == carrier.host[:width]
      else
        true
      end
    end

    def exact_gin_element(value, type)
      if Types::INTEGER_BITS.key?(type)
        if value.is_a?(Decimal)
          return nil unless value == value.trunc
          value = value.to_i
        end
        return nil unless value.is_a?(Integer)
        bits = Types::INTEGER_BITS[type]
        return nil unless value.between?(-(1 << (bits - 1)), (1 << (bits - 1)) - 1)
      elsif type == 'f32' && value.is_a?(Float)
        converted = [value].pack('f').unpack1('f')
        return nil unless converted == value || value.nan? && converted.nan?
        value = converted
      elsif type == 'decimal' && value.is_a?(Integer)
        value = Decimal.new(value)
      end
      value
    end

  end
  Engine.prepend(AuxiliaryScans)
end
