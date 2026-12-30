# frozen_string_literal: true

module JedNative
  # All generations on a byte device share one decoded-leaf budget. An entry
  # holds raw PAX regions and keys, and the typed columns decoded from them
  # (column_batch.rb), whose bytes have a limit of their own: past it the columns
  # decoded first go, before any leaf does. A decompressed or external value
  # belongs to the caller's row or operator, never to this cache.
  class DecodedLeafCache
    PAGE_BITS = 32

    # One Integer names a page under a table's columns. Hashing the identity of
    # the columns avoids hashing each descriptor for every field read. A cached
    # leaf retains that exact object, so its identity is not reused meanwhile.
    def self.key(page, columns) = columns.object_id << PAGE_BITS | page

    PAGE_BYTES = 8192

    # `column_bytes` is what the typed columns may hold.
    def initialize(limit, column_bytes: limit * PAGE_BYTES)
      @limit, @entries, @generation = [limit, 1].max, {}, 0
      @column_bytes, @held_bytes, @held = column_bytes, 0, {}
      # The keys of the entries of each page.
      @keys = {}
      @mutex = Mutex.new
    end

    # Accounts for typed columns added to `leaf`, the entry of `key`.
    def hold(key, leaf, bytes)
      @mutex.synchronize do
        next unless @entries[key].equal?(leaf)
        @held[key] = (@held[key] || 0) + bytes
        @held_bytes += bytes
        while @held_bytes > @column_bytes && @held.length > 1
          oldest = @held.first[0]
          oldest = @held.keys[1] if oldest == key
          @entries[oldest].delete(:decoded)
          release(oldest)
        end
      end
    end

    def held_bytes = @mutex.synchronize { @held_bytes }

    def fetch(key)
      generation = nil
      @mutex.synchronize do
        # A scan reads one leaf many times in a row.
        return @entries[key] if key == @latest
        value = @entries.delete(key)
        if value
          @latest = key
          return @entries[key] = value
        end
        generation = @generation
      end
      value = yield
      @mutex.synchronize do
        # A concurrent publication may invalidate a reused page while it is
        # being decoded. Its old bytes remain valid for the pinned caller, but
        # must not be inserted into the new generation's shared cache.
        if generation == @generation
          (@keys[page_of(key)] ||= []) << key unless @entries.key?(key)
          release(key) if @entries.delete(key)
          forget(@entries.shift[0]) while @entries.length >= @limit
          @entries[@latest = key] = value
        end
      end
      value
    end

    def invalidate(indices = nil)
      @mutex.synchronize do
        @generation += 1
        @latest = nil
        if indices
          indices.each { |page| @keys.delete(page)&.each { |key| release(key) if @entries.delete(key) } }
        else
          @entries.clear
          @held.clear
          @held_bytes = 0
          @keys.clear
        end
      end
    end

    def size = @mutex.synchronize { @entries.length }

    private

    # A GiST node has its own key, whose second part is the page.
    def page_of(key) = key.is_a?(Array) ? key[1] : key & (1 << PAGE_BITS) - 1

    # Drop what is kept beside an entry that left the cache.
    def forget(key)
      release(key)
      keys = @keys[page_of(key)]
      keys.length == 1 ? @keys.delete(page_of(key)) : keys.delete(key)
    end

    def release(key)
      bytes = @held.delete(key)
      @held_bytes -= bytes if bytes
    end
  end

  # Pending pages retain their written prefix. Zero padding is reconstructed at
  # the byte-device boundary; a sparse GiST node need not retain an entire page.
  # This is an in-memory representation only: checksums and writes still see the
  # canonical full page, including every zero byte.
  class PendingPages
    include Enumerable

    def initialize(page_size)
      @page_size, @entries = page_size, {}
    end

    def [](page)
      bytes = @entries[page]
      bytes && (bytes.bytesize == @page_size ? bytes : bytes.ljust(@page_size, "\0".b))
    end

    def fetch(page)
      self[page] || raise(KeyError, "page not present: #{page}")
    end

    def []=(page, bytes)
      raise ArgumentError, 'page length mismatch' unless bytes.bytesize == @page_size
      # 'A*' strips trailing blanks as well as zeros.
      content = bytes.unpack1('A*')
      blanks = bytes.byteslice(content.bytesize..).count(' ')
      @entries[page] = blanks.zero? ? content : bytes.sub(/\x00+\z/n, ''.b)
    end

    def write(page, offset, bytes)
      target = (@entries[page] ||= +''.b)
      target << "\0".b * (offset - target.bytesize) if offset > target.bytesize
      target[offset, bytes.bytesize] = bytes
    end

    def slice(page, offset, length)
      bytes = @entries[page]
      value = bytes && offset < bytes.bytesize ? bytes.byteslice(offset, length) : +''.b
      value.bytesize == length ? value : value.ljust(length, "\0".b)
    end

    def keys = @entries.keys
    def length = @entries.length
    alias size length
    def empty? = @entries.empty?
    def key?(page) = @entries.key?(page)
    def retained_bytes = @entries.values.sum(&:bytesize)

    def each
      return enum_for(:each) unless block_given?
      @entries.each_key { |page| yield page, self[page] }
      self
    end

    def merge!(other)
      other.each { |page, bytes| self[page] = bytes }
      self
    end

    def select
      return enum_for(:select) unless block_given?
      each_with_object({}) { |(page, bytes), result| result[page] = bytes if yield(page, bytes) }
    end

    def reject
      return enum_for(:reject) unless block_given?
      each_with_object({}) { |(page, bytes), result| result[page] = bytes unless yield(page, bytes) }
    end
  end

  # The codec addresses logical pages. A commit buffers only its newly encoded
  # pages, so an append commit does not allocate the preceding file's length.
  class PageBuffer
    attr_reader :page_size, :page_count, :pages

    def initialize(page_size, page_count, compact: false)
      raise ArgumentError, "invalid page count" unless page_count.between?(3, 0xFFFF_FFFF)

      @page_size = page_size
      @page_count = page_count
      @pages = compact ? PendingPages.new(page_size) : {}
    end

    def bytesize = @page_size * @page_count

    def resize(page_count)
      raise ArgumentError, "invalid page count" unless page_count.between?(3, 0xFFFF_FFFF) && @pages.keys.none? { |page| page >= page_count }

      @page_count = page_count
    end

    def []=(offset, length, value)
      raise ArgumentError, "page write length mismatch" unless length == value.bytesize
      raise ArgumentError, "page write outside image" unless offset >= 0 && offset + length <= bytesize

      page, within = offset.divmod(@page_size)
      raise ArgumentError, "page write crosses boundary" if within + length > @page_size

      if @pages.is_a?(PendingPages)
        @pages.write(page, within, value)
      else
        bytes = (@pages[page] ||= "\0".b * @page_size)
        bytes[within, length] = value
      end
    end

    def byteslice(offset, length)
      return nil if offset.negative? || offset > bytesize

      length = [length, bytesize - offset].min
      out = +"".b
      while length.positive?
        page, within = offset.divmod(@page_size)
        count = [length, @page_size - within].min
        out << if @pages.is_a?(PendingPages)
          @pages.slice(page, within, count)
        else
          @pages[page] ? @pages[page].byteslice(within, count) : "\0".b * count
        end
        offset += count
        length -= count
      end
      out
    end

    def to_s = byteslice(0, bytesize)
  end

  # A bounded page reader implementing the codec's image seam. Recovery can
  # inspect manifests and catalogs without copying the entire file into a String.
  class FileImage
    DEFAULT_CACHE_BYTES = 256 * 1024 * 1024
    attr_reader :bytesize, :cache_pages, :decoded_leaf_cache

    def initialize(file, page_size, cache_bytes: DEFAULT_CACHE_BYTES)
      @file = file
      @page_size = page_size
      @bytesize = file.size
      @cache_pages = [1, cache_bytes / page_size].max
      @cache = {}
      @decoded_leaf_cache = DecodedLeafCache.new(@cache_pages, column_bytes: @cache_pages * page_size)
    end

    def invalidate(pages = nil)
      pages ? pages.each { |page| @cache.delete(page) } : @cache.clear
      @decoded_leaf_cache.invalidate(pages)
      @bytesize = @file.size
    end

    def cached_pages = @cache.length

    def byteslice(offset, length)
      return nil if offset.negative? || offset > @bytesize

      length = [length, @bytesize - offset].min
      out = +"".b
      while length.positive?
        page, within = offset.divmod(@page_size)
        bytes = @cache.delete(page)
        unless bytes
          bytes = @file.pread(@page_size, page * @page_size)
          @cache.shift if @cache.size >= @cache_pages
        end
        @cache[page] = bytes
        count = [length, @page_size - within].min
        part = bytes.byteslice(within, count)
        raise IOError, "short database page read" unless part && part.bytesize == count

        out << part
        offset += count
        length -= count
      end
      out
    end

    # A view of the same file that reads the device and bypasses the page cache: the integrity check
    # reads the catalog tree's nodes this way on every check (integrity-check.md §5.1).
    def device = DeviceImage.new(@file, @bytesize)
  end

  class DeviceImage
    attr_reader :bytesize
    def initialize(file, bytesize)
      @file, @bytesize = file, bytesize
    end

    def byteslice(offset, length)
      return nil if offset.negative? || offset > @bytesize

      bytes = @file.pread([length, @bytesize - offset].min, offset)
      raise IOError, 'short database page read' unless bytes.bytesize == [length, @bytesize - offset].min

      bytes
    end
  end

  # Commit preparation reads new pages from its private body and clean pages
  # from the existing pager. Publication switches the same views to the file.
  class PageOverlay
    attr_reader :cache_pages
    def initialize(image, pages)
      @image, @pages = image, pages
      @page_size, @cache_pages = pages.page_size, image.cache_pages
      @private_leaf_cache = DecodedLeafCache.new(@cache_pages, column_bytes: @cache_pages * @page_size)
    end
    def bytesize = @pages ? @pages.bytesize : @image.bytesize
    def cached_pages = @image.cached_pages
    def decoded_leaf_cache = @pages ? @private_leaf_cache : @image.decoded_leaf_cache
    def publish
      @private_leaf_cache.invalidate
      @pages = nil
    end
    def byteslice(offset, length)
      return @image.byteslice(offset, length) unless @pages
      return nil if offset.negative? || offset > bytesize
      length = [length, bytesize - offset].min
      out = +''.b
      while length.positive?
        page, within = offset.divmod(@page_size)
        count = [length, @page_size - within].min
        bytes = @pages.pages[page]
        out << (bytes ? bytes.byteslice(within, count) : @image.byteslice(offset, count))
        offset += count
        length -= count
      end
      out
    end
  end
end
