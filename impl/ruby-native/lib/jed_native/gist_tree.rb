# frozen_string_literal: true

module JedNative
  # The GiST R-tree (spec/design/gist.md §3/§4.1). A node is
  # { leaf: true, entries: [[bound, storage key], ...] } or
  # { leaf: false, children: [[cover, node], ...] }, with `origin` naming the committed page a copied
  # node replaces. Nodes are immutable once another node or a root holds them. A bound has one
  # component per key column: a range value, [min, max] key bytes, or a host class's bound bytes.
  module GistTrees
    # A child pointer counts at its encrypted width in every file.
    GIST_CHILD_POINTER = 4 + Crypto::TAG

    # The entry bytes a node may hold: an encrypted page's payload, in a plaintext file too.
    def gist_node_capacity(cap) = cap_tag(cap).zero? ? cap - Crypto::RESERVE : cap
    # The longest cover two of which always fit one node.
    def gist_max_cover(cap) = gist_node_capacity(cap) / 2 - 2 - GIST_CHILD_POINTER

    # One opclass per key column: range_ops for a range column, else the scalar `=` class. A host class
    # replaces either (host_engine.rb).
    def gist_opclasses_for(table, ix)
      ix[:cols].map do |ci|
        ct = index_key_type(table[:columns], ci)
        if (elem = range_elem(ct))
          { kind: :range, elem: elem }
        else
          { kind: :scalar, type: ct }
        end
      end
    end

    # A column's leaf component for value `v`.
    def gist_comp_leaf(op, v)
      return v if op[:kind] == :range

      k = key_body(op[:type], v).b
      [k, k]
    end

    # A row's leaf bound, nil when any indexed column is NULL.
    def gist_leaf_bound(ops, row, cols)
      cols.each_with_index.map do |key, k|
        value = key.is_a?(Hash) ? key.fetch(:evaluate).call(row) : row[key]
        return nil if value.nil?
        gist_comp_leaf(ops[k], value)
      end
    end

    # Compare one side of two nonempty ranges as PostgreSQL's range_cmp_bounds does.
    def gist_compare_ends(elem, a, b, side)
      x, y = a[side], b[side]
      if x.nil? || y.nil?
        return 0 if x.nil? && y.nil?
        return x.nil? == (side == :lower) ? -1 : 1
      end
      comparison = x.is_a?(Integer) && y.is_a?(Integer) ? x <=> y : key_body(elem, x) <=> key_body(elem, y)
      return comparison unless comparison.zero?
      inclusive = side == :lower ? :lower_inc : :upper_inc
      return 0 if a[inclusive] == b[inclusive]
      a[inclusive] == (side == :lower) ? -1 : 1
    end

    def gist_range_contains_range?(elem, outer, inner)
      return true if inner.equal?(:empty)
      return false if outer.equal?(:empty)
      gist_compare_ends(elem, outer, inner, :lower) <= 0 && gist_compare_ends(elem, inner, outer, :upper) <= 0
    end

    # The union of two components. An end of `a` gives way only to one that is strictly wider.
    def gist_comp_union(op, a, b)
      if op[:kind] == :range
        return a if b.equal?(:empty)
        return b if a.equal?(:empty)
        elem = op[:elem]
        low = gist_compare_ends(elem, b, a, :lower).negative? ? b : a
        high = gist_compare_ends(elem, b, a, :upper).positive? ? b : a
        return low if low.equal?(high)
        return { lower: low[:lower], upper: high[:upper], lower_inc: low[:lower_inc], upper_inc: high[:upper_inc] }
      end
      low = b[0] < a[0] ? b[0] : a[0]
      high = b[1] > a[1] ? b[1] : a[1]
      low.equal?(a[0]) && high.equal?(a[1]) ? a : [low, high]
    end

    # Whether a cover holds a component without growing.
    def gist_comp_covers?(op, cover, bound, merged)
      case op[:kind]
      when :host then merged == cover
      when :range then gist_range_contains_range?(op[:elem], cover, bound)
      else cover[0] <= bound[0] && bound[1] <= cover[1]
      end
    end

    def gist_encode_bound(ops, bound)
      return bound if bound.is_a?(String)
      out = +"".b
      ops.each_index do |k|
        op = ops[k]
        if op[:kind] == :range
          out << encode_range_body(op[:elem], bound[k])
        else
          min, max = bound[k]
          out << length16(min) << min << length16(max) << max
        end
      end
      out
    end

    def gist_bound_size(ops, bound) = gist_encode_bound(ops, bound).bytesize

    # A bound's total-order key: encode_range_key order is range_total_cmp.
    def gist_sortkey(ops, bound)
      ops.each_index.flat_map do |k|
        ops[k][:kind] == :range ? [encode_range_key(ops[k][:elem], bound[k])] : bound[k]
      end
    end

    # The cover of a node's entries, folded in slot order.
    def gist_node_union(ops, node)
      items = node[:leaf] ? node[:entries] : node[:children]
      return items.dig(0, 0) if items.length < 2
      ops.each_with_index.map do |op, k|
        next gist_ranges_union(op[:elem], items, k) if op[:kind] == :range
        cover = nil
        items.each_with_index { |(bound, _), i| cover = i.zero? ? bound[k] : gist_comp_union(op, cover, bound[k]) }
        cover
      end
    end

    # gist_comp_union folded over component `k` of `items`.
    def gist_ranges_union(elem, items, k)
      low = high = nil
      items.each do |item|
        range = item[0][k]
        next if range.equal?(:empty)
        next low = high = range unless low
        lower, least = range[:lower], low[:lower]
        if lower.is_a?(Integer) && least.is_a?(Integer) && lower != least
          low = range if lower < least
        elsif gist_compare_ends(elem, range, low, :lower).negative?
          low = range
        end
        upper, greatest = range[:upper], high[:upper]
        if upper.is_a?(Integer) && greatest.is_a?(Integer) && upper != greatest
          high = range if upper > greatest
        elsif gist_compare_ends(elem, range, high, :upper).positive?
          high = range
        end
      end
      return :empty unless low
      return low if low.equal?(high)
      { lower: low[:lower], upper: high[:upper], lower_inc: low[:lower_inc], upper_inc: high[:upper_inc] }
    end

    def gist_row_size_error(size, limit)
      Error.new('54000', "index row size #{size} exceeds maximum #{limit} for index")
    end

    # The refusal of a row, or nil. Admit a bound only if no union with other admitted bounds can be too long for an interior
    # entry, so a later edit never fails on a cover: each column has an equal share of the longest cover
    # and a range counts its longer end twice. The leaf entry must fit a node as well.
    def gist_row_error(ops, bound, key, cap)
      limit = gist_max_cover(cap) / ops.length
      ops.each_index do |k|
        size = if ops[k][:kind] == :range && bound[k] != :empty
          1 + 2 * %i[lower upper].map { |side| gist_end_size(ops[k][:elem], bound[k][side]) }.max
        else
          gist_bound_size([ops[k]], [bound[k]])
        end
        return gist_row_size_error(size, limit) if size > limit
      end
      gist_entry_error(ops, bound, key, cap)
    end

    def check_gist_row(ops, bound, key, cap)
      error = gist_row_error(ops, bound, key, cap)
      raise error if error
    end

    def gist_end_size(elem, value)
      return 0 if value.nil?
      encode_range_body(elem, { lower: value, upper: nil, lower_inc: true, upper_inc: false }).bytesize - 1
    end

    def gist_entry_error(ops, bound, key, cap)
      size = gist_leaf_weight(ops, bound, key)
      gist_row_size_error(size, gist_node_capacity(cap)) if size > gist_node_capacity(cap)
    end

    # An entry of an index empty at statement start, refused when it is staged (the build that follows
    # checks each column's share).
    def check_gist_staged_entry(ops, bound, key, cap)
      size = gist_bound_size(ops, bound)
      raise gist_row_size_error(size, gist_max_cover(cap)) if size > gist_max_cover(cap)
      error = gist_entry_error(ops, bound, key, cap)
      raise error if error
    end

    def gist_leaf_weight(ops, bound, key) = 4 + gist_bound_size(ops, bound) + key.bytesize
    def gist_child_weight(ops, cover) = 2 + gist_bound_size(ops, cover) + GIST_CHILD_POINTER

    # Build the tree of an index that held nothing: every level packed full, from the leaves up.
    def gist_build(ops, entries, cap)
      return nil if entries.empty?
      keyed = entries.map { |bound, key| [gist_sortkey(ops, bound) << key, bound, key] }
      keyed.sort_by!(&:first)
      raise Error.new('XX001', 'duplicate GiST leaf key') if keyed.each_cons(2).any? { |a, b| a[0] == b[0] }
      items = keyed.map { |_, bound, key| [bound, key].freeze }
      # The refusal of the first entry in staged-key order.
      refused = items.filter_map { |bound, key| (error = gist_row_error(ops, bound, key, cap)) && [gist_encode_bound(ops, bound) + key, error] }
      raise refused.min_by(&:first)[1] unless refused.empty?
      gist_grow_root(ops, gist_split(ops, { leaf: true, entries: items }, cap, true), cap, true)
    end

    # Put interiors over the nodes of one level until a single root is left.
    def gist_grow_root(ops, nodes, cap, bulk)
      while nodes.length > 1
        children = gist_covered(ops, nodes, cap)
        order = children.each_with_index.sort_by { |(cover, _), i| [gist_sortkey(ops, cover), i] }
        nodes = gist_split(ops, { leaf: false, children: order.map(&:first) }, cap, bulk)
      end
      nodes[0]
    end

    # Give nodes their covers, refusing one so long that a node could not hold two of them.
    def gist_covered(ops, nodes, cap)
      nodes.map do |node|
        cover = gist_node_union(ops, node)
        size = gist_bound_size(ops, cover)
        raise gist_row_size_error(size, gist_max_cover(cap)) if size > gist_max_cover(cap)
        [cover, node].freeze
      end
    end

    # Divide an overfull node into nodes that fit, in slot order; the first keeps its origin. `last_edit`
    # marks a new last entry on the tree's right edge: the left node then stays full.
    def gist_split(ops, node, cap, last_edit)
      capacity = gist_node_capacity(cap)
      return [node] if node[:weight] && node[:weight] <= capacity
      items = node[:leaf] ? node[:entries] : node[:children]
      sizes = items.map { |bound, key| node[:leaf] ? gist_leaf_weight(ops, bound, key) : gist_child_weight(ops, bound) }
      right = sizes.sum
      if right <= capacity
        node[:weight] = right
        return [node]
      end
      parts = []
      at = 0
      # A lone entry stays: only a damaged file holds one over the capacity.
      while right > capacity && at < sizes.length - 1
        total, left, count = right, 0, 0
        while at + count < sizes.length - 1
          grown = left + sizes[at + count]
          break if count.positive? && (grown > capacity || !last_edit && 2 * left >= total && total - left <= capacity)
          left = grown
          count += 1
        end
        parts << gist_part(node, items[at, count], left)
        at += count
        right -= left
      end
      parts << gist_part(node, items[at..], right)
      parts[0][:origin] = node[:origin]
      parts
    end

    def gist_part(node, items, weight)
      node[:leaf] ? { leaf: true, entries: items, weight: weight } : { leaf: false, children: items, weight: weight }
    end

    # The child to descend on insert, compared column by column: a cover that needs no growth, then the
    # tighter merged cover. Ties take the higher slot, where a split puts its new sibling.
    def gist_choose_child(ops, children, bound)
      best = 0
      top = nil
      children.each_with_index do |(cover, _), i|
        candidate = Array.new(ops.length)
        worse = decided = false
        ops.each_with_index do |op, k|
          merged = gist_comp_union(op, cover[k], bound[k])
          candidate[k] = [gist_comp_covers?(op, cover[k], bound[k], merged), merged]
          next if top.nil? || decided
          comparison = gist_compare_candidates(op, candidate[k], top[k])
          break worse = true if comparison.positive?
          decided = comparison.negative?
        end
        best, top = i, candidate unless worse
      end
      best
    end

    def gist_compare_candidates(op, a, b)
      return a[0] ? -1 : 1 if a[0] != b[0]
      x, y = a[1], b[1]
      return y <=> x if op[:kind] == :host
      if op[:kind] == :range
        return encode_range_key(op[:elem], x) <=> encode_range_key(op[:elem], y) if x == :empty || y == :empty
        comparison = gist_compare_ends(op[:elem], y, x, :lower)
        return comparison.zero? ? gist_compare_ends(op[:elem], x, y, :upper) : comparison
      end
      comparison = y[0] <=> x[0]
      comparison.zero? ? x[1] <=> y[1] : comparison
    end

    # Path edits copy the visited nodes and share every other. `visit` meters each node: it is called
    # with the node (and :promotion for a promoted root) and runs the block for the node's own work.
    def gist_insert(ops, root, bound, key, cap, &visit)
      check_gist_row(ops, bound, key, cap)
      nodes = gist_insert_path(ops, root, bound, key, cap, true, &visit)
      gist_grow_root(ops, nodes, cap, false)
    end

    # The changed node followed by any new right siblings. `edge`: the descent has taken the last slot of
    # every node above.
    def gist_insert_path(ops, original, bound, key, cap, edge, &visit)
      visit.call(original) do
        if original[:leaf]
          entries = original[:entries]
          at, found = gist_leaf_slot(ops, entries, bound, key)
          raise Error.new('XX001', 'duplicate GiST entry') if found
          weight = original[:weight]
          node = { leaf: true, entries: entries.dup.insert(at, [bound, key].freeze), origin: gist_origin(original) }
          node[:weight] = weight + gist_leaf_weight(ops, bound, key) if weight
          next gist_split(ops, node, cap, edge && at == entries.length)
        end
        slot = gist_choose_child(ops, original[:children], bound)
        edge &&= slot == original[:children].length - 1
        nodes = gist_insert_path(ops, original[:children][slot][1], bound, key, cap, edge, &visit)
        gist_replace_child(ops, original, slot, nodes, cap, edge)
      end
    end

    # The root without the entry, or the same root when it holds none. An emptied tree is an empty leaf:
    # the statement's later entries still edit it.
    def gist_remove(ops, root, bound, key, cap, &visit)
      nodes = gist_remove_path(ops, root, bound, key, cap, &visit)
      return root unless nodes
      node = gist_grow_root(ops, nodes, cap, false)
      return { leaf: true, entries: [], weight: 0 } if gist_empty_node?(node)
      while !node[:leaf] && node[:children].length == 1
        node = node[:children][0][1]
        visit.call(node, :promotion) { nil }
      end
      node
    end

    # nil when the subtree lacks the entry; an empty node asks the caller to drop its slot. Covers can
    # overlap, so the search can descend more than one child. A shrunken cover can take more bytes, so a
    # removal can split interiors too.
    def gist_remove_path(ops, original, bound, key, cap, &visit)
      visit.call(original) do
        if original[:leaf]
          entries = original[:entries]
          at, found = gist_leaf_slot(ops, entries, bound, key)
          next nil unless found
          remaining = entries.dup
          remaining.delete_at(at)
          node = { leaf: true, entries: remaining, origin: gist_origin(original) }
          node[:weight] = original[:weight] - gist_leaf_weight(ops, bound, key) if original[:weight]
          next [node]
        end
        result = nil
        original[:children].each_with_index do |(cover, child), slot|
          next unless gist_may_contain_leaf?(ops, cover, bound)
          nodes = gist_remove_path(ops, child, bound, key, cap, &visit)
          next unless nodes
          if gist_empty_node?(nodes[0])
            children = original[:children].dup
            children.delete_at(slot)
            result = [{ leaf: false, children: children, origin: gist_origin(original) }]
          else
            result = gist_replace_child(ops, original, slot, nodes, cap, false)
          end
          break
        end
        result
      end
    end

    def gist_empty_node?(node) = (node[:leaf] ? node[:entries] : node[:children]).empty?

    def gist_origin(node) = node[:page] ? node : node[:origin]

    # Whether a stored node's entries ascend: strictly in a leaf, with equal covers allowed in an interior.
    def gist_ordered?(ops, node)
      return node[:children].map { |cover, _| gist_sortkey(ops, cover) }.each_cons(2).all? { |a, b| (a <=> b) <= 0 } unless node[:leaf]
      node[:entries].map { |bound, key| gist_sortkey(ops, bound) << key }.each_cons(2).all? { |a, b| (a <=> b).negative? }
    end

    # Whether a stored node agrees with the cover its parent entry holds. A host class's cover is its
    # union over the node; an unavailable class or an empty stored bound is not checked.
    def gist_cover_valid?(ops, cover, node)
      items = node[:leaf] ? node[:entries] : node[:children]
      ops.each_with_index.all? do |op, k|
        case op[:kind]
        when :host
          next true if op[:opclass].nil? || cover[k].empty? || items.any? { |bound, _| bound[k].empty? }
          items.map { |bound, _| bound[k] }.reduce { |union, bound| gist_comp_union(op, union, bound) } == cover[k]
        when :range then items.all? { |bound, _| gist_range_contains_range?(op[:elem], cover[k], bound[k]) }
        else items.all? { |bound, _| cover[k][0] <= bound[k][0] && bound[k][1] <= cover[k][1] }
        end
      end
    end

    # Host covers are opaque: only a class whose union is canonical can exclude a child.
    def gist_may_contain_leaf?(ops, cover, bound)
      ops.each_with_index.all? do |op, k|
        case op[:kind]
        when :host
          !op[:opclass]&.canonical_union || cover[k].empty? || gist_comp_union(op, cover[k], bound[k]) == cover[k]
        when :range then gist_range_contains_range?(op[:elem], cover[k], bound[k])
        else cover[k][0] <= bound[k][0] && bound[k][1] <= cover[k][1]
        end
      end
    end

    # [slot, whether the entry is there] in (bound, storage key) order.
    def gist_leaf_slot(ops, entries, bound, key)
      wanted = gist_sortkey(ops, bound) << key
      at = entries.bsearch_index { |item, item_key| ((gist_sortkey(ops, item) << item_key) <=> wanted) >= 0 } || entries.length
      [at, at < entries.length && gist_sortkey(ops, entries[at][0]) << entries[at][1] == wanted]
    end

    # Put an edited child back, with its new siblings after every other slot, in the order of a stable
    # sort by cover, then split an overfull node.
    def gist_replace_child(ops, original, slot, nodes, cap, edge)
      replacements = gist_covered(ops, nodes, cap)
      children = original[:children].dup
      previous = children.delete_at(slot)
      replacements.each_with_index do |item, i|
        wanted = gist_sortkey(ops, item[0])
        after = children.bsearch_index { |cover, _| (gist_sortkey(ops, cover) <=> wanted).positive? } || children.length
        if i.zero?
          # Among equal covers the edited child keeps its place; the others are already in order.
          first = children.bsearch_index { |cover, _| (gist_sortkey(ops, cover) <=> wanted) >= 0 } || children.length
          after = slot.clamp(first, after)
        end
        children.insert(after, item)
      end
      node = { leaf: false, children: children, origin: gist_origin(original) }
      if original[:weight]
        node[:weight] = original[:weight] - gist_child_weight(ops, previous[0]) + replacements.sum { |cover, _| gist_child_weight(ops, cover) }
      end
      gist_split(ops, node, cap, edge && nodes.length > 1 && children.last[1].equal?(nodes.last))
    end

    # Leaf entry: bound_len(u16) ‖ bound ‖ skey_len(u16) ‖ skey. Interior entry: bound_len(u16) ‖
    # cover ‖ child page. `pointers` gives an interior's children.
    def gist_payload(ops, node, pointers)
      payload = +"".b
      if node[:leaf]
        node[:entries].each do |bound, key|
          bytes = gist_encode_bound(ops, bound)
          payload << length16(bytes) << bytes << length16(key) << key
        end
      else
        node[:children].each_with_index do |(cover, _), i|
          bytes = gist_encode_bound(ops, cover)
          payload << length16(bytes) << bytes << pointers[i]
        end
      end
      payload
    end

    def gist_serialize(ops, node, next_index, pages)
      pointers = (node[:leaf] ? [] : node[:children]).map do |_, child|
        page, next_index = gist_serialize(ops, child, next_index, pages)
        pointer(page)
      end
      count = (node[:leaf] ? node[:entries] : node[:children]).length
      page_out(pages, @gist_page_size, next_index, node[:leaf] ? FileFormat::PAGE_GIST_LEAF : FileFormat::PAGE_GIST_INTERIOR,
               count, gist_payload(ops, node, pointers))
      [next_index, next_index + 1]
    end

    # Build and serialize an index from its table's rows; [root page (0 when empty), next free page]. A
    # row with a NULL key column has no entry.
    def serialize_gist_index(table, ix, next_index, pages)
      ops = gist_opclasses_for(table, ix)
      entries = table_entries(table).filter_map do |storage_key, row|
        next unless index_admits?(ix, row)
        bound = gist_leaf_bound(ops, row, ix[:cols])
        [bound, storage_key] if bound
      end
      return [0, next_index] if entries.empty?

      gist_serialize(ops, gist_build(ops, entries, payload_capacity(@gist_page_size)), next_index, pages)
    end

    # Check a persisted tree's pages; the stored entries (bound ‖ storage key).
    def read_gist_keys(image, ps, root_page)
      keys = []
      seen = Set.new
      walk = lambda do |page|
        raise "GiST page reached twice" unless seen.add?(page)
        node = decode_gist_node(read_page(image, ps, page), nil) { |child| child }
        if node[:leaf]
          node[:entries].each { |bound, key| keys << (bound + key).b }
        else
          node[:children].each { |_, child| walk.call(child) }
        end
      end
      walk.call(root_page) unless root_page.zero?
      keys
    end
  end
end
