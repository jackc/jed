# frozen_string_literal: true

require 'set'

module JedNative
  # The integrity check (spec/design/integrity-check.md): a host-API walk of one database's pinned
  # generation that reports structured findings instead of failing on the first problem. It reads the
  # catalog tree, every table and index tree, overflow chains and the free list, and checks the
  # invariants between them; `full` probes each index for the entries its table derives, and
  # `constraints` re-checks the declared constraints against the stored rows.
  #
  # The report is the cross-core contract of §4: the same findings (all but `detail`) in the same
  # order, the same skips and counters as the Rust/Go/TS cores and spec/fileformat/integrity.rb.
  #
  # Its memory does not grow with the rows (§5.4): a pass reads a tree again a leaf at a time, and an
  # index is probed for the entries of a bounded group of rows. It is unmetered, like compaction, and
  # charges no session account.
  IntegrityFinding = Struct.new(:kind, :database, :object, :page, :key, :detail, keyword_init: true)
  IntegritySkip = Struct.new(:object, :reason, keyword_init: true)
  IntegrityReport = Struct.new(:findings, :truncated, :skipped, :pages, :rows, keyword_init: true) do
    def ok? = findings.empty? && !truncated
  end

  # The registered finding kinds and skip reasons (spec/integrity/findings.toml), cross-checked by a
  # unit test.
  INTEGRITY_KINDS = %w[
    meta_invalid manifest_page_mismatch key_block_mismatch catalog_page_corrupt catalog_mismatch sequence_out_of_range
    page_out_of_range page_reached_twice page_corrupt page_type_wrong tree_depth_uneven keys_unordered
    separator_violation leaf_not_canonical row_key_not_primary_key value_undecodable overflow_chain_corrupt
    row_count_mismatch gist_bounds_violation
    live_count_mismatch free_list_corrupt free_page_out_of_range free_page_duplicate free_page_live
    free_page_manifest_dependency
    index_entry_missing index_entry_count_mismatch index_entry_error
    not_null_violation typmod_violation domain_violation domain_check_error check_violation check_error unique_violation
    foreign_key_violation exclusion_violation
  ].freeze
  INTEGRITY_SKIP_REASONS = %w[
    unparsable_definition missing_host_function missing_host_type missing_loaded_data table_unreadable index_unreadable
  ].freeze

  # Reads whole pages of an in-memory domain as an image (pages it never wrote read as zeros).
  class IntegrityPagesImage
    def initialize(pages, page_size, page_count)
      @pages, @page_size, @page_count = pages, page_size, page_count
    end

    def bytesize = @page_size * @page_count

    def byteslice(offset, length)
      out = +''.b
      while length.positive?
        page, within = offset.divmod(@page_size)
        bytes = @pages[page] || ("\x00".b * @page_size)
        piece = bytes.byteslice(within, [length, @page_size - within].min)
        out << piece
        offset += piece.bytesize
        length -= piece.bytesize
      end
      out
    end
  end

  # The set of the pages that a check has reached, a bit for each.
  class IntegrityPageSet
    attr_reader :size

    def initialize(page_count)
      @bits, @size = "\x00".b * (page_count / 8 + 1), 0
    end

    # The set, or nil when the page is already in it.
    def add?(page)
      return if include?(page)
      @bits.setbyte(page / 8, @bits.getbyte(page / 8) | 1 << page % 8)
      @size += 1
      self
    end

    def include?(page) = @bits.getbyte(page / 8)[page % 8] == 1
  end

  class IntegrityCheck
    MAX_TREE_DEPTH = 256
    # The entries that one group of rows derives before the index is probed for them, in key order.
    PROBE_ENTRIES = 4096
    # The decoded nodes that the probes keep.
    PROBE_NODES = 64

    class Truncated < StandardError; end

    class Reach < StandardError
      attr_reader :kind, :page

      def initialize(kind, page)
        @kind, @page = kind, page
        super("page #{page} #{kind == 'page_reached_twice' ? 'reached twice' : 'out of range'}")
      end
    end

    # image: whole-page reads of the pinned generation; meta: its root/page_count/free_head/live and
    # manifest; durable: whether the meta, manifest and free list live in the file (an in-memory domain
    # keeps them in RAM: memory_free is its free list). engine: the pinned session's engine, which
    # evaluates expression keys, predicates and CHECKs.
    def initialize(database:, image:, page_size:, meta:, engine:, catalog_engine:, durable:, memory_free: nil,
                   level: :full, constraints: false, max_findings: 100, crypto: nil)
      level = level.to_s
      raise Error.new('22023', "unknown integrity check level #{level}") unless %w[quick full].include?(level)
      raise Error.new('22023', 'max_findings must be a nonnegative integer') unless max_findings.is_a?(Integer) && max_findings >= 0

      @database, @image, @ps, @meta, @engine = database, image, page_size, meta, engine
      @catalog_engine = catalog_engine
      @durable, @memory_free = durable, memory_free
      @level, @constraints, @max = level, constraints, max_findings
      @codec = FileFormat.new(collation_key: lambda { |name, value|
        collation = engine.resolve_collation(name)
        collation ? collation.sort_key(value) : value.b
      }, crypto: crypto)
      @codec.instance_variable_set(:@remap, meta[:remap] || {})
      @findings, @skipped = [], []
      @truncated = false
      @reached = IntegrityPageSet.new(meta[:page_count])
      @rows = 0
      @damaged = false
      @free_chain_pages = 0
      @tables = {}
      @index_clean = {}
      @nodes = {}
      @first = @codec.first_body
    end

    def run
      begin
        check_generation
        catalog = load_catalog
        if catalog
          @collation_entries = catalog[:collations]
          check_sequences(catalog[:sequences])
          tables = catalog[:tables].sort_by { |t| t[:name].b }
          @by_name = tables.to_h { |t| [t[:name], t] }
          tables.each { |t| check_table(t) }
          tables.each { |t| check_constraints(t) } if @constraints
        end
        check_free_list
        if @durable && !@damaged && @meta[:live] != @reached.size
          add('live_count_mismatch', detail: "meta records #{@meta[:live]} live pages, #{@reached.size} are reachable")
        end
      rescue Truncated
        @truncated = true
      end
      IntegrityReport.new(findings: @findings, truncated: @truncated, skipped: @skipped,
                          pages: @reached.size + @free_chain_pages, rows: @rows)
    end

    private

    def add(kind, object: nil, page: nil, key: nil, detail: '')
      raise Truncated if !@max.zero? && @findings.size == @max

      @findings << IntegrityFinding.new(kind: kind, database: @database, object: object, page: page,
                                        key: key&.b, detail: detail)
    end

    def skip(object, reason) = @skipped << IntegritySkip.new(object: object, reason: reason)

    def read_page(page) = @codec.read_page(@image, @ps, page)

    # --- generation (§3.1) ----------------------------------------------------------------------------

    # A live handle's meta slot and commit manifest are re-verified: damage since open is reported
    # (meta_invalid, manifest_page_mismatch) rather than failing the call.
    def check_generation
      return unless @durable

      slot = @meta[:slot]
      reread = slot && @codec.read_meta(@image, @ps, slot, manifest: false)
      if slot && (reread.nil? || reread[:txid] != @meta[:txid])
        add('meta_invalid', page: slot, detail: "meta slot #{slot} no longer verifies")
      end
      if slot && reread && @codec.encrypted?
        stored = @image.byteslice(slot * @ps, @ps)
        manifest = (@meta[:manifest_pages] || []).map { |page| [page, @image.byteslice(page * @ps, @ps)] }
        add('meta_invalid', page: slot, detail: "meta slot #{slot} fails authentication") unless @codec.crypto.meta_authentic?(slot, stored, manifest)
      end
      (@meta[:manifest_pages] || []).each do |page|
        block = @image.byteslice(page * @ps, @ps)
        next if block.getbyte(0) == 8 && @codec.page_crc(block) == block.byteslice(12, 4).unpack1('N') &&
                block.byteslice(16, 8).unpack1('Q>') == @meta[:txid]

        add('manifest_page_mismatch', page: page, detail: 'manifest page does not verify')
      end
      (@meta[:manifest] || []).each do |index, expected|
        if index < @first || index >= @meta[:page_count]
          add('manifest_page_mismatch', page: index, detail: 'listed page outside the body range')
          next
        end
        block = @image.byteslice(index * @ps, @ps)
        # An encrypted body page is ciphertext: its manifest identity alone checks it.
        next if @codec.listed_crc(block) == expected && (@codec.encrypted? || (2..7).cover?(block.getbyte(0)) &&
                @codec.page_crc(block) == block.byteslice(12, 4).unpack1('N'))

        add('manifest_page_mismatch', page: index, detail: "page #{index} no longer carries its recorded identity")
      end
    end

    # The stored catalog tree (v56): its nodes, and the overflow pages of its entries' bodies, are
    # reached first, each read from the device. A page that fails to verify or decode is
    # catalog_page_corrupt, and no table can then be walked (the generation is damaged).
    def load_catalog
      ctypes = {}
      @codec.instance_variable_set(:@ctypes, ctypes)
      cols = FileFormat::CATALOG_COLS
      device = @image.respond_to?(:device) ? @image.device : @image
      entries = []
      current = @meta[:root_page]
      claim = lambda do |page|
        current = page
        raise "catalog tree names page #{page}" unless page >= @first && page < @meta[:page_count] && @reached.add?(page)
      end
      fetch = lambda do |page|
        claim.call(page)
        @codec.read_page(device, @ps, page)
      end
      walk = lambda do |page|
        claim.call(page)
        pg = @codec.read_page(device, @ps, page)
        case pg[:type]
        when FileFormat::PAGE_LEAF
          keys, regions = @codec.parse_pax_leaf(pg[:payload], pg[:item_count], cols)
          keys.each_with_index do |key, slot|
            body = @codec.leaf_value(regions[0], cols[0], slot, fetch)
            raise 'a catalog entry has no body' if body.nil?

            entries << [key.b, body.b]
          end
        when FileFormat::PAGE_INTERIOR
          children = Array.new(pg[:item_count] + 1) { |slot| pg[:payload].byteslice(slot * 4, 4).unpack1('N') }
          children.each do |child|
            walk.call(child)
            current = page
          end
        else
          raise "expected a catalog tree node, got page type #{pg[:type]}"
        end
      end
      begin
        raise 'the catalog has no root page' if current.zero?

        walk.call(current)
        entries.each_cons(2) { |x, y| raise 'catalog keys are not ascending' unless (x[0] <=> y[0]) == -1 }
        current = @meta[:root_page]
        catalog = @codec.decode_catalog(entries, @meta[:page_count] * @codec.payload_capacity(@ps))
      rescue Error, StandardError => error
        raise unless catalog_error?(error)

        @damaged = true
        add('catalog_page_corrupt', page: current, detail: error.message)
        return nil
      end
      @codec.set_types(catalog[:types])
      { types: catalog[:types], sequences: catalog[:sequences], collations: catalog[:collations], tables: catalog[:tables] }
    end

    # A failure decoding stored bytes is a finding. This core's decoders report malformed bytes with
    # assorted StandardErrors (a short read surfaces as a nil-receiver NoMethodError), so every one is a
    # decode failure; the walk's own truncation signal is not.
    def catalog_error?(error) = error.is_a?(StandardError) && !error.is_a?(Truncated)

    def check_sequences(sequences)
      sequences.sort_by { |s| s[:name].b }.each do |s|
        next if s[:last_value].between?(s[:min_value], s[:max_value])

        add('sequence_out_of_range', object: s[:name], detail: "value #{s[:last_value]} outside [#{s[:min_value]}, #{s[:max_value]}]")
      end
    end

    # --- trees and pages (§3.2) -----------------------------------------------------------------------

    # Record a page as reached; false (after reporting) when the walk must not read it.
    def reach(object, page)
      unless page >= @first && page < @meta[:page_count]
        add('page_out_of_range', object: object, page: page, detail: "page #{page} outside [#{@first}, #{@meta[:page_count]})")
        return false
      end
      unless @reached.add?(page)
        add('page_reached_twice', object: object, page: page, detail: "page #{page} is already part of the database")
        return false
      end
      true
    end

    def check_table(t)
      before, damaged = @rows, false
      walk = BtreeWalk.new(self, t[:name], @codec.leaf_table_cols(t))
      damaged = true unless walk.run(t[:root_data_page]) { |page, key, values| check_row(t, page, key, values) or damaged = true }
      if !damaged && t[:row_count] != @rows - before
        add('row_count_mismatch', object: t[:name], detail: "catalog records #{t[:row_count]} rows, the tree holds #{@rows - before}")
      end
      @damaged ||= damaged
      @tables[t[:name]] = { table: t, readable: !damaged }
      t[:indexes].sort_by { |ix| ix[:name].b }.each { |ix| check_index(t, ix, !damaged) }
    end

    # The rows of a table whose walk read every one of them, by storage key.
    def each_row(t)
      fetch = method(:read_page)
      each_record(t[:root_data_page], @codec.leaf_table_cols(t)) do |key, values|
        yield key, values.map { |type, raw| raw && @codec.decode_span(type, raw, fetch) }
      end
    end

    # The records of a tree that the walk found whole, a leaf at a time.
    def each_record(page, columns, &block)
      return if page.zero?
      raw = read_page(page)
      if raw[:type] == FileFormat::PAGE_INTERIOR
        BtreePages.interior(raw).first.each { |child| each_record(child, columns, &block) }
      else
        BtreePages.each_leaf_record(@codec, raw, columns, &block)
      end
    end

    # A decoded node of an index or of a referenced table, kept while the probes are near it.
    def probe_node(page)
      node = @nodes.delete(page) || yield(read_page(page))
      @nodes.shift if @nodes.size >= PROBE_NODES
      @nodes[page] = node
    end

    # The first key of a tree at or after `key`.
    def seek(page, key, columns = [])
      return if page.zero?
      children, keys = probe_node(page) do |raw|
        next BtreePages.interior(raw) if raw[:type] == FileFormat::PAGE_INTERIOR
        [nil, @codec.parse_pax_leaf(raw[:payload], raw[:item_count], columns).first.map(&:b)]
      end
      return keys.bsearch { |candidate| candidate >= key } unless children
      first = keys.bsearch_index { |separator| separator > key } || keys.size
      (first...children.size).each do |slot|
        found = seek(children[slot], key, columns)
        return found if found
      end
      nil
    end

    def overflow_fetch
      @overflow_fetch ||= lambda do |page|
        raise Reach.new('page_out_of_range', page) unless page >= @first && page < @meta[:page_count]
        raise Reach.new('page_reached_twice', page) unless @reached.add?(page)

        read_page(page)
      end
    end

    # Decode and check one row; false when a value does not decode (the table is then unreadable).
    def check_row(t, page, key, values)
      @rows += 1
      row = values.each_with_index.map do |(type, raw), ci|
        next nil if raw.nil?

        column = "column #{t[:columns][ci][:name]}"
        begin
          value = @codec.decode_span(type, raw, overflow_fetch)
          # A registered integer-class host type may narrow the stored range
          # beyond its lane's width, e.g. time_io (format.md v83).
          Types.from_storage_value(type, value) if type.is_a?(HostStandIn)
          value
        rescue Reach => e
          add(e.kind, object: t[:name], page: e.page, key: key, detail: "#{column}: #{e.message}")
          return false
        rescue Error, StandardError => e
          raise unless catalog_error?(e)

          external = [FileFormat::TAG_EXTERNAL, FileFormat::TAG_EXTERNAL_COMP].include?(raw.getbyte(0))
          add(external ? 'overflow_chain_corrupt' : 'value_undecodable', object: t[:name], page: page, key: key, detail: "#{column}: #{e.message}")
          return false
        end
      end
      unless t[:pk].empty?
        want = begin
          t[:pk].map { |pi| key_body(t[:columns][pi], row[pi]) }.join.b
        rescue Error, StandardError
          nil
        end
        unless want == key
          add('row_key_not_primary_key', object: t[:name], page: page, key: key, detail: "stored key is not the row's primary-key encoding")
        end
      end
      true
    end

    def key_body(column, value)
      collation = column[:collation]
      collation = nil if collation == 'C'
      @codec.key_body(column[:type], value, collation)
    end

    # An index whose walk reported anything is not checked for agreement (§5.2).
    def check_index(t, ix, table_readable)
      before = @findings.size
      count = 0
      if ix[:kind] == 'gist'
        walk = GistWalk.new(self, ix[:name], @codec.gist_opclasses_for(t, ix))
        readable = walk.run(ix[:root_page])
        count = walk.count
      else
        walk = BtreeWalk.new(self, ix[:name], nil, gin: ix[:kind] == 'gin')
        readable = walk.run(ix[:root_page]) { count += 1 }
        count = walk.postings if ix[:kind] == 'gin'
      end
      @damaged ||= !readable
      clean = readable && @findings.size == before
      @index_clean[ix[:name]] = clean
      return unless @level == 'full'

      definition = resolve_index(t, ix)
      return skip(ix[:name], definition) if definition.is_a?(String)
      return skip(ix[:name], 'table_unreadable') unless table_readable
      return skip(ix[:name], 'index_unreadable') unless clean

      found = 0
      each_derived_group(t, definition) do |group|
        derived = group.flat_map { |_, entries| entries.is_a?(Error) ? [] : entries }.sort
        held = derived.uniq.to_h { |entry| [entry, index_holds?(t, ix, entry)] }
        found += derived.count { |entry| held[entry] }
        group.each do |key, entries|
          if entries.is_a?(Error)
            add('index_entry_error', object: ix[:name], key: key, detail: "#{entries.sqlstate}: #{entries.message}")
          else
            entries.each { |entry| add('index_entry_missing', object: ix[:name], key: key, detail: 'no entry for the row') unless held[entry] }
          end
        end
      end
      return if count == found

      add('index_entry_count_mismatch', object: ix[:name], detail: "index holds #{count} entries, #{found} derive from rows")
    end

    # Rows with the entries that each derives, or the error that it raises, in bounded groups. The
    # entries of a group are looked up in key order, so that they share the index's leaves.
    def each_derived_group(t, definition)
      group, size = [], 0
      each_row(t) do |key, row|
        entries = begin
          derive_entries(t, definition, key, row)
        rescue Error => e
          e
        end
        group << [key, entries]
        size += entries.is_a?(Error) ? 1 : entries.size + 1
        next if size < PROBE_ENTRIES
        yield group
        group, size = [], 0
      end
      yield group
    end

    # The engine's form of a stored table and index, which evaluates expression keys and predicates.
    def engine_table(name)
      @catalog_engine.tables.values.find do |table|
        !table[:temporary] && table[:database] == (@database == 'main' ? nil : @database) && (table[:local_name] || table[:name]) == name
      end
    end

    def engine_index(table, name)
      table && table[:indexes].find { |index| (index[:local_name] || index[:name]) == name }
    end

    # An index whose entries this environment cannot derive (host-types.md §9): a GiST index over a
    # host type without its opclass, or a key over a custom-key host type whose key code is absent.
    def host_index_underivable?(t, ix)
      if ix[:kind] == 'gin'
        registry = HostRegistry.current
        return true if Array(ix[:opclass_deps]).any? do |dep|
          type = registry.type(dep[:type])
          !type || registry.gin[dep[:type]]&.binding(type) != dep
        end
      end
      if ix[:kind] == 'gist'
        return true if @codec.gist_opclasses_for(t, ix).any? { |op| op[:kind] == :host && op[:opclass].nil? }
      end
      ix[:cols].any? do |c|
        next false unless c.is_a?(Integer) && (type = t[:columns][c] && t[:columns][c][:type]).is_a?(HostStandIn)
        host = type.host
        next false unless host[:slot] && host[:slot][:kind] == TypeDirectory::HOST_KIND_CUSTOM_KEY
        registered = HostRegistry.current.type(host[:name])
        !(registered&.custom_key? && HostStorageValues.same_identity?(registered, host))
      end
    end

    # The decoded index with evaluators for its expression keys and predicate, or the skip reason its
    # definition and the environment decide (§3.5).
    def resolve_index(t, ix)
      expressions = ix[:predicate] || ix[:cols].any? { |c| c.is_a?(Hash) }
      table = engine_table(t[:name])
      index = engine_index(table, ix[:name])
      return 'unparsable_definition' if index && index[:unparsed]
      return 'missing_host_function' unless (ix[:host_deps] || []).empty? || (index && @engine.send(:host_index_usable?, index.except(:timezone_deps)))
      return 'missing_host_type' if host_index_underivable?(t, ix)
      return 'missing_loaded_data' unless @engine.send(:index_timezones_match?, ix[:timezone_deps])

      exported = nil
      if expressions
        return 'unparsable_definition' unless index

        exported = @catalog_engine.send(:export_index, table, index)
        return 'unparsable_definition' if exported[:predicate] && !exported[:where]
        return 'unparsable_definition' if exported[:cols].any? { |c| c.is_a?(Hash) && !c[:evaluate] }
      end
      return 'missing_loaded_data' if index_collations(t, ix, index).any? { |name| collation_unavailable?(name) }

      return ix unless exported

      ix.merge(cols: exported[:cols], where: exported[:where])
    end

    # Collations an index depends on: its bare key columns' and every column its expressions read.
    def index_collations(t, ix, index)
      ordinals = ix[:cols].grep(Integer)
      names = ordinals.map { |ci| t[:columns][ci][:collation] }
      if index
        referenced = column_names([index[:elements], index[:where]])
        names.concat(t[:columns].select { |c| referenced.include?(c[:name]) }.map { |c| c[:collation] })
      end
      names.compact.uniq
    end

    def column_names(node, out = Set.new)
      case node
      when Array then node.each { |child| column_names(child, out) }
      when Hash
        out << node[:name] if node[:kind] == :column && node[:name].is_a?(String)
        node.each_value { |child| column_names(child, out) if child.is_a?(Hash) || child.is_a?(Array) }
      end
      out
    end

    def skewed_collations
      @skewed_collations ||= (@collation_entries || []).filter_map do |entry|
        loaded = @engine.resolve_collation(entry[:name])
        entry[:name] if loaded.nil? || [entry[:unicode], entry[:cldr]] != [loaded.unicode_version, loaded.cldr_version]
      rescue Error
        entry[:name]
      end.to_set
    end

    def collation_unavailable?(name)
      return false if name.nil? || name == 'C' || name.empty?
      return true if skewed_collations.include?(name)

      @engine.resolve_collation(name).nil?
    rescue Error
      true
    end

    # The entries one row derives, in entry order (§3.4).
    def derive_entries(t, ix, key, row)
      case ix[:kind]
      when 'gin'
        terms = []
        ix[:cols].each_with_index do |ci, pos|
          v = row[ci]
          next if v.nil?

          tag = ix[:cols].size > 1 ? [pos].pack('C') : ''.b
          type = t[:columns][ci][:type]
          col_terms = if @codec.gin_host_class(type)
                        @codec.gin_host_prefixes(type, v)
                      elsif type == 'jsonb'
                        @codec.gin_jsonb_terms(v)
                      else
                        @codec.gin_array_prefixes(@codec.array_elem(type), v.is_a?(Hash) ? v[:elements] : v)
                      end
          col_terms.map(&:b).uniq.each { |term| terms << (tag + term).b }
        end
        terms.sort.map { |term| [term, key] }
      when 'gist'
        return [] unless @codec.index_admits?(ix, row)
        ops = @codec.gist_opclasses_for(t, ix)
        bound = @codec.gist_leaf_bound(ops, row, ix[:cols])
        bound ? [[@codec.gist_encode_bound(ops, bound).b, key]] : []
      else
        return [] unless @codec.index_admits?(ix, row)

        [@codec.index_entry_key(t, ix, key, row).b]
      end
    end

    # Whether the index holds a derived entry, found as its lookup finds it.
    def index_holds?(t, ix, entry)
      case ix[:kind]
      when 'gin'
        term, k = entry
        run = seek(ix[:root_page], term + k)
        return false unless run&.start_with?(term)

        begin
          @codec.gin_decode_run(term, run).include?(k)
        rescue StandardError
          false
        end
      when 'gist'
        ops = @codec.gist_opclasses_for(t, ix)
        !ix[:root_page].zero? && gist_holds?(ops, ix[:root_page], @codec.decode_gist_bound(ops, entry[0]), entry)
      else seek(ix[:root_page], entry) == entry
      end
    end

    # Descends into each child whose bound can contain the entry's.
    def gist_holds?(ops, page, bound, entry)
      leaf, items = probe_node(page) { |raw| [raw[:type] == FileFormat::PAGE_GIST_LEAF, gist_items(ops, raw)] }
      return items.any? { |_, bytes, key| bytes == entry[0] && key == entry[1] } if leaf
      items.any? { |cover, _, child| @codec.gist_may_contain_leaf?(ops, cover, bound) && gist_holds?(ops, child, bound, entry) }
    end

    # --- constraints (§3.4) ---------------------------------------------------------------------------

    def check_constraints(t)
      named = (t[:checks] || []).map { |c| [c[:name], 0, c] } +
              t[:indexes].select { |ix| ix[:unique] && (ix[:kind].nil? || ix[:kind] == 'btree') }.map { |ix| [ix[:name], 1, ix] } +
              (t[:fks] || []).map { |fk| [fk[:name], 2, fk] } +
              (t[:exclusions] || []).map { |ex| [ex[:name], 3, ex] }
      named = named.sort_by { |name, kind, _| [name.b, kind] }
      return ([t[:name]] + named.map(&:first)).each { |o| skip(o, 'table_unreadable') } unless @tables[t[:name]][:readable]

      check_columns(t)
      named.each do |_name, kind, c|
        case kind
        when 0 then check_check(t, c)
        when 1 then check_unique(t, c)
        when 2 then check_foreign_key(t, c)
        else check_exclusion(t, c)
        end
      end
    end

    def check_columns(t)
      table = engine_table(t[:name])
      domains = domain_column_plans(t, table)
      each_row(t) do |key, row|
        t[:columns].each_with_index do |c, ci|
          # A virtual generated column's slot is never read (generated-columns.md §9).
          next if c[:virtual]
          v = row[ci]
          if v.nil? && (c[:not_null] || c[:pk] || t[:pk].include?(ci))
            add('not_null_violation', object: t[:name], key: key, detail: "column #{c[:name]} is NULL")
          elsif !not_null_fields_hold?(c[:type], v)
            add('not_null_violation', object: t[:name], key: key, detail: "column #{c[:name]} holds NULL in a NOT NULL field")
          elsif !v.nil? && !typmod_fixed?(table, c, ci, v)
            add('typmod_violation', object: t[:name], key: key, detail: "column #{c[:name]} exceeds its typmod")
          elsif domains[ci]
            check_domain_value(t, table, c, domains[ci], key, v)
          end
        end
      end
    end

    # The columns whose domain use's check plan builds here (integrity-check.md §constraints): a
    # plan that does not build records one skip for `table.column`, in column order.
    def domain_column_plans(t, table)
      return {} unless table

      plans = {}
      table[:columns].each_with_index do |column, ci|
        use = column[:domain]
        unless use
          # A composite (or array of composites) whose fields use domains: their plans (domain.md §3).
          if @catalog_engine.send(:composite_type_has_domains?, column[:type])
            plans[ci] = [:composite, column[:type]]
          end
          next
        end
        begin
          @catalog_engine.send(:domain_plan, use.delete_suffix('[]'))
          plans[ci] = use
        rescue Error => e
          skip("#{t[:name]}.#{column[:name]}", resolve_skip(e))
        end
      end
      plans
    end

    def check_domain_value(t, table, c, use, key, v)
      column = table[:columns].find { |item| item[:name] == c[:name] }
      value = v.nil? ? nil : @catalog_engine.send(:from_storage_value, column[:type], v)
      @catalog_engine.send(:domain_check, value, use)
    rescue Error => e
      if %w[23502 23514].include?(e.sqlstate)
        add('domain_violation', object: t[:name], key: key, detail: "column #{c[:name]}: #{e.message}")
      else
        add('domain_check_error', object: t[:name], key: key, detail: "column #{c[:name]}: #{e.sqlstate}: #{e.message}")
      end
    end

    # Whether the column's write-time typmod coercion leaves the stored value unchanged: a scalar
    # against the column's typmod, each array element against the array's element typmod, each
    # composite field against its field's (integrity-check.md §3.4).
    def typmod_fixed?(table, c, ci, v)
      if c[:type] == 'interval'
        return true unless c[:temporal] && table

        column = table[:columns][ci]
        begin
          value = @catalog_engine.send(:from_storage_value, 'interval', v)
          return @catalog_engine.send(:storage_value, 'interval', @catalog_engine.send(:assign, value, column.merge(nullable: true))) == v
        rescue Error
          return false
        end
      end
      value_typmod_fixed?(c[:type], c, v)
    end

    def value_typmod_fixed?(type, c, v)
      return true if v.nil?
      if (elem = @codec.array_elem(type))
        elems = v.is_a?(Hash) ? v[:elements] : v
        return elems.all? { |e| value_typmod_fixed?(elem, c, e) }
      end
      if (fields = @codec.composite_fields(type))
        return fields.each_with_index.all? { |f, i| value_typmod_fixed?(f[:type], f, v[i]) }
      end

      case type
      when 'text'
        c[:varchar_len].nil? || c[:varchar_len].zero? || v.length <= c[:varchar_len]
      when 'bpchar'
        # a char(n) value is exactly n characters (the coercion pads or cuts — bpchar.md §8)
        c[:varchar_len].nil? || c[:varchar_len].zero? || v.length == c[:varchar_len]
      when 'decimal'
        return true if c[:precision].nil?

        m = v.to_s.match(/\A-?(\d+)(?:\.(\d+))?\z/) or return false
        # the display scale is max(s, 0); a negative scale's integer is a multiple of 10^|s|; the
        # unscaled integer is below 10^p in magnitude (decimal.md §2)
        s = c[:scale] || 0
        frac = m[2] || ''
        return false unless frac.size == [s, 0].max

        u = (m[1] + frac).to_i
        if s.negative?
          u, r = u.divmod(10**-s)
          return false unless r.zero?
        end
        u < 10**c[:precision]
      when 'timestamp', 'timestamptz'
        p = c[:temporal]&.dig(:precision)
        return true if p.nil? || v >= 2**63 - 1 || v <= -(2**63)

        unit = 10**(6 - p)
        half = unit / 2
        rounded = v >= 0 ? (v + half) / unit * unit : -((-v + half) / unit * unit)
        rounded == v
      when 'time'
        # a time(p) value is a multiple of 10^(6-p) µs (time.md §4)
        p = c[:temporal]&.dig(:precision)
        p.nil? || (v % 10**(6 - p)).zero?
      else
        true
      end
    end

    # Whether a value holds no NULL in a composite field declared NOT NULL, descending into each field
    # of a non-NULL composite and each element of a non-NULL array (integrity-check.md §3.4).
    def not_null_fields_hold?(type, v)
      return true if v.nil?
      if (elem = @codec.array_elem(type))
        return (v.is_a?(Hash) ? v[:elements] : v).all? { |e| not_null_fields_hold?(elem, e) }
      end
      if (fields = @codec.composite_fields(type))
        return fields.each_with_index.all? { |f, i| v[i].nil? ? !f[:not_null] : not_null_fields_hold?(f[:type], v[i]) }
      end

      true
    end

    # An EXCLUDE constraint (gist.md §7): each participating row (its predicate TRUE, no element
    # NULL, no `&&` element empty) conflicts with a row of lesser storage key when every element
    # comparison holds. A clean backing index gives the rows to compare with, as it does to a write.
    def check_exclusion(t, ex)
      ix = t[:indexes].find { |i| i[:name] == ex[:index] }
      definition = ix ? resolve_index(t, ix) : 'unparsable_definition'
      return skip(ex[:name], definition) if definition.is_a?(String)
      return skip(ex[:name], 'index_unreadable') unless @index_clean[ix[:name]]

      table = engine_table(t[:name])
      each_row(t) do |key, row|
        values = ex[:elements].map do |ci, _op|
          v = row[ci]
          v.nil? ? nil : @catalog_engine.send(:from_storage_value, t[:columns][ci][:type], v)
        end
        takes_part = begin
          (definition[:where].nil? || definition[:where].call(row)) &&
            ex[:elements].each_with_index.none? { |(_, op), i| values[i].nil? || (op == '&&' && values[i].is_a?(RangeValue) && values[i].empty) }
        rescue Error
          false
        end
        next unless takes_part

        conflict = exclusion_conflict_before?(table, ix, ex, values, key)
        add('exclusion_violation', object: ex[:name], key: key, detail: 'the row conflicts with a row of lesser storage key') if conflict
      end
    end

    # Whether the backing index holds a conflicting row of lesser storage key than `key`. The index
    # alone decides, as in the supported cores, except for a host class whose bounds may be wider.
    def exclusion_conflict_before?(table, ix, ex, values, key)
      if ix[:kind] != 'gist'
        prefix = @catalog_engine.send(:ordered_key, table, ex[:name], values)
        entry = seek(ix[:root_page], prefix)
        return !entry.nil? && entry.start_with?(prefix) && entry.byteslice(prefix.bytesize..) < key
      end
      found = @catalog_engine.send(:gist_candidates, table, ex[:name], values, ex[:elements].map(&:last))
      earlier = found[:keys].select { |other| other < key }
      return !earlier.empty? unless table[:native_auxiliary_indexes].fetch(ex[:name])[:opclasses].any? { |op| op[:kind] == :host }
      earlier.any? do |other|
        row = @catalog_engine.send(:stored_point, table, other)
        row && ex[:elements].each_with_index.all? { |(ci, op), i| @catalog_engine.send(:exclusion_match?, op, values[i], row[ci]) }
      end
    end

    def check_check(t, c)
      table = engine_table(t[:name])
      constraint = table && table[:constraints].find { |item| item[:kind] == :check && item[:name] == c[:name] }
      expr = constraint && constraint[:expr]
      return skip(c[:name], 'unparsable_definition') if expr.nil? || @catalog_engine.send(:opaque_definition?, expr)
      unless (c[:host_deps] || []).empty? || @engine.send(:host_index_usable?, { name: c[:name], host_deps: c[:host_deps] })
        return skip(c[:name], 'missing_host_function')
      end

      referenced = column_names(expr)
      if t[:columns].any? { |col| referenced.include?(col[:name]) && collation_unavailable?(col[:collation]) }
        return skip(c[:name], 'missing_loaded_data')
      end

      compiled = begin
        @catalog_engine.send(:compile, expr, @catalog_engine.send(:table_columns, table))
      rescue Error => e
        return skip(c[:name], resolve_skip(e))
      end
      each_row(t) do |key, row|
        ok = begin
          @catalog_engine.send(:unmetered_storage_evaluate, compiled, table[:columns], row, 'boolean')
        rescue Error => e
          add('check_error', object: c[:name], key: key, detail: "#{e.sqlstate}: #{e.message}")
          next
        end
        add('check_violation', object: c[:name], key: key, detail: 'the row fails the check') if ok == false
      end
    end

    def resolve_skip(error)
      case error.sqlstate
      when 'XX003' then 'unparsable_definition'
      when '42883' then 'missing_host_function'
      when 'XX002' then 'missing_loaded_data'
      else raise error
      end
    end

    # Adjacent entries of a unique index with equal, NULL-free key prefixes.
    def check_unique(t, ix)
      types = if ix[:cols].any? { |c| c.is_a?(Hash) }
                definition = resolve_index(t, ix)
                return skip(ix[:name], definition) if definition.is_a?(String)

                definition[:cols].map { |c| c.is_a?(Hash) ? [c[:type], c[:collation]] : [t[:columns][c][:type], t[:columns][c][:collation]] }
              else
                ix[:cols].map { |c| [t[:columns][c][:type], t[:columns][c][:collation]] }
              end
      return skip(ix[:name], 'index_unreadable') unless @index_clean[ix[:name]]

      orders = @codec.index_orders(ix)
      prev = nil
      each_record(ix[:root_page], []) do |entry, _|
        split = split_index_entry(entry, types, orders)
        if split.nil?
          prev = nil
          next
        end
        prefix, has_null, skey = split
        add('unique_violation', object: ix[:name], key: skey, detail: "the key repeats the previous entry's") if prev && !has_null && prefix == prev
        prev = has_null ? nil : prefix
      end
    end

    # [key prefix, whether an element is NULL, storage key] of an ordered index entry; nil when the
    # bytes are not an entry.
    def split_index_entry(entry, types, orders)
      pos = 0
      has_null = false
      types.each_with_index do |(type, collation), i|
        present, null = @codec.ordered_slot_tags(*orders[i])
        tag = entry.getbyte(pos)
        return nil if tag.nil?

        pos += 1
        if tag == null
          has_null = true
          next
        end
        return nil unless tag == present

        collation = nil if collation == 'C'
        pos = @codec.skip_key_body(collation ? 'bytea' : type, entry, pos, collation, orders[i][0])
      end
      [entry.byteslice(0, pos), has_null, entry.byteslice(pos..)]
    rescue Error, StandardError
      nil
    end

    def check_foreign_key(t, fk)
      ref = @tables[fk[:ref_table]]
      rt = ref && ref[:table]
      if rt && fk[:ref].any? { |ci| collation_unavailable?(rt[:columns][ci][:collation]) }
        return skip(fk[:name], 'missing_loaded_data')
      end
      return skip(fk[:name], 'table_unreadable') if ref.nil? || !ref[:readable]

      by_pk = !rt[:pk].empty? && rt[:pk].sort == fk[:ref].sort
      via = nil
      unless by_pk
        via = rt[:indexes].sort_by { |ix| ix[:name].b }.find do |ix|
          ix[:unique] && (ix[:kind].nil? || ix[:kind] == 'btree') && ix[:cols].all?(Integer) && ix[:cols].sort == fk[:ref].sort
        end
        return skip(fk[:name], 'index_unreadable') if via.nil? || !@index_clean[via[:name]]
      end
      target = via ? via[:cols] : rt[:pk]
      full = (fk[:actions] & 0x40) != 0
      columns = via ? [] : @codec.leaf_table_cols(rt)
      local_table, parent_table = engine_table(t[:name]), engine_table(rt[:name])
      each_row(t) do |key, row|
        vals = fk[:local].map { |ci| row[ci] }
        nulls = vals.count(&:nil?)
        next if nulls == vals.size || (nulls.positive? && !full)

        ok = nulls.zero? && begin
          bodies = target.map do |rci|
            i = fk[:ref].index(rci)
            ref_key_body(rt[:columns][rci], t[:columns][fk[:local][i]], vals[i], parent_table, local_table)
          end
          if bodies.include?(nil)
            false
          elsif via
            orders = @codec.index_orders(via)
            prefix = bodies.each_with_index.map do |b, i|
              b = b.bytes.map { |x| x ^ 0xFF }.pack('C*') if orders[i][0]
              @codec.ordered_slot_tags(*orders[i])[0].chr.b + b
            end.join.b
            seek(via[:root_page], prefix)&.start_with?(prefix) || false
          else
            wanted = bodies.join.b
            seek(rt[:root_data_page], wanted, columns) == wanted
          end
        end
        add('foreign_key_violation', object: fk[:name], key: key, detail: 'no referenced row') unless ok
      end
    end

    # The referenced column's key body for a referencing value, converted to the referenced type as
    # at write time; nil when no row can hold it.
    def ref_key_body(ref_col, local_col, v, parent_table, local_table)
      if ref_col[:type] == local_col[:type]
        return key_body(ref_col, v)
      end

      converted = begin
        value = @catalog_engine.send(:from_storage_value, local_col[:type], v)
        target = parent_table && parent_table[:columns].find { |c| c[:name] == ref_col[:name] }
        cast = @catalog_engine.send(:cast_value, value, target ? target[:type] : ref_col[:type], source_type: local_col[:type])
        @catalog_engine.send(:storage_value, ref_col[:type], cast)
      rescue Error
        return nil
      end
      key_body(ref_col, converted)
    rescue Error, StandardError
      nil
    end

    # --- space accounting (§3.3) ----------------------------------------------------------------------

    def check_free_list
      entries = []
      if @durable
        chain = []
        page = @meta[:free_head]
        until page.zero?
          if page < @first || page >= @meta[:page_count] || chain.include?(page)
            add('free_list_corrupt', page: page, detail: "free-list chain names page #{page}")
            break
          end
          add('free_page_live', page: page, detail: "free-list page #{page} is reachable") if @reached.include?(page)
          begin
            pg = read_page(page)
            raise 'not a free-list page' unless pg[:type] == 7
            raise 'invalid free-list count' if pg[:item_count] > pg[:payload].bytesize / 4
          rescue Error, StandardError => e
            raise unless catalog_error?(e)

            add('free_list_corrupt', page: page, detail: e.message)
            break
          end
          chain << page
          @free_chain_pages += 1
          entries.concat(pg[:payload].byteslice(0, pg[:item_count] * 4).unpack('N*'))
          page = pg[:next_page]
        end
      else
        entries = (@memory_free || []).dup
      end
      protected_pages = (@meta[:protected] || []).to_set
      seen = IntegrityPageSet.new(@meta[:page_count])
      entries.each do |p|
        if p < @first || p >= @meta[:page_count]
          add('free_page_out_of_range', page: p, detail: "free page #{p} outside [#{@first}, #{@meta[:page_count]})")
        elsif !seen.add?(p)
          add('free_page_duplicate', page: p, detail: "free page #{p} listed twice")
        elsif @reached.include?(p)
          add('free_page_live', page: p, detail: "free page #{p} is reachable")
        elsif protected_pages.include?(p)
          add('free_page_manifest_dependency', page: p, detail: "free page #{p} is a dependency of the generation")
        end
      end
    end

    public

    attr_reader :codec

    def page_ok?(object, page) = reach(object, page)
    def finding(kind, **args) = add(kind, **args)
    def page(index) = read_page(index)
    def decode_error?(error) = catalog_error?(error)

    # [decoded bound, bound bytes, storage key or child page] per entry; nil for another page type.
    def gist_items(ops, pg)
      return nil unless [FileFormat::PAGE_GIST_LEAF, FileFormat::PAGE_GIST_INTERIOR].include?(pg[:type])

      raise 'a GiST node has no entries' if pg[:item_count].zero?
      payload = pg[:payload]
      pos = 0
      previous = nil
      (0...pg[:item_count]).map do
        bl, pos = codec.take(payload, pos, 2)
        raw, pos = codec.take(payload, pos, bl.unpack1('n'))
        bound = codec.decode_gist_bound(ops, raw.b)
        order = codec.gist_sortkey(ops, bound)
        if pg[:type] == FileFormat::PAGE_GIST_LEAF
          sl, pos = codec.take(payload, pos, 2)
          skey, pos = codec.take(payload, pos, sl.unpack1('n'))
          order << skey.b
          item = [bound, raw.b, skey.b]
        else
          cp, pos = codec.take(payload, pos, 4)
          item = [bound, raw.b, cp.unpack1('N')]
        end
        comparison = previous ? previous <=> order : -1
        raise 'unordered GiST page entries' if comparison.positive? || comparison.zero? && pg[:type] == FileFormat::PAGE_GIST_LEAF
        previous = order
        item
      end
    end

    # What the walk and the later passes read of a B+tree page.
    module BtreePages
      def self.interior(pg)
        n = pg[:item_count]
        payload = pg[:payload]
        raise 'interior directory overruns page' if 4 * (n + 1) + 4 * n > payload.bytesize

        children = payload.byteslice(0, 4 * (n + 1)).unpack('N*')
        ends = payload.byteslice(4 * (n + 1), 4 * n).unpack('N*')
        pos = 8 * n + 4
        raise 'interior separator directory not ascending' unless ends.each_cons(2).all? { |a, b| a <= b }
        raise 'interior key blob overruns page' if pos + (ends.last || 0) > payload.bytesize

        seps = ends.each_with_index.map do |e, i|
          from = i.zero? ? 0 : ends[i - 1]
          payload.byteslice(pos + from, e - from).b
        end
        [children, seps]
      end

      # A value's span in a parsed leaf region, for decode_span; nil for NULL.
      def self.raw_value(region, i)
        if region[:width]
          w = region[:width]
          return nil if (region[:bitmap].getbyte(i / 8) & (0x80 >> (i % 8))) != 0

          "\x00".b + region[:body].byteslice(i * w, w)
        else
          from = i.zero? ? 0 : region[:ends][i - 1]
          len = region[:ends][i] - from
          len.zero? ? nil : region[:body].byteslice(from, len)
        end
      end

      # Each record of a leaf as its key and, by column, [type, stored bytes or nil].
      def self.each_leaf_record(codec, pg, columns, &block)
        keys, regions = codec.parse_pax_leaf(pg[:payload], pg[:item_count], columns)
        each_record(codec, keys.map(&:b), regions, columns, &block)
      end

      def self.each_record(codec, keys, regions, columns)
        keys.each_with_index do |key, i|
          values = columns.each_with_index.map do |column, ci|
            raw = raw_value(regions[ci], i)
            if raw && codec.fixed_decimal_width(column)
              value = codec.decode_fixed_decimal(column, raw.byteslice(1..))
              raw = codec.encode_value(column[:type], value)
            end
            [column[:type], raw]
          end
          yield key, values
        end
      end
    end

    # Walk one B+tree depth-first in child order, checking page verification, node types, uniform leaf
    # depth, strict key order within a node and separator bounds. Yields each leaf record in key order.
    # Returns false when part of the tree could not be read (§5.2).
    class BtreeWalk
      attr_reader :postings

      def initialize(check, object, columns, gin: false)
        @check, @object, @columns, @gin = check, object, columns, gin
        @leaf_depth = nil
        @readable = true
        @postings = 0
      end

      def run(root, &block)
        @block = block
        visit(root, 0, nil, nil) unless root.zero?
        @readable
      end

      private

      def visit(page, depth, lo, hi)
        unless @check.page_ok?(@object, page)
          @readable = false
          return
        end
        return corrupt(page, 'deeper than any valid tree') if depth >= MAX_TREE_DEPTH

        pg = begin
          @check.page(page)
        rescue Error, StandardError => e
          raise unless @check.decode_error?(e)

          return corrupt(page, e.message)
        end
        case pg[:type]
        when FileFormat::PAGE_INTERIOR
          begin
            children, seps = BtreePages.interior(pg)
          rescue Error, StandardError => e
            raise unless @check.decode_error?(e)

            return corrupt(page, e.message)
          end
          check_keys(page, seps, lo, hi)
          children.each_with_index do |child, i|
            visit(child, depth + 1, i.zero? ? lo : seps[i - 1], i == seps.size ? hi : seps[i])
          end
        when FileFormat::PAGE_LEAF
          @leaf_depth ||= depth
          if depth != @leaf_depth
            @check.finding('tree_depth_uneven', object: @object, page: page, detail: "leaf at depth #{depth}, others at #{@leaf_depth}")
          end
          begin
            keys, regions, info = @check.codec.parse_pax_leaf(pg[:payload], pg[:item_count], @columns || [])
          rescue Error, StandardError => e
            raise unless @check.decode_error?(e)

            return corrupt(page, e.message)
          end
          keys = keys.map(&:b)
          check_keys(page, keys, lo, hi)
          check_canonical(page, pg, keys, regions, info)
          if @gin
            begin
              @postings += keys.sum { |key| @check.codec.gin_run_postings(key) }
            rescue Error, StandardError => e
              raise unless @check.decode_error?(e)

              return corrupt(page, e.message)
            end
          end
          BtreePages.each_record(@check.codec, keys, regions, @columns || []) { |key, values| @block&.call(page, key, values) }
        else
          @readable = false
          @check.finding('page_type_wrong', object: @object, page: page, detail: "page type #{pg[:type]} in a B-tree")
        end
      end

      # The leaf's content-dependent choices (the longest key prefix, stored exactly when it saves
      # bytes; each region's smallest kind) are the writer's: its key section and every stored region
      # equal the encoding of its own keys and stored values (integrity-check.md §3.2).
      def check_canonical(page, pg, keys, regions, info)
        fixed = (info[:flags] & FileFormat::LEAF_FIXED_KEY) != 0
        vals = regions.map do |r|
          if r[:width]
            (0...keys.size).map { |i| (r[:bitmap].getbyte(i / 8) & (0x80 >> (i % 8))).zero? ? r[:body].byteslice(i * r[:width], r[:width]) : nil }
          else
            low = 0
            r[:ends].map do |finish|
              start, low = low, finish
              r[:body].byteslice(start, finish - start) unless finish == start
            end
          end
        end
        want = begin
          @check.codec.encode_leaf(@columns || [], keys, vals, fixed).first
        rescue StandardError
          nil
        end
        return if want && pg[:payload].byteslice(0, want.bytesize) == want

        @check.finding('leaf_not_canonical', object: @object, page: page, detail: "the leaf is not the writer's encoding of its keys and values")
      end

      def corrupt(page, message)
        @readable = false
        @check.finding('page_corrupt', object: @object, page: page, detail: message)
      end

      # At most one keys_unordered and one separator_violation per page.
      def check_keys(page, keys, lo, hi)
        unless keys.each_cons(2).all? { |a, b| (a <=> b) == -1 }
          @check.finding('keys_unordered', object: @object, page: page, detail: 'keys do not ascend strictly')
        end
        return if keys.all? { |k| (lo.nil? || (k <=> lo) >= 0) && (hi.nil? || (k <=> hi) == -1) }

        @check.finding('separator_violation', object: @object, page: page, detail: 'a key lies outside the bounds its parent gives it')
      end
    end

    # Walk a GiST R-tree: page verification, node types, uniform leaf depth, every bound decoding under
    # the index's opclasses, and each interior bound containing every bound in its child. Counts the
    # leaf entries.
    class GistWalk
      attr_reader :count

      def initialize(check, object, ops)
        @check, @object, @ops = check, object, ops
        @leaf_depth = nil
        @readable = true
        @count = 0
      end

      def run(root)
        visit(root, 0, nil) unless root.zero?
        @readable
      end

      private

      def visit(page, depth, parent_bound)
        unless @check.page_ok?(@object, page)
          @readable = false
          return
        end
        if depth >= MAX_TREE_DEPTH
          @readable = false
          return @check.finding('page_corrupt', object: @object, page: page, detail: 'deeper than any valid tree')
        end
        begin
          pg = @check.page(page)
          items = @check.gist_items(@ops, pg)
        rescue Error, StandardError => e
          raise unless @check.decode_error?(e)

          @readable = false
          return @check.finding('page_corrupt', object: @object, page: page, detail: e.message)
        end
        if items.nil?
          @readable = false
          return @check.finding('page_type_wrong', object: @object, page: page, detail: "page type #{pg[:type]} in a GiST tree")
        end
        leaf = pg[:type] == FileFormat::PAGE_GIST_LEAF
        if leaf
          @leaf_depth ||= depth
          if depth != @leaf_depth
            @check.finding('tree_depth_uneven', object: @object, page: page, detail: "leaf at depth #{depth}, others at #{@leaf_depth}")
          end
        end
        node = { leaf: leaf, (leaf ? :entries : :children) => items.map { |bound, _, item| [bound, item] } }
        if parent_bound && !@check.codec.gist_cover_valid?(@ops, parent_bound, node)
          @check.finding('gist_bounds_violation', object: @object, page: page, detail: "a bound lies outside its parent's bound for this page")
        end
        if leaf
          @count += items.size
        else
          items.each { |bound, _, child| visit(child, depth + 1, bound) }
        end
      end
    end
  end

  # Database#integrity_check (spec/design/integrity-check.md §2): checks `main` or an attachment on
  # this handle, pinned like a read session, without taking the writer gate.
  module IntegrityOperations
    def integrity_check(name = 'main', level: :full, constraints: false, max_findings: 100)
      name = String(name)
      reader = read_session
      target = nil
      @shared_mutex.synchronize do
        shared_open!
        attachment = name == 'main' ? nil : @engine.instance_variable_get(:@attachments)[name]
        raise Error.new('42704', 'database is not attached') unless name == 'main' || attachment

        storage = attachment ? attachment[:storage] : @engine.instance_variable_get(:@storage)
        target = if storage
                   storage.load
                   meta = storage.meta.dup
                   image = storage.instance_variable_get(:@image)
                   reread = meta[:slot] && storage.instance_variable_get(:@codec).read_meta(image, storage.page_size, meta[:slot], validate_body: false)
                   meta = meta.merge(reread.slice(:manifest, :manifest_pages, :protected)) if reread && reread[:txid] == meta[:txid]
                   { image: image, page_size: storage.page_size, meta: meta, durable: true, crypto: storage.crypto }
                 else
                   memory_integrity_target(name)
                 end
      end
      check = -> { IntegrityCheck.new(database: name, engine: reader.engine, catalog_engine: reader.engine,
                                      level: level, constraints: constraints, max_findings: max_findings, **target).run }
      # Host GiST opclasses and stand-ins resolve through the environment's registry.
      reader.engine.respond_to?(:host_registry, true) ? HostRegistry.with_current(reader.engine.send(:host_registry), &check) : check.call
    ensure
      reader&.close
    end

    private

    # An in-memory domain: its pages, catalog root and high-water, and the free list it keeps in RAM
    # (no live count, manifest or persisted free list — §2).
    def memory_integrity_target(name)
      domain = @engine.instance_variable_get(:@memory_domains)[name]
      codec = @engine.send(:new_codec)
      unless domain
        page_size = self.page_size
        image = codec.build_image([], [], [], page_size)
        meta = codec.select_meta(image, page_size)
        return { image: image, page_size: page_size, meta: meta.merge(protected: []), durable: false, memory_free: [] }
      end
      pages = domain.pages
      meta = { root_page: domain.root, page_count: domain.page_count, free_head: 0, live: nil, protected: [] }
      { image: IntegrityPagesImage.new(pages, domain.page_size, domain.page_count), page_size: domain.page_size,
        meta: meta, durable: false, memory_free: domain.free_pages }
    end
  end
  Database.prepend(IntegrityOperations)
end
