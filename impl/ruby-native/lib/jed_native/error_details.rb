# frozen_string_literal: true

module JedNative
  # The integrity violations of a table's rows, with their structured fields (error-fields.md). A
  # Detail is built after the error is decided, from values the statement holds, and charges nothing.
  module ErrorDetails
    DETAIL_VALUE_BYTES = 64
    ASSIGNMENT_HINT = 'You will need to rewrite or cast the expression.'

    private

    def table_fields(table)
      { table_name: table[:local_name] || local_domain_name(table[:name]),
        database_name: table[:database] || (table[:temporary] ? 'temp' : 'main') }
    end

    # An error from storing a value into a column of +table+.
    def store_error(error, table)
      # A domain's own violation names the domain.
      return error if error.data_type_name && error.sqlstate.start_with?('23')
      table_fields(table).each { |field, value| error.public_send(:"#{field}=", value) }
      error.hint ||= ASSIGNMENT_HINT if error.sqlstate == '42804'
      error
    end

    def assign_stored(table, value, column, source = nil)
      assign(value, column, source)
    rescue Error => error
      raise store_error(error, table)
    end

    # +row+ is nil for a table's existing rows, which PostgreSQL gives no Detail.
    def not_null_violation(table, column, row = nil)
      Error.new('23502', "null value in column #{column} violates not-null constraint",
                column_name: column, detail: failing_row_detail(table, row), **table_fields(table))
    end

    def check_violation(table, name, row = nil)
      fields = table_fields(table)
      Error.new('23514', "new row for relation #{fields[:table_name]} violates check constraint #{name}",
                constraint_name: name, detail: failing_row_detail(table, row), **fields)
    end

    # +key+ is the primary key, UNIQUE constraint or unique index that two rows of +table+ share. An
    # +existing+ duplicate was in the table before the key.
    def unique_violation(table, key, values, existing: false)
      fields = table_fields(table)
      name = key[:kind] == :primary_key ? "#{identifier_prefix(fields[:table_name], 58)}_pkey" : local_domain_name(key[:name].to_s)
      detail = readable_detail(table) { "Key #{key_phrase(table, key_names(key), key_labels(key), values)} #{existing ? 'is duplicated' : 'already exists'}." }
      Error.new('23505', "duplicate key value violates unique constraint: #{name}", constraint_name: name, detail: detail, **fields)
    end

    def exclusion_violation(table, constraint, values, other, existing: false)
      labels = key_labels(constraint)
      detail = readable_detail(table) do
        shown, held = [values, other].map { |tuple| key_phrase(table, key_names(constraint), labels, tuple) }
        "Key #{shown} conflicts with #{'existing ' unless existing}key #{held}."
      end
      Error.new('23P01', "conflicting key value violates exclusion constraint: #{constraint[:name]}",
                constraint_name: constraint[:name], detail: detail, **table_fields(table))
    end

    def missing_reference(child, foreign, parent, values)
      tail = "is not present in table \"#{table_fields(parent)[:table_name]}\"."
      detail = reference_detail(child, foreign[:columns], values, tail)
      child_reference_error(child, foreign, detail)
    end

    def mixed_reference(child, foreign)
      child_reference_error(child, foreign, 'MATCH FULL does not allow mixing of null and nonnull key values.')
    end

    def child_reference_error(child, foreign, detail)
      fields = table_fields(child)
      Error.new('23503', "insert or update on table #{fields[:table_name]} violates foreign key constraint #{foreign[:name]}",
                constraint_name: foreign[:name], detail: detail, **fields)
    end

    def remaining_reference(child, parent, foreign, columns, values)
      fields, child_name = table_fields(parent), table_fields(child)[:table_name]
      detail = reference_detail(parent, columns, values, "is still referenced from table \"#{child_name}\".")
      Error.new('23503', "update or delete on table #{fields[:table_name]} violates foreign key constraint #{foreign[:name]} on table #{child_name}",
                constraint_name: foreign[:name], detail: detail, **fields)
    end

    def lateral_join_error
      Error.new('42P10', 'invalid reference to FROM-clause entry for table',
                detail: 'The combining JOIN type must be INNER or LEFT for a LATERAL reference.')
    end

    # Without the privilege to read the table the sentence names no values (§9.4).
    def reference_detail(table, columns, values, tail)
      return "Key #{tail}" unless privilege?(table[:name], :select)
      readable_detail(table) { "Key #{key_phrase(table, columns, columns.map { |name| DefinitionText.quote(name) }, values)} #{tail}" }
    end

    def failing_row_detail(table, row)
      return unless row
      readable_detail(table) do
        values = table[:columns].each_with_index.map { |column, index| column[:virtual] ? 'virtual' : detail_value(row[index], column[:type]) }
        "Failing row contains (#{values.join(', ')})."
      end
    end

    # Nil when the session may not read the table, or when a value has no text in its time zone.
    def readable_detail(table)
      yield if privilege?(table[:name], :select)
    rescue Error
      nil
    end

    def key_labels(key)
      return key[:columns].map { |name| DefinitionText.quote(name) } unless key[:elements]
      key[:elements].map { |element| element[:expr][:kind] == :column ? DefinitionText.quote(element[:expr][:name]) : catalog_expression(element[:expr]) }
    end

    # The columns of a key, nil for an expression.
    def key_names(key)
      return key[:columns] unless key[:elements]
      key[:elements].map { |element| element[:expr][:name] if element[:expr][:kind] == :column }
    end

    def key_phrase(table, names, labels, values)
      types = names.map { |name| table[:columns].find { |column| column[:name] == name }&.fetch(:type) }
      "(#{labels.join(', ')})=(#{values.zip(types).map { |value, type| detail_value(value, type) }.join(', ')})"
    end

    def detail_value(value, type = nil)
      return 'null' if value.nil?
      text = render_value(value, type).to_s
      text.bytesize > DETAIL_VALUE_BYTES ? "#{identifier_prefix(text, DETAIL_VALUE_BYTES)}..." : text
    end
  end
  Engine.include(ErrorDetails)
end
