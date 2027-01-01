# frozen_string_literal: true

module JedNative
  module JsonRelations
    JSON_RELATIONS = %w[json_array_elements jsonb_array_elements json_array_elements_text jsonb_array_elements_text json_each jsonb_each json_each_text jsonb_each_text json_object_keys jsonb_object_keys json_to_record jsonb_to_record json_to_recordset jsonb_to_recordset json_populate_record jsonb_populate_record json_populate_recordset jsonb_populate_recordset].freeze

    def json_relation_columns(source, arguments = nil)
      name = source[:expr][:name]
      type = name.start_with?('jsonb_') ? 'jsonb' : 'json'
      if source[:definitions] && !name.include?('_to_record')
        raise Error.new('42601', 'only a record function accepts a column definition list')
      end
      if name.include?('_to_record')
        raise Error.new('42601', 'record function requires a column definition list') unless source[:definitions]
        columns = declared_record_columns(source[:definitions])
      elsif name.include?('_populate_record')
        arguments ||= source[:expr][:args].map { |arg| source_expression(arg) }
        base = arguments[0]&.type
        columns = @types[base]
        raise Error.new('0A000', "#{name} over an anonymous record is not supported") if base == 'record'
        raise Error.new('42804', "first argument of #{name} must be a row type") unless columns
      elsif name.end_with?('object_keys')
        columns = [{ name: source[:alias] || name, type: 'text' }]
      elsif name.include?('_each')
        columns = [{ name: 'key', type: 'text' }, { name: 'value', type: name.end_with?('_text') ? 'text' : type }]
      else
        columns = [{ name: 'value', type: name.end_with?('_text') ? 'text' : type }]
      end
      if columns.any? { |column| column[:type].end_with?('[]') || @types.key?(column[:type]) || @enums.key?(column[:type]) }
        raise Error.new('0A000', 'JSON record array, enum and composite fields are not supported')
      end
      raise Error.new('42701', 'duplicate record column') unless columns.map { |column| column[:name] }.uniq.length == columns.length
      raise Error.new('42P10', 'too many table function column aliases') if (source[:columns] || []).length > columns.length
      columns.each_with_index.map { |column, i| column.merge(json_field: column[:name], name: source[:columns]&.[](i) || column[:name], table: source[:alias] || name) }
    end

    # The columns a definition list gives a record function's rows.
    def declared_record_columns(definitions)
      columns = definitions.map { |column| erase_domain_member(column.merge(type: Types.normalize(column[:type]))) }
      columns.each { |column| require_type(column[:type], column[:type_mod]) }
    end

    def refuse_column_definitions(name)
      return if name == 'unnest' || JSON_RELATIONS.include?(name) || host_function_name?(name)
      return unless builtin_function_name?(name) || FunctionCatalog::HAND_RESOLVED.include?(name) || FunctionCatalog::SET_RETURNING.include?(name)

      raise Error.new('42601', "a column definition list is only allowed for a record-returning function, not #{name}")
    end

    def source_relation(source)
      node = source[:expr] || source
      name = node[:name]
      return super unless JSON_RELATIONS.include?(name)
      arguments = node[:args].map { |arg| source_expression(arg) }
      raise Error.new('42883', 'invalid JSON argument') if host_scalar_type?(arguments.last&.type)
      columns = json_relation_columns(source, arguments)
      values = arguments.map { |arg| evaluate(arg, []) }
      document = values.last
      document = JsonValue.parse(document, binary: name.start_with?('jsonb_')) unless document.nil? || document.is_a?(JsonValue)
      rows = []
      if document.nil?
        if name.end_with?('_record')
          charge
          rows << (values[0].is_a?(Array) ? values[0].to_a : Array.new(columns.length))
        end
      elsif name.include?('_record')
        list = if name.end_with?('recordset')
          json_require_container(document, :array)
          document.binary ? document.value.map { |item| JsonValue.new(item) } : document.tree[:children].map { |child| document.subtree(child) }
        else [document]
        end
        list.each do |object|
          # An array is refused at its opening bracket, before its escapes are read.
          object.decoded_value unless object.value.is_a?(Array)
          charge
          json_require_container(object, :object)
          data = object.decoded_value
          unless object.binary
            # A json document's members convert from their source text
            # (json-table.md §2); the last duplicate key wins.
            text = object.to_s
            data = {}
            object.tree[:children].each do |key, child, start, finish|
              data[JsonParser.new(text.byteslice(start...finish)).parse] = JsonSourceMember.new(text.byteslice(child[:start]...child[:finish]))
            end
          end
          rows << columns.each_with_index.map do |column, index|
            key = column[:json_field]
            if !data.key?(key) && name.include?('_populate_') && values[0]
              values[0][index]
            else
              value = json_record_field(data[key], column)
              domain_check(value, column[:domain]) if column[:domain]
              value
            end
          end
        end
      elsif name.include?('array_elements')
        # Elements that stay json are never decoded.
        json_require_container(document, :array, decoded: name.end_with?('_text'))
        document.decoded_value if name.end_with?('_text')
        if document.binary
          rows = document.value.map do |item|
            charge
            value = JsonValue.new(item)
            result = name.end_with?('_text') ? value.text : value
            charge_checked(result.bytesize) if name.end_with?('_text') && (item.is_a?(Hash) || item.is_a?(Array)) && !arguments.all? { |arg| growth_constant?(arg) }
            [result]
          end
        else
          rows = document.tree[:children].map do |child|
            charge
            [document.subtree(child, text: name.end_with?('_text'))]
          end
        end
      else
        json_require_container(document, :object)
        document.decoded_value
        entries = if document.binary
          JsonValue.ordered_keys(document.value).map { |key| [key, JsonValue.new(document.value[key])] }
        else
          document.tree[:children].map { |key, child, start, finish| [JsonParser.new(document.to_s.byteslice(start...finish)).parse, document.subtree(child)] }
        end
        rows = entries.map do |key, value|
          charge
          if name.end_with?('_text') && value.binary && (value.value.is_a?(Hash) || value.value.is_a?(Array)) && !arguments.all? { |arg| growth_constant?(arg) }
            charge_checked(value.text.bytesize)
          end
          name.end_with?('object_keys') ? [key] : [key, name.end_with?('_text') ? value.binary ? value.text : value.subtree(value.tree, text: true) : value]
        end
      end
      Relation.new(columns: columns, rows: rows)
    end

    # The document is a value of the function's own JSON type, or a literal or
    # parameter that takes it.
    def check_json_relation(name, arguments)
      populate = name.include?('_populate_')
      document = arguments.last
      wanted = name.start_with?('jsonb_') ? 'jsonb' : 'json'
      return if arguments.length == (populate ? 2 : 1) &&
                (document.type == wanted || %w[unknown null].include?(document.type) || Types.untyped_string?(document.extra))
      raise Error.new('42883', "function #{name} does not exist", hint: HostCallResolution::FUNCTION_NO_MATCH_HINT)
    end

    def json_require_container(document, kind, decoded: true)
      value = document.value
      correct = kind == :object ? value.is_a?(Hash) : value.is_a?(Array)
      return if correct
      document.decoded_value if decoded && !value.is_a?(Array) && !value.is_a?(Hash)
      raise Error.new('22023', "JSON function requires an #{kind}")
    end

    JsonSourceMember = Struct.new(:source)

    def json_record_field(item, column)
      return nil if item.nil?
      type = column[:type]
      if item.is_a?(JsonSourceMember)
        source = item.source
        parsed = JsonParser.new(source).parse
        return nil if parsed.nil?
        if type == 'json'
          return parsed.is_a?(String) ? json_result_value(parsed, type) : JsonValue.new(parsed, binary: false, source: source)
        end
        return JsonValue.parse(source, binary: true) if type == 'jsonb'
        if parsed.is_a?(String) || !(type.end_with?('[]') || @types.key?(type))
          item = parsed.is_a?(String) ? parsed : JsonSourceMember.new(source)
          value = item.is_a?(String) ? item : item.source
          result = cast_value(value, type)
          result = assign(result, column.merge(type: Types.normalize(type), nullable: true, domain: nil)) if column[:type_mod] && !result.nil?
          return result
        end
        item = parsed
      end
      return json_result_value(item, type) if %w[json jsonb].include?(type)
      value = item.is_a?(String) ? item : JsonValue.render(item)
      result = cast_value(value, type)
      result = assign(result, column.merge(type: Types.normalize(type), nullable: true, domain: nil)) if column[:type_mod] && !result.nil?
      result
    end
  end
  Engine.prepend(JsonRelations)
end
