# frozen_string_literal: true

module JedNative
  # A secondary bound selects immutable row ordinals. The original predicate
  # remains the residual filter, including expression keys and partial indexes.
  module IndexScans
    def select(statement)
      previous = @native_scan_columns
      @native_scan_columns = scan_column_inventory(statement)
      super
    ensure
      @native_scan_columns = previous
    end

    def update(statement)
      previous = @native_scan_columns
      @native_scan_columns = scan_column_inventory(statement, mutation: true)
      super
    ensure
      @native_scan_columns = previous
    end

    def delete(statement)
      previous = @native_scan_columns
      @native_scan_columns = scan_column_inventory(statement, mutation: true)
      super
    ensure
      @native_scan_columns = previous
    end

    def primary_scan(stored, predicate)
      result = primary_key_scan(stored, predicate)
      return result unless result.nil?
      secondary_scan(stored, predicate)
    end

    def full_scan_pages(stored)
      stored[:native_primary_metadata] ? primary_page_count(stored) : (stored[:rows].empty? ? 0 : 1)
    end

    def charge_scan_payload(stored, ordinals = nil, columns = nil)
      return unless stored[:native_primary_metadata]
      columns ||= @native_scan_columns&.[](stored[:name])
      debit(primary_scan_units(stored, ordinals, columns).sum)
    end

    # The scan that builds an index reads the columns of its keys and predicate (indexes.md §10.4).
    def charge_index_build(stored, index)
      debit(full_scan_pages(stored))
      charge_each(stored[:rows].length)
      names = index[:columns].to_a | catalog_column_names(index.slice(:elements, :where))
      charge_scan_payload(stored, nil, stored[:columns].each_index.select { |ordinal| names.include?(stored[:columns][ordinal][:name]) })
    end

    def scan_rows(stored, ordinals, lookup: false, reverse: @native_reverse_scan)
      iterator = Enumerator.new do |output|
        sequence = reverse ? ordinals.reverse_each : ordinals.each
        sequence.each do |ordinal|
          if lookup
            # A secondary-index hit's table point fetch: its descent's
            # page_read plus one index_fetch (cost.md §3 "index_fetch").
            charge((stored.dig(:native_primary_metadata, :height) || 1) + CostSchedule::INDEX_FETCH)
            charge_scan_payload(stored, [ordinal])
          end
          output << storage_row(stored, ordinal)
        end
      end
      @native_stream_scan ? iterator : iterator.to_a
    end

    private

    def scan_column_inventory(statement, mutation: false)
      sources = if mutation
        [{ kind: :table, name: statement[:table], alias: statement[:alias] }]
      else
        (statement[:from] || []) + (statement[:joins] || []).map { |item| item[:relation] }
      end
      result = {}
      sources = [statement[:native_scan_source]] if statement[:native_scan_source]
      sources.each do |source|
        next unless source[:kind] == :table && (stored = @tables[source[:name]])
        labels = [source[:alias] || source[:name]]
        labels.concat(%w[old new]) if mutation
        ordinals = []
        # An explicit stack: the order is immaterial (the ordinals are sorted),
        # and a cursor walks its statement on a fiber's small stack.
        visit = lambda do |root, root_nested = false|
          stack = [[root, root_nested]]
          until stack.empty?
            node, nested = stack.pop
            case node
            when Array then node.each { |child| stack.push([child, nested]) }
            when Hash
              if node[:kind] == :column && (node[:table] ? labels.include?(node[:table]) : !nested)
                ordinal = stored[:columns].index { |column| column[:name] == node[:name] }
                if ordinal && stored[:columns][ordinal][:virtual]
                  # A virtual column reads as its expression over the stored
                  # columns (generated-columns.md §5.1).
                  stack.push([stored[:columns][ordinal][:generated], false])
                elsif ordinal
                  ordinals << ordinal
                elsif !node[:table] && labels.include?(node[:name])
                  ordinals.concat(stored[:columns].each_index.to_a)
                end
              elsif node[:kind] == :star && (node[:table] ? labels.include?(node[:table]) : !nested)
                ordinals.concat(stored[:columns].each_index.to_a)
              elsif node[:kind] == :call && node[:name] == 'count' && node[:args]&.first&.dig(:kind) == :star
                stack.push([node[:filter], nested])
              elsif (survivors = fold_surviving_nodes(node))
                # Constant folding (planner.md §3.7) prunes arms the touched set never reads.
                survivors.each { |child| stack.push([child, nested]) }
              else
                node.each { |key, child| stack.push([child, nested || key == :query]) }
              end
            end
          end
        end
        visit.call(mutation ? statement.reject { |key, _| key == :returning } : statement)
        if mutation && statement[:returning]
          # cost.md "RETURNING": an assigned column's new value is not a storage
          # read, its old value is, and a deleted row has no new side.
          sources = ordinals.dup
          old, new = { old: 'old', new: 'new' }.merge(statement[:returning_aliases] || {}).values_at(:old, :new)
          ordinals.clear
          labels = [source[:alias] || source[:name], statement[:kind] == :delete ? old : new]
          visit.call(statement[:returning])
          if statement[:kind] == :update
            assigned = statement[:assignments].map { |assignment| assignment[:column] }
            ordinals.reject! { |ordinal| assigned.include?(stored[:columns][ordinal][:name]) }
            labels = [old]
            visit.call(statement[:returning], true)
          end
          ordinals.concat(sources)
        end
        unless mutation || (statement[:group_by] || []).empty?
          analyzer = ParameterBindings.new(self, statement)
          scope = query_input_columns(statement, @ctes.transform_values(&:columns), [], analyzer)
          visit.call(physical_group_nodes(statement, resolve_group_nodes(statement, scope), scope))
        end
        result[stored[:name]] = ordinals.uniq.sort
      end
      result
    end

    def primary_key_scan(stored, predicate, bounds: nil)
      metadata = stored[:native_primary_metadata]
      return nil unless metadata && !metadata[:columns].empty? && predicate
      bounds = nil if @native_join_bounds_disabled || !bounds&.prepared
      terms = bounds ? join_bound_terms(bounds, predicate) : conjunctions(predicate)
      values, range = [], nil
      metadata[:columns].each_with_index do |column, i|
        key = bounds&.keys&.[](i)
        unless key
          key = Expression.new(kind: :column, type: metadata[:types][i], value: column)
          if bounds && bounds.units + 5 <= IndexNestedLoops::MAX_JOIN_BOUND_UNITS
            bounds.units += 5
            bounds.keys[i] = key.freeze
          end
        end
        comparisons = bounds ? join_bound_comparisons(bounds, bounds.comparisons, i, key, terms) : key_comparisons(key, terms)
        break if comparisons.empty?
        equality = comparisons.find { |operator, _| operator == '=' || operator == 'is null' }
        if equality
          operator, source = equality
          return [] if operator == 'is null'
          value = evaluate(source, [])
          return [] if value.nil?
          value = normalize_scan_bound(key.type, value)
          return [] if value == :unmatchable
          return [] if scan_term_bound(key.type, '=', value) == :empty
          # Multiple point bounds (including a LATERAL parameter and a
          # pushed constant) must agree before the descent is charged.
          comparisons.each do |other_op, other|
            next unless other_op == '=' && !other.equal?(source)
            candidate = normalize_scan_bound(key.type, evaluate(other, []))
            return [] if candidate.nil? || candidate == :unmatchable || !Types.compare(value, candidate).zero?
          end
          if (bits = Types::INTEGER_BITS[key.type]) && !value.between?(-(1 << (bits - 1)), (1 << (bits - 1)) - 1)
            return []
          end
          values << value
        else
          range = [i, comparisons]
          break
        end
      end
      return nil if values.empty? && !range
      prefix = primary_prefix_key(stored, values)
      lower, upper = prefix.empty? ? [nil, nil] : [prefix, prefix_successor(prefix)]
      if range
        i, comparisons = range
        comparisons.each do |operator, source|
          value = evaluate(source, [])
          return [] if value.nil?
          value = normalize_scan_bound(metadata[:types][i], value)
          next if value == :unmatchable
          adjusted = scan_term_bound(metadata[:types][i], operator, value)
          return [] if adjusted == :empty
          next if adjusted == :drop
          operator, value = adjusted
          if (bits = Types::INTEGER_BITS[metadata[:types][i]])
            minimum, maximum = -(1 << (bits - 1)), (1 << (bits - 1)) - 1
            if value < minimum
              return [] if %w[< <=].include?(operator)
              next
            elsif value > maximum
              return [] if %w[> >=].include?(operator)
              next
            end
          end
          key = primary_prefix_key(stored, values + [value])
          if %w[> >=].include?(operator)
            bound = operator == '>' ? prefix_successor(key) : key
            return [] unless bound
            lower = bound if lower.nil? || bound > lower
          else
            bound = operator == '<=' ? prefix_successor(key) : key
            upper = bound if bound && (upper.nil? || bound < upper)
          end
        end
      end
      return [] if lower && upper && lower >= upper
      if @native_stream_scan && @native_ordered_scan
        return storage_stream_rows(stored, lower: lower, upper: upper, reverse: @native_reverse_scan)
      end
      entries = stored[:native_primary_entries]
      if stored[:rows].is_a?(PagedRows)
        ordinals = paged_scan_ordinals(stored, lower: lower, upper: upper)
      else
        first = lower ? entries.bsearch_index { |key, _| key >= lower } || entries.length : 0
        last = upper ? entries.bsearch_index { |key, _| key >= upper } || entries.length : entries.length
        ordinals = entries[first...last].map(&:last)
      end
      debit(primary_page_count(stored, lower, upper) + primary_point_fetch(stored, lower, upper))
      charge_scan_payload(stored, ordinals)
      scan_rows(stored, ordinals)
    end

    def secondary_scan(stored, predicate, selected_name: nil, allow_full: false, bounds: nil)
      indexes = stored[:native_secondary_indexes]
      return nil unless indexes && predicate
      bounds = nil if @native_join_bounds_disabled || !bounds&.prepared
      terms = bounds ? join_bound_terms(bounds, predicate) : conjunctions(predicate)
      choices = []
      indexes.keys.sort_by(&:b).each do |name|
        next if selected_name && name != selected_name
        details = stored[:native_secondary_metadata][name]
        next unless partial_predicate_implied?(details[:predicate], terms)
        equalities = []
        range = nil
        empty = false
        details[:expressions].each_with_index do |expression, ordinal|
          comparisons = bounds ? join_bound_comparisons(bounds, bounds.comparisons, ordinal, expression, terms) : key_comparisons(expression, terms)
          break if comparisons.empty?
          equality = comparisons.find { |operator, _| operator == '=' || operator == 'is null' }
          if equality
            operator, value_expression = equality
            value = operator == 'is null' ? nil : evaluate(value_expression, [])
            if value.nil? && operator != 'is null'
              empty = true
              break
            end
            value = normalize_scan_bound(expression.type, value) unless value.nil?
            return [] if value == :unmatchable
            return [] if !value.nil? && scan_term_bound(expression.type, '=', value) == :empty
            equalities << value
          else
            range = [ordinal, comparisons]
            break
          end
        end
        return [] if empty
        next if equalities.empty? && !range && !allow_full
        prefix = secondary_prefix_key(stored, name, equalities)
        lower = prefix.empty? ? nil : prefix
        upper = prefix.empty? ? nil : prefix_successor(prefix)
        if range
          ordinal, comparisons = range
          present, = stored[:native_secondary_codec].ordered_slot_tags(*details[:orders][ordinal])
          lower = prefix + [present].pack('C')
          upper = prefix_successor(lower)
          comparisons.each do |operator, value_expression|
            value = evaluate(value_expression, [])
            return [] if value.nil?
            value = normalize_scan_bound(details[:types][ordinal], value)
            next if value == :unmatchable
            adjusted = scan_term_bound(details[:types][ordinal], operator, value)
            return [] if adjusted == :empty
            next if adjusted == :drop
            operator, value = adjusted
            key = secondary_prefix_key(stored, name, equalities + [value])
            if details[:orders][ordinal][0]
              operator = { '<' => '>', '<=' => '>=', '>' => '<', '>=' => '<=' }.fetch(operator)
            end
            if operator == '>' || operator == '>='
              bound = operator == '>' ? prefix_successor(key) : key
              return [] unless bound
              lower = bound if lower.nil? || bound > lower
            else
              bound = operator == '<=' ? prefix_successor(key) : key
              upper = bound if bound && (upper.nil? || bound < upper)
            end
          end
        end
        return [] if lower && upper && lower >= upper
        entries = indexes[name]
        if stored[:rows].is_a?(PagedRows)
          selected = paged_scan_ordinals(stored, name, lower: lower, upper: upper)
          choices << [selected.length, name.b, name, nil, nil, lower, upper, selected]
        else
          first = lower ? entries.bsearch_index { |key, _| key >= lower } || entries.length : 0
          last = upper ? entries.bsearch_index { |key, _| key >= upper } || entries.length : entries.length
          choices << [last - first, name.b, name, first, last, lower, upper, nil]
        end
      end
      choice = choices.min
      return nil unless choice
      _, _, name, first, last, lower, upper, selected = choice
      entries = indexes[name]
      pages = if respond_to?(:secondary_page_count)
        secondary_page_count(stored, name, lower, upper)
      else
        entries.empty? ? 0 : 1
      end
      debit(pages)
      if @native_reverse_scan
        return scan_rows(stored, secondary_walk_entries(stored, name, lower, upper).lazy.map(&:last), lookup: true, reverse: false)
      end
      ordinals = selected || entries[first...last].map(&:last)
      scan_rows(stored, ordinals, lookup: true)
    end

    # A secondary index's entries over [lower, upper) in walk order. The
    # backward walk (indexes.md §11.1) runs backward over tie groups — entries
    # equal before the storage-key suffix — and forward within each, so ties
    # still break PK-ascending; it holds one group, never the whole range.
    def secondary_walk_entries(stored, name, lower, upper, reverse: @native_reverse_scan)
      return storage_scan_entries(stored, name, lower: lower, upper: upper) unless reverse
      backward = storage_scan_entries(stored, name, lower: lower, upper: upper, reverse: true)
      Enumerator.new do |output|
        group, prefix = [], nil
        backward.each do |entry|
          current = secondary_tie_prefix(stored, name, entry[0])
          unless current == prefix
            group.reverse_each { |item| output << item }
            group.clear
            prefix = current
          end
          group << entry
        end
        group.reverse_each { |item| output << item }
      end
    end

    def secondary_tie_prefix(stored, name, key)
      details = stored[:native_secondary_metadata][name]
      codec = stored[:native_secondary_codec]
      offset = 0
      details[:types].each_with_index do |type, slot|
        desc, first = details[:orders][slot]
        present, = codec.ordered_slot_tags(desc, first)
        tag = key.getbyte(offset)
        offset += 1
        offset = codec.skip_key_body(type, key, offset, details[:collations][slot], desc) if tag == present
      end
      key.byteslice(0, offset)
    end

    def conjunctions(expression)
      expression.kind == :binary && expression.value == 'and' ? expression.args.flat_map { |arg| conjunctions(arg) } : [expression]
    end

    def key_comparisons(key, terms)
      return [] unless key.type == 'bpchar' || tuple_scalar_key?(key.type)

      terms.filter_map do |term|
        if term.kind == :unary && term.value == 'is null' && same_key_expression?(key, term.args[0])
          next ['is null', nil]
        end
        next unless term.kind == :binary && %w[= < <= > >=].include?(term.value)
        left, right = term.args
        next if [left, right].any? { |argument| argument.extra&.dig(:subquery_origin) }
        operator = term.value
        if same_key_expression?(key, right)
          left, right = right, left
          operator = { '=' => '=', '<' => '>', '<=' => '>=', '>' => '<', '>=' => '<=' }.fetch(operator)
        end
        next unless same_key_expression?(key, left) && %i[literal param outer].include?(right.kind)
        # An integer literal against a decimal key never bounds it (cost.md §3).
        next if key.type == 'decimal' && right.extra&.dig(:native_integer_bound)
        compatible = key.type == right.type || %w[null unknown].include?(right.type) || Types::INTEGER_BITS.key?(key.type) && Types::INTEGER_BITS.key?(right.type)
        compatible ||= [key.type, right.type].sort == %w[f32 f64]
        compatible ||= right.kind == :outer && (Types::INTEGER_BITS.key?(key.type) && right.type == 'decimal' || key.type == 'decimal' && Types::INTEGER_BITS.key?(right.type))
        next unless compatible
        [operator, right]
      end
    end

    # A bound term `col operator value` as the key column's class keys it: [operator, value], :empty
    # (no key satisfies it) or :drop (every key does). Built-in keys take the term as written, except
    # an integer their type cannot hold.
    def scan_term_bound(type, operator, value)
      bits = Types::INTEGER_BITS[type]
      return [operator, value] unless bits && value.is_a?(Integer)

      above = value >= 1 << (bits - 1)
      return [operator, value] unless above || value < -(1 << (bits - 1))

      (above ? %w[< <=] : %w[> >=]).include?(operator) ? :drop : :empty
    end

    def normalize_scan_bound(type, value)
      if Types::INTEGER_BITS.key?(type) && value.is_a?(Decimal)
        return :unmatchable unless value == value.trunc
        integer = value.to_i
        bits = Types::INTEGER_BITS[type]
        return integer.between?(-(1 << (bits - 1)), (1 << (bits - 1)) - 1) ? integer : :unmatchable
      end
      # An f64 element against an f32 key is the f32 that holds it exactly.
      return :unmatchable if type == 'f32' && value.is_a?(Float) && !value.nan? && [value].pack('f').unpack1('f') != value
      type == 'decimal' && value.is_a?(Integer) ? Decimal.new(value) : value
    end

    def same_key_expression?(left, right)
      return false unless left.is_a?(Expression) && right.is_a?(Expression)
      if left.kind == :column && right.kind == :column && left.value == right.value &&
         Types::INTEGER_BITS.key?(left.type) && Types::INTEGER_BITS.key?(right.type) &&
         (left.extra&.dig(:native_body_type) || right.extra&.dig(:native_body_type))
        return true
      end
      return false unless [left.kind, left.type, left.value] == [right.kind, right.type, right.value]
      return false if left.kind == :cast && left.extra&.dig(:type_mod) != right.extra&.dig(:type_mod)
      return false if left.kind == :host_call && left.extra&.dig(:operator) != right.extra&.dig(:operator)
      a, b = left.args || [], right.args || []
      return false unless a.length == b.length
      a.zip(b).all? { |x, y| x.is_a?(Expression) ? same_key_expression?(x, y) : x == y }
    end

    def prefix_successor(prefix)
      bytes = prefix.bytes
      bytes.pop while bytes.last == 255
      return nil if bytes.empty?
      bytes[-1] += 1
      bytes.pack('C*')
    end
  end
  Engine.prepend(IndexScans)
end
