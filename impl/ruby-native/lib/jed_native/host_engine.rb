# frozen_string_literal: true

module JedNative
  # Types-level host awareness: a cast to a host type runs its input; a host value renders by its
  # output (HostValue#to_s). The registry is the running statement's (HostRegistry.current).
  module HostTypeCasts
    def cast(value, type, source_type: nil)
      return nil if value.nil?
      registry = HostRegistry.current
      unless registry.types.empty?
        target = type.is_a?(String) ? type : type.to_s
        unless target.end_with?(']')
          host = registry.type(target.sub(/\(.*\)\z/, ''))
          return HostTypeCasts.into(value, host) if host
        end
      end
      super
    end

    def self.into(value, host)
      case value
      when HostValue
        return value if value.type_name == host.name
        raise Error.new('42846', "cannot cast type #{value.type_name} to #{host.name}")
      when String
        return host.parse(value) unless value.is_a?(Bytea) || value.is_a?(UUID)
      end
      raise Error.new('42804', "cannot cast #{Types.infer(value)} to #{host.name}")
    end
  end
  Types.singleton_class.prepend(HostTypeCasts)

  # Host values to and from their class's storage form (host-types.md §8).
  module HostStorageValues
    def storage_value(type, value, composites = {})
      if value.is_a?(HostValue)
        stand_in = type.is_a?(HostStandIn) ? type : host_stand_in(type, value)
        return HostStandIn.to_storage(stand_in, value)
      end
      if type.is_a?(HostStandIn) && type.end_with?('[]') && value
        elem = type.element
        elements = value.map { |v| storage_value(elem, v, composites) }
        return elements unless value.respond_to?(:dimensions) && (value.dimensions.length > 1 || value.lower_bound != 1)
        return { dims: value.dimensions, lbounds: value.lower_bounds, elements: elements }
      end
      super
    end

    def host_stand_in(type, value)
      registered = value.host_type || HostRegistry.current.type(value.type_name)
      return HostStandIn.class_type(TypeDirectory::CLASS_VARBYTES, nil) unless registered
      HostStandIn.for_type(registered)
    end

    def from_storage_value(type, value, composites = {})
      return nil if value.nil?
      if type.is_a?(HostStandIn)
        if type.end_with?('[]')
          elem = type.element
          elements = value.is_a?(Hash) ? value.fetch(:elements) : value
          name = type.host[:name]
          return ArrayValue.new(elements.map { |v| from_storage_value(elem, v, composites) }, element_type: name,
                                dimensions: value.is_a?(Hash) ? value[:dims] : nil, lower_bounds: value.is_a?(Hash) ? value[:lbounds] : nil)
        end
        return HostStorageValues.host_value_from(type, value)
      end
      registry = HostRegistry.current
      if !registry.types.empty? && type.is_a?(String) && (registered = registry.type(type.sub(/\(.*\)\z/, '')))
        return registered.value(HostStandIn.lane_from_storage(HostStandIn.for_type(registered), value, registered.form))
      end
      super
    end

    def self.host_value_from(stand_in, raw)
      host = stand_in.host
      registered = HostRegistry.current.type(host[:name])
      form = HostType.form_of(host[:ident][:cls])
      lane = HostStandIn.lane_from_storage(stand_in, raw, form)
      registered && HostStorageValues.same_identity?(registered, host) ? registered.value(lane) : HostValue.new(host[:name], lane, form: form)
    end

    def self.same_identity?(registered, host)
      id = registered.identity
      id[:component] == host[:ident][:component] && id[:version] == host[:ident][:version] && id[:cls] == host[:ident][:cls] &&
        id[:width] == host[:ident][:width]
    end
  end
  Types.singleton_class.prepend(HostStorageValues)

  # The engine hands the codec its own column types; a host type there is its class's stand-in.
  module HostCodecTypes
    def host_codec_type(type)
      return type if !type.is_a?(String) || type.is_a?(HostStandIn)
      registry = HostRegistry.current
      return type if registry.types.empty?
      registry.stand_in(type) || type
    end

    def host_codec_column(column)
      type = column[:type]
      return column if !type.is_a?(String) || type.is_a?(HostStandIn)
      registry = HostRegistry.current
      return column if registry.types.empty?
      mod = column[:type_mod] || column[:typmod]
      stand_in = registry.stand_in(type, mod.is_a?(Hash) ? mod[:host] : nil)
      stand_in ? column.merge(type: stand_in, type_mod: nil, typmod: nil) : column
    end

    def host_codec_table(table)
      columns = table[:columns]
      return table if columns.nil? || HostRegistry.current.types.empty?
      mapped = columns.map { |column| host_codec_column(column) }
      mapped.each_with_index.any? { |column, i| !column.equal?(columns[i]) } ? table.merge(columns: mapped) : table
    end

    def host_codec_value(type, value)
      return HostStandIn.to_storage(type, value) if value.is_a?(HostValue) && type.is_a?(HostStandIn)
      if type.is_a?(HostStandIn) && value.is_a?(String) && %w[i16 i32 i64].include?(type.to_s)
        return HostStandIn.to_storage(type, HostValue.new(type.host[:name], value))
      end
      value
    end

    def encode_value(type, value)
      type = host_codec_type(type)
      super(type, host_codec_value(type, value))
    end

    def decode_value(type, buf, pos, fetch = nil) = super(host_codec_type(type), buf, pos, fetch)

    def key_body(type, value, collation = nil)
      type = host_codec_type(type)
      super(type, host_codec_value(type, value), collation)
    end

    def plan_record(table, key, row, cap, **options) = super(host_codec_table(table), key, row, cap, **options)
    def compression_units(table, key, row, cap) = super(host_codec_table(table), key, row, cap)
    def leaf_columns(columns, pk) = super(columns.map { |column| host_codec_column(column) }, pk)
    def tree_fixed_key?(table) = super(host_codec_table(table))
    def fixed_width(col) = super(col.is_a?(Hash) ? host_codec_column(col) : host_codec_type(col))
    def string_col?(c) = super(host_codec_column(c))
    def offset_col?(c) = super(host_codec_column(c))
    def bits_col?(c) = super(host_codec_column(c))
  end
  FileFormat.prepend(HostCodecTypes)

  module HostEngine
    def host_registry = @environment ? @environment.host : HostRegistry::EMPTY
    def host_type(name)
      return nil if name.nil?
      registry = host_registry
      return nil if registry.types.empty?
      registry.type(name.to_s.sub(/\(.*\)\z/, ''))
    end
    def host_type?(name) = !host_type(name).nil?

    def run(statement, params = [])
      registry = host_registry
      return super if registry.empty? && HostRegistry.current.equal?(registry)
      HostRegistry.with_current(registry) { super }
    end

    def validate_type(type, modifier = nil)
      if (host = host_type(type))
        if modifier && !host.typmod?
          raise Error.new('0A000', "a type modifier is not supported for type #{host.name}")
        end
        return
      end
      if type.is_a?(String) && type.end_with?('[]') && (host = host_type(type.delete_suffix('[]').sub(/\[\]\z/, '')))
        return
      end
      super
    end

    # --- persistence: a host column is erased to its class's stand-in (host-types.md §8) ----------

    def host_typmod_of(column)
      mod = column[:type_mod] || column[:typmod]
      mod.is_a?(Hash) ? mod[:host] : nil
    end

    def export_column(column, composite: false)
      type = column[:type]
      array = type.is_a?(String) && type.end_with?('[]')
      host = host_type(array ? type.delete_suffix('[]') : type)
      return super unless host
      stand_in = HostStandIn.for_type(host, host_typmod_of(column), array: array)
      result = super(column.merge(type: stand_in, type_mod: nil, typmod: nil), composite: composite)
      result[:type] = stand_in
      result[:host] = stand_in.host
      result
    end

    def attach_storage(storage = nil, **options)
      HostRegistry.with_current(host_registry) { super }
    end

    def import_storage(state)
      HostRegistry.with_current(host_registry) { super }
    end

    def import_column(column)
      type = column[:type]
      return super unless type.is_a?(HostStandIn)
      host = type.host
      result = super
      result[:type] = type.end_with?('[]') ? "#{host[:name]}[]" : host[:name]
      result[:type_mod] = host[:typmod] ? { precision: nil, scale: nil, host: host[:typmod] } : nil
      result[:host_storage] = type
      result
    end

    private

    def literal_adapts?(expression, target)
      return true if expression.value.is_a?(String) && host_type?(target)
      super
    end
  end
end
JedNative::Engine.prepend(JedNative::HostEngine)
