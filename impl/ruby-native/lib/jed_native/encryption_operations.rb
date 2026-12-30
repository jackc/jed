# frozen_string_literal: true

module JedNative
  # The handle's scratch_encryption setting (spec/design/encryption.md §6; encrypted.md §11): fixed
  # at open, `auto` (sealed when the main database is encrypted) or `on`.
  module ScratchEncryptionSetting
    def initialize(scratch_encryption: :auto, **options)
      setting = scratch_encryption.to_s.downcase.to_sym
      raise Error.new('22023', 'scratch_encryption must be auto or on') unless %i[auto on].include?(setting)
      @scratch_encryption = setting
      super(**options)
    end

    attr_reader :scratch_encryption

    def scratch_sealed? = @scratch_encryption == :on || !!@storage&.encrypted?

    # The scratch stream: a key-entropy stream of the handle's own, so scratch keys never perturb a
    # database's stream (encrypted.md §11).
    def scratch_stream
      @scratch_stream ||= (@environment ||= Environment.new).key_stream
    end
  end
  Engine.prepend(ScratchEncryptionSetting)

  # Credential change and rekey on a file database (spec/fileformat/encrypted.md §5, §12).
  module StorageEncryption
    # The key block of `credential`. Its draws and the KDF come before the change asks for the writer
    # slot (encrypted.md §8).
    def credential_block(credential, kdf = nil)
      ensure_open(write: true)
      raise Error.new('55000', 'a page client cannot change its owner\'s credential') if @service_remote
      raise Error.new('28P03', 'the database is not encrypted') unless encrypted?
      raise Error.new('22023', 'a credential must be a JedNative::Credential') unless credential.is_a?(Credential)
      @codec.crypto.rewrap(credential, kdf)
    end

    # Rewrap the data key for a new credential, writing only the key block: the new copy over the
    # one not selected, then over the other, each followed by a barrier (encrypted.md §5).
    def change_credential(block)
      crypto = @codec.crypto
      operation = lambda do
        @mutex.synchronize do
          ensure_open(write: true)
          pages = [2, 3].map { |page| @file.pread(@page_size, page * @page_size) }
          selected = KeyBlock.select(*pages)
          unless KeyBlock.generation(block) == KeyBlock.generation(selected) + 1
            raise Error.new('55006', 'the credential changed concurrently')
          end
          first = KeyBlock.unselected_page(*pages)
          bytes = block.ljust(@page_size, "\0")
          begin
            flush_pending(shrink: false)
            durable_sync(@file) if @sync
            if @needs_directory_sync
              sync_directory if @sync
              @needs_directory_sync = false
            end
            write_at(@file, bytes, first * @page_size)
            durable_sync(@file) if @sync
            write_at(@file, bytes, (5 - first) * @page_size)
            durable_sync(@file) if @sync
          rescue SystemCallError, IOError => error
            @poisoned = true
            @service_owner&.close
            raise Error.new('58030', error.message)
          end
          @image.invalidate([2, 3])
          crypto.key_block = block
        end
      end
      @service_owner ? @service_owner.with_exclusive_operation(&operation) : operation.call
      nil
    end

    # The codec of a file rekeyed for `credential`, nil for plaintext. Its draws and the KDF come before
    # the rekey asks for the writer slot, as a credential change's do.
    def rekey_target(credential, kdf = nil, scratch_sealed: false)
      ensure_open(write: true)
      raise Error.new('55006', 'a page client cannot rekey its owner') if @service_remote
      unless credential.nil? || credential.is_a?(Credential)
        raise Error.new('22023', 'a credential must be a JedNative::Credential')
      end
      if credential
        raise Error.new('55000', 'encrypting needs scratch_encryption = on') unless scratch_sealed
        raise Error.new('0A000', 'an encrypted database needs a page size of at least 1024') if @page_size < Crypto::MIN_PAGE_SIZE
      end
      credential && PageCodec.create(credential, kdf, encrypted? ? @codec.crypto.random : @key_random)
    end

    # Rewrite the file under the target's data key, every tree rebuilt by ascending insertion at its
    # layout (encrypted.md §12). Like compaction it never waits and replaces the file by rename.
    def rekey(target)
      operation = lambda do
        flush(shrink: false)
        load
        @mutex.synchronize { rekey_file(target) }
      end
      @service_owner ? @service_owner.with_exclusive_operation(&operation) : operation.call
      nil
    end

    private

    # The ordered trees are rebuilt at the capacity of `writer` from the records they hold, so a GIN
    # index keeps the bounds of its runs. GiST keeps the shape its edits gave it (gist.md §4.1). The
    # records of a tree are read from this file as it is written, a leaf at a time.
    def rebuilt_snapshot(writer)
      capacity = writer.payload_capacity(@page_size)
      tables = @snapshot.fetch(:tables, []).map do |table|
        indexes = table.fetch(:indexes, []).map do |index|
          next index if index[:kind] == 'gist'
          keys, gin = index.fetch(:tree_profile).fetch(:paged_rows).keys, index[:kind] == 'gin'
          tree = AscendingTree.new(writer, capacity) do
            Enumerator.new { |records| keys.each { |key| records.yield(key, writer.index_record(key, gin)) } }
          end
          index.merge(physical_tree: tree)
        end
        tree = AscendingTree.new(writer, capacity) do
          Enumerator.new do |records|
            @codec.table_entries(table).each { |key, row| records.yield(key, rebuilt_record(writer, capacity, table, key, row)) }
          end
        end
        table.merge(physical_tree: tree, indexes: indexes)
      end
      @snapshot.merge(tables: tables)
    end

    def rebuilt_record(writer, capacity, table, key, row)
      values = row.map { |value| value.is_a?(StoredValue) ? value.resolve : value }
      forms, comps, size = writer.plan_record(table, key, values, capacity)
      { key: key, row: values, table: table, forms: forms, comps: comps, size: size, pointer_tag: writer.cap_tag(capacity) }
    end

    def rekey_file(target)
      writer = @codec.reader(crypto: target)
      writer.set_types(@snapshot.fetch(:types, []))
      replace_file(writer) do |output|
        image = PhysicalImage.new(writer, @page_size)
        meta = image.write(rebuilt_snapshot(writer), @meta[:txid] + 1) { |page, bytes| write_at(output, bytes, page * @page_size) }
        if @max_storage_bytes.positive? && meta[:live] * @page_size > @max_storage_bytes
          raise Error.new('54P06', 'database storage limit exceeded')
        end
        meta
      rescue NotImplementedError => error
        raise Error.new('0A000', error.message)
      end
    end
  end

  # Database#change_credential and Database#rekey (spec/design/api.md, "Encryption at rest").
  module DatabaseEncryption
    def change_credential(name, credential, kdf = nil)
      block = nil
      encryption_operation(name, before: ->(storage) { block = storage.credential_block(credential, kdf) }) do |storage, _|
        storage.change_credential(block)
      end
    end

    def rekey(name, credential, kdf = nil)
      target = nil
      prepare = ->(storage) { target = storage.rekey_target(credential, kdf, scratch_sealed: @engine.scratch_sealed?) }
      encryption_operation(name, rekey: true, before: prepare) do |storage, attachment|
        storage.rekey(target)
        @engine.send(:adopt_storage_pages, storage, attachment ? String(name) : nil, loaded: true)
        if attachment
          attachment[:storage_signature] = @engine.send(:storage_signature, @engine.export_attachment_storage(String(name)))
        else
          @engine.instance_variable_set(:@persisted_snapshot, @engine.send(:storage_signature, @engine.export_storage))
        end
        @service_seen ||= {}
        @service_seen[storage.path] = [storage.service_generation, storage.meta[:txid]]
        @logical_version += 1 unless attachment
        @publication_generation += 1
        @main_publication_tag = shared_tag
      end
    end

    private

    def encryption_operation(name, rekey: false, before: nil)
      name = String(name)
      @shared_mutex.synchronize do
        shared_open!
        attachment = name == 'main' ? nil : @engine.instance_variable_get(:@attachments)[name]
        raise Error.new('42704', 'database is not attached') unless name == 'main' || attachment
        storage = attachment ? attachment[:storage] : @engine.instance_variable_get(:@storage)
        raise Error.new('55000', 'an in-memory database is not encrypted') unless storage
        raise Error.new('25006', 'database is read-only') if attachment&.dig(:read_only) || storage.read_only?
        before&.call(storage)
        raise Error.new('55006', 'database is in use') unless @writer.nil? && (!rekey || @pins.empty?)
        storage.load
        yield storage, attachment
      end
      nil
    end
  end
  Storage.prepend(StorageEncryption)
  Database.prepend(DatabaseEncryption)

  class << self
    alias plaintext_memory memory

    # An in-memory database cannot be encrypted (encrypted.md §9).
    def memory(**options, &block)
      raise Error.new('55000', 'an in-memory database cannot be encrypted') if options[:credential]
      plaintext_memory(**options, &block)
    end
  end
end
