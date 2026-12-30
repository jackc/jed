# frozen_string_literal: true

module JedNative
  # DROP INDEX over a list (grammar.md §30, constraints.md §5.5): every name
  # resolves and is checked before the first index goes.
  module DropIndexes
    def drop_index(statement)
      dropping = []
      statement[:targets].each do |target|
        entry = resolve_drop_index(target, dropping)
        if entry
          dropping << entry unless dropping.include?(entry)
        elsif !statement[:if_exists]
          raise Error.new('42704', "index does not exist: #{target[:native_local_name] || target[:name]}")
        end
      end
      dropping.each do |table_name, name|
        stored = @tables[table_name]
        @tables[table_name] = stored.merge(indexes: stored[:indexes].reject { |index| index[:name] == name })
        catalog_changed(stored)
      end
      Result.new
    end

    private

    # [table name, index name], or nil for a name no relation has. An
    # unqualified name is looked up in the temporary and the main database.
    def resolve_drop_index(target, dropping)
      database = target[:native_database] || target[:database]
      name = target[:native_local_name] || target[:name]
      raise Error.new('25006', "cannot write to read-only database \"#{database}\"") if target[:native_database] && @attachments.fetch(database)[:read_only]
      tables = @tables.values.select { |table| drop_index_scope?(table[:database], table[:temporary], database) }
      relation = tables.any? { |table| (table[:local_name] || table[:name]) == name }
      relation ||= [@views[name], @sequences[name]].compact.any? { |object| drop_index_scope?(nil, object[:temporary], database) }
      raise Error.new('42809', "#{name} is not an index") if relation
      tables.each do |table|
        check_index_owner(table, name)
        index = table[:indexes].find { |candidate| (candidate[:local_name] || candidate[:name]) == name }
        next unless index
        check_index_dependents(table, index, dropping)
        return [table[:name], index[:name]]
      end
      nil
    end

    def drop_index_scope?(attached, temporary, database)
      case database
      when nil then attached.nil?
      when 'main' then attached.nil? && !temporary
      when 'temp' then attached.nil? && temporary
      else attached == database
      end
    end

    def check_index_owner(table, name)
      owner = table[:constraints].find { |constraint| %i[unique exclude].include?(constraint[:kind]) && constraint[:name] == name }
      return unless owner
      raise Error.new('2BP01', "cannot drop index #{name} because constraint #{owner[:name]} on table #{table[:local_name] || table[:name]} requires it",
                      hint: "You can drop constraint #{owner[:name]} on table #{DefinitionText.quote(table[:local_name] || table[:name])} instead.")
    end

    # A foreign key needs one unique key over the columns it references; an
    # index this statement also drops is none.
    def check_index_dependents(table, index, dropping)
      columns = unique_index_columns(index)
      return unless columns
      return if table[:constraints].any? { |key| %i[primary_key unique].include?(key[:kind]) && key[:columns].uniq.sort == columns }
      return if table[:indexes].any? do |other|
        other[:name] != index[:name] && !dropping.include?([table[:name], other[:name]]) && unique_index_columns(other) == columns
      end
      @tables.values.sort_by { |child| child[:name].b }.each do |child|
        child[:constraints].each do |constraint|
          next unless constraint[:kind] == :foreign_key && constraint[:table] == table[:name] && foreign_key_targets(table, constraint) == columns
          raise Error.new('2BP01', "cannot drop index #{index[:local_name] || index[:name]} because other objects depend on it: " \
                                   "constraint #{constraint[:name]} on table #{child[:local_name] || child[:name]}")
        end
      end
    end

    def foreign_key_targets(parent, constraint)
      columns = constraint[:ref_columns] || parent[:constraints].find { |key| key[:kind] == :primary_key }&.dig(:columns) || []
      columns.uniq.sort
    end

    def unique_index_columns(index)
      return nil unless index[:unique] && !index[:where]
      columns = index[:columns] || index[:elements]&.map { |element| element[:expr][:name] if element[:expr][:kind] == :column }
      columns.uniq.sort if columns && columns.none?(&:nil?)
    end
  end
  Engine.prepend(DropIndexes)
end
