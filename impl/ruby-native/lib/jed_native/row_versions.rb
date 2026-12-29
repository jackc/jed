# frozen_string_literal: true

module JedNative
  # Which returned rows of a write have an old and a new version
  # (generated-columns.md §5.3). A version every row has reads as an ordinary
  # row, one no row has is NULL whatever the expression, and one only some rows
  # have reads like a relation an outer join may NULL-extend.
  module RowVersions
    private

    def returning_versions(statement)
      case statement[:kind]
      when :insert then { old: statement.dig(:on_conflict, :action) == :update ? :sometimes : :never, new: :always }
      when :update then { old: :always, new: :always }
      when :delete then { old: :always, new: :never }
      else
        actions = statement[:clauses].map { |clause| clause[:action] } - [:nothing]
        { old: row_version_presence(actions, :insert), new: row_version_presence(actions, :delete) }
      end
    end

    # The version the given action leaves without a row.
    def row_version_presence(actions, without)
      return :always unless actions.include?(without)
      actions.uniq == [without] ? :never : :sometimes
    end

    def row_version_column(column, version, presence)
      column = column.merge(qualified_only: true, row_version: version, whole_nullable: presence == :sometimes)
      presence == :never ? column.merge(version_absent: true) : column
    end

    # A view's columns as its old and new versions read them, by qualifier.
    def view_version_columns(statement, view, plan, aliases)
      versions = returning_versions(statement)
      base = @tables[plan[:table]]
      guard = virtual_guard_ordinal(base)
      types = view_schema(view).to_h { |column| [column[:name], column[:type]] }
      aliases.to_h do |version, qualifier|
        presence = versions.fetch(version)
        next [qualifier, plan[:columns]] if presence == :always
        columns = plan[:columns].to_h do |name, node|
          next [name, node] if node[:kind] == :column
          next [name, { kind: :literal, value: nil, type: types.fetch(name) }] if presence == :never
          next [name, node] if null_propagating?(node)
          next [name, { kind: :unreadable_version, name: name }] unless guard
          present = { kind: :unary, op: 'is null', expr: { kind: :column, name: base[:columns][guard][:name], view_target: true } }
          [name, { kind: :case, operand: nil, branches: [[present, { kind: :literal, value: nil, type: 'null' }]], else: node }]
        end
        [qualifier, columns]
      end
    end
  end
  Engine.include(RowVersions)
end
