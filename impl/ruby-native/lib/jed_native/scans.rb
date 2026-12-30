# frozen_string_literal: true

module JedNative
  # A secondary bound selects immutable row ordinals. The original predicate
  # remains the residual filter, including expression keys and partial indexes.
  module IndexScans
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
        result[stored[:name]] = ordinals.uniq.sort
      end
      result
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
