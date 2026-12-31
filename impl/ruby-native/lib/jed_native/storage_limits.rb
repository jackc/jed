# frozen_string_literal: true

require_relative 'persistence'
require_relative 'memory_storage'

module JedNative
  module StorageLimits
    attr_accessor :max_temp_storage_bytes
    # Returns the oldest main version a live reader pins (nil for none), and whether this session has an
    # open cursor.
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

    # The committed state is the imported one in the form that a commit is compared with.
    def seed_memory_image(bytes, decoded)
      meta = decoded[:meta]
      @memory_domains['main'] = MemoryStorage.new(new_codec, page_size: storage_page_size, image: bytes, state: export_storage,
                                                  version: meta[:txid], meta: meta, free_pages: decoded[:free_pages])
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
      # Limits are checked in this order: attachments by name, then main (memory.md §8.3).
      states = {}
      @attachments.sort_by { |name, _| name.b }.each do |name, attachment|
        states[name] = export_attachment_storage(name) unless attachment[:storage]
      end
      states['main'] = export_storage unless @storage
      temporary = @tables.values.any? { |table| table[:temporary] } || @memory_domains.key?('temp')
      states['temp'] = export_temp_storage if temporary
      staged = []
      oldest, cursors = @readers_provider ? @readers_provider.call : [nil, false]
      states.each do |name, state|
        domain = @memory_domains[name] ||= MemoryStorage.new(new_codec, page_size: storage_page_size)
        signature, committed = storage_signature(state), domain.signature || storage_signature(domain.state)
        next if signature == committed && !(name != 'temp' && @underway.changed_domains.include?(name == 'main' ? nil : name))
        limit = name == 'temp' ? 0 : @storage_limits.fetch(name, 0)
        plan = domain.prepare(state, merge: mergeable_version(name, oldest, cursors), limit: limit, name: name)
        set = commit_table_set(committed, signature, name == 'main' ? nil : name) if @commit_listener && name != 'temp'
        staged << [domain, plan, state, name, set, signature]
      end
      super
      staged.each do |domain, plan, state, name, _, signature|
        domain.adopt(plan, state, signature, quiet: name == 'temp' ? !cursors : oldest.nil?)
      end
      # In-memory domains report their commits through the handle's notifier (change-notifications.md §4).
      staged.select { |stage| stage[4] }.sort_by { |_, _, _, name| [name == 'main' ? 0 : 1, name.b] }.each do |domain, _, _, name, set|
        @commit_listener.call(name, domain.version, set[0], set[1])
      end
    end

    private

    # The newest version whose orphans no reader needs any more (transactions.md §8). A reader pins the
    # handle's version, which main's commits number. The commits of an attachment and of the temp domain
    # have numbers of their own, so they reuse all of their orphans or none.
    def mergeable_version(name, oldest, cursors)
      return oldest || Float::INFINITY if name == 'main'
      (name == 'temp' ? cursors : oldest) ? -1 : Float::INFINITY
    end

    def export_temp_storage
      base = export_storage
      base.merge(tables: export_tables(@tables.values.select { |table| table[:temporary] }),
                 sequences: [], views: @views.select { |_, view| view[:temporary] }.map { |name, view| export_view(name, view) })
    end
  end
  Engine.prepend(StorageLimits)
end
