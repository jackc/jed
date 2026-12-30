# frozen_string_literal: true

require_relative 'persistence'
require_relative 'memory_storage'

module JedNative
  module StorageLimits
    attr_accessor :max_temp_storage_bytes
    # Returns the oldest main version a live reader pins (nil for none), the committed main version,
    # and whether this session has an open cursor.
    attr_writer :readers_provider

    def initialize(max_storage_bytes: 0, max_temp_storage_bytes: 0, page_size: 8192, **options)
      # In-memory refuses the page sizes a file refuses, before any image is built (api.md §2.1).
      unless page_size.is_a?(Integer) && page_size.between?(256, 65_536) && (page_size & (page_size - 1)).zero?
        raise Error.new("0A000", "invalid page size")
      end
      @native_page_size = page_size
      @storage_limits = { 'main' => [max_storage_bytes, 0].max }
      @max_temp_storage_bytes = max_temp_storage_bytes
      @memory_domains = {}
      super(**options)
    end

    def set_max_storage_bytes(bytes, database = 'main')
      raise Error.new('22023', 'max_storage_bytes must be an integer') unless bytes.is_a?(Integer)
      raise Error.new('42704', 'database is not attached') unless database == 'main' || @attachments.key?(database)
      bytes = [bytes, 0].max
      @storage_limits[database] = bytes
      storage = database == 'main' ? @storage : @attachments[database][:storage]
      storage.max_storage_bytes = bytes if storage
      nil
    end

    def seed_memory_image(bytes, state)
      @memory_domains['main'] = MemoryStorage.new(statistics_codec, page_size: storage_page_size, image: bytes, state: state)
    end

    def dispatch(statement)
      result = super
      if temporary_statement?(statement) && !%i[drop_table drop_view drop_index drop_sequence].include?(statement[:kind]) && @max_temp_storage_bytes.positive?
        size = @memory_domains['temp']&.page_count.to_i * storage_page_size
        raise Error.new('54P03', 'temporary storage limit exceeded') if size > @max_temp_storage_bytes
      end
      result
    end

    def persist
      # COMMIT can apply ON COMMIT DELETE ROWS after the last statement's
      # inventory refresh. Publish the resulting tree, including an empty root.
      refresh_primary_indexes
      states = {}
      states['main'] = export_storage unless @storage
      @attachments.each do |name, attachment|
        states[name] = export_attachment_storage(name) unless attachment[:storage]
      end
      temporary = @tables.values.any? { |table| table[:temporary] } || @memory_domains.key?('temp')
      states['temp'] = export_temp_storage if temporary
      staged = []
      oldest, version, cursors = @readers_provider ? @readers_provider.call : [nil, 0, false]
      states.each do |name, state|
        domain = @memory_domains[name] ||= MemoryStorage.new(statistics_codec, page_size: storage_page_size)
        signature, committed = storage_signature(state), storage_signature(domain.state)
        next if signature == committed && !(name != 'temp' && @changed_domains.include?(name == 'main' ? nil : name))
        limit = name == 'temp' ? 0 : @storage_limits.fetch(name, 0)
        plan = domain.prepare(state, limit: limit, oldest: (oldest if name == 'main'), compact: oldest.nil? || oldest >= version,
                              version: version, stages_rows: -> { storage_stages_rows?(domain.state, state) })
        set = commit_table_set(committed, signature, name == 'main' ? nil : name) if @commit_listener && name != 'temp'
        staged << [domain, plan, state, name, set]
      end
      super
      staged.each do |domain, plan, state, name|
        domain.adopt(plan, state, compact: name == 'temp' ? !cursors : oldest.nil?, version: version + 1)
      end
      # In-memory domains report their commits through the handle's notifier (change-notifications.md §4).
      staged.select { |*, set| set }.sort_by { |_, _, _, name| [name == 'main' ? 0 : 1, name.b] }.each do |domain, _, _, name, set|
        @commit_listener.call(name, domain.version, set[0], set[1])
      end
    end

    private

    def export_temp_storage
      base = export_storage
      base.merge(tables: @tables.values.select { |table| table[:temporary] }.map { |table| export_table(table) },
                 sequences: [], views: @views.select { |_, view| view[:temporary] }.map { |name, view| export_view(name, view) })
    end

    # Asked only when a commit is over its limit.
    def storage_stages_rows?(previous, current)
      old_tables = previous[:tables].to_h { |table| [table[:name], table] }
      codec = statistics_codec
      current[:tables].any? do |table|
        old = old_tables[table[:name]]
        next !table[:rows].empty? unless old
        next false if old.key?(:physical_tree) && table.key?(:physical_tree) && old[:physical_tree].equal?(table[:physical_tree])
        prior = codec.table_entries(old).to_h
        codec.table_entries(table).any? { |key, row| prior[key] != row }
      end
    end
  end
  Engine.prepend(StorageLimits)
end
