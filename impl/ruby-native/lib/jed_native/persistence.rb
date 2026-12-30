# frozen_string_literal: true

require_relative "storage"
require_relative "sql_render"

module JedNative
  # Converts idiomatic engine values/catalogs to the language-neutral file
  # representation. The file never contains Ruby object dumps or Ruby source.
  module Persistence
    # A table's row store in a storage signature. Trees are immutable and an edit that changes
    # nothing returns the same root, so two stores differ exactly when their roots are different
    # objects, or the row id counter of a table without a primary key moved (change-notifications.md
    # §2.1, transactions.md §2.1). No comparison reads a row, unless a state has no tree.
    class RowStore
      attr_reader :root, :rows, :keys, :next_rowid
      def initialize(table)
        @rooted, @root, @rows, @keys = table.key?(:physical_tree), table[:physical_tree], table[:rows], table[:storage_keys]
        @next_rowid = table[:next_rowid]
      end
      def rooted? = @rooted
      def ==(other) = other.is_a?(RowStore) && @next_rowid == other.next_rowid && (@rooted && other.rooted? ? @root.equal?(other.root) : same_rows?(other))
      def same_rows?(other) = @rows.to_a == other.rows.to_a && @keys.to_a == other.keys.to_a
    end

    FOREIGN_ACTIONS = %i[no_action restrict cascade set_null set_default].freeze

    def initialize(**options)
      @exported_tables = ExportedTables.new
      super
    end

    def primary_scan(stored, predicate)
      return nil unless stored[:collation_skew].to_a.empty?
      super
    end

    def dispatch(statement)
      if %i[insert update delete merge create_index alter_table].include?(statement[:kind])
        stored = @tables[statement[:table] || statement[:name]]
        if stored && !stored[:collation_skew].to_a.empty?
          raise Error.new('XX002', "table requires collation upgrade: #{stored[:collation_skew].join(', ')}")
        end
      end
      super
    end

    def snapshot = super + [{ native_changes_snapshot: true, domains: [@changed_domains, @redefined_domains] }]

    def restore(state)
      if state.last.is_a?(Hash) && state.last[:native_changes_snapshot]
        @changed_domains, @redefined_domains = state.last[:domains]
        super(state[0...-1])
      else
        super
      end
    end

    def attach_storage(storage = nil, **options)
      options[:collation_key] ||= ->(name, value) { resolve_collation(name).sort_key(value) }
      options[:clock] ||= (@environment ||= Environment.new).clock
      options[:key_random] ||= @environment.key_stream
      storage ||= Storage.new(**options)
      storage.collation_key = options[:collation_key]
      @storage = storage
      import_storage(storage.load)
      @persisted_snapshot = storage_signature(export_storage)
      @storage_publication = [storage.service_generation, storage.meta[:txid]]
      storage.service_finish_open
      self
    rescue StandardError
      storage&.close
      @storage = nil
      raise
    end

    def persist
      publications = []
      if @storage
        state = export_storage
        signature = storage_signature(state)
        publications << [nil, @storage, state, signature] unless signature == @persisted_snapshot && !@changed_domains.include?(nil)
      end
      (@attachments || {}).each do |domain, attachment|
        next unless attachment[:storage]
        state = export_attachment_storage(domain)
        signature = storage_signature(state)
        next if signature == attachment[:storage_signature] && !@changed_domains.include?(domain)
        raise Error.new('25006', 'attachment is read-only') if attachment[:read_only]
        publications << [domain, attachment[:storage], state, signature]
      end
      if publications.length > 1
        raise Error.new('0A000', 'a transaction may write at most one durable database')
      end
      publications.each do |domain, storage, state, signature|
        previous = domain ? @attachments[domain][:storage_signature] : @persisted_snapshot
        storage.instance_variable_set(:@service_commit_set, commit_table_set(previous, signature, domain))
        storage.commit(state)
        adopt_storage_pages(storage, domain)
        if domain
          @attachments[domain][:storage_signature] = storage_signature(export_attachment_storage(domain))
        else
          @persisted_snapshot = storage_signature(export_storage)
        end
      end
      # Each published domain has already refreshed its adopted page roots in
      # adopt_storage_pages. The memory-domain caller refreshes before staging.
      @dirty = false
      @changed_domains, @redefined_domains = [], []
      @exported_tables.retain(@tables.keys)
    end

    # A commit's table set (change-notifications.md §2.1) from the storage signatures of the state it
    # started from and the one it commits: [flags (bit 0 schema_changed), relation names sorted by
    # bytes]. A relation is listed when its row store differs, or it exists on one side only.
    def commit_table_set(previous, current, domain)
      previous ||= {}
      before = (previous[:tables] || []).to_h { |table| [table[:name], table] }
      after = (current[:tables] || []).to_h { |table| [table[:name], table] }
      changed = (before.keys | after.keys).reject { |name| before[name].equal?(after[name]) }
      names = changed.select do |name|
        old, new = before[name], after[name]
        old.nil? || new.nil? || old[:row_store] != new[:row_store]
      end
      [@redefined_domains.include?(domain) ? 1 : 0, names.sort_by(&:b)]
    end

    def to_image
      state = export_storage
      codec = statistics_codec
      codec.build_image(state[:types], state[:sequences], state[:tables],
                        storage_page_size, state[:collations], definitions: state.fetch(:definitions, []), views: state[:views])
    end

    def close
      @storage&.close
      (@attachments || {}).each_value { |attachment| attachment[:storage]&.close }
    ensure
      super
    end

    def export_storage
      {
        tables: @tables.values.reject { |table| table[:temporary] || table[:database] }.map { |table| export_table(table) },
        types: @types.map { |name, fields| { name: name, fields: fields.map { |field| export_column(field, composite: true) } } },
        sequences: @sequences.reject { |_, sequence| sequence[:database] || sequence[:temporary] || @tables[sequence[:owned_by]&.first]&.dig(:temporary) }.map do |name, sequence|
          { name: name, increment: sequence[:increment], min_value: sequence[:min_value] || 1,
            max_value: sequence[:max_value] || ((1 << 63) - 1), start: sequence[:start] || 1,
            cache: sequence[:cache] || 1, cycle: !!sequence[:cycle], last_value: sequence[:value],
            is_called: sequence[:called], owned_by: sequence[:owned_by] }
        end,
        collations: export_collations,
        definitions: @stored_definitions || [],
        views: @views.reject { |_, view| view[:temporary] || view[:database] }.map { |name, view| export_view(name, view) }
      }
    end

    def export_attachment_storage(domain)
      attachment = @attachments.fetch(domain)
      base = attachment[:stored_catalog] || { types: [], sequences: [], views: [], collations: [], definitions: [] }
      stored_tables = @tables.values.select { |table| table[:database] == domain }
      names = stored_tables.to_h { |table| [table[:name], table[:local_name] || table[:name]] }
      tables = stored_tables.map do |table|
        state = export_table(table).dup
        index_names = table[:indexes].to_h { |index| [index[:name], index[:local_name] || index[:name]] }
        local = ->(name) { names[name] || index_names[name] || name.to_s.split("\0").last }
        state[:name] = names.fetch(table[:name])
        state[:indexes] = state[:indexes].map { |index| index.merge(name: local.call(index[:name])) }
        state[:fks] = state[:fks].map { |fk| fk.merge(name: local.call(fk[:name]), ref_table: local.call(fk[:ref_table])) }
        state[:checks] = state[:checks].map { |check| check.merge(name: local.call(check[:name])) }
        state[:exclusions] = state[:exclusions].map { |exclusion| exclusion.merge(name: local.call(exclusion[:name]), index: local.call(exclusion[:index])) }
        state[:encoding], state[:signature] = TableEncoding.new, storage_table_signature(state)
        state
      end
      base.merge(tables: tables)
    end

    def remember_attachment_storage(domain)
      @attachments.fetch(domain)[:storage].collation_key = ->(name, value) { resolve_collation(name).sort_key(value) }
      @attachments.fetch(domain)[:storage_signature] = storage_signature(export_attachment_storage(domain))
    end

    private

    # `loaded`: the file was written anew and read back, so each row id counter starts over from the
    # stored keys (format.md *Rowid reconstruction*).
    def adopt_storage_pages(storage, domain, loaded: false)
      catalog = storage.load[:tables].to_h { |entry| [entry[:name], entry] }
      catalog_types = storage_type_registry
      @tables.transform_values! do |table|
        next table if table[:temporary] || table[:database] != domain
        entry = catalog.fetch(table[:local_name] || table[:name])
        next table if table[:storage_entry].equal?(entry)
        raw = entry[:rows]
        rows = raw.converted { |type, value| Types.from_storage_value(type, value, catalog_types) }
        raw_indexes = entry[:indexes].to_h { |index| [index[:name], index] }
        indexes = table[:indexes].map do |index|
          stored = raw_indexes.delete(index[:local_name] || index[:name])
          next index unless stored
          index.merge(storage_tree_profile: stored[:tree_profile], storage_gist_profile: stored[:gist_profile], storage_index: stored)
        end
        # Unique/exclusion backing indexes also become regular paged indexes.
        raw_indexes.each_value { |index| indexes << import_index(entry, index) }
        rowids = entry[:pk].empty? ? rows.rowids(FileFormat.new) : PageSequence.new(rows.length, ->(index) { index })
        clean = table.reject { |key, _| key == :index_rebuild_generation || key.to_s.start_with?('native_') }
        clean[:next_rowid] = next_stored_rowid(rows, rowids) if loaded && entry[:pk].empty?
        clean.merge(storage_entry: entry, rows: rows, rowids: rowids, indexes: indexes,
                    storage_rows: rows, storage_statistics: entry[:statistics], storage_tree_profile: rows.profile,
                    storage_tree_rows: rows, storage_keys: rows.keys)
      end
      refresh_primary_indexes
    end

    def export_collations
      references = (@storage_collations || []).to_h { |entry| [entry[:name], entry] }
      default = respond_to?(:default_collation) ? default_collation : 'C'
      references.transform_values! { |entry| entry.merge(default: entry[:name] == default) }
      if default != 'C' && !references.key?(default)
        loaded = resolve_collation(default)
        references[default] = { name: default, default: true, unicode: loaded.unicode_version, cldr: loaded.cldr_version, desc: loaded.description }
      end
      @tables.each_value do |table|
        next if table[:temporary] || table[:database]
        table[:columns].each do |column|
          name = column[:collation]
          next unless name && name != 'C' && !references.key?(name)
          loaded = resolve_collation(name)
          references[name] = { name: name, default: false, unicode: loaded.unicode_version, cldr: loaded.cldr_version, desc: loaded.description }
        end
      end
      references.values.sort_by { |entry| entry[:name].b }
    end

    def invalidate_storage_profiles(domain)
      # Imported scan profiles have served their purpose; the immutable native
      # tree now carries the actual shape across subsequent edits and commits.
      @tables.transform_values! do |table|
        next table unless table[:database] == domain && table[:storage_tree_profile]
        table.reject { |key, _| %i[storage_tree_profile storage_tree_rows native_page_signature native_secondary_signature native_auxiliary_signature].include?(key) }
             .merge(indexes: table[:indexes].map { |index| index.reject { |key, _| key == :storage_tree_profile } })
      end
    end

    # A state as values that `==` compares, without its derived trees and functions.
    def storage_signature(state)
      signature = storage_signature_form(state.except(:tables))
      signature[:tables] = state[:tables].map { |table| table[:signature] || storage_table_signature(table) } if state[:tables]
      signature
    end

    def storage_table_signature(table)
      storage_signature_form(table.except(:rows, :storage_keys, :next_rowid, :encoding, :signature)).merge(row_store: RowStore.new(table))
    end

    def storage_signature_form(value)
      case value
      when Hash
        value.reject { |key, _| %i[evaluate where physical_tree physical_gist tree_profile gist_profile].include?(key) }.transform_values { |item| storage_signature_form(item) }
      when Array then value.map { |item| storage_signature_form(item) }
      else value
      end
    end

    def export_column(column, composite: false)
      type = column[:type]
      modifier = column[:type_mod] || column[:typmod]
      modifier = { precision: modifier[0], scale: modifier[1] } if modifier.is_a?(Array)
      result = { name: column[:name], type: type, pk: !!column[:primary_key],
                 not_null: column[:nullable] == false, precision: nil, scale: nil, varchar_len: nil,
                 default: :none, default_expr: nil, identity: nil, collation: nil, temporal: nil }
      scalar = type.delete_suffix('[]')
      if scalar == 'decimal'
        result[:precision], result[:scale] = modifier&.values_at(:precision, :scale)
      elsif %w[text bpchar].include?(scalar)
        result[:varchar_len] = modifier&.dig(:precision)
      elsif %w[timestamp timestamptz time interval].include?(scalar) && modifier
        fields = modifier[:fields]
        fields = DateTimeUnits::INTERVAL_QUALIFIER_CODES.fetch(fields) if fields.is_a?(String)
        result[:temporal] = { precision: modifier[:precision], fields: fields || 0 }
      end
      result[:collation] = column[:collation] if column[:collation] && column[:collation] != 'C'
      if column[:default]
        container = type.end_with?('[]') || FileFormat::RANGE_ELEM.key?(type) || @types.key?(type)
        literal = column[:default][:kind] == :literal
        if constant_default?(column)
          # A constant default is stored as its value (format.md *Table entry*, has_default).
          result[:default] = storage_value(type, constant_default(column))
        elsif !literal || !column[:default][:value].nil?
          result[:default_expr] = catalog_expression(column[:default])
        end
      end
      identity = column[:identity]
      result[:identity] = identity.is_a?(Hash) ? identity[:mode] : identity if identity
      if column[:generated]
        # v55: bit7 is_generated with bit3; the expression-text slot holds the
        # generation expression (generated-columns.md §6).
        result[:default] = :none
        result[:default_expr] = catalog_expression(column[:generated])
        result[:generated] = true
        result[:generated_deps] = column[:generated_deps] if column[:generated_deps]
        # v62: bit0 generated_virtual (generated-columns.md §9).
        result[:virtual] = true if column[:virtual]
      end
      result.delete(:pk) if composite
      result
    end

    # A table as the file format describes it. A commit exports every table, so one that did not change
    # keeps its export.
    def export_table(table)
      referenced = table[:constraints].filter_map { |constraint| constraint[:table] || constraint[:ref_table] if constraint[:kind] == :foreign_key }
                                      .flat_map { |name| table(name).values_at(:name, :columns, :constraints) }
      inputs = @exported_tables.inputs(index_build_inputs << @stored_definitions)
      @exported_tables.fetch(table, referenced, inputs) do
        definition = @exported_tables.definition(table, referenced, inputs) do
          state = export_definition(table)
          ExportedDefinition.new(state, storage_signature_form(state))
        end
        exported = export_table_state(table, definition.state)
        rows = { row_store: RowStore.new(exported) }.merge(storage_signature_form(exported.slice(:statistics, :rebuild_generation)))
        exported.merge(encoding: definition.encoding(exported[:statistics]), signature: definition.signature.merge(rows))
      end
    end

    # What a table's rows do not decide.
    def export_definition(table)
      columns = table[:columns].map { |column| export_column(column) }
      pk = table[:constraints].find { |constraint| constraint[:kind] == :primary_key }
      pk_order = pk ? pk[:columns].map { |name| column_ordinal(table, name) } : []
      checks, indexes, fks, exclusions = [], table[:indexes].map { |index| export_index(table, index) }, [], []
      table[:constraints].each_with_index do |constraint, position|
        case constraint[:kind]
        when :check
          name = constraint[:name] || "#{table[:name]}_check#{position.zero? ? '' : position}"
          checks << { name: name, expr: catalog_expression(constraint[:expr]), host_deps: constraint[:host_deps] || constraint.dig(:storage_check, :host_deps) || [] }
        when :unique
          name = constraint[:name] || "#{table[:name]}_#{constraint[:columns].join('_')}_key"
          # v50: the index backing a UNIQUE constraint carries is_constraint (constraints.md §5.5).
          if (backing = indexes.find { |index| index[:name] == name })
            backing[:constraint] = true if backing[:unique]
          else
            indexes << { name: name, cols: constraint[:columns].map { |column| column_ordinal(table, column) }, unique: true, constraint: true, kind: 'btree' }
          end
        when :foreign_key
          parent = table(constraint[:table] || constraint[:ref_table])
          remote = constraint[:ref_columns] || constraint[:reference_columns]
          remote ||= parent[:constraints].find { |entry| entry[:kind] == :primary_key }&.dig(:columns)
          raise Error.new('42830', 'foreign key has no referenced key') unless remote

          actions = FOREIGN_ACTIONS.index(constraint[:on_delete] || :no_action) || 0
          actions |= (FOREIGN_ACTIONS.index(constraint[:on_update] || :no_action) || 0) << 3
          actions |= 64 if constraint[:match] == :full
          fks << { name: constraint[:name] || "#{table[:name]}_#{constraint[:columns].join('_')}_fkey",
                   local: constraint[:columns].map { |column| column_ordinal(table, column) },
                   ref_table: parent[:name], ref: remote.map { |column| column_ordinal(parent, column) }, actions: actions }
        when :exclude
          elements = constraint[:elements] || []
          unless elements.all? { |element| element[:expr][:kind] == :column && (element[:host_type] || %w[= &&].include?(element[:op])) }
            raise Error.new('0A000', 'file exclusion keys require columns and supported operator classes')
          end
          name = constraint[:name] || "#{table[:name]}_#{elements.map { |element| element[:expr][:name] }.join('_')}_excl"
          unless indexes.any? { |index| index[:name] == name }
            indexes << export_index(table, constraint.merge(name: name, method: constraint[:method] || 'gist'))
          end
          exclusions << { name: name, index: name, elements: elements.map { |element| [column_ordinal(table, element[:expr][:name]), element[:op], element[:host_type]].compact } }
        end
      end
      table_name = table[:shadowed_main] ? table[:local_name] : table[:name]
      { name: table_name, columns: columns, pk_order: pk_order,
        checks: checks.sort_by { |check| check[:name].b }, indexes: indexes.sort_by { |index| index[:name].b },
        fks: fks.sort_by { |fk| fk[:name].b }, exclusions: exclusions.sort_by { |exclusion| exclusion[:name].b } }
    end

    def export_table_state(table, definition)
      columns, pk_order = definition.values_at(:columns, :pk_order)
      rows = if table[:rows].is_a?(PagedRows)
        table[:rows].raw || table[:rows]
      else
        # A commit writes the tree, so most exports never read these.
        types = columns.map { |column| column[:type] }
        PageSequence.new(table[:rows].length, ->(index) { row = table[:rows][index]; types.each_with_index.map { |type, column| storage_value(type, row[column]) } })
      end
      result = definition.merge(rows: rows, indexes: definition[:indexes].map(&:dup))
      result[:next_rowid] = table[:next_rowid] if pk_order.empty?
      result[:physical_tree] = table[:native_primary_tree] if table.key?(:native_primary_tree)
      result[:indexes].each do |index|
        metadata = table[:native_secondary_metadata]&.[](index[:name]) || table[:native_auxiliary_indexes]&.[](index[:name])
        if index[:kind] == 'gist'
          index[:physical_gist] = metadata[:tree] if metadata
          index[:physical_gist] = index[:gist_profile][:tree] if !metadata && index[:gist_profile]
          index[:physical_gist] = nil if !metadata && index[:root_page] == 0
        elsif metadata && metadata.key?(:physical_tree)
          index[:physical_tree] = metadata[:physical_tree]
        elsif index[:tree_profile]
          index[:physical_tree] = held_tree(index[:tree_profile]) { |profile| statistics_codec.tree_from_profile(profile, [], gin: index[:kind] == 'gin') }
        end
      end
      result[:rebuild_generation] = table[:index_rebuild_generation] if table[:index_rebuild_generation]
      if table[:rows].is_a?(PagedRows)
        result[:storage_keys] = table[:rows].keys
      elsif pk_order.empty? && table[:rowids]
        codec = FileFormat.new
        rowids = table[:rowids]
        result[:storage_keys] = PageSequence.new(rowids.length, ->(index) { codec.encode_int(8, rowids[index]) })
      end
      if table[:storage_statistics]
        statistics = table[:storage_statistics]
        # Statistics that are already stale stay one object, which keeps the table's encoding.
        statistics = statistics.map { |item| item.merge(stale: true) } unless statistics.all? { |item| item[:stale] } || table[:rows] == table[:storage_rows]
        result[:statistics] = statistics
      end
      result
    end

    # The rowid after the largest stored one, which ends the rightmost leaf (format.md *Rowid
    # reconstruction*).
    def next_stored_rowid(rows, rowids)
      return (rowids.max || -1) + 1 unless rows.is_a?(PagedRows)
      node = rows.tree
      return 0 unless node
      node = node[:children].last until node[:children].empty?
      key = node[:keys].last
      raise Error.new('XX001', 'a table without a primary key has an invalid row key') unless key && key.bytesize == 8
      rowid = FileFormat.new.decode_int(8, key)
      raise Error.new('XX001', 'a stored row id has no successor') if rowid == (1 << 63) - 1
      rowid + 1
    end

    def column_ordinal(table, name)
      table[:columns].index { |column| column[:name] == name } || raise(Error.new('42703', "unknown column #{name}"))
    end

    def export_index(table, index)
      stale = index[:unparsed] || respond_to?(:host_index_usable?, true) && !host_index_usable?(index)
      trees = { tree_profile: index[:storage_tree_profile], gist_profile: index[:storage_gist_profile] }.compact if stale
      return index[:storage_index].merge(trees) if stale && index[:storage_index]
      elements = index[:elements] || (index[:columns] || []).map { |name| { expr: { kind: :column, name: name } } }
      scope, columns = table_columns(table), table[:columns]
      cols = elements.map do |element|
        node = element[:expr]
        if node[:kind] == :column
          column_ordinal(table, node[:name])
        else
          reject_stateful_index(node)
          resolved = compile(node, scope)
          { expr: catalog_expression(node), type: resolved.type,
            evaluate: ->(row) { unmetered_storage_evaluate(resolved, columns, row, resolved.type) } }
        end
      end
      orders = elements.map do |element|
        desc = element[:direction] == :desc
        first = element[:nulls] ? element[:nulls] == :first : desc
        FileFormat::ORDER_SYMBOLS.key([desc, first])
      end
      result = { name: index[:name], cols: cols, unique: !!index[:unique], kind: index[:method] || 'btree', orders: orders }
      result.merge!(trees) if stale
      result[:host_deps] = index[:host_deps] if index[:host_deps]
      result[:opclass_deps] = index[:opclass_deps] if index[:opclass_deps]
      result[:timezone_deps] = index[:timezone_deps] if index[:timezone_deps]
      if index[:where]
        reject_stateful_index(index[:where])
        predicate = compile_source_order_filter(index[:where], scope)
        result[:predicate] = catalog_expression(index[:where])
        result[:where] = ->(row) { unmetered_storage_evaluate(predicate, columns, row, 'boolean') == true }
      end
      result
    end

    # The tree of a stale index, whose records a tree of keys alone has yet to get from the block.
    def held_tree(profile)
      tree = profile[:tree]
      profile[:paged_rows] || tree.nil? || tree.key?(:recs) ? tree : yield(profile)
    end

    def reject_stateful_index(node)
      return unless node.is_a?(Hash)

      if node[:kind] == :call && %w[nextval currval setval lastval now clock_timestamp current_date current_time localtimestamp uuidv4 uuidv7 random].include?(node[:name])
        raise Error.new('42P17', 'index expressions must be immutable')
      end
      node.each_value do |value|
        value.is_a?(Array) ? value.each { |item| reject_stateful_index(item) } : reject_stateful_index(value)
      end
    end

    def unmetered_storage_evaluate(expression, columns, stored_row, type)
      unmetered_storage_scope do
        row = stored_row.each_with_index.map { |value, i| from_storage_value(columns[i][:type], value) }
        storage_value(type, evaluate(expression, row))
      end
    end

    # Whether the catalog holds a column's default as a value: a literal default of a built-in scalar
    # type. A domain's, a literal still to be checked when it is applied (:deferred), and a date literal
    # that names the current day stay expressions. HostEngine decides a host type's.
    def constant_default?(column)
      type, node = column.values_at(:type, :default)
      return false unless node.is_a?(Hash) && node[:kind] == :literal && !node[:deferred] && !column[:domain]
      return false if type.end_with?('[]') || FileFormat::RANGE_ELEM.key?(type) || @types.key?(type) || @enums&.key?(type)
      !(type == 'date' && date_clock_offset(node[:value])) && !type.is_a?(HostStandIn) && !host_type(type)
    end

    def constant_default(column)
      unmetered_storage_scope do
        expression = compile(column[:default], [])
        assign(evaluate(expression, []), column.merge(nullable: true), expression)
      end
    end

    def unmetered_storage_scope
      cost, lifetime = @cost, @session_cost.total
      maximum, lifetime_maximum = @max_cost, @lifetime_max_cost
      @max_cost = @lifetime_max_cost = 0
      yield
    ensure
      @cost, @session_cost.total = cost, lifetime
      @max_cost, @lifetime_max_cost = maximum, lifetime_maximum
    end

    def storage_value(type, value)
      Types.storage_value(type, value, storage_type_registry)
    end

    def from_storage_value(type, value)
      Types.from_storage_value(type, value, storage_type_registry)
    end

    def import_storage(state)
      @storage_collations = state[:collations] || []
      @default_collation = @storage_collations.find { |entry| entry[:default] }&.dig(:name) || 'C'
      skewed_collations = @storage_collations.filter_map do |entry|
        begin
          loaded = resolve_collation(entry[:name])
        rescue Error
          raise Error.new('XX002', "required collation #{entry[:name]} is unavailable")
        end
        entry[:name] if [entry[:unicode], entry[:cldr]] != [loaded.unicode_version, loaded.cldr_version]
      end
      @types = state[:types].to_h do |type|
        [type[:name], type[:fields].map { |field| import_column(field) }]
      end
      @tables = state[:tables].to_h do |stored|
        columns = stored[:columns].map do |column|
          imported = import_column(column)
          imported[:default][:detail] = "default of column #{column[:name].inspect} of table #{stored[:name].inspect}" if opaque_definition?(imported[:default])
          imported
        end
        # A table's own expressions may read its fields as `(t).c` (grammar.md §15).
        names = columns.map { |column| column[:name] }
        columns.each { |column| column[:generated] &&= RelationFields.bind_table(column[:generated], stored[:name], names) }
        constraints = []
        unless stored[:pk].empty?
          constraints << { kind: :primary_key, name: object_name(stored[:name], '', 'pkey'),
                           columns: stored[:pk].map { |index| columns[index][:name] } }
        end
        stored[:checks].each do |check|
          expression = parse_stored_expression(check[:expr], "check constraint #{check[:name].inspect} of table #{stored[:name].inspect}")
          constraints << { kind: :check, name: check[:name], storage_check: check,
                           host_deps: check[:host_deps] || [],
                           expr: RelationFields.bind_table(expression, stored[:name], names) }
        end
        stored[:fks].each do |fk|
          parent = state[:tables].find { |candidate| candidate[:name] == fk[:ref_table] }
          constraints << { kind: :foreign_key, name: fk[:name], columns: fk[:local].map { |i| columns[i][:name] },
                           table: fk[:ref_table], ref_columns: fk[:ref].map { |i| parent[:columns][i][:name] },
                           on_delete: FOREIGN_ACTIONS[fk[:actions] & 7], on_update: FOREIGN_ACTIONS[(fk[:actions] >> 3) & 7],
                           match: fk[:actions] & 64 == 64 ? :full : :simple }
        end
        indexes = stored[:indexes].map { |index| import_index(stored, index) }
        stored[:exclusions].each do |exclusion|
          backing = indexes.find { |index| index[:name] == exclusion[:index] }
          raise Error.new('XX001', 'exclusion constraint has no backing index') unless backing
          constraints << { kind: :exclude, name: exclusion[:name], method: backing[:method], where: backing[:where],
                           host_deps: backing[:host_deps], opclass_deps: backing[:opclass_deps],
                           elements: exclusion[:elements].map { |ordinal, operator, host_type| { expr: { kind: :column, name: columns[ordinal][:name] }, op: operator, host_type: host_type && host_type.host[:name] } } }
        end
        indexes.each do |index|
          next unless index[:unique] && index[:storage_index][:constraint] && !index[:where] && index[:elements].all? { |element| element[:expr][:kind] == :column }

          constraints << { kind: :unique, name: index[:name], columns: index[:columns] }
        end
        rows = if stored[:rows].is_a?(PagedRows)
          catalog_types = storage_type_registry
          stored[:rows].converted { |type, value| Types.from_storage_value(type, value, catalog_types) }
        else
          stored[:rows].map { |row| row.each_with_index.map { |value, i| from_storage_value(columns[i][:type], value) } }
        end
        rowids = if stored[:pk].empty?
                   codec = FileFormat.new
                   rows.is_a?(PagedRows) ? rows.rowids(codec) : stored[:storage_keys].map { |key| codec.decode_int(8, key) }
                 else
                   rows.is_a?(PagedRows) ? PageSequence.new(rows.length, ->(index) { index }) : (0...rows.length).to_a
                 end
        [stored[:name], { name: stored[:name], columns: columns, constraints: constraints, indexes: indexes,
                         rows: rows, rowids: rowids, next_rowid: stored[:pk].empty? ? next_stored_rowid(rows, rowids) : rows.length, temporary: false,
                         storage_rows: rows, storage_statistics: stored[:statistics], storage_tree_profile: stored[:tree_profile], storage_tree_rows: rows,
                         storage_keys: stored[:storage_keys],
                         collation_skew: columns.filter_map { |column| column[:collation] if skewed_collations.include?(column[:collation]) }.uniq }]
      end
      @sequences = state[:sequences].to_h do |sequence|
        [sequence[:name], sequence.merge(value: sequence[:last_value], called: sequence[:is_called])]
      end
      @stored_definitions = state.fetch(:definitions, [])
      @views = state[:views].to_h do |view|
        query = parse_stored_query(view[:definition], "view #{view[:name].inspect}")
        dependencies = view[:deps].select { |dependency| dependency[:kind] < 2 }.to_h { |dependency| [dependency[:name], dependency[:columns]] }
        [view[:name], { kind: :create_view, name: view[:name], columns: view[:columns], query: query,
                       definition: view[:definition], unbound: true,
                       dependencies: dependencies,
                       sequence_dependencies: view[:deps].select { |dependency| dependency[:kind] == 2 }.map { |dependency| dependency[:name] },
                       type_dependencies: view[:deps].select { |dependency| dependency[:kind] == 3 }.map { |dependency| dependency[:name] },
                       defaults: (view[:defaults] || {}).transform_values { |sql| parse_stored_expression(sql, "default of view #{view[:name].inspect}") },
                       check_option: [nil, :local, :cascaded][view[:check_option] || 0],
                       options: { 'security_barrier' => !!view[:security_barrier], 'security_invoker' => !!view[:security_invoker] } }]
      end
      # A materialized view's table half carries its rows; the view entry
      # carries the body and the populated state (materialized-views.md §5).
      state[:views].each do |view|
        next unless view[:materialized]
        half = @tables.fetch(view[:name])
        @tables[view[:name]] = half.merge(matview: true)
        schema = half[:columns].map { |column| { name: column[:name], type: column[:type], type_mod: column[:type_mod], collation: column[:collation] } }
        @views[view[:name]] = @views[view[:name]].merge(materialized: true, populated: !!view[:populated], schema: schema,
                                                        options: nil, check_option: nil, defaults: {})
      end
      refresh_primary_indexes
    end

    def import_column(column)
      modifier = if column[:precision]
                   { precision: column[:precision], scale: column[:scale] }
                 elsif column[:varchar_len]
                   { precision: column[:varchar_len], scale: nil }
                 elsif column[:temporal]
                   temporal = column[:temporal]
                   fields = temporal[:fields]
                   temporal.merge(fields: fields.to_i.zero? ? nil : DateTimeUnits::INTERVAL_QUALIFIER_CODES.key(fields))
                 end
      if column[:generated]
        generated = parse_stored_expression(column[:default_expr], "generation expression of column #{column[:name].inspect}")
      end
      default = if generated
                  nil
                elsif column[:default_expr]
                  node = parse_stored_expression(column[:default_expr], "default of column #{column[:name].inspect}")
                  node[:kind] == :literal ? node.merge(deferred: true) : node
                elsif column.key?(:default) && column[:default] != :none
                  { kind: :literal, type: column[:type], value: from_storage_value(column[:type], column[:default]) }
                end
      result = { name: column[:name], type: column[:type], nullable: !column[:not_null], primary_key: !!column[:pk],
                 type_mod: modifier, default: default, identity: column[:identity], collation: column[:collation], checks: [] }
      if generated
        result[:generated] = generated
        result[:generated_deps] = column[:generated_deps] || [] unless column[:virtual]
      end
      result[:virtual] = true if generated && column[:virtual]
      result
    end

    def import_index(table, index)
      elements = index[:cols].each_with_index.map do |column, position|
        expression = column.is_a?(Hash) ? parse_stored_expression(column[:expr], "index #{index[:name].inspect} of table #{table[:name].inspect}") : { kind: :column, name: table[:columns][column][:name] }
        desc, first = FileFormat::ORDER_SYMBOLS.fetch(index[:orders]&.at(position) || :asc)
        { expr: expression, direction: desc ? :desc : :asc, nulls: first ? :first : :last }
      end
      predicate = index[:predicate] ? parse_stored_expression(index[:predicate], "index #{index[:name].inspect} of table #{table[:name].inspect}") : nil
      unparsed = opaque_definition?(predicate) || elements.any? { |element| opaque_definition?(element[:expr]) }
      { kind: :create_index, name: index[:name], table: table[:name], method: index[:kind], unique: index[:unique], storage_index: index, unparsed: unparsed,
        host_deps: index[:host_deps] || [], opclass_deps: index[:opclass_deps], timezone_deps: index[:timezone_deps],
        storage_gist_profile: index[:gist_profile],
        elements: elements, columns: elements.map { |element| element[:expr][:name] }, storage_tree_profile: index[:tree_profile],
        where: predicate }
    end

    def export_view(name, view)
      columns = view[:columns] || view_schema(view).map { |column| column[:name] }
      options = view[:options] || {}
      dependencies = view_dependencies(view).map do |relation, columns|
        { name: relation, kind: @views.key?(relation) ? 1 : 0,
          columns: @views.key?(relation) ? [] : columns.sort_by(&:b) }
      end
      if view[:sequence_dependencies] && view[:type_dependencies]
        sequence_names, type_names = view.values_at(:sequence_dependencies, :type_dependencies)
      else
        sequence_names, type_names = view_catalog_dependencies(view[:query], view_schema(view))
      end
      sequence_names.each { |sequence| dependencies << { name: sequence, kind: 2, columns: [] } }
      type_names.each { |type| dependencies << { name: type, kind: 3, columns: [] } }
      defaults = (view[:defaults] || {}).transform_values { |node| catalog_expression(node) }
      { name: name, columns: columns, definition: view[:definition],
        deps: dependencies.sort_by { |dependency| [dependency[:name].b, dependency[:kind]] },
        check_option: { local: 1, cascaded: 2 }.fetch(view[:check_option], 0), defaults: defaults,
        security_barrier: !!options['security_barrier'], security_invoker: !!options['security_invoker'],
        materialized: !!view[:materialized], populated: !!(view[:materialized] && view[:populated]) }
    end
  end

  Engine.prepend(Persistence)
end
