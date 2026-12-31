# frozen_string_literal: true

module JedNative
  # One statement's edits of one B+tree. Every edit replaces the root; the nodes it leaves behind stay
  # valid for readers and savepoints. `staged` and `unstaged`, when given, hear of each record version
  # written and each key removed (memory.md §7).
  class TreeWriter
    # format.md *Delete*: a run is taken only from a leaf of this many records, and is at most this long.
    RUN_MIN_LEAF = 16
    RUN_MAX = 512

    attr_reader :codec, :capacity

    # The tree so far. Its nodes no longer change once it is read.
    def root
      @leaves.clear
      @root
    end

    def initialize(codec, root, capacity, staged: nil, unstaged: nil, checkpoint: nil)
      @codec, @root, @capacity = codec, root, capacity
      @staged, @unstaged, @checkpoint = staged, unstaged, checkpoint
      @leaves = {}.compare_by_identity
    end

    def checkpoint = @checkpoint&.call

    # Store `record` under `key`, over any record already there.
    def put(key, record, bytes = record.size)
      return @staged&.call(key, bytes) if enter(key, record)
      singleton = { keys: [key], recs: [record], children: [] }
      raise Error.new('0A000', 'record exceeds page capacity after spilling') unless @codec.leaf_fits?(singleton, @capacity)
      @staged&.call(key, bytes)
      @root = @root ? @codec.grow_root(@codec.put_tree_key(@root, key, record, @capacity), @capacity) : singleton
      @leaves[leaf_for(key)] = true
    end

    # Store a record whose key must be new; false when it is taken.
    def insert(key, record, bytes = record.size)
      return false if include?(key)
      put(key, record, bytes)
      true
    end

    def include?(key)
      node = @root or return false
      node = node[:children][@codec.child_slot(node, key)] until node[:children].empty?
      !@codec.leaf_slot(node[:keys], key).nil?
    end

    def remove(key)
      removed = remove_group(key, nil)
      @unstaged&.call(key) if removed
      removed
    end

    # Remove keys in the order given. Consecutive keys that are consecutive records of one leaf leave it
    # as one edit (format.md *Delete*).
    def remove_all(keys)
      return if keys.empty?
      return remove(keys[0]) if keys.length == 1
      run = DeleteRun.new(keys, 0, 1)
      while run.start < keys.length
        checkpoint unless run.start.zero?
        run.count = 1
        removed = remove_group(keys[run.start], run)
        run.count.times { |offset| @unstaged.call(keys[run.start + offset]) } if removed && @unstaged
        run.start += run.count
      end
    end

    # The keys a DELETE still has to remove, from `start`, and how many of them one edit takes.
    DeleteRun = Struct.new(:keys, :start, :count) do
      def edits = nil
      def bulk? = count > 1
    end

    private

    # A put replaces the leaf it reaches, so that leaf is this writer's own (`@leaves`). Until the
    # writer hands out its root, a later record can enter it in place, with the result that a put
    # would give. False when the leaf is not the writer's, or has no room.
    def enter(key, record)
      return false if @leaves.empty?
      leaf = leaf_for(key)
      return false unless @leaves.key?(leaf)
      keys, records = leaf[:keys], leaf[:recs]
      measure = @codec.leaf_measure(leaf, records)
      last = keys.last
      slot = last && (last <=> key).negative? ? keys.length : keys.bsearch_index { |item| item >= key } || keys.length
      replaced = records[slot] if keys[slot] == key
      unless measure.replace(@codec, replaced, record)
        leaf.delete(:measure)
        return false
      end
      if replaced
        records[slot] = record
      else
        keys.insert(slot, key)
        records.insert(slot, record)
      end
      if measure.fits?(@codec, records, @capacity)
        leaf.delete(:inline) unless record.inline?
        return true
      end
      if replaced
        records[slot] = replaced
      else
        keys.delete_at(slot)
        records.slice!(slot, 1)
      end
      measure.replace(@codec, record, replaced)
      false
    end

    # The leaf that a put of `key` reaches.
    def leaf_for(key)
      node = @root
      until (children = node[:children]).empty?
        separators = node[:keys]
        last = separators.last
        node = last.nil? || last <= key ? children.last : children[separators.bsearch_index { |item| item > key }]
      end
      node
    end

    def remove_group(key, run)
      return false unless @root
      node = @codec.delete_tree_path(@root, key, @capacity, run)
      return false if node.equal?(@root)
      node = node[:children].first while !node[:children].empty? && node[:keys].empty?
      @root = node[:children].empty? && node[:keys].empty? ? nil : node
      @leaves.clear unless @root
      true
    end
  end

  # Edits of a key-only tree: an ordered index's entries, or a GIN index's posting runs.
  class IndexWriter < TreeWriter
    def initialize(codec, root, capacity, gin: false, **hooks)
      super(codec, root, capacity, **hooks)
      @gin = gin
    end

    def add(key) = put(key, @codec.index_record(key, @gin))
    def add_absent(key) = insert(key, @codec.index_record(key, @gin))

    # Each edit is [old key, new key or nil], old keys ascending. A replacement keeps its place between
    # its neighbours, so the edits that fall in one leaf are made together (gin.md §5.2).
    def edit_keys(edits, limits: true)
      start = 0
      while start < edits.length
        checkpoint if limits
        run = KeyEdits.new(edits, start, 0, 0, [], @gin)
        if remove_group(edits[start][0], run)
          edits[start, run.used].each { |old, new| report(old, new) }
          start += run.used
          next
        end
        # The replacement grows past the page or crosses the leaf's bounds.
        old, new = edits[start]
        raise Error.new('XX001', 'index record disappeared during maintenance') unless remove(old)
        add(new)
        start += 1
      end
    end

    # The edits still to make from `start`; the leaf that takes `used` of them records their slots.
    KeyEdits = Struct.new(:edits, :start, :used, :removed, :slots, :gin) do
      def bulk? = removed > 1
    end

    private

    def report(old, new)
      @unstaged&.call(old)
      @staged&.call(new, new.bytesize) if new
    end
  end
end
