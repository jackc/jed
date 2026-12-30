# frozen_string_literal: true

module JedNative
  # TRUNCATE (grammar.md §65): every name resolves and every foreign key is
  # checked before the first table is emptied.
  module Truncate
    def truncate(statement)
      names = truncate_names(statement)
      emptied = truncate_tables(statement)
      reject_truncate_reference(names, emptied)
      emptied.sort_by(&:b).each do |name|
        stored = @tables[name]
        unless stored[:rows].empty?
          # A stale index has no other source of entries than these trees.
          indexes = stored[:indexes].map { |index| index.except(:storage_tree_profile, :storage_gist_profile, :storage_index) }
          @tables[name] = stored.merge(rows: [], rowids: [], indexes: indexes)
          mark_statistics_stale(name)
          rows_changed(stored)
        end
        restart_owned_sequences(name) if statement[:restart_identity]
      end
      Result.new
    end

    # Every table the statement empties, the ones CASCADE reaches included.
    def truncate_tables(statement)
      names = truncate_names(statement)
      return names unless statement[:cascade]
      pending = names.dup
      while (parent = pending.shift)
        referencing_tables(parent).each do |child|
          next if names.include?(child)
          names << child
          pending << child
        end
      end
      names
    end

    private

    def truncate_names(statement)
      statement[:names].map do |name|
        if @views.key?(name) || @sequences.key?(name) || index_named?(name)
          raise Error.new('42809', "\"#{local_domain_name(name)}\" is not a table")
        end
        table(name)[:name]
      end.uniq
    end

    def index_named?(name)
      @tables.each_value.any? { |stored| stored[:indexes].any? { |index| index[:name] == name } }
    end

    def referencing_tables(parent)
      children = @tables.select do |_, stored|
        stored[:constraints].any? { |constraint| constraint[:kind] == :foreign_key && constraint[:table] == parent }
      end
      children.keys.sort_by(&:b)
    end

    def reject_truncate_reference(names, emptied)
      names.each do |parent|
        child = (referencing_tables(parent) - emptied).first or next
        child, parent = [child, parent].map { |name| table_fields(@tables[name])[:table_name] }
        raise Error.new('0A000', 'cannot truncate a table referenced in a foreign key constraint',
                        detail: "Table \"#{child}\" references \"#{parent}\".",
                        hint: "Truncate table \"#{child}\" at the same time, or use TRUNCATE ... CASCADE.")
      end
    end

    def restart_owned_sequences(name)
      @sequences.each do |key, sequence|
        next unless sequence[:owned_by]&.first == name
        @sequences[key] = sequence.merge(value: sequence[:start], called: false)
        sequence_changed(key, schema: false)
      end
    end
  end
  Engine.prepend(Truncate)
end
