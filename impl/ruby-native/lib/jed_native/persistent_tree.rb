# frozen_string_literal: true

module JedNative
  # Immutable page-sized B+tree edits. Existing nodes retain their page identity;
  # a changed path has no page until a successful commit assigns one.
  module PersistentTrees
    def patch_tree(root, pairs, capacity)
      records = {}
      visit = lambda do |node|
        next unless node
        if node[:children].empty?
          node[:keys].zip(node[:recs]) { |key, record| records[key] = record }
        else
          node[:children].each { |child| visit.call(child) }
        end
      end
      visit.call(root)
      edit_tree(root, records, pairs, capacity)
    end

    # Replace the entries of `replaced` (key => record) by `pairs`: keys that do not return are deleted
    # in key order, then each pair that differs is put.
    def edit_tree(root, replaced, pairs, capacity)
      present = pairs.to_h
      replaced.keys.sort.each { |key| root = delete_tree_key(root, key, capacity) unless present.key?(key) }
      pairs.each do |key, record|
        old = replaced[key]
        next if old && same_tree_record?(old, record)
        singleton = { keys: [key], recs: [record], children: [] }
        unless leaf_fits?(singleton, capacity)
          raise Error.new('0A000', 'record exceeds page capacity after spilling')
        end
        if root
          result = put_tree_key(root, key, record, capacity)
          root = grow_root(result, capacity)
        else
          root = singleton
        end
      end
      root
    end

    def same_tree_record?(left, right)
      left.row == right.row && left.forms == right.forms && left.comps == right.comps &&
        same_leaf_columns?(leaf_shape(left.table), leaf_shape(right.table))
    end

    # A patch compares one pair of shapes for every record; the last pair's answer is kept.
    def same_leaf_columns?(left, right)
      return true if left.equal?(right)
      if @compared_shapes && @compared_shapes[0].equal?(left) && @compared_shapes[1].equal?(right)
        return @compared_shapes[2]
      end
      same = left.fixed_key == right.fixed_key && left.cols == right.cols
      @compared_shapes = [left, right, same]
      same
    end

    # A copy of a leaf's records that can take `record`, whose layout may differ from theirs while a
    # schema change rewrites a table.
    def records_to_edit(node, record)
      records = node[:recs]
      return records.dup unless records.is_a?(ColumnarRecords) && !records.shape.same_layout?(leaf_shape(record.table))
      records.to_a
    end

    # A leaf's measure moves to the leaf that replaces it.
    def take_measure(node) = node.is_a?(Hash) ? node.delete(:measure) : node.take_measure

    # The leaf after each change's old record gave way to its new one (either may be nil), with its
    # measure kept current.
    def edited_leaf(node, keys, records, changes)
      leaf = { keys: keys, recs: records, children: [] }
      measure = take_measure(node)
      leaf[:measure] = measure if measure && changes.all? { |before, after| measure.replace(self, before, after) }
      # What CommitPlan#place_chains found holds for the new leaf too.
      leaf[:inline] = true if node.is_a?(Hash) && node[:inline] && changes.all? { |_, after| after.nil? || after.inline? }
      leaf
    end

    def tree_from_profile(profile, pairs, gin: false)
      records = pairs.to_h
      convert = lambda do |node|
        next nil unless node
        children = node[:children].map { |child| convert.call(child) }
        recs = if children.empty?
          node[:keys].map do |key|
            records.fetch(key) do
              # A skewed or unavailable index is retained verbatim and is not
              # seekable. Its stored keys need not match the loaded collation.
              if pairs.empty? || index_columns?(pairs.first[1].table[:columns])
                index_record(key, gin)
              else
                raise KeyError, 'stored primary key has no corresponding row'
              end
            end
          end
        else
          []
        end
        { keys: node[:keys], recs: recs, children: children, page: node[:page], overflow_pages: node[:overflow_pages] }
      end
      convert.call(profile[:tree])
    end

    def put_tree_key(node, key, record, capacity)
      if node[:children].empty?
        index = node[:keys].bsearch_index { |item| (item <=> key) >= 0 } || node[:keys].length
        keys, records = node[:keys].dup, records_to_edit(node, record)
        if keys[index] == key
          replaced = records[index]
          records[index] = record
        else
          keys.insert(index, key)
          records.insert(index, record)
        end
        return split_node(edited_leaf(node, keys, records, [[replaced, record]]), capacity, index)
      end
      index = node[:keys].bsearch_index { |item| (item <=> key) > 0 } || node[:keys].length
      result = put_tree_key(node[:children][index], key, record, capacity)
      children = node[:children].dup
      if result[0] == :split
        if result[1].length == 2 && result[1][0][:children].empty?
          even = even_leaves(node, index, result[1][0], result[1][1], key, capacity)
          if even
            at, left, separator, right = even
            children[at, 2] = [left, right]
            keys = node[:keys].dup
            keys[at] = separator
            return [:whole, { keys: keys, recs: [], children: children }]
          end
        end
        children[index, 1] = result[1]
        keys = node[:keys].dup.insert(index, *result[2])
        split_node({ keys: keys, recs: [], children: children }, capacity, index + result[2].length - 1)
      else
        children[index] = result[1]
        [:whole, { keys: node[:keys], recs: [], children: children, origin: node[:origin] || (node if node[:page]) }]
      end
    end

    # format.md: try the right sibling first; right-edge edits never pull
    # records from the left. Redistribution must retain the parent's fanout.
    def even_leaves(node, index, left, right, key, capacity)
      right_edge = right[:keys].last == key
      own_keys, own_recs = left[:keys] + right[:keys], left[:recs] + right[:recs]
      [index + 1, index - 1].each do |sibling_index|
        next if sibling_index.negative? || sibling_index >= node[:children].length
        next if sibling_index < index && right_edge
        sibling = node[:children][sibling_index]
        next if node_payload(sibling, capacity) > capacity - capacity / 8
        keys, records = if sibling_index < index
          [sibling[:keys] + own_keys, sibling[:recs] + own_recs]
        else
          [own_keys + sibling[:keys], own_recs + sibling[:recs]]
        end
        left_size, right_size = part_sizes(records)
        middle = pick_split_m(1..(keys.length - 1), recs_payload_size(records), capacity, false, left_size, right_size)
        next unless middle
        at = [index, sibling_index].min
        separator = leaf_separator(keys[middle], records[middle])
        next if node_payload(node, capacity) - node[:keys][at].bytesize + separator.bytesize > capacity
        return [at, { keys: keys[0, middle], recs: records[0, middle], children: [] }, separator,
                { keys: keys[middle..], recs: records[middle..], children: [] }]
      end
      nil
    end

    def empty_unary_tree?(node)
      node = node[:children][0] while node[:keys].empty? && node[:children].length == 1
      node[:keys].empty? && node[:children].empty?
    end

    def empty_leaf = { keys: [], recs: [], children: [] }

    def leaf_without(node, slot, count)
      keys, records = node[:keys].dup, node[:recs].dup
      keys.slice!(slot, count)
      removed = records.slice!(slot, count)
      edited_leaf(node, keys, records, removed.map { |record| [record, nil] })
    end

    def extend_delete_run(keys, slot, run)
      return if keys.length < TreeWriter::RUN_MIN_LEAF
      wanted, start = run.keys, run.start
      limit = [TreeWriter::RUN_MAX, wanted.length - start, keys.length - slot].min
      run.count += 1 while run.count < limit && keys[slot + run.count] == wanted[start + run.count]
    end

    # Take the longest prefix of the remaining edits that this leaf can make in place: a replacement
    # stays between the leaf's first and last keys, and only a lone one may grow (gin.md §5.2).
    def plan_key_edits(node, slot, run, capacity)
      keys = node[:keys]
      last = keys.length - 1
      lone = run.edits.length - run.start == 1
      index = run.start
      while index < run.edits.length
        old, new = run.edits[index]
        if index > run.start
          break if slot == last
          slot = keys[slot + 1] == old ? slot + 1 : leaf_slot(keys, old)
          break unless slot
        end
        if new
          break if slot.zero? && new < keys[0] || slot == last && new > keys[last]
          growth = new.bytesize - old.bytesize
          break if growth.positive? && !(lone && leaf_fits?(node, capacity - growth))
        else
          run.removed += 1
        end
        run.slots << slot
        index += 1
      end
      run.used = index - run.start
      run.used.positive?
    end

    def edit_leaf_keys(node, run)
      keys, records = node[:keys].dup, node[:recs].dup
      changes = run.slots.each_with_index.map do |slot, offset|
        new = run.edits[run.start + offset][1]
        change = [records[slot], new && index_record(new, run.gin)]
        keys[slot], records[slot] = new, change[1]
        change
      end
      if run.removed.positive?
        keys.compact!
        records.compact!
      end
      edited_leaf(node, keys, records, changes)
    end

    # The first key in [lower, upper) and the last key in it; an upper of nil has no end.
    def first_tree_key(node, lower, upper)
      return nil unless node
      keys = node[:keys]
      if node[:children].empty?
        slot = keys.bsearch_index { |item| item >= lower }
        return slot && (upper.nil? || keys[slot] < upper) ? keys[slot] : nil
      end
      last = upper ? keys.bsearch_index { |item| item >= upper } || keys.length : keys.length
      (child_slot(node, lower)..last).each do |index|
        key = first_tree_key(node[:children][index], lower, upper)
        return key if key
      end
      nil
    end

    def last_tree_key(node, lower, upper)
      return nil unless node
      keys = node[:keys]
      if node[:children].empty?
        slot = (keys.bsearch_index { |item| item >= upper } || keys.length) - 1
        return slot >= 0 && keys[slot] >= lower ? keys[slot] : nil
      end
      last = keys.bsearch_index { |item| item >= upper } || keys.length
      last.downto(child_slot(node, lower)) do |index|
        key = last_tree_key(node[:children][index], lower, upper)
        return key if key
      end
      nil
    end

    def delete_tree_key(root, key, capacity)
      return nil unless root
      node = delete_tree_path(root, key, capacity)
      node = node[:children].first while !node[:children].empty? && node[:keys].empty?
      node[:children].empty? && node[:keys].empty? ? nil : node
    end

    def leaf_slot(keys, key)
      slot = keys.bsearch_index { |item| (item <=> key) >= 0 }
      slot if slot && keys[slot] == key
    end

    def child_slot(node, key) = node[:keys].bsearch_index { |item| (item <=> key) > 0 } || node[:keys].length

    # The tree without `key`, unbalanced at the root; the same node when the key is absent. A `run`
    # (TreeWriter::DeleteRun, IndexWriter::KeyEdits) may widen the edit within the key's leaf.
    def delete_tree_path(node, key, capacity, run = nil)
      if node[:children].empty?
        keys = node[:keys]
        slot = leaf_slot(keys, key)
        return node unless slot
        if run&.edits
          return node unless plan_key_edits(node, slot, run, capacity)
          return empty_leaf if run.removed == keys.length
          return edit_leaf_keys(node, run)
        end
        extend_delete_run(keys, slot, run) if run
        count = run ? run.count : 1
        return empty_leaf if count > 1 && count == keys.length
        return leaf_without(node, slot, count)
      end
      index = child_slot(node, key)
      child = delete_tree_path(node[:children][index], key, capacity, run)
      return node if child.equal?(node[:children][index])
      children = node[:children].dup
      children[index] = child
      keys = node[:keys].dup
      # format.md *Delete*: an edit of one record that empties a leaf merges it as before; one that
      # took a run unlinks it.
      if children.length > 1 && (run&.bulk? || !child[:children].empty?) && empty_unary_tree?(child)
        children.delete_at(index)
        keys.delete_at([index, keys.length - 1].min)
        return { keys: keys, recs: [], children: children }
      end
      # format.md *Deferral* step 2: whether the separators are still the page's is tracked through
      # the mutation, not compared: a merge, or a merge split back into two, edits them even when the
      # new separator's bytes equal the old one's. An abandoned merge leaves them untouched.
      rebalanced = false
      if children.length > 1 && 2 * node_payload(child, capacity) < capacity
        left_index = index + 1 < children.length ? index : index - 1
        left, right = children[left_index, 2]
        merged = if left[:children].empty?
          { keys: left[:keys] + right[:keys], recs: left[:recs] + right[:recs], children: [] }
        else
          { keys: left[:keys] + [keys[left_index]] + right[:keys], recs: [], children: left[:children] + right[:children] }
        end
        begin
          result = split_node(merged, capacity, nil)
          if result[0] == :whole
            children[left_index, 2] = [result[1]]
            keys.delete_at(left_index)
            rebalanced = true
          elsif result[1].length == 2 &&
              node_payload(node, capacity) - keys[left_index].bytesize + result[2][0].bytesize <= capacity
            children[left_index, 2] = result[1]
            keys[left_index] = result[2][0]
            rebalanced = true
          end
        rescue Error => error
          # A merge never grows the parent or produces more than two children.
          raise unless !merged[:children].empty? && error.sqlstate == '0A000'
        end
      end
      { keys: keys, recs: [], children: children, origin: rebalanced ? nil : (node[:origin] || (node if node[:page])) }
    end
  end
end
