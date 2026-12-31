# frozen_string_literal: true

require_relative 'file_format'

module JedNative
  # Deterministic maintenance facts. Collection retains a bounded sample and KMV
  # set while file-backed tables stream their committed rows in storage order.
  module Maintenance
    SAMPLE_ROWS = 30_000
    KMV_HASHES = 4096
    STATISTIC_ENTRIES = 100
    HISTOGRAM_BOUNDS = 101
    RETAINED_BYTES = 128
    MAX_I64 = (1 << 63) - 1
    MASK64 = (1 << 64) - 1

    # A fixed-capacity max heap retains the smallest priorities. Entries compare
    # only their first two fields, so SQL values never become tie breakers.
    class RetainedHeap
      attr_reader :entries

      def initialize(limit)
        @limit, @entries = limit, []
      end

      def retain(entry)
        if @entries.length < @limit
          @entries << entry
          position = @entries.length - 1
          while position.positive?
            parent = (position - 1) / 2
            break unless greater?(@entries[position], @entries[parent])
            @entries[position], @entries[parent] = @entries[parent], @entries[position]
            position = parent
          end
          return nil
        end
        return entry unless greater?(@entries.first, entry)
        removed = @entries.first
        @entries[0] = entry
        position = 0
        loop do
          left = 2 * position + 1
          break if left >= @entries.length
          right = left + 1
          child = right < @entries.length && greater?(@entries[right], @entries[left]) ? right : left
          break unless greater?(@entries[child], @entries[position])
          @entries[position], @entries[child] = @entries[child], @entries[position]
          position = child
        end
        removed
      end

      private

      def greater?(left, right) = left[0] > right[0] || left[0] == right[0] && left[1] > right[1]
    end

    def dispatch(statement)
      case statement[:kind]
      when :analyze then analyze_table(statement)
      when :reindex then reindex(statement)
      else super
      end
    end

    def insert(statement)
      before = statistics_row_snapshots
      result = super
      mark_changed_statistics(before) if result.rows_affected.positive?
      result
    end

    def update(statement)
      before = statistics_row_snapshots
      result = super
      mark_changed_statistics(before) if result.rows_affected.positive?
      result
    end

    def delete(statement)
      before = statistics_row_snapshots
      result = super
      mark_changed_statistics(before) if result.rows_affected.positive?
      result
    end

    def alter_table(statement)
      columns = @tables[statement[:name]]&.fetch(:columns).to_a.map { |column| column[:name] }
      result = super
      name = statement[:action] == :rename ? statement[:new_name] : statement[:name]
      stored = @tables[name]
      if stored && stored[:storage_statistics]
        cleared = (statement[:actions] || []).any? do |action|
          columns << action[:column][:name] if action[:kind] == :add_column
          action[:kind] == :set_type || action[:kind] == :drop_column && columns.include?(action[:column]) ||
            action[:kind] == :set_expression && stored[:columns].any? { |column| column[:name] == action[:column] && !column[:virtual] }
        end
        facts = cleared ? [] : stored[:storage_statistics]
        @tables[name] = stored.merge(storage_statistics: facts, storage_rows: stored[:rows])
      end
      result
    end

    private

    def statistics_value(type, value)
      Types.storage_value(type, value, storage_type_registry)
    end

    def storage_record_plan(table, key, row, codec, capacity)
      columns, types, stored = table[:columns], storage_type_registry, row.respond_to?(:storage_reference)
      kept = kept_classes(columns, types)
      values = Array.new(columns.length) do |index|
        reference = row.storage_reference(index) if stored
        next reference if reference.is_a?(StoredValue)
        value = row[index]
        value.nil? || value.instance_of?(kept[index]) ? value : Types.storage_value(columns[index][:type], value, types)
      end
      units = 0
      forms, compressed, size = codec.plan_record(table, key, values, capacity, compression_units: ->(count) { units += count })
      return [values, forms, compressed, size, units] unless stored
      changed = false
      values.each_with_index do |value, index|
        next unless value.is_a?(StoredValue) && forms[index] != value.form
        values[index] = value.resolve
        row.discard_storage_reference(index) if row.respond_to?(:discard_storage_reference)
        changed = true
      end
      forms, compressed, size = codec.plan_record(table, key, values, capacity) if changed
      [values, forms, compressed, size, units]
    end

    # By column, the class of the values that are their own storage form.
    def kept_classes(columns, types)
      known, against, classes = @kept.classes
      return classes if known.equal?(columns) && against.equal?(types)
      classes = columns.map do |column|
        type = column[:type]
        next NilClass if types.key?(type)
        Types::INTEGER_BITS.key?(type) ? Integer : type == 'text' ? String : NilClass
      end
      @kept.classes = [columns, types, classes] if columns.frozen?
      classes
    end

    # The columns of a row's record that keep the overflow chain of a resident record, each with that
    # record and the column's place in it.
    def carried_chains(row, forms)
      return if forms.all?(:inline)
      carried = row.is_a?(CarriedRow) ? row.storage_references : @underway.carried_values&.[](row)
      carried = carried&.select do |column, source|
        source.is_a?(Array) && %i[external external_comp].include?(forms[column]) && source[0].forms[source[1]] == forms[column]
      end
      carried unless carried.nil? || carried.empty?
    end

    # A codec of its own for a caller that changes it. statistics_codec is shared.
    def new_codec
      codec = FileFormat.new(collation_key: ->(name, value) { resolve_collation(name).sort_key(value) })
      codec.instance_variable_set(:@ctypes, @types)
      codec
    end

    def statistics_storage_rows(table, codec)
      primary = primary_ordinals(table)
      return table[:native_primary_entries] if table[:native_page_signature]&.first == table[:rows].object_id
      entries = table[:rows].each_with_index.map { |row, index| [resident_storage_key(table, codec, row, index, primary), row] }.sort_by(&:first)
      EntryList.build(entries.map(&:first), entries.map(&:last))
    end

    def primary_ordinals(table)
      names = table[:constraints].find { |constraint| constraint[:kind] == :primary_key }&.dig(:columns) || []
      names.map { |name| table[:columns].index { |column| column[:name] == name } }
    end

    def resident_storage_key(table, codec, row, index, primary = primary_ordinals(table))
      return codec.encode_int(8, table[:rowids]&.at(index) || index) if primary.empty?
      primary.map do |ordinal|
        column = table[:columns][ordinal]
        codec.key_body(column[:type], statistics_value(column[:type], row[ordinal]), column[:collation] == 'C' ? nil : column[:collation])
      end.join.b
    end

    def statistics_hash(bytes)
      hash = 0xcbf29ce484222325
      bytes.each_byte { |byte| hash = ((hash ^ byte) * 0x100000001b3) & MASK64 }
      hash ^= hash >> 30
      hash = (hash * 0xbf58476d1ce4e5b9) & MASK64
      hash ^= hash >> 27
      hash = (hash * 0x94d049bb133111eb) & MASK64
      hash ^ (hash >> 31)
    end

    def analyze_table(statement)
      name = statement[:table]
      raise Error.new('42809', 'cannot analyze system relation') if introspection_relation?(name)
      introspection_scope(statement[:database])
      return Result.new if plain_view?(name)
      stored = table(name)
      names = statement[:columns] || stored[:columns].map { |column| column[:name] }
      raise Error.new('42701', 'column appears more than once') unless names.uniq.length == names.length
      columns = names.map do |column|
        stored[:columns].index { |item| item[:name] == column } || raise(Error.new('42703', "unknown column #{column}"))
      end
      codec = statistics_codec
      if stored[:rows].is_a?(PagedRows) && stored[:rows].actual_count != stored[:rows].length
        raise Error.new('XX001', 'persisted row count does not match tree')
      end
      rows = stored[:rows].is_a?(PagedRows) ? stored[:rows].entries : statistics_storage_rows(stored, codec)
      facts = (stored[:storage_statistics] || []).map do |fact|
        fact.merge(stale: fact[:stale] || stored[:storage_rows] && stored[:storage_rows] != stored[:rows])
      end.to_h { |fact| [fact[:column], fact] }
      # ANALYZE collects nothing for a virtual column (generated-columns.md §8).
      columns.each { |column| facts[column] = collect_statistics(stored, column, rows, codec) unless stored[:columns][column][:virtual] }
      @tables[name] = stored.merge(storage_statistics: facts.values.sort_by { |fact| fact[:column] }, storage_rows: stored[:rows])
      catalog_changed(stored, schema: false) unless columns.all? { |column| stored[:columns][column][:virtual] }
      Result.new(rows_affected: 0)
    end

    def collect_statistics(stored, ordinal, rows, codec)
      column = stored[:columns][ordinal]
      type = column[:type]
      eligible = !@types.key?(type) && !type.end_with?('[]') && !%w[json jsonb jsonpath record].include?(codec.host_codec_type(type))
      term_eligible = codec.term_eligible?(type)
      sample, hashes, seen = RetainedHeap.new(SAMPLE_ROWS), RetainedHeap.new(KMV_HASHES), {}
      overflow = false
      null_count, width_sum, occurrences = 0, 0, 0
      terms, pruned, oversized_terms = {}, false, false
      debit(primary_page_count(stored))
      rows.each_with_index do |(storage_key, row), position|
        charge(1 + primary_scan_units(stored, [row], [ordinal]).sum)
        value = statistics_value(type, row[ordinal])
        priority = statistics_hash(storage_key)
        if value.nil?
          debit
          null_count += 1
          sample.retain([priority, position, false, false, nil, nil])
          next
        end
        body = codec.encode_value(type, value)
        key = eligible ? codec.key_body(type, value, column[:collation] == 'C' ? nil : column[:collation]) : nil
        width = key ? key.bytesize : body.bytesize - 1
        debit([width, 1].max)
        width_sum = [MAX_I64, width_sum + width].min
        if eligible
          hash = statistics_hash(key)
          unless seen[hash]
            overflow ||= seen.length == KMV_HASHES
            removed = hashes.retain([hash, 0])
            seen.delete(removed[0]) if removed
            seen[hash] = true unless removed && removed[0] == hash
          end
        end
        if term_eligible
          codec.gin_value_terms(type, value).each do |term|
            debit([term.bytesize, 1].max)
            occurrences = [MAX_I64, occurrences + 1].min
            bucket = (occurrences + FileFormat::TERM_BUCKET_WIDTH - 1) / FileFormat::TERM_BUCKET_WIDTH
            if term.bytesize > RETAINED_BYTES
              oversized_terms = true
            elsif terms.key?(term)
              terms[term][0] += 1
            else
              terms[term] = [1, bucket - 1]
            end
            if (occurrences % FileFormat::TERM_BUCKET_WIDTH).zero?
              before = terms.length
              terms.reject! { |_, (count, delta)| count + delta <= bucket }
              pruned ||= terms.length != before
            end
          end
        end
        oversized = body.bytesize - 1 > RETAINED_BYTES || key && key.bytesize > RETAINED_BYTES
        sample.retain([priority, position, true, !!oversized, eligible && !oversized ? key : nil, eligible && !oversized ? value : nil])
      end
      distinct = if eligible
                   if overflow
                     denominator = hashes.entries.first[0] + 1
                     estimate = (((KMV_HASHES - 1) << 64) + denominator - 1) / denominator
                     [[estimate, KMV_HASHES + 1].max, rows.length - null_count].min
                   else
                     seen.length
                   end
                 end
      sampled = sample.entries
      nonnull = sampled.count { |entry| entry[2] }
      groups = {}
      # Values with equal keys keep their order in the sample, and the first of them is the one stored.
      sampled.select { |entry| entry[4] }.each_with_index.sort_by { |entry, place| [entry[4], place] }.each do |entry, _|
        if groups.key?(entry[4])
          groups[entry[4]][1] += 1
        else
          groups[entry[4]] = [entry[5], 1]
        end
      end
      oversized = sampled.any? { |entry| entry[3] }
      all_groups = rows.length <= SAMPLE_ROWS && !oversized && groups.length <= STATISTIC_ENTRIES
      selected = groups.select { |_, (_, frequency)| all_groups || frequency >= 2 && frequency * distinct > nonnull }
                       .sort_by { |key, (_, frequency)| [-frequency, key] }.first(STATISTIC_ENTRIES)
      selected_keys = selected.to_h { |key, _| [key, true] }
      histogram = []
      unless oversized
        remaining = groups.reject { |key, _| selected_keys[key] }.sort_by(&:first).flat_map { |_, (value, frequency)| Array.new(frequency, value) }
        if remaining.length >= 2
          bounds = [HISTOGRAM_BOUNDS, remaining.length].min
          histogram = Array.new(bounds) { |index| remaining[index * (remaining.length - 1) / (bounds - 1)] }
        end
      end
      fact = { column: ordinal, analyzed_rows: rows.length, stale: false, null_count: null_count, width_sum: width_sum,
               distinct_count: distinct, sample_rows: sampled.length, sample_nonnull_rows: nonnull,
               mcv: selected.map { |_, pair| pair }, histogram: histogram }
      if term_eligible
        ranked = terms.map { |term, (count, _)| [term, count] }.sort_by { |term, count| [-count, term] }
        untracked = [ranked[STATISTIC_ENTRIES]&.last || 0,
                     pruned ? (occurrences + FileFormat::TERM_BUCKET_WIDTH - 1) / FileFormat::TERM_BUCKET_WIDTH : 0,
                     oversized_terms ? 1 : 0].max
        fact[:terms] = { occurrences: occurrences, untracked_rows: untracked, entries: ranked.first(STATISTIC_ENTRIES) }
      end
      fact
    end

    def statistics_row_snapshots
      @tables.filter_map { |name, stored| [name, stored[:rows]] unless stored[:storage_statistics].to_a.empty? }.to_h
    end

    def mark_changed_statistics(before)
      before.each do |name, rows|
        stored = @tables[name]
        mark_statistics_stale(name) if stored && !stored[:rows].equal?(rows)
      end
    end

    def mark_statistics_stale(name)
      stored = @tables[name]
      return unless stored && !stored[:storage_statistics].to_a.empty?
      @tables[name] = stored.merge(storage_statistics: stored[:storage_statistics].map { |fact| fact.merge(stale: true) }, storage_rows: stored[:rows])
    end

    def reindex(statement)
      if @transaction && (statement[:options][:concurrently] || %i[database system].include?(statement[:object]))
        raise Error.new('25001', 'REINDEX form cannot run inside a transaction block')
      end
      targets = reindex_targets(statement)
      replacements = []
      targets.each do |stored, definitions|
        next if definitions.empty?
        definitions.each { |index| secondary_metadata(stored, index) }
        definitions.each { |index| scan_index_build(stored, index) }
        if stored[:rows].is_a?(PagedRows)
          replacements << [stored[:name], rederived { rebuild_paged_indexes(stored, definitions) }]
          next
        end
        codec = statistics_codec
        ordered, auxiliary = definitions.partition { |index| !index[:method] || index[:method] == 'btree' }
        metadata, indexes = rederived { build_secondary_indexes(stored, codec, ordered, fresh: true) }
        auxiliary_indexes = rederived { build_auxiliary_indexes(stored, codec, auxiliary, fresh: true) }
        replacements << [stored[:name], stored.merge(
          native_secondary_metadata: (stored[:native_secondary_metadata] || {}).merge(metadata).freeze,
          native_secondary_indexes: (stored[:native_secondary_indexes] || {}).merge(indexes).freeze,
          native_secondary_codec: codec,
          native_auxiliary_indexes: (stored[:native_auxiliary_indexes] || {}).merge(auxiliary_indexes).freeze,
          native_auxiliary_codec: codec, index_rebuild_generation: (stored[:index_rebuild_generation] || 0) + 1)]
      end
      replacements.each do |name, stored|
        @tables[name] = stored
        catalog_changed(stored)
      end
      Result.new
    end

    def reindex_targets(statement)
      kind, name, database = statement.values_at(:object, :name, :database)
      if %i[database system].include?(kind)
        raise Error.new('0A000', 'cannot reindex system catalogs concurrently') if kind == :system && statement[:options][:concurrently]
        raise Error.new('0A000', 'can only reindex the currently open database') unless name.nil? || name == 'main'
        return [] if kind == :system
        return @tables.values.sort_by { |stored| [stored[:temporary] ? 1 : 0, stored[:name].b] }.map { |stored| [stored, catalog_indexes(stored)] }
      end
      introspection_scope(database) if database
      candidates = @tables.values.select { |stored| !database || !!stored[:temporary] == (database == 'temp') }
      if kind == :table && (stored = candidates.find { |candidate| candidate[:name] == name })
        return [[stored, catalog_indexes(stored)]]
      end
      if kind == :index
        candidates.each do |stored|
          index = catalog_indexes(stored).find { |candidate| candidate[:name] == name }
          return [[stored, [index]]] if index
        end
      end
      exists = candidates.any? { |stored| stored[:name] == name || catalog_indexes(stored).any? { |index| index[:name] == name } } || @views.key?(name) || @sequences.key?(name) || introspection_relation?(name)
      raise Error.new(exists ? '42809' : '42P01', "relation #{name} is not a #{kind}")
    end
  end

  Engine.prepend(Maintenance)
end
