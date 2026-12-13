# frozen_string_literal: true

module JedNative
  class PagedPostings
    def initialize(index, rows)
      @index, @rows = index, rows
    end
    def [](term)
      ordinals = []
      @index.each_entry(lower: term) do |key, _|
        break unless key.start_with?(term)
        @index.pool.codec.gin_decode_run(term, key).each do |storage_key|
          ordinals << (@rows.point(storage_key) || raise(Error.new('XX001', 'index entry references absent row')))
        end
      end
      ordinals
    end
  end

  class PagedRowPositions
    def initialize(rows) = (@rows = rows)
    def fetch(key) = @rows.point(key) || raise(Error.new('XX001', 'index entry references absent row'))
    alias [] fetch
  end

  # A reference belongs to one snapshot. The bounded cache owns the decoded
  # page. Child references do not fault in pruned branches.
  class PagedGistNode
    def self.profile(pool, root, operations)
      { tree: root.zero? ? nil : new(pool, root, operations), opclasses: operations }
    end

    def initialize(pool, page, operations, depth = 0)
      @pool, @page, @operations, @depth = pool, page, operations, depth
    end

    def [](key) = key == :page ? @page : load[key]

    def load
      raise Error.new('XX001', 'GiST tree too deep') if @depth >= IntegrityCheck::MAX_TREE_DEPTH
      @pool.decoded_cache.fetch([:gist, @page, @operations.object_id, @depth]) do
        @pool.codec.decode_gist_node(@pool.page(@page), @operations) do |child|
          raise Error.new('XX001', 'invalid GiST child') if child < @pool.codec.first_body
          PagedGistNode.new(@pool, child, @operations, @depth + 1)
        end.merge(page: @page, opclasses: @operations)
      end
    rescue Error
      raise
    rescue StandardError => e
      raise Error.new('XX001', e.message)
    end
  end

  module GistReader
    def decode_gist_node(raw, operations)
      decode_bound = lambda do |bytes|
        next bytes unless operations
        offset = 0
        bound = operations.map do |operation|
          if operation[:kind] == :range
            value, offset = decode_range_body(operation[:elem], bytes, offset)
            value
          elsif operation[:kind] == :host
            length, offset = take(bytes, offset, 2)
            value, offset = take(bytes, offset, length.unpack1('n'))
            value.b
          else
            2.times.map do
              length, offset = take(bytes, offset, 2)
              value, offset = take(bytes, offset, length.unpack1('n'))
              value
            end
          end
        end
        raise Error.new('XX001', 'trailing GiST bound bytes') unless offset == bytes.bytesize
        bound
      end
      raise Error.new('XX001', 'invalid GiST fanout') unless raw[:item_count].between?(1, FileFormat::GIST_FANOUT)
      leaf = raw[:type] == FileFormat::PAGE_GIST_LEAF
      raise Error.new('XX001', 'expected a GiST page') unless leaf || raw[:type] == FileFormat::PAGE_GIST_INTERIOR
      offset = 0
      entries = Array.new(raw[:item_count]) do
        length, offset = take(raw[:payload], offset, 2)
        bytes, offset = take(raw[:payload], offset, length.unpack1('n'))
        bound = decode_bound.call(bytes)
        if leaf
          length, offset = take(raw[:payload], offset, 2)
          key, offset = take(raw[:payload], offset, length.unpack1('n'))
          [bound, key]
        else
          child, offset = take(raw[:payload], offset, 4)
          [bound, yield(child.unpack1('N'))]
        end
      end
      { leaf: leaf, leaf ? :entries : :children => entries }
    end
  end
  FileFormat.include(GistReader)
end
