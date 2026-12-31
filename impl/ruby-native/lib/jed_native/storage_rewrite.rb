# frozen_string_literal: true

require_relative 'ascending_tree'

module JedNative
  # Rewrites existing nodes without rebalancing them. The sink owns each page
  # immediately, so a file rewrite never buffers the complete database image.
  # In an encrypted file the codec seals each page as it is emitted — post-order,
  # chains last page first — with fresh nonces; the reader `source` codec opens
  # the source image's pages (encrypted.md §7, §13).
  class PhysicalImage
    def initialize(codec, page_size, source_image: nil, source_codec: codec)
      @codec, @page_size, @source_image, @source_codec = codec, page_size, source_image, source_codec
      @capacity, @next_page = codec.payload_capacity(page_size), codec.first_body
    end

    def write(snapshot, txid, &sink)
      raise Error.new('54000', 'transaction id overflow') unless txid.between?(0, 0xFFFF_FFFF_FFFF_FFFF)
      @codec.stamp_txid = txid
      @sink = sink
      if @codec.encrypted?
        block = @codec.crypto.key_block_page(@page_size)
        @sink.call(2, block)
        @sink.call(3, block)
      end
      @codec.set_types(snapshot.fetch(:types, []))
      tables = snapshot.fetch(:tables, []).sort_by { |table| table[:name].b }
      data_roots = []
      index_roots = []
      tables.each do |table|
        tree = table[:physical_tree] || table.dig(:tree_profile, :tree)
        raise Error.new('XX001', 'nonempty table has no physical tree') if !tree && (table[:row_count] || table[:rows].length).positive?
        root = write_tree(tree)
        roots = table.fetch(:indexes, []).map do |index|
          if index[:kind] == 'gist'
            gist = index[:physical_gist] || index.dig(:gist_profile, :tree)
            operations = index.dig(:gist_profile, :opclasses)
            operations ||= @codec.gist_opclasses_for(table, index) if gist && !@source_image
            write_gist(gist, operations)
          else
            write_tree(index[:physical_tree] || index.dig(:tree_profile, :tree))
          end
        end
        data_roots << root
        index_roots << roots
      end
      # v56: the catalog tree of a from-scratch image is built by putting every entry, in ascending
      # key order, into an empty tree (format.md *Catalog*), and written post-order after every other
      # tree (and sealed so, when encrypted, after the roots its state entries bind).
      records = @codec.catalog_records(snapshot.fetch(:types, []).sort_by { |type| type[:name].b },
                                       snapshot.fetch(:sequences, []).sort_by { |sequence| sequence[:name].b },
                                       snapshot.fetch(:collations, []).sort_by { |collation| collation[:name].b },
                                       tables, data_roots, index_roots,
                                       snapshot.fetch(:views, []).sort_by { |view| view[:name].b }, snapshot.fetch(:definitions, []))
      root = write_tree(@codec.build_catalog_tree(records, @capacity))
      meta = { txid: txid, root_page: root, page_count: @next_page, live: @next_page - @codec.first_body, free_head: 0, protected: [], slot: txid & 1 }
      self.class.meta_pages(@codec, @page_size, meta).each { |page, bytes| @sink.call(page, bytes) }
      meta
    end

    # Both meta slots of a bootstrap meta (no manifest), each sealed for its own slot when encrypted.
    def self.meta_pages(codec, page_size, meta)
      buffer = PageBuffer.new(page_size, [codec.first_body + 1, meta[:page_count]].max)
      2.times do |slot|
        codec.write_meta(buffer, page_size, slot, page_size, meta[:txid], meta[:root_page], meta[:page_count], meta[:live], seal: false)
        codec.write_meta_free_head(buffer, page_size, slot, meta[:free_head] || 0)
        codec.write_remap(buffer, page_size, slot, meta[:remap] || {})
        codec.finish_meta(buffer, page_size, slot)
      end
      buffer.pages
    end

    # FileFormat's page emitters use an indexed page sink: a descriptor, or sealed bytes.
    def []=(page, descriptor)
      return @sink.call(page, descriptor) if descriptor.is_a?(String)

      kind, count, payload, following, flags = descriptor
      emit(page, kind, count, payload, following || 0, flags: flags || 0)
    end

    private

    def allocate
      raise Error.new('54000', 'database page count overflow') if @next_page >= 0xFFFF_FFFF
      page = @next_page
      @next_page += 1
      page
    end

    def emit(page, kind, count, payload, following = 0, flags: 0)
      buffer = PageBuffer.new(@page_size, [@codec.first_body + 1, page + 1].max)
      @codec.write_page(buffer, @page_size, page, kind, count, following, payload, flags: flags)
      @sink.call(page, buffer.pages.fetch(page))
    end

    # `unread` holds the records of an AscendingTree from the first of the next leaf on.
    def write_tree(node, unread = nil)
      return 0 unless node
      return write_tree(node.outline, node.records) if node.is_a?(AscendingTree)
      children = node[:children].map { |child| write_tree(child, unread) }
      page = allocate
      if children.empty?
        node = filled_leaf(node, unread) if unread && node[:count]
        if node.is_a?(PagedLeaf)
          raw = node.pool.page(node.page)
          payload = rewrite_leaf(raw[:payload].dup, raw[:item_count], node.columns, node.pool)
          emit(page, FileFormat::PAGE_LEAF, raw[:item_count], payload)
        else
          payload = @codec.emit_leaf_pax(node, @capacity, -> { allocate }, self)
          emit(page, FileFormat::PAGE_LEAF, node[:keys].length, payload)
        end
      else
        emit(page, FileFormat::PAGE_INTERIOR, node[:keys].length, @codec.emit_interior(node[:keys], children))
      end
      page
    end

    def filled_leaf(node, unread)
      keys, records = Array.new(node[:count]) { unread.next }.transpose
      { keys: keys, recs: records, children: [] }
    end

    # A stored leaf with its overflow chains copied, in (record, column) order.
    def rewrite_leaf(payload, count, columns, pool)
      _, _, layout = @codec.parse_pax_leaf(payload, count, columns)
      starts = payload.unpack("n#{columns.length}", offset: layout[:col_dir])
      pointers = columns.each_with_index.flat_map do |column, index|
        next [] if @codec.fixed_width(column)
        external_pointers(payload, starts[index], count).map { |row, offset| [row, index, offset] }
      end
      pointers.sort.each { |_, _, offset| rewrite_pointer(payload, offset, pool) }
      payload
    end

    # The row and the offset of each value of a column region that is a pointer to an overflow chain. A
    # dictionary holds such a value too, in an entry that only its row refers to.
    def external_pointers(payload, start, count)
      case payload.getbyte(start)
      when FileFormat::REGION_PLAIN then spans, directory = count, start + 1
      when FileFormat::REGION_DICT then spans, directory = payload.unpack1('n', offset: start + 1), start + 3
      else return []
      end
      body, low = directory + 2 * spans, 0
      found = payload.unpack("n#{spans}", offset: directory).each_with_index.filter_map do |finish, span|
        offset, empty = body + low, finish == low
        low = finish
        [span, offset] if !empty && [FileFormat::TAG_EXTERNAL, FileFormat::TAG_EXTERNAL_COMP].include?(payload.getbyte(offset))
      end
      return found if found.empty? || payload.getbyte(start) == FileFormat::REGION_PLAIN
      codes = payload.unpack("C#{count}", offset: body + low)
      found.map { |entry, offset| [codes.index(entry), offset] }
    end

    def rewrite_pointer(payload, offset, pool)
      width = payload.getbyte(offset) == FileFormat::TAG_EXTERNAL ? FileFormat::EXTERNAL_PTR_LEN : FileFormat::EXTERNAL_COMP_PTR_LEN
      @source_codec.note_external(payload.byteslice(offset, width + Crypto::TAG))
      original, length = payload.unpack('N2', offset: offset + 1)
      first = copy_overflow(pool, original, length)
      payload[offset + 1, 4] = [first].pack('N')
      payload[offset + width, Crypto::TAG] = @codec.tag_of(first) if @codec.encrypted?
    end

    def copy_overflow(pool, original, remaining)
      seen = Set.new
      slabs = []
      until original.zero?
        raise Error.new('XX001', 'overflow chain cycle') unless seen.add?(original)
        raw = pool.page(original)
        count = raw[:item_count]
        unless raw[:type] == FileFormat::PAGE_OVERFLOW && count.positive? && count <= @capacity && count <= remaining
          raise Error.new('XX001', 'invalid overflow chain')
        end
        remaining -= count
        following = raw[:next_page]
        raise Error.new('XX001', 'overflow length mismatch') unless following.zero? == remaining.zero?
        slabs << raw[:payload].byteslice(0, count)
        original = following
      end
      raise Error.new('XX001', 'overflow length mismatch') unless remaining.zero?
      ids = slabs.map { allocate }
      # Last page first: an encrypted chain page binds its successor's tag.
      (slabs.length - 1).downto(0) do |index|
        emit(ids[index], FileFormat::PAGE_OVERFLOW, slabs[index].bytesize, slabs[index], ids[index + 1] || 0)
      end
      ids.first
    end

    def write_gist(node, operations)
      return 0 unless node
      children = node[:leaf] ? [] : node[:children].map { |_, child| write_gist(child, operations) }
      page = allocate
      if @source_image && node[:page]
        raw = @source_codec.read_page(@source_image, @page_size, node[:page])
        payload = raw[:payload].dup
        unless node[:leaf]
          rebuilt = +''.b
          offset = 0
          children.each do |child|
            length = payload.byteslice(offset, 2).unpack1('n')
            rebuilt << payload.byteslice(offset, 2 + length) << @codec.pointer(child)
            offset += 2 + length + 4
          end
          payload = rebuilt
        end
        emit(page, raw[:type], raw[:item_count], payload)
      else
        payload = @codec.gist_payload(operations, node, children.map { |child| @codec.pointer(child) })
        emit(page, node[:leaf] ? FileFormat::PAGE_GIST_LEAF : FileFormat::PAGE_GIST_INTERIOR,
             (node[:leaf] ? node[:entries] : children).length, payload)
      end
      page
    end
  end

  module StorageRewrite
    # A node-preserving image of snapshot into a new file. An encrypted one keeps the data key and the
    # selected key-block copy and draws fresh nonces from the database's stream; its pointer tags are
    # the new file's (writer.crypto, adopted when the file replaces this one).
    def physical_scratch(snapshot = @snapshot, txid = @meta[:txid] + 1, writer: image_writer, &sink)
      PhysicalImage.new(writer, @page_size, source_image: @image, source_codec: @codec).write(snapshot, txid, &sink)
    end

    def compact
      ensure_open(write: true)
      raise Error.new('55006', 'a page client cannot compact its owner') if @service_remote
      operation = lambda do
        flush(shrink: false) if respond_to?(:flush)
        load
        @mutex.synchronize { compact_file }
      end
      @service_owner ? @service_owner.with_exclusive_operation(&operation) : operation.call
    end

    def backup(destination, form:)
      ensure_open
      captured = nil
      loop do
        load
        captured = @mutex.synchronize { [@snapshot, @meta.dup, @image] }
        break if captured.first
      end
      snapshot, selected_meta, source_image = captured
      codec = @codec.reader
      # Reading an interior kept in place notes its children's tags, which the remap entries correct.
      codec.instance_variable_set(:@remap, selected_meta[:remap] || {})
      destination = File.join(File.realpath(File.dirname(destination)), File.basename(destination))
      raise Error.new('58P02', 'backup destination exists') if File.exist?(destination) || File.symlink?(destination)
      temporary = "#{destination}.jedtmp"
      published = false
      begin
        Storage.open_temporary(temporary) do |output|
          if form == :compacted
            meta = PhysicalImage.new(image_writer(current_key_block), @page_size, source_image: source_image, source_codec: codec).write(snapshot, selected_meta[:txid] + 1) do |page, bytes|
              write_at(output, bytes, page * @page_size)
            end
          else
            meta = selected_meta
            reached = snapshot.fetch(:live_pages).to_set
            raise Error.new('XX001', 'backup live page count mismatch') unless reached.length == meta[:live]
            page = meta[:free_head] || 0
            until page.zero?
              raise Error.new('XX001', 'free-list chain cycle or overlap') unless reached.add?(page)
              raw = codec.read_page(source_image, @page_size, page)
              raise Error.new('XX001', 'expected free-list page') unless raw[:type] == 7
              page = raw[:next_page]
            end
            zero = "\0".b * @page_size
            if codec.encrypted?
              # Both key-block pages receive the selected copy (encrypted.md §13).
              block = current_key_block.ljust(@page_size, "\0")
              write_at(output, block, 2 * @page_size)
              write_at(output, block, 3 * @page_size)
            end
            (codec.first_body...meta[:page_count]).each do |id|
              codec.read_page(source_image, @page_size, id) if reached.include?(id)
              bytes = reached.include?(id) ? source_image.byteslice(id * @page_size, @page_size) : zero
              write_at(output, bytes, id * @page_size)
            end
            PhysicalImage.meta_pages(codec, @page_size, meta).each { |id, bytes| write_at(output, bytes, id * @page_size) }
          end
          output.truncate(meta[:page_count] * @page_size)
          durable_sync(output) if @sync
        end
        File.link(temporary, destination)
        published = true
        File.unlink(temporary)
        File.open(File.dirname(destination), File::RDONLY) { |directory| directory.fsync } if @sync
      rescue Errno::EEXIST
        raise Error.new('58P02', 'backup destination exists')
      rescue SystemCallError, IOError => error
        File.unlink(destination) if published && File.exist?(destination)
        raise Error.new('58030', error.message)
      rescue Error
        raise
      rescue StandardError => error
        raise Error.new('XX001', error.message)
      ensure
        File.unlink(temporary) if temporary && File.exist?(temporary)
      end
      nil
    end

    private

    def rewrite_codec = @codec.reader(crypto: nil)

    # The codec that writes a new file of this database: the same keys with a fresh pointer namespace.
    def image_writer(key_block = nil)
      return rewrite_codec unless @codec.encrypted?

      @codec.reader(crypto: @codec.crypto.fork(key_block || @codec.crypto.key_block))
    end

    # The key-block copy a backup or compacted image carries (encrypted.md §5, §13): an owner's held
    # copy, never the bytes at pages 2 and 3, so a copy altered at rest under a running owner reaches
    # no backup. A page client reads pages 2 and 3 through the service, which answers with the owner's
    # held copy, and selects by §5 (a client that unlocked before a credential change copies the
    # current pair).
    def current_key_block
      return nil unless @codec.encrypted?

      return KeyBlock.select(*@service_remote.read_pages([2, 3])) if @service_remote

      @codec.crypto.key_block
    end

    def compact_file
      writer = image_writer
      replace_file(writer) { |output| physical_scratch(writer: writer) { |page, bytes| write_at(output, bytes, page * @page_size) } }
    end

    # Writes the image that the block sends to a new file, as `writer` seals it, and puts it in this
    # file's place. The block answers the image's meta.
    def replace_file(writer)
      temporary = "#{@path}.jedtmp"
      renamed = false
      mode = @file.stat.mode & 0o7777
      Storage.open_temporary(temporary, mode) do |output|
        output.chmod(mode)
        meta = yield output
        output.truncate(meta[:page_count] * @page_size)
        durable_sync(output) if @sync
      end
      @file.close
      File.rename(temporary, @path)
      renamed = true
      @file = File.open(@path, 'r+b')
      @file.close_on_exec = true
      sync_directory if @sync
      @codec.crypto = writer.crypto
      @snapshot = decode_file
      @meta = @snapshot.fetch(:meta)
      @free_pages, @free_generation = [], @meta[:txid]
      @live_at_compaction = @meta[:live]
      @needs_stabilization = @needs_directory_sync = false
      reset_durability_image
      @service_owner&.replace_image(@meta, @image.byteslice((@meta[:slot] || 0) * @page_size, @page_size))
      @meta
    rescue SystemCallError, IOError => error
      renamed ? @poisoned = true : reopen_file
      raise Error.new('58030', error.message)
    rescue Error
      @poisoned = true if renamed
      raise
    rescue StandardError => error
      @poisoned = true if renamed
      raise Error.new('XX001', error.message)
    ensure
      File.unlink(temporary) if temporary && File.exist?(temporary)
    end

    def reopen_file
      return unless @file.closed?
      @file = File.open(@path, 'r+b')
      @file.close_on_exec = true
    rescue SystemCallError, IOError
      @poisoned = true
    end
  end
  Storage.prepend(StorageRewrite)
end
