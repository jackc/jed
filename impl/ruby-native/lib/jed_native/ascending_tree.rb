# frozen_string_literal: true

require_relative 'tree_writer'

module JedNative
  # The tree that inserting records in ascending key order into an empty tree produces, found without
  # holding them. An ascending key changes only the last leaf, so each leaf before it is complete and
  # is kept as the number of its records. Its writer fills the leaves from a second reading.
  class AscendingTree
    # `read` answers an Enumerator of every [key, record], the same each time.
    def initialize(codec, capacity, &read)
      @codec, @capacity, @read = codec, capacity, read
    end

    def records = @read.call

    # The root, or nil when there are no records. The last leaf holds its records; every other leaf
    # has a :count in place of them.
    def outline
      writer = Outline.new(@codec, nil, @capacity)
      records.each { |key, record| writer.put(key, record) }
      writer.root
    end

    class Outline < TreeWriter
      def put(key, record)
        before = @root
        super
        count_completed(@root) unless @root.equal?(before)
      end

      private

      # Counts the leaves left of the last one, from the right as far as an earlier call reached.
      def count_completed(node)
        children = node[:children]
        return if children.empty?
        count_completed(children.last)
        complete(children, children.length - 2)
      end

      def complete(nodes, last)
        last.downto(0) do |slot|
          node = nodes[slot]
          break if node[:complete]
          complete(node[:children], node[:children].length - 1)
          node.replace(keys: [], recs: [], children: [], count: node[:keys].length) if node[:children].empty?
          node[:complete] = true
        end
      end
    end
    private_constant :Outline
  end
end
