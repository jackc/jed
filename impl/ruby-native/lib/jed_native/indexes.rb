# frozen_string_literal: true

require_relative 'gin_maintenance'

module JedNative
  # Native B-tree search inventory. Keys are the shared byte-order contract,
  # including nullable slots, direction, and the row storage-key suffix.
  module SecondaryIndexes
    ZERO_SCAN_UNITS = [0, 0].freeze

    def storage_page_size(table = nil)
      if table && table[:database] && !table[:temporary] && (attached = @attachments&.dig(table[:database], :storage))
        return attached.page_size
      end
      # Temporary tables and in-memory attachments have pages of the main database's size
      # (temp-tables.md §6, attached-databases.md §6).
      @storage&.page_size || @native_page_size || 8192
    end

    # The payload capacity C of the table's database's pages: an encrypted file's pages hold 40 bytes
    # less (spec/fileformat/encrypted.md §1), and the capacity carries the variant into the tree rules.
    def storage_capacity(table = nil)
      page_size = storage_page_size(table)
      storage = if table && table[:temporary] then nil
                elsif table && table[:database] then @attachments&.dig(table[:database], :storage)
                else @storage
                end
      page_size - FileFormat::PAGE_HEADER - (storage&.encrypted? ? Crypto::RESERVE : 0)
    end

    def refresh_primary_indexes
      refresh_primary_pages
      refresh_secondary_indexes
      refresh_auxiliary_indexes
    end

    GIN_ELEMENT_TYPES = %w[i16 i32 i64 boolean uuid date time timestamp timestamptz f32 f64 interval text bpchar bytea decimal].freeze
    # Every class with a constant key width has the scalar `=` opclass
    # (gist.md §6): the floats and interval key as equality keys.
    GIST_SCALAR_TYPES = %w[i16 i32 i64 boolean uuid date time timestamp timestamptz f32 f64 interval].freeze

    def create_index(statement)
      method = statement[:method] || 'btree'
      return super if method == 'btree'
      stored = table(statement[:table])
      raise Error.new('42704', "unknown access method #{method}") unless %w[gin gist].include?(method)
      elements = statement[:elements] || []
      elements.each do |element|
        node = element[:expr]
        if node[:kind] == :column
          column = stored[:columns].find { |item| item[:name] == node[:name] }
          raise Error.new('42703', "unknown column #{node[:name]}") unless column
          auxiliary_type_gate(method, column[:type])
        else
          raise Error.new('0A000', 'GIN expression keys are not supported') if method == 'gin'
          scope = table_columns(stored)
          validate_index_expression(node, scope)
          type = compile(node, scope).type
          index_key_gate(node, type) unless host_type(type)
          auxiliary_type_gate(method, type)
        end
        if element[:direction_explicit] || element[:direction] == :desc || element[:nulls]
          raise Error.new('0A000', "#{method} does not accept key ordering options")
        end
      end
      raise Error.new('0A000', "#{method} does not support unique indexes") if statement[:unique]
      # Multi-column GIN (gin.md §4.4) and GiST (gist.md §5.2) take up to 32 keys.
      raise Error.new('54011', 'an index may contain at most 32 keys') if elements.length > 32
      # A partial GiST index serves reads its WHERE implies (gist.md §5.1).
      raise Error.new('0A000', "partial #{method} indexes are not supported") if statement[:where] && method == 'gin'
      validate_index_predicate(statement[:where], table_columns(stored)) if statement[:where]
      if stored[:database]
        raise Error.new('0A000', "#{method} indexes on attached databases are not supported")
      end
      unless statement[:name]
        base = "#{stored[:name]}_#{elements.map { |element| element[:expr][:name] }.join('_')}_idx"
        name, suffix = base, 0
        while relation_exists?(name)
          suffix += 1
          name = "#{base}#{suffix}"
        end
        statement = statement.merge(name: name)
      end
      if relation_exists?(statement[:name])
        return Result.new if statement[:if_not_exists]
        raise Error.new('42P07', 'index exists')
      end
      scan_index_build(stored, statement)
      @tables[stored[:name]] = stored.merge(indexes: stored[:indexes] + [statement])
      catalog_changed(stored)
      Result.new
    end

    # Derive what a resident table keeps beside its rows. A statement's own edits have already
    # published theirs (publish_resident_rows); this is for a table that is new or was rewritten.
    def refresh_primary_pages
      @tables.each do |name, stored|
        page_size = storage_page_size(stored)
        signature = resident_signatures(stored, page_size)[:native_page_signature]
        next if stored[:native_page_signature] == signature
        if same_stored_rows?(stored, signature)
          @tables[name] = stored.merge(native_page_signature: signature)
          next
        end
        stored = stored.merge(rows: distinct_row_objects(stored[:rows]))
        codec, capacity = statistics_codec, storage_capacity(stored)
        shape = stored.slice(:name, :columns, :constraints)
        ordinals = primary_ordinals(stored)
        imported = stored[:storage_tree_profile] && stored[:storage_tree_rows].equal?(stored[:rows]) && stored[:storage_keys]
        records = stored[:rows].each_with_index.map do |row, index|
          key = imported ? stored[:storage_keys][index] : resident_storage_key(stored, codec, row, index, ordinals)
          values, forms, comps, size = storage_record_plan(shape, key.freeze, row, codec, capacity)
          record = { key: key, row: values, table: shape, forms: forms, comps: comps, size: size, pointer_tag: codec.cap_tag(capacity) }
          carried = carried_chains(row, forms)
          record[:carried] = carried if carried
          record
        end
        order = records.each_index.to_a
        order.sort_by! { |index| records[index][:key] } unless records.each_cons(2).all? { |left, right| left[:key] < right[:key] }
        entries = order.map { |index| [records[index][:key], stored[:rows][index]].freeze }
        scan_units = {}.compare_by_identity
        records.each_with_index { |record, index| (units = record_scan_units(record, capacity)) && scan_units[stored[:rows][index]] = units }
        tree = if records.empty?
          nil
        elsif imported
          codec.tree_from_profile(stored[:storage_tree_profile], records.map { |record| [record[:key], record] })
        elsif (staged = @staged_tables&.[](name))
          staged.primary
        else
          # Page splits follow the order in which the rows were written, except by row id.
          records = order.map { |index| records[index] } if ordinals.empty?
          codec.patch_tree(stored[:native_primary_tree], records.map { |record| [record[:key], record] }, capacity)
        end
        types = ordinals.map { |ordinal| stored[:columns][ordinal][:type] }
        collations = ordinals.map { |ordinal| stored[:columns][ordinal][:collation] == 'C' ? nil : stored[:columns][ordinal][:collation] }
        metadata = tree_profile(tree).merge(scan_units: scan_units.freeze, columns: ordinals.freeze, types: types.freeze, collations: collations.freeze).freeze
        integer = ordinals.first if ordinals.length == 1 && Types::INTEGER_BITS.key?(types.first)
        rows = entries.map(&:last)
        rows = stored[:rows] if imported
        stored = stored.merge(rows: rows, native_primary_metadata: metadata, native_primary_entries: entries, native_primary_codec: codec, native_primary_tree: tree,
                              native_primary_ordinal: integer, native_primary_index: integer && ResidentTables::IntegerLookup.new(rows, integer))
        stored[:native_row_keys] = ordinals.empty? ? entries.each_with_object({}.compare_by_identity) { |(key, row), keys| keys[row] = key } : nil
        stored[:rowids] = PageSequence.new(rows.length, ordinals.empty? ? ->(index) { codec.decode_int(8, entries[index][0]) } : ->(index) { index })
        stored[:native_page_signature] = resident_signatures(stored, page_size)[:native_page_signature]
        @tables[name] = stored
      end
    end

    # Whether only the definition of a table changed: its rows, their keys and its pages are the same.
    def same_stored_rows?(stored, signature)
      previous = stored[:native_page_signature] or return false
      return false unless previous.first == signature.first && previous.drop(3) == signature.drop(3)
      ordinals, metadata = primary_ordinals(stored), stored[:native_primary_metadata]
      columns = stored[:columns].values_at(*ordinals)
      metadata[:columns] == ordinals && metadata[:types] == columns.map { |column| column[:type] } &&
        metadata[:collations] == columns.map { |column| column[:collation] == 'C' ? nil : column[:collation] }
    end

    # A row's identity names it, so a row object stored twice (a query may return one twice) is copied.
    def distinct_row_objects(rows)
      seen = {}.compare_by_identity
      rows.each { |row| seen[row] = true }
      return rows if seen.length == rows.length
      seen.clear
      rows.map { |row| seen.key?(row) ? row.dup : (seen[row] = true) && row }
    end

    def primary_prefix_key(table, values)
      metadata = table.fetch(:native_primary_metadata)
      codec = table.fetch(:native_primary_codec)
      raise Error.new('42601', 'too many primary-key values') if values.length > metadata[:types].length
      values.each_with_index.map do |value, index|
        raise Error.new('23502', 'NULL primary key') if value.nil?
        type = metadata[:types][index]
        codec.key_body(type, statistics_value(type, value), metadata[:collations][index])
      end.join.b
    end

    # cost.md §3 "index_fetch": a PK point descent — a read of one whole
    # storage key — charges one index_fetch, unless the tree is one leaf.
    def primary_point_fetch(table, lower = nil, upper = nil, point: nil)
      metadata = table[:native_primary_metadata]
      return 0 unless metadata && (metadata[:height] || 0) >= 2
      point = lower && upper && upper == prefix_successor(lower) && primary_whole_key?(table, lower) if point.nil?
      point ? CostSchedule::INDEX_FETCH : 0
    end

    def primary_whole_key?(table, key)
      metadata = table[:native_primary_metadata]
      codec = table[:native_primary_codec]
      return false if metadata[:columns].empty? || !codec
      offset = 0
      metadata[:types].each_with_index do |type, index|
        return false if offset >= key.bytesize
        offset = codec.skip_key_body(type, key, offset, metadata[:collations]&.[](index))
      end
      offset == key.bytesize
    rescue Error
      false
    end

    def primary_page_count(table, lower = nil, upper = nil)
      tree_page_count(table.fetch(:native_primary_metadata)[:tree], lower, upper)
    end

    # Overflow pages and decompression slabs for the selected rows/columns,
    # separate from B-tree traversal pages. Nil selects all rows or all columns.
    def primary_scan_units(table, row_ordinals = nil, columns = nil)
      units = table.fetch(:native_primary_metadata)[:scan_units]
      return ZERO_SCAN_UNITS unless units && !units.empty?
      pages, slabs = 0, 0
      selected = row_ordinals ? row_ordinals.filter_map { |row| units[row] } : units.values
      selected.each do |row|
        row.each do |column, (extra_pages, extra_slabs)|
          next if columns && !columns.include?(column)
          pages += extra_pages
          slabs += extra_slabs
        end
      end
      [pages, slabs]
    end

    # Everything outside a table that its index entries are built from. A
    # statement works on copies of the registries, so they are compared by content.
    def index_build_inputs
      [@types, @enums, @domains, HostRegistry.current, @environment&.collations&.dup]
    end

    def refresh_secondary_indexes
      inputs = index_build_inputs
      @tables.each do |name, stored|
        next if !stored.key?(:native_secondary_indexes) && stored[:indexes].empty? && stored[:constraints].none? { |constraint| %i[unique exclude].include?(constraint[:kind]) }
        signature = [stored[:rows].object_id, stored[:columns].object_id, stored[:indexes].object_id,
                     stored[:constraints].object_id]
        next if stored[:native_secondary_signature] == signature && stored[:native_secondary_inputs] == inputs
        codec = statistics_codec
        kept = stored[:native_secondary_metadata] if stored[:native_secondary_signature]&.first == signature.first && stored[:native_secondary_inputs] == inputs
        metadata, indexes = build_secondary_indexes(stored, codec, kept: kept || {})
        @tables[name] = stored.merge(native_secondary_signature: signature, native_secondary_inputs: inputs, native_secondary_metadata: metadata.freeze,
                                    native_secondary_indexes: indexes.freeze, native_secondary_codec: codec)
      end
    end

    def secondary_prefix_key(table, name, values)
      metadata = table.fetch(:native_secondary_metadata).fetch(name)
      raise Error.new('42601', 'too many index key values') if values.length > metadata[:types].length
      codec = table.fetch(:native_secondary_codec)
      values.each_with_index.map do |value, index|
        type = metadata[:types][index]
        desc, first = metadata[:orders][index]
        present, absent = codec.ordered_slot_tags(desc, first)
        if value.nil?
          [absent].pack('C')
        else
          body = codec.key_body(type, statistics_value(type, value), metadata[:collations][index])
          body = body.bytes.map { |byte| byte ^ 255 }.pack('C*') if desc
          [present].pack('C') + body
        end
      end.join.b
    end

    # Logical page visits in this concrete rebuilt B-tree. Bounds use the same
    # encoded order as entries; the upper end is exclusive.
    def secondary_page_count(table, name, lower = nil, upper = nil)
      tree_page_count(table.fetch(:native_secondary_metadata).fetch(name)[:tree], lower, upper)
    end

    def refresh_auxiliary_indexes
      inputs = index_build_inputs
      @tables.each do |name, stored|
        definitions = catalog_indexes(stored).select { |index| %w[gin gist].include?(index[:method]) }
        next if definitions.empty? && !stored.key?(:native_auxiliary_indexes)
        signature = [stored[:rows].object_id, stored[:columns].object_id, stored[:indexes].object_id,
                     stored[:constraints].object_id]
        next if stored[:native_auxiliary_signature] == signature && stored[:native_auxiliary_inputs] == inputs
        codec = statistics_codec
        kept = stored[:native_auxiliary_indexes] if stored[:native_auxiliary_signature]&.first == signature.first && stored[:native_auxiliary_inputs] == inputs
        indexes = build_auxiliary_indexes(stored, codec, definitions, kept: kept || {})
        @tables[name] = stored.merge(native_auxiliary_signature: signature, native_auxiliary_inputs: inputs, native_auxiliary_indexes: indexes.freeze,
                                    native_auxiliary_codec: codec)
      end
    end

    # A GIN posting dictionary maps canonical terms to row ordinals. Multi-key
    # indexes prefix each term with its key position, matching the stored runs.
    #
    # An array_ops posting prefix leads with its category byte (gin.md §4):
    # 0x00 before an element key; a stored array with no element at all
    # carries the empty item 0x02 (empty_item: true, the row side).
    GIN_NORM_KEY = "\x00".b.freeze
    GIN_EMPTY_ITEM = "\x02".b.freeze

    def gin_terms(table, name, key_position, value, empty_item: false)
      metadata = table.fetch(:native_auxiliary_indexes).fetch(name)
      return [] if value.nil?
      type = metadata[:types].fetch(key_position)
      codec = table.fetch(:native_auxiliary_codec)
      stored = statistics_value(type, value)
      terms = if codec.gin_host_class(type)
                codec.gin_host_prefixes(type, value)
              elsif type == 'jsonb'
                codec.gin_jsonb_terms(stored)
              else
                elements = stored.is_a?(Hash) ? stored[:elements] : stored
                if empty_item && elements.empty?
                  [GIN_EMPTY_ITEM]
                else
                  elements.compact.map { |element| GIN_NORM_KEY + codec.gin_element_term(codec.array_elem(type), element) }.uniq.sort
                end
              end
      prefix = metadata[:columns].length > 1 ? [key_position].pack('C') : ''.b
      terms.map { |term| (prefix + term).b }
    end

    def gin_page_count(table, name, lower = nil, upper = nil)
      tree_page_count(table.fetch(:native_auxiliary_indexes).fetch(name)[:tree], lower, upper)
    end

    # Queries have one value/strategy per key component. A nil value is an
    # unbound component; results still pass through the SQL residual filter.
    # Empty containment cannot use the overlap descent and requests a fallback.
    def gist_candidates(table, name, values, strategies)
      metadata = table.fetch(:native_auxiliary_indexes).fetch(name)
      codec = table.fetch(:native_auxiliary_codec)
      queries = values.each_with_index.map do |value, position|
        next nil if value.nil?
        op = metadata[:opclasses][position]
        next value if op[:kind] == :host
        if op[:kind] == :range
          stored = statistics_value(metadata[:types][position], value)
          return nil if strategies[position] == '@>' && stored == :empty
          stored
        else
          type = metadata[:types][position]
          # A value its column's class cannot hold equals no stored one (layout-classes.md §13.7 7i item 6).
          value = exact_key_value(value, type)
          return { keys: [], pages: 0 } if value.nil? || !host_class_holds?(codec.host_codec_type(type), value)
          codec.key_body(type, statistics_value(type, value))
        end
      end
      keys, pages, tested = [], 0, 0
      matches = lambda do |bounds, leaf|
        bounds.each_with_index.all? do |bound, i|
          query = queries[i]
          next true if query.nil?
          op = metadata[:opclasses][i]
          if op[:kind] == :host
            op[:opclass].consistent.call(bound, strategies[i], query)
          elsif op[:kind] == :scalar
            leaf ? bound[0] == query : bound[0] <= query && query <= bound[1]
          elsif leaf && strategies[i] == '@>'
            gist_range_contains?(codec, op[:elem], bound, query)
          else
            gist_range_overlaps?(codec, op[:elem], bound, query)
          end
        end
      end
      visited = query_memory_owner
      seen = Set.new
      visit = lambda do |node|
        query_memory_add(visited, MemorySchedule::ENTRY + 4) if @query_memory
        charge(CostSchedule::PAGE_READ)
        pages += 1
        raise Error.new('XX001', 'GiST page reached twice') if node[:page] && !seen.add?(node[:page])
        node = node.load if node.is_a?(PagedGistNode)
        if node[:leaf]
          tested += node[:entries].length
          node[:entries].each { |bound, key| keys << key if matches.call(bound, true) }
        else
          tested += node[:children].length
          node[:children].each { |bound, child| visit.call(child) if matches.call(bound, false) }
        end
      end
      # An empty tree's root is a leaf with no entries, visited like any other.
      visit.call(metadata[:tree] || { leaf: true, entries: [] })
      debit(CostSchedule::GIST_DESCENT * tested)
      { keys: keys.sort, pages: pages }
    ensure
      query_memory_release(visited) if visited
    end

    def tree_page_count(root, lower = nil, upper = nil)
      return 0 unless root
      count = 0
      visit = lambda do |node|
        count += 1
        return if node[:children].empty?
        first = lower ? (node[:keys].bsearch_index { |key| key > lower } || node[:keys].length) : 0
        last = upper ? (node[:keys].bsearch_index { |key| key >= upper } || node[:keys].length) : node[:children].length - 1
        (first..last).each { |index| visit.call(node[:children][index]) } if first <= last
      end
      visit.call(root)
      count
    end

    private

    def gist_range_overlaps?(codec, element, left, right)
      return false if left == :empty || right == :empty
      [[left, right], [right, left]].none? do |before, after|
        next false if before[:upper].nil? || after[:lower].nil?
        comparison = codec.key_body(element, before[:upper]) <=> codec.key_body(element, after[:lower])
        comparison.negative? || comparison.zero? && !(before[:upper_inc] && after[:lower_inc])
      end
    end

    def gist_range_contains?(codec, element, left, right)
      return true if right == :empty
      return false if left == :empty
      %i[lower upper].all? do |side|
        next true if left[side].nil?
        next false if right[side].nil?
        comparison = codec.key_body(element, right[side]) <=> codec.key_body(element, left[side])
        comparison = -comparison if side == :upper
        inclusive = side == :lower ? :lower_inc : :upper_inc
        comparison.positive? || comparison.zero? && (!right[inclusive] || left[inclusive])
      end
    end

    def auxiliary_type_gate(method, type)
      if method == 'gin'
        return if type == 'jsonb'
        raise Error.new('42704', "#{type} has no GIN operator class") unless type.end_with?('[]')
        element = type[0...-2]
        raise Error.new('42883', "could not identify a comparison function for type #{element}") if element == 'json'
        raise Error.new('0A000', "#{type} has no supported GIN element class") unless statistics_codec.gin_element_admitted?(element)
      elsif !Types::RANGES.key?(type) && !GIST_SCALAR_TYPES.include?(type)
        deferred = %w[text bpchar bytea decimal].include?(type)
        raise Error.new(deferred ? '0A000' : '42704', "#{type} has no supported GiST operator class")
      end
    end

    def build_auxiliary_indexes(table, codec, definitions, fresh: false, kept: {})
      cost, lifetime = @cost, @session_cost.total
      @scalar_bytes ||= 0
      maximum, lifetime_maximum = @max_cost, @lifetime_max_cost
      @max_cost, @lifetime_max_cost = 0, 0
      result = {}
      return result if definitions.empty?
      rows = nil
      definitions.each do |definition|
        details = secondary_metadata(table, definition)
        if same_index_entries?(kept[definition[:name]], details)
          result[definition[:name]] = kept[definition[:name]].merge(details).freeze
          next
        end
        rows ||= resident_entries(table)
        if details[:kind] == 'gin' && details[:columns].any?(&:nil?)
          raise Error.new('0A000', 'GIN/GiST expression keys are not supported')
        end
        details[:types].each { |type| auxiliary_type_gate(details[:kind], type) }
        entries = []
        if details[:kind] == 'gin'
          prior = table[:native_auxiliary_indexes]&.[](definition[:name]) unless fresh
          staged = @staged_tables&.[](table[:name]) if prior
          prior ||= held_index_metadata(definition) unless fresh
          postings = staged ? {} : gin_table_postings(table, codec, definition[:name], details, rows)
          if staged || prior && gin_tree_holds?(codec, prior[:physical_tree], postings)
            tree = staged ? staged.index_root(definition[:name], prior) : prior[:physical_tree]
            profile = tree_profile(tree).merge(physical_tree: tree)
          else
            postings.each { |term, keys| codec.gin_pack_runs(term, keys).each { |run| entries << [run.freeze, nil] } }
            imported = definition[:storage_tree_profile] if !fresh && table[:storage_tree_rows].equal?(table[:rows])
            profile = secondary_tree_profile(codec, entries, table, imported: imported, gin: true)
          end
          details.merge!(profile)
        else
          shape = { columns: table[:columns] }
          ops = codec.gist_opclasses_for(shape, cols: gist_key_descriptors(details), opclass_deps: gist_bindings(definition, details[:types]))
          rows.each do |key, row|
            bound = gist_row_bound(codec, ops, details, row)
            entries << [bound, key] if bound
          end
          prior = table.dig(:native_auxiliary_indexes, definition[:name]) unless fresh
          staged = @staged_tables&.[](table[:name]) if prior
          prior ||= definition[:storage_gist_profile]&.merge(definition: definition) unless fresh
          tree = if staged
            staged.index_root(definition[:name], prior)
          elsif prior && prior[:definition] == definition && gist_tree_holds?(codec, ops, prior[:tree], entries)
            # A metadata refresh (including after rollback) preserves the
            # physical edit history and the committed page identities.
            prior[:tree]
          elsif !entries.empty?
            codec.gist_build(ops, entries, storage_capacity(table))
          end
          details.merge!(tree: tree, opclasses: ops.freeze)
        end
        result[definition[:name]] = details.freeze
      end
      result
    ensure
      @cost, @session_cost.total = cost, lifetime
      @max_cost, @lifetime_max_cost = maximum, lifetime_maximum
    end

    # The tree that an index kept while it was stale.
    def held_index_metadata(definition)
      tree = definition.dig(:storage_tree_profile, :tree)
      { physical_tree: tree } if tree&.key?(:recs)
    end

    # Every term of a table's rows with its storage keys, both ascending.
    def gin_table_postings(table, codec, name, details, rows)
      shape = table.merge(native_auxiliary_indexes: { name => details }, native_auxiliary_codec: codec)
      postings = Hash.new { |hash, term| hash[term] = [] }
      rows.each do |key, row|
        next if details[:predicate] && evaluate(details[:predicate], row) != true
        details[:columns].each_with_index do |column, position|
          gin_terms(shape, name, position, row[column], empty_item: true).each { |term| postings[term] << key }
        end
      end
      postings.sort.to_h
    end

    # Whether a GIN tree holds exactly these postings, however its runs divide them.
    def gist_tree_holds?(codec, ops, tree, entries)
      held = []
      each_gist_entry(tree) { |bound, key| held << codec.gist_encode_bound(ops, bound) + key }
      held.sort == entries.map { |bound, key| codec.gist_encode_bound(ops, bound) + key }.sort
    end

    def gin_tree_holds?(codec, tree, postings)
      runs = BTreeRange.each_key(tree, nil, nil).to_a
      position = 0
      postings.each do |term, keys|
        held = 0
        while held < keys.length
          run = runs[position]
          return false unless run&.start_with?(term)
          found = codec.gin_decode_run(term, run)
          return false unless keys[held, found.length] == found
          held += found.length
          position += 1
        end
      end
      position == runs.length
    end

    def gist_key_descriptors(details)
      details[:columns].each_with_index.map { |column, i| column || { type: details[:types][i] } }
    end

    def gist_row_bound(codec, operations, details, row)
      return nil if !row || (details[:predicate] && evaluate(details[:predicate], row) != true)
      operations.each_with_index.map do |op, i|
        col = details[:columns][i]
        value = col ? row[col] : evaluate(details[:expressions][i], row)
        return nil if value.nil?
        codec.gist_comp_leaf(op, statistics_value(details[:types][i], value))
      end
    end

    def secondary_metadata(table, index)
      scope = table_columns(table)
      elements = index[:elements] || index[:columns].map { |name| { expr: { kind: :column, name: name } } }
      expressions = elements.map do |element|
        validate_index_expression(element[:expr], scope)
        # Index keys fold as query expressions do, so the two still match (planner.md §3.7).
        fold_constants(compile(element[:expr], scope))
      end
      predicate = index[:where] && (validate_index_predicate(index[:where], scope); compile_source_order_filter(index[:where], scope))
      { definition: index, kind: index[:method] || 'btree', elements: elements,
        types: expressions.map(&:type), expressions: expressions, predicate: predicate,
        columns: elements.map { |element| table[:columns].index { |column| column[:name] == element[:expr][:name] } if element[:expr][:kind] == :column },
        collations: elements.map do |element|
          column = element[:expr][:kind] == :column && table[:columns].find { |item| item[:name] == element[:expr][:name] }
          column && column[:collation] != 'C' ? column[:collation] : nil
        end,
        orders: elements.map do |element|
          desc = element[:direction] == :desc
          [desc, element[:nulls] ? element[:nulls] == :first : desc]
        end }
    end

    # Whether an index over unchanged rows still holds the entries its definition asks for. A rename
    # changes the names in a definition, not the columns they stand for.
    def same_index_entries?(previous, details)
      return false unless previous && !previous[:definition][:unique] == !details[:definition][:unique]
      %i[kind types columns collations orders].all? { |part| previous[part] == details[part] } &&
        previous[:predicate].nil? == details[:predicate].nil?
    end

    # The tree of an ordered index after a statement's edits, or nil when none were staged.
    def staged_index_tree(table, name)
      staged = @staged_tables&.[](table[:name]) or return nil
      staged.index_root(name, table[:native_secondary_metadata].fetch(name))
    end

    def secondary_tree_profile(codec, entries, table = nil, previous: nil, imported: nil, gin: false)
      if imported && imported[:paged_rows]
        tree = imported[:tree]
        return tree_profile(tree).merge(physical_tree: tree)
      end
      pairs = entries.map { |key, _| [key, codec.index_record(key, gin)] }
      tree = imported ? codec.tree_from_profile(imported, pairs, gin: gin) : codec.patch_tree(previous, pairs, storage_capacity(table))
      tree_profile(tree).merge(physical_tree: tree)
    end

    def build_secondary_indexes(table, codec, definitions = nil, fresh: false, kept: {})
      cost, lifetime = @cost, @session_cost.total
      @scalar_bytes ||= 0
      maximum, lifetime_maximum = @max_cost, @lifetime_max_cost
      @max_cost, @lifetime_max_cost = 0, 0
      metadata, indexes = {}, {}
      definitions ||= catalog_indexes(table).select { |index| !index[:method] || index[:method] == 'btree' }
      return [metadata, indexes] if definitions.empty?
      rows = nil
      definitions.each do |index|
        details = secondary_metadata(table, index)
        if same_index_entries?(kept[index[:name]], details)
          metadata[index[:name]] = kept[index[:name]].merge(details).freeze
          indexes[index[:name]] = table[:native_secondary_indexes].fetch(index[:name])
          next
        end
        rows ||= resident_entries(table)
        metadata[index[:name]] = details
        shape = table.merge(native_secondary_metadata: metadata, native_secondary_codec: codec)
        seen = {}
        entries = []
        rows.each do |storage_key, row|
          next if details[:predicate] && evaluate(details[:predicate], row) != true
          values = details[:expressions].map { |expression| evaluate(expression, row) }
          prefix = secondary_prefix_key(shape, index[:name], values)
          if index[:unique] && values.none?(&:nil?)
            raise unique_violation(table, index, values, existing: true) if seen[prefix]
            seen[prefix] = true
          end
          entries << [(prefix + storage_key).freeze, row].freeze
        end
        indexes[index[:name]] = entries.sort_by(&:first).freeze
        imported = index[:storage_tree_profile] if !fresh && table[:storage_tree_rows].equal?(table[:rows])
        profile = if !fresh && (tree = staged_index_tree(table, index[:name]))
          tree_profile(tree).merge(physical_tree: tree)
        else
          previous = (table[:native_secondary_metadata]&.[](index[:name]) || held_index_metadata(index))&.fetch(:physical_tree) unless fresh
          secondary_tree_profile(codec, indexes[index[:name]], table, previous: previous, imported: imported)
        end
        details.merge!(profile)
        details.freeze
      end
      [metadata, indexes]
    ensure
      @cost, @session_cost.total = cost, lifetime
      @max_cost, @lifetime_max_cost = maximum, lifetime_maximum
    end
  end

  Engine.prepend(SecondaryIndexes)
end
