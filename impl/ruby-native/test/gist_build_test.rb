# frozen_string_literal: true

require_relative '../lib/jed_native'

# The GiST editor keeps node weights and slot order incrementally. After a long edit history they must
# equal what the node's own entries give, whichever page variant the tree is planned for.
module NativeGistBuildTests
  OPERATIONS = [{ kind: :range, elem: 'decimal' }, { kind: :scalar, type: 'i32' }].freeze

  def self.entry(index)
    lower = (index * 37) % 113
    upper = format('%d.%0*d', lower + 1 + index % 40, 1 + index % 7, index % 10)
    bound = { lower: lower.to_s, upper: (index % 9).zero? ? nil : upper, lower_inc: true, upper_inc: false }
    [[bound, [[index % 5].pack('N').b] * 2], [index].pack('N').b]
  end

  def self.check(codec, node, capacity, leaf_keys, root: true)
    raise 'node order' unless codec.gist_ordered?(OPERATIONS, node)
    items = node[:leaf] ? node[:entries] : node[:children]
    weight = items.sum { |bound, key| node[:leaf] ? codec.gist_leaf_weight(OPERATIONS, bound, key) : codec.gist_child_weight(OPERATIONS, bound) }
    raise "stale node weight #{node[:weight]} for #{weight}" if node[:weight] && node[:weight] != weight
    raise 'overfull node' if weight > codec.gist_node_capacity(capacity)
    raise 'empty node' if items.empty? && !root
    return leaf_keys.concat(items.map(&:last)) if node[:leaf]
    items.each do |cover, child|
      raise 'stale cover' unless codec.gist_encode_bound(OPERATIONS, cover) == codec.gist_encode_bound(OPERATIONS, codec.gist_node_union(OPERATIONS, child))
      check(codec, child, capacity, leaf_keys, root: false)
    end
  end

  def self.run
    codec = JedNative::FileFormat.new
    capacities = [1024 - 16, 1024 - 56]
    trees = capacities.map do |capacity|
      tree = codec.gist_build(OPERATIONS, Array.new(300) { |i| entry(i) }, capacity)
      live = (0...300).to_a
      visit = ->(_node, _phase = nil, &work) { work.call }
      random = Random.new(9)
      1500.times do |step|
        if random.rand(100) < (step < 700 ? 65 : 30) || live.empty?
          bound, key = entry(300 + step)
          tree = codec.gist_insert(OPERATIONS, tree, bound, key, capacity, &visit)
          live << 300 + step
        else
          bound, key = entry(live.delete_at(random.rand(live.length)))
          tree = codec.gist_remove(OPERATIONS, tree, bound, key, capacity, &visit)
        end
        next unless (step % 50).zero?
        keys = []
        check(codec, tree, capacity, keys)
        raise 'lost entries' unless keys.sort == live.map { |i| entry(i).last }.sort
      end
      absent = codec.gist_remove(OPERATIONS, tree, *entry(99_999), capacity, &visit)
      raise 'a missing entry copied its path' unless absent.equal?(tree)
      shape = ->(node) { node[:leaf] ? node[:entries].map(&:last) : node[:children].map { |_, child| shape.call(child) } }
      shape.call(tree)
    end
    raise 'the page variant changed the tree shape' unless trees[0] == trees[1]
    puts 'ruby-native GiST: 1500 path edits keep node weights, order, covers and entries in both page variants'
  end
end

NativeGistBuildTests.run
