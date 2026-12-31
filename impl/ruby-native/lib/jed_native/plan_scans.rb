# frozen_string_literal: true

module JedNative
  # Reads base relations by their planned access (cost.md §3, indexes.md §5).
  # Each opened range pays its page and payload block; each index entry then
  # pays for its row, or for its own integers when it holds every column read.
  module PlanScans
    # How the entries of a covering index rebuild a row: [width, column or nil
    # when unread, present tag or nil for a primary-key part, descending].
    CoverPart = Struct.new(:bytes, :column, :present, :descending)

    # Yields the rows of relation `index` in the plan's direction, each after
    # its row read is paid. `left` is the joined row a probe reads. `filtered`
    # says that a predicate follows, whose first operand tests the ceiling. An
    # `eager` read pays every fetch of a key set before it visits a row.
    def each_base_row(plan, index, left: nil, filtered: false, eager: false, reverse: false, &block)
      access = plan.physical.probes[index] || plan.physical.accesses[index] || PlanAccess::FULL
      each_access_row(plan.relations[index].stored, access, plan.touched[index], left: left, filtered: filtered, eager: eager, reverse: reverse, &block)
    end

    # The rows of a write's target, whole, with every page and fetch paid before
    # the first is visited.
    def each_target_row(stored, target, &block)
      return if target.contradiction
      if %i[secondary secondary_interval].include?(target.access.kind)
        each_fetched_row(stored, target.access, index_ranges(stored, target.access), flagged_columns(target.touched), row_read(!target.filter.nil?), &block)
      else
        each_access_row(stored, target.access, target.touched, filtered: !target.filter.nil?, eager: true, &block)
      end
    end

    # The rows of one table by an access. `touched` flags the columns read.
    def each_access_row(stored, access, touched, left: nil, filtered: false, eager: false, reverse: false, &block)
      columns = flagged_columns(touched)
      read = row_read(filtered)
      case access.kind
      when :full, :primary, :primary_interval
        ranges = primary_ranges(stored, access, left)
        ranges = ranges.reverse if reverse
        ranges.each { |range| charge_primary_range(stored, range, columns) } if eager
        path = eager ? 'scan/row' : 'scan/stream'
        ranges.each do |range|
          charge_primary_range(stored, range, columns) unless eager
          each_primary_row(stored, range, reverse, path: path) { |row| read.call; block.call(row) }
        end
      when :secondary, :secondary_interval
        if access.endpoint
          each_endpoint_row(stored, access, touched, left) { |row| read.call; block.call(row) }
        else
          each_index_row(stored, access, touched, left, columns, filtered: filtered, eager: eager && access.interval_set?, reverse: reverse, &block)
        end
      else
        each_opclass_row(stored, access, left, columns, eager: eager, reverse: reverse) { |row| read.call; block.call(row) }
      end
    end

    def row_read(filtered) = filtered ? method(:charge_checked) : method(:charge)

    # The columns of base relation `index` its plan reads.
    def touched_ordinals(plan, index) = flagged_columns(plan.touched[index])
    def flagged_columns(flags) = flags.each_index.select { |column| flags[column] }

    def charge_primary_range(stored, range, columns)
      debit(primary_range_units(stored, range, columns))
    end

    # The pages of a storage-key range, and the large values of `columns` there.
    def primary_range_units(stored, range, columns)
      return full_scan_pages(stored) unless stored[:native_primary_metadata]
      lower, upper = range.lower, range.upper
      units = primary_page_count(stored, lower, upper)
      units += primary_point_fetch(stored) if range.point?
      return units + stored[:rows].range_units(lower, upper, columns).sum if stored[:rows].is_a?(PagedRows)
      return units if stored[:native_primary_metadata][:scan_units].empty?
      rows = storage_scan_entries(stored, lower: lower, upper: upper).lazy.map(&:last) if lower || upper
      units + primary_scan_units(stored, rows, columns).sum
    end

    # The stored rows of a storage-key range, unpaid. `path` names a read of the
    # whole table.
    def each_primary_row(stored, range, reverse, path: 'scan/row', &block)
      return walk_primary_rows(stored, range, reverse, &block) unless @paths
      path = range.point? ? 'scan/point' : 'scan/range' if range.low || range.high
      observed_scan(path, stored) { |count| walk_primary_rows(stored, range, reverse) { |row| count.call; block.call(row) } }
    end

    UNCOUNTED = -> {}

    # Runs one read, whose block gets a meter to call for each row. The rows
    # are those of `stored`, or new ones without it.
    def observed_scan(path, stored = nil, &block) = @paths ? @paths.scan(path, stored, &block) : yield(UNCOUNTED)

    def walk_primary_rows(stored, range, reverse, &block)
      if range.low.nil? && range.high.nil?
        reverse ? stored[:rows].reverse_each(&block) : stored[:rows].each(&block)
      elsif range.point?
        row = stored_point(stored, range.low)
        yield row if row
      elsif stored[:rows].is_a?(PagedRows)
        storage_scan_entries(stored, lower: range.lower, upper: range.upper, reverse: reverse).each { |_, row| yield row }
      else
        stored[:native_primary_entries].each_row(range.lower, range.upper, reverse: reverse, &block)
      end
    end

    # What reading one row by its storage key costs beside the row itself.
    def point_fetch_units(stored, row, columns)
      (stored.dig(:native_primary_metadata, :height) || 1) + CostSchedule::INDEX_FETCH + primary_scan_units(stored, [row], columns).sum
    end

    def each_index_row(stored, access, touched, left, columns, filtered:, eager:, reverse:, &block)
      ranges = index_ranges(stored, access, left)
      ranges = ranges.reverse if reverse
      cover = covering_parts(stored, access.name, touched) unless access.interval_set?
      return each_fetched_row(stored, access, ranges, columns, row_read(filtered), reverse: reverse, &block) if eager
      ranges.each do |range|
        debit(secondary_page_count(stored, access.name, range.lower, range.upper))
        if cover
          observed_scan('scan/covering') do |count|
            each_index_key(stored, access.name, range, reverse) do |key|
              charge(CostSchedule::INDEX_COVER + 1)
              guard if filtered
              count.call
              yield covered_row(key, cover, touched.length)
            end
          end
        else
          observed_scan('scan/index', stored) do |count|
            secondary_walk_entries(stored, access.name, range.lower, range.upper, reverse: reverse).each do |_, row|
              charge(point_fetch_units(stored, row, columns) + 1)
              guard if filtered
              count.call
              yield row
            end
          end
        end
      end
    end

    # Finds every entry of the ranges, then pays for all their rows at once.
    def each_fetched_row(stored, access, ranges, columns, read, reverse: false)
      found = ranges.map do |range|
        debit(secondary_page_count(stored, access.name, range.lower, range.upper))
        secondary_walk_entries(stored, access.name, range.lower, range.upper, reverse: reverse).map(&:last)
      end.flatten(1)
      debit(found.sum { |row| point_fetch_units(stored, row, columns) })
      observed_scan('scan/index', stored) { |count| found.each { |row| read.call; count.call; yield row } }
    end

    # The whole of an ordered index in its order, or against it by tie group.
    def each_ordered_index_row(plan, order, filtered:, &block)
      access = PlanAccess.new(:secondary, name: order.name)
      each_index_row(plan.relations.first.stored, access, plan.touched.first, nil, touched_ordinals(plan, 0), filtered: filtered, eager: false, reverse: order.reverse, &block)
    end

    # MIN or MAX from one end of an index range: a single descent.
    def each_endpoint_row(stored, access, touched, left)
      range = index_ranges(stored, access, left).first or return
      metadata = stored[:native_secondary_metadata][access.name]
      debit(metadata[:height] * CostSchedule::PAGE_READ)
      key = each_index_key(stored, access.name, range, access.endpoint == :reverse, ties: false).first or return
      debit(CostSchedule::INDEX_COVER)
      @paths&.add('scan/covering', 1, 1)
      yield covered_row(key, covering_parts(stored, access.name, touched, primary: false), touched.length)
    end

    # The keys of an index range in order. A backward walk keeps the entries
    # that differ only in their storage key ascending, unless `ties` is false.
    def each_index_key(stored, name, range, reverse, ties: true, &block)
      return enum_for(:each_index_key, stored, name, range, reverse, ties: ties) unless block
      tree = stored[:native_secondary_metadata][name][:tree]
      return BTreeRange.each_key(tree, range.lower, range.upper, &block) unless reverse
      return BTreeRange.each_key_back(tree, range.lower, range.upper, &block) unless ties
      group, prefix = [], nil
      BTreeRange.each_key_back(tree, range.lower, range.upper) do |key|
        current = secondary_tie_prefix(stored, name, key)
        unless current == prefix
          group.reverse_each(&block)
          group.clear
          prefix = current
        end
        group << key
      end
      group.reverse_each(&block)
    end

    # The parts of an all-integer index that hold every column read, or nil.
    # Without `primary` the storage key at the end of an entry is not read.
    def covering_parts(stored, name, touched, primary: true)
      metadata = stored[:native_secondary_metadata][name]
      return if metadata[:columns].include?(nil)
      held = metadata[:columns]
      if primary
        return if stored[:native_primary_metadata][:columns].empty?
        held += stored[:native_primary_metadata][:columns]
      end
      return if touched.each_with_index.any? { |read, column| read && !held.include?(column) }
      codec = stored[:native_secondary_codec]
      held.each_with_index.map do |column, position|
        bits = Types::INTEGER_BITS[stored[:columns][column][:type]] or return
        order = metadata[:orders][position] if position < metadata[:columns].length
        present, = codec.ordered_slot_tags(*order) if order
        CoverPart.new(bits / 8, touched[column] ? column : nil, present, order && order[0])
      end
    end

    def covered_row(key, parts, width)
      row = Array.new(width)
      offset = 0
      parts.each do |part|
        if part.present
          tag = key.getbyte(offset)
          offset += 1
          next if tag != part.present
        end
        if part.column
          # The first byte has the sign.
          value = key.getbyte(offset) - 0x80 << 8 | key.getbyte(offset + 1)
          index, last = offset + 2, offset + part.bytes
          while index < last
            value = value << 16 | key.getbyte(index) << 8 | key.getbyte(index + 1)
            index += 2
          end
          row[part.column] = part.descending ? -1 - value : value
        end
        offset += part.bytes
      end
      row
    end

    # The rows a GIN or GiST gather finds, in storage-key order.
    def each_opclass_row(stored, access, left, columns, eager:, reverse:, &block)
      bound = left ? bind_probe(access.bound, left) : access.bound
      keys = opclass_keys(stored, bound)
      unless keys
        range = ScanBounds::KeyBound.new
        charge_primary_range(stored, range, columns)
        return each_primary_row(stored, range, reverse, &block)
      end
      keys = keys.reverse if reverse
      rows = keys.lazy.map { |key| stored_point(stored, key) || raise(Error.new('XX001', 'index entry references absent row')) }
      if eager
        rows = rows.to_a
        debit(rows.sum { |row| point_fetch_units(stored, row, columns) })
      end
      observed_scan('scan/index', stored) do |count|
        rows.each do |row|
          charge(point_fetch_units(stored, row, columns)) unless eager
          count.call
          block.call(row)
        end
      end
    end

    # A probe's operands with the joined row's columns put in.
    def bind_probe(bound, left)
      arms = bound[:arms].map do |position, operator, source|
        next [position, operator, source] unless expression_nodes(source).any? { |node| sibling_column?(node) }
        [position, operator, bound_probe(source, left)]
      end
      bound.merge(arms: arms)
    end

    # A host operator's probe is a list of operands.
    def bound_probe(source, left)
      if source.kind == :gist_probe
        return source.dup.tap { |copy| copy.args = source.args.map { |argument| bound_probe(argument, left) } }
      end
      value = unmetered_storage_scope { evaluate(sibling_columns(source), left) }
      Expression.new(kind: :literal, type: source.type, value: value)
    end

    def sibling_column?(node)
      node.is_a?(Expression) && node.kind == :outer && node.extra.is_a?(Hash) && node.extra[:native_sibling]
    end

    # The expression with its sibling columns as slots of the joined row.
    def sibling_columns(node)
      return node.map { |item| sibling_columns(item) } if node.is_a?(Array)
      return node unless node.is_a?(Expression)
      if sibling_column?(node)
        copy = node.dup
        copy.kind, copy.value = :column, node.value[1]
        return copy
      end
      return node if node.args.nil? || node.args.empty?
      node.dup.tap { |copy| copy.args = sibling_columns(node.args) }
    end
  end
  Engine.include(PlanScans)
end
