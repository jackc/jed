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
      when Bpchar
        return host.parse(value.text)
      end
      raise Error.new('42846', "cannot cast #{Types.infer(value)} to #{host.name}")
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
      # A composite's host field of a typmod stores in the class of its typmod (§2.5).
      if !registry.types.empty? && (fields = composites[type]).is_a?(Array) && value.is_a?(Array)
        typed = fields.map do |field|
          mod = field[:type_mod]
          name = field[:type].to_s
          base = name.delete_suffix('[]')
          next field[:type] unless mod.is_a?(Hash) && mod[:host] && (host = registry.type(base))
          HostStandIn.for_type(host, mod[:host], array: name.end_with?('[]'))
        end
        unless typed.each_with_index.all? { |t, i| t.equal?(fields[i][:type]) }
          return CompositeValue.of(type, fields, typed.each_with_index.map { |t, i| from_storage_value(t, value[i], composites) })
        end
      end
      if !registry.types.empty? && type.is_a?(String) && (registered = registry.type(type.sub(/\(.*\)\z/, '')))
        return registered.stored_value(HostStandIn.lane_from_storage(HostStandIn.for_type(registered), value, registered.form))
      end
      super
    end

    def self.host_value_from(stand_in, raw)
      host = stand_in.host
      registered = HostRegistry.current.type(host[:name])
      form = HostType.form_of(host[:ident][:cls])
      lane = HostStandIn.lane_from_storage(stand_in, raw, form)
      registered && HostStorageValues.same_identity?(registered, host) ? registered.stored_value(lane) : HostValue.new(host[:name], lane, form: form)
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
      return registry.stand_in(String.new(type), type.typmod) || type if type.is_a?(HostTypmodName)
      registry.stand_in(type) || type
    end

    def host_codec_column(column)
      type = column[:type]
      return column if !type.is_a?(String) || type.is_a?(HostStandIn)
      registry = HostRegistry.current
      return column if registry.types.empty?
      mod = column[:type_mod] || column[:typmod]
      stand_in = registry.stand_in(type, mod.is_a?(Hash) ? mod[:host] : nil)
      return column unless stand_in
      column.merge(type: stand_in, type_mod: nil, typmod: nil).merge(stand_in.storage_modifier)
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
    def value_from_payload(type, payload) = super(host_codec_type(type), payload)

    # --- host GiST operator classes (host-types.md §7) ---------------------------------------------

    # The registered type a GiST key column's type names, when it takes a host opclass: one registered
    # with an opclass, or a stand-in whose type this environment lacks (its bounds still decode).
    def host_gist_column_type(type)
      registry = HostRegistry.current
      name = type.is_a?(HostStandIn) ? type.host[:name] : type.to_s.sub(/\(.*\)\z/, '')
      return nil if name.end_with?('[]')
      registered = registry.types.empty? ? nil : registry.type(name)
      return registered if registered&.gist
      return :missing if type.is_a?(HostStandIn) && type.host[:ident][:flags].anybits?(TypeDirectory::HOST_FLAG_GIST) && registered.nil?
      nil
    end

    def gin_host_class(type)
      return if type.end_with?('[]')
      HostRegistry.current.gin[type.is_a?(HostStandIn) ? type.host[:name] : type]
    end

    def gin_host_body(type, value)
      lane = value.is_a?(HostValue) ? value.lane : value
      lane.is_a?(String) ? lane.b : key_body(type, lane)
    end

    def gin_host_terms(terms)
      terms.map { |term| enc_terminated(term.b.byteslice(0, 128)) }.uniq.sort
    end

    def gin_host_prefixes(type, value)
      op = gin_host_class(type)
      raise Error.new('XX002', 'missing GIN operator class') unless op
      gin_host_terms(op.extract_value.call(gin_host_body(type, value)))
    end

    def gist_opclasses_for(table, ix)
      ops = super
      deps = Array(ix[:opclass_deps]).dup
      ix[:cols].each_with_index do |ci, k|
        host = host_gist_column_type(index_key_type(table[:columns], ci))
        next unless host
        dep = deps.shift
        opclass = HostRegistry.current.gist_class(host.name, dep && dep[:name]) unless host == :missing
        ops[k] = { kind: :host, opclass: opclass, type: index_key_type(table[:columns], ci) }
      end
      ops
    end

    def gist_comp_leaf(op, v)
      return super unless op[:kind] == :host
      lane = v.is_a?(HostValue) ? v.lane : v
      lane = lane.is_a?(String) ? lane.b : key_body(op[:type], lane)
      opclass = op[:opclass]
      opclass&.leaf_key ? opclass.leaf_key.call(lane).b : lane.b
    end

    def gist_comp_union(op, a, b)
      return super unless op[:kind] == :host
      op[:opclass] ? op[:opclass].union.call(a, b).b : ''.b
    end

    def gist_encode_bound(ops, bound)
      return super if bound.is_a?(String) || ops.none? { |op| op[:kind] == :host }
      out = +''.b
      ops.each_index do |k|
        if ops[k][:kind] == :host
          out << length16(bound[k]) << bound[k]
        else
          out << super([ops[k]], [bound[k]])
        end
      end
      out
    end

    def gist_sortkey(ops, bound)
      return super if ops.none? { |op| op[:kind] == :host }
      ops.each_index.flat_map { |k| ops[k][:kind] == :host ? [bound[k]] : super([ops[k]], [bound[k]]) }
    end

    INT_KEY_WIDTHS = { 'i16' => 2, 'i32' => 4 }.freeze

    # A custom key's bytes (host-types.md §2.3), which key a value instead of its body, or nil.
    def host_custom_key(type, value)
      return value.key_type&.custom_key? && value.lane.is_a?(String) ? value.sort_key : nil if value.is_a?(HostValue)
      return unless value.is_a?(String) && type.is_a?(String)
      # Integrity and from-scratch rebuilds receive raw lane bytes and
      # the file's descriptor, while ordinary probes carry the SQL name.
      registered = HostRegistry.current.type(type.is_a?(HostStandIn) ? type.host[:name] : type)
      return unless registered&.custom_key?
      registered.key_of(value.b) if !type.is_a?(HostStandIn) || HostStorageValues.same_identity?(registered, type.host)
    end

    # A host element has GIN terms whatever its class; a host value only through an operator class.
    def gin_element_admitted?(elem) = host_codec_type(elem).is_a?(HostStandIn) || super

    def term_eligible?(type)
      stand_in = host_codec_type(type)
      stand_in.is_a?(HostStandIn) ? stand_in.end_with?('[]') : super
    end

    # A host element's term is its class's term (layout-classes.md §13.1).
    def gin_element_term(elem_type, element)
      type = host_codec_type(elem_type)
      return super unless type.is_a?(HostStandIn)
      key = host_custom_key(type, element)
      return enc_terminated(key.b.byteslice(0, FileFormat::GIN_JSONB_MAX_TERM_BYTES)) if key
      super(type, host_codec_value(type, element))
    end

    def key_body(type, value, collation = nil)
      if (key = host_custom_key(type, value))
        return super(host_codec_type(type), Bytea.new(key), collation)
      end
      type = host_codec_type(type)
      value = host_codec_value(type, value)
      # A probe outside an integer use's class (layout-classes.md §13.7 7i item 6): below the range
      # encodes before every key of the class, above it after every key.
      if type.is_a?(HostStandIn) && value.is_a?(Integer) && (width = INT_KEY_WIDTHS[type.to_s])
        limit = 1 << (8 * width - 1)
        return ''.b if value < -limit
        return ("\xFF".b * (width + 1)) if value >= limit
      end
      super(type, value, collation)
    end

    def scalar_ref(type, m = {})
      typmod = m.is_a?(Hash) ? m[:host] : nil
      if typmod.is_a?(Integer) && type.is_a?(String) && !type.is_a?(HostStandIn) && (stand_in = HostRegistry.current.stand_in(String.new(type), typmod))
        return super(stand_in, m)
      end
      super(host_codec_type(type), m)
    end

    # A composite's fields encode in the class of each field's use (its typmod's, for a class rule).
    def composite_fields(type)
      fields = super
      return fields if fields.nil? || HostRegistry.current.types.empty?
      mapped = fields.map { |field| host_codec_column(field) }
      mapped.each_with_index.any? { |field, i| !field.equal?(fields[i]) } ? mapped : fields
    end

    # A host-typed key element skips as its storage class's key (indexes.md §5.1).
    def skip_key_body(type, bytes, offset = 0, collation = nil, inverted = false)
      super(host_codec_type(type), bytes, offset, collation, inverted)
    end

    # A host-function dependency names its host types by their engine names.
    def read_host_deps(buf, pos)
      deps, pos = super
      name = ->(type) { type.is_a?(HostStandIn) ? HostSignatureName.new(type) : type }
      [deps.map { |dep| dep.merge(arg_types: dep[:arg_types].map(&name), result: name.call(dep[:result])) }, pos]
    end

    def leaf_columns(columns, pk) = super(columns.map { |column| host_codec_column(column) }, pk)
    def tree_fixed_key?(table) = super(index_columns?(table[:columns]) ? table : host_codec_table(table))
    def table_entries(table) = super(host_codec_table(table))
    def index_entry_key(table, ix, storage_key, row) = super(host_codec_table(table), ix, storage_key, row)
    def fixed_width(col) = super(col.is_a?(Hash) ? host_codec_column(col) : host_codec_type(col))
    def string_col?(c) = super(host_codec_column(c))
    def offset_col?(c) = super(host_codec_column(c))
    def bits_col?(c) = super(host_codec_column(c))
  end
  FileFormat.prepend(HostCodecTypes)

  module HostEngine
    def host_registry = @environment ? @environment.host : HostRegistry::EMPTY

    # A host aggregate in WHERE or ON is 42803 before any path (a streaming cursor included) would
    # evaluate it as a scalar call.
    def select(statement)
      if statement.is_a?(Hash) && !host_registry.aggregates.empty? &&
         [statement[:where], *(statement[:joins] || []).map { |join| join[:on] }].any? { |value| local_aggregate?(value) }
        raise Error.new('42803', 'aggregate functions are not allowed in this clause')
      end
      super
    end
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
      @host_prepared = nil
      HostRegistry.with_current(registry, self) { super }
    end

    # Storage work outside a statement (a commit's persist, an image) encodes host values through
    # this environment's registry.
    def with_host_registry(&block)
      registry = host_registry
      return yield if HostRegistry.current.equal?(registry)
      HostRegistry.with_current(registry, self, &block)
    end

    def persist = with_host_registry { super }
    # A cursor types its statement before it runs (cursors.rb): that typing sees the registry too.
    def cursor_metadata(statement) = with_host_registry { super }
    def to_image = with_host_registry { super }

    def validate_type(type, modifier = nil)
      base = type.is_a?(String) ? type.sub(/(\[\])+\z/, '') : type
      if (host = host_type(base))
        host_resolve_typmod(host, modifier) if modifier
        return
      end
      super
    end

    # --- type modifiers (host-types.md §2.5) ----------------------------------------------------------

    # The typmod of a use written H(m…): typmod_in's, checked, memoized on the modifier hash.
    def host_resolve_typmod(host, modifier)
      return nil if modifier.nil?
      raise Error.new('0A000', "a type modifier is not supported for type #{host.name}") unless host.typmod?
      return modifier[:host] if modifier.is_a?(Hash) && modifier.key?(:host)
      mods = modifier.is_a?(Hash) ? modifier[:args] || [modifier[:precision], modifier[:scale]].compact : Array(modifier).compact
      typmod = begin
        if mods.any? { |m| m.is_a?(String) } && !host.text_modifiers
          raise Error.new('42601', 'expected an integer type modifier')
        end
        host.typmod_in.call(host.text_modifiers ? mods.map(&:to_s) : mods)
      rescue Error
        raise
      rescue StandardError
        raise Error.new('22023', "invalid type modifier for type #{host.name}")
      end
      raise Error.new('22023', "invalid type modifier for type #{host.name}") unless typmod.is_a?(Integer)
      raise Error.new('22023', "typmod_in for type #{host.name} returned a negative typmod") if typmod.negative?
      host.use_class(typmod)
      modifier[:host] = typmod if modifier.is_a?(Hash) && !modifier.frozen?
      typmod
    end

    def host_column_typmod(column)
      return nil unless column.is_a?(Hash)
      mod = column[:type_mod] || column[:typmod]
      mod.is_a?(Hash) ? mod[:host] : nil
    end

    # The typmod an expression already has: a column declared with one, or a typmod coercion.
    def host_expression_typmod(expression, columns)
      return nil unless expression.is_a?(Expression)
      case expression.kind
      when :column then host_column_typmod(columns[expression.value]) if expression.value.is_a?(Integer)
      when :host_typmod then expression.extra[:typmod]
      end
    end

    # typmod_apply over a value (element-wise over an array), one operator_eval per call.
    def host_apply_typmod(value, host, typmod, explicit, type_name: nil)
      return nil if value.nil?
      if value.is_a?(ArrayValue)
        elements = value.map { |element| host_apply_typmod(element, host, typmod, explicit, type_name: type_name) }
        return ArrayValue.new(elements, element_type: value.element_type, dimensions: value.dimensions, lower_bounds: value.lower_bounds)
      end
      return value unless value.is_a?(HostValue)
      charge_checked
      lane = value.lane
      result = host.typmod_apply.call(lane.is_a?(String) ? lane.dup : lane, typmod, explicit)
      result = result.b if result.is_a?(String)
      cls, width = host.use_class(typmod)
      host.check_lane(result, cls, width, typmod_name: "#{host.name}#{host.typmod_text(typmod)}")
      host.check_lane(result) if cls == host.cls
      host.value(result)
    end

    # A query column's host typmod (host-types.md §2.5): a typmod coercion's, a column's, or the one
    # every arm of a set operation agrees on.
    def view_query_columns(query, *rest)
      columns = super
      return columns if host_registry.types.empty? || !query.is_a?(Hash)
      if %i[set_operation setop].include?(query[:kind]) && query[:left] && query[:right]
        left = view_query_columns(query[:left], *rest)
        right = view_query_columns(query[:right], *rest)
        return columns.each_with_index.map do |column, index|
          next column unless host_type(column[:type].to_s.sub(/(\[\])+\z/, ''))
          a, b = host_column_typmod(left[index]), host_column_typmod(right[index])
          a && a == b ? column.merge(type_mod: left[index][:type_mod]) : column.merge(type_mod: nil)
        end
      end
      columns.map do |column|
        mod = column[:type_mod]
        next column unless mod.is_a?(Hash) && !mod.key?(:host)
        host = host_type(column[:type].to_s.sub(/(\[\])+\z/, ''))
        next column unless host
        column.merge(type_mod: mod.merge(host: host_resolve_typmod(host, mod.dup)))
      end
    end

    # A probe of a class-rule use (layout-classes.md §13.7 7i item 6): a value the use's class holds
    # keeps its term; for an integer class an equality outside the range, a lower bound above it and
    # an upper bound below it are empty, a lower bound below it and an upper bound above it drop; for
    # bytes(n) an equality of another length is empty, and a bound of another length moves — shorter
    # to b ‖ 0x00… (inclusive below, exclusive above), longer to b[:n] (exclusive below, inclusive
    # above). Each keeps exactly the rows the value comparison keeps.
    def scan_term_bound(type, operator, value)
      return super unless value.is_a?(HostValue) && type.is_a?(HostTypmodName)
      stand_in = HostRegistry.current.stand_in(String.new(type), type.typmod)
      return super unless stand_in
      lower = %w[> >=].include?(operator)
      equality = operator == '='
      if (width = HostCodecTypes::INT_KEY_WIDTHS[stand_in.to_s]) && value.lane.is_a?(Integer)
        limit = 1 << (8 * width - 1)
        n = value.lane
        return super if n >= -limit && n < limit
        return :empty if equality
        above = n >= limit
        return lower ? (above ? :empty : :drop) : (above ? :drop : :empty)
      end
      width = stand_in.host[:width]
      lane = value.lane
      return super unless lane.is_a?(String) && width && stand_in.host[:cls] != TypeDirectory::CLASS_VARBYTES
      return super if lane.bytesize == width
      return :empty if equality
      if lane.bytesize < width
        [lower ? '>=' : '<', HostValue.new(value.type_name, lane + ("\x00".b * (width - lane.bytesize)), type: value.host_type)]
      else
        [lower ? '>' : '<=', HostValue.new(value.type_name, lane.byteslice(0, width), type: value.host_type)]
      end
    end

    # An integer-class host column interpolates within a histogram bucket as its built-in does
    # (statistics.md §6.2, layout-classes.md §13).
    def statistics_interpolating?(type)
      host = host_type(type.to_s)
      return super unless host
      %i[int decimal].include?(host.form)
    end

    def statistics_bucket_offset(type, low, value, high, scale)
      return super unless host_type(type)&.form == :decimal
      super('decimal', low, value, high, scale)
    end

    # A default is checked against the column's typmod when it is applied, not when it is recorded or
    # shown (PostgreSQL's typmod coercion).
    def record_default(column, node) = deferring_host_typmod { super }

    def introspection_default(column) = deferring_host_typmod { super }

    def deferring_host_typmod
      deferred, @host_typmod_deferred = @host_typmod_deferred, true
      yield
    ensure
      @host_typmod_deferred = deferred
    end

    def introspection_type(column)
      return super if column[:domain]
      base = column[:type].to_s.sub(/(\[\])+\z/, '')
      if (host = host_type(base))
        typmod = host_column_typmod(column)
        return column[:type] unless typmod
        return "#{host.name}#{host.typmod_text(typmod)}#{column[:type].to_s[base.length..]}"
      end
      super
    end

    # --- casts (host-types.md §5) ------------------------------------------------------------------

    STRING_TYPES = %w[text bpchar varchar unknown].freeze

    def compile(node, columns)
      return super unless node.is_a?(Hash)
      if node[:kind] == :cast && node[:adopted_literal]
        type = Types.normalize(node[:type])
        return Expression.new(kind: :literal, type: type, value: cast_value(node[:expr][:value], type, source_type: 'text'),
                              extra: { kind: :literal })
      end
      if node[:kind] == :quantified && (rebuilt = adopt_quantified_literals(node, columns))
        return super(rebuilt, columns)
      end
      return compile(search_case(node), columns) if node[:kind] == :case && node[:operand]
      node = resolve_case_conditions(node, columns) if node[:kind] == :case
      if UNIFYING_KINDS.include?(node[:kind]) && (rebuilt = compile_unifying(node, columns))
        return super(rebuilt, columns)
      end
      if node[:kind] == :cast && node[:type_mod] && Types.normalize(node[:type]).delete_suffix('[]') == 'uuid'
        raise Error.new('0A000', 'a type modifier is not supported for type uuid')
      end
      registry = host_registry
      return super if registry.empty?
      case node[:kind]
      when :quantified
        rebuilt = host_quantified_conversion(node, columns)
        return super(rebuilt, columns) if rebuilt
      when :cast
        return super if domain_type(node[:type].to_s.delete_suffix('[]'))
        resolved = compile_host_cast(node, columns)
        return resolved if resolved.is_a?(Expression)
        return super(resolved, columns)
      when :call
        if host_aggregate_name?(node[:name]) && Functions.aggregate_call?(node)
          return compile_host_aggregate(node, columns) { |call| super(call, columns) }
        end
        if Functions.aggregate_call?(node) && preloaded_aggregate?(node[:name]) && HostAggregateCalls::AGGREGATE_SLOTS.key?(node[:name])
          return compile_cast_aggregate(node, columns) { |call| super(call, columns) }
        end
        return host_builtin_slot_call(node, columns) { |call| super(call, columns) }
      when :unary
        op = node[:op].to_s
        candidates = registry.prefix_operators_for(op)
        return super if candidates.empty?
        arg = compile(node[:expr], columns)
        if op == '-' && !host_involved?(arg.type) && (unknown_operand?(arg) || arg.type == 'interval' || BUILTIN_CATEGORIES.dig(arg.type, 0) == 'N')
          return super(node.merge(expr: { kind: :resolved_expression, expression: arg }), columns)
        end
        return compile_bitwise_not(arg) if op == '~' && Types::INTEGER_BITS.key?(arg.type)
        binding = resolve_host_operator(op, arg)
        raise Error.new('42883', "operator does not exist: #{op} #{arg.type}") unless binding
        return build_host_call(binding, [arg], operator: op)
      when :binary
        op = node[:op].to_s.downcase
        # A row and a query of several columns compare field by field, not as two operands.
        return super if Subqueries::ROW_QUERY_OPERATORS.include?(op) && node[:left][:kind] == :row && node[:right][:kind] == :subquery
        return super unless host_text_operator?(op) || HostTypeRegistration::OVERLOADABLE_OPERATORS.include?(op) ||
                            COMPARISON_OPERATORS.include?(op) || !registry.operators_for(op).empty?
        left, right = compile(node[:left], columns), compile(node[:right], columns)
        if COMPARISON_OPERATORS.include?(op)
          converted = compile_host_comparison(op, left, right)
          return super(host_rebuilt_binary(node, *(converted || [left, right]), !converted.nil?), columns)
        end
        answer = rank_operators(op, left, right) do |converted|
          super(host_rebuilt_binary(node, *(converted || [left, right]), !converted.nil?), columns)
        end
        return answer unless answer.is_a?(HostBinding)
        return build_host_call(answer, [left, right], operator: op)
      end
      super
    end

    def host_cast_types(type)
      base = Types.normalize(type).to_s
      array = base.end_with?('[]')
      base = base.sub(/(\[\])+\z/, '')
      [base.sub(/\(.*\)\z/, ''), array]
    end

    # A built-in function's slot takes a host argument through its implicit registered cast to a
    # built-in type (host-types.md §5.2), tried after the call resolves no other way.
    SLOT_KEPT_KINDS = %i[literal null param star named_arg resolved_expression].freeze

    def host_builtin_slot_call(node, columns)
      implicit = host_registry.casts.values.select { |cast| cast.context == :implicit && host_type?(cast.source) && !host_type?(cast.target) }
      return yield(node) if implicit.empty? || !node[:args].is_a?(Array) || node[:star] || node[:over] ||
                      Functions.aggregate?(node[:name].to_s.downcase)
      # Each argument compiles once (nested calls stay linear); a host argument retries through its cast.
      compiled = node[:args].map do |arg|
        next arg[:expression] if arg.is_a?(Hash) && arg[:kind] == :resolved_expression
        next nil unless arg.is_a?(Hash) && !SLOT_KEPT_KINDS.include?(arg[:kind]) && !host_subquery?(arg)
        compile(arg, columns)
      end
      return yield(node) if compiled.none?
      resolved = node[:args].each_with_index.map { |arg, i| compiled[i] ? { kind: :resolved_expression, expression: compiled[i] } : arg }
      begin
        yield(node.merge(args: resolved))
      rescue Error => error
        raise unless error.sqlstate == '42883'
        converted = false
        args = resolved.each_with_index.map do |arg, i|
          candidates = compiled[i] ? implicit.select { |candidate| candidate.source == compiled[i].type } : []
          if candidates.length > 1
            slots = FunctionCatalog::SIGNATURES.fetch(node[:name], []).map { |signature| signature[0][i] }
            typed = candidates.select do |candidate|
              slots.include?(candidate.target) ||
                (%w[abs to_char].include?(node[:name]) && slots.include?(Functions.family(candidate.target)))
            end
            raise Error.new('42725', 'ambiguous implicit cast') if typed.length > 1
            raise error unless typed.length == 1
            candidates = typed
          end
          cast = candidates.first
          next arg unless cast
          converted = true
          { kind: :resolved_expression, expression: host_unify_conversion(compiled[i], cast.target) }
        end
        raise unless converted
        yield(node.merge(args: args))
      end
    end

    def host_subquery?(node)
      return false unless node.is_a?(Hash)
      return true if %i[subquery exists].include?(node[:kind]) || node[:query]
      node.each_value.any? { |value| value.is_a?(Hash) ? host_subquery?(value) : value.is_a?(Array) && value.any? { |v| host_subquery?(v) } }
    end

    def registered_cast(source, target)
      registry = host_registry
      return nil if registry.casts.empty?
      registry.cast(source, target)
    end

    # A cast with a host type on either side: an
    # Expression, or a node for the built-in resolution (its operand passed compiled when it holds a
    # subquery, which must not run twice).
    def compile_host_cast(node, columns)
      target_name, target_array = host_cast_types(node[:type])
      target_host = host_type(target_name)
      # ARRAY[]::T[] is the empty array: the cast supplies the element type (array.md §1).
      if target_array && node[:expr].is_a?(Hash) && empty_array_constructor?(node[:expr])
        node = node.merge(expr: { kind: :literal, type: 'text', value: '{}', untyped: true })
      end
      operand = compile(node[:expr], columns)
      fallback = node[:expr][:kind] == :cast || host_subquery_node?(node[:expr]) ? node.merge(expr: { kind: :resolved_expression, expression: operand }) : node
      source_name, source_array = host_cast_types(operand.type)
      source_host = host_type(source_name)
      if !target_host && !source_host && !registered_cast(source_name, target_name)
        return fallback
      end
      if target_host && node[:type_mod]
        typmod = host_resolve_typmod(target_host, node[:type_mod])
        if target_host.typmod_input && !target_array && string_constant?(operand)
          return Expression.new(kind: :literal, type: target_name, value: read_host_text(operand.value, target_host, typmod, false), extra: { kind: :literal })
        end
        if target_host.typmod_input && STRING_TYPES.include?(source_name) && !source_array
          return Expression.new(kind: :host_typmod_input, type: Types.normalize(node[:type]), value: target_host,
                                args: [operand], extra: { typmod: typmod, array: target_array })
        end
        inner = compile_host_cast(node.merge(type_mod: nil, expr: { kind: :resolved_expression, expression: operand }), columns)
        inner = compile(inner, columns) unless inner.is_a?(Expression)
        return inner if host_expression_typmod(inner, columns) == typmod
        return Expression.new(kind: :host_typmod, type: inner.type, value: target_host, args: [inner],
                              extra: { typmod: typmod, array: target_array })
      end
      target = target_array ? "#{target_name}[]" : target_name
      text_target = !target_array && %w[text bpchar varchar].include?(target_name)
      if source_array != target_array && !%w[unknown null].include?(operand.type)
        if target_host && !source_array && source_name == 'bpchar'
          raise Error.new('0A000', "casting type bpchar to #{target} is not supported")
        elsif target_host && !source_array && STRING_TYPES.include?(source_name)
          # text → H[]: the array input
        elsif source_array && text_target
          return Expression.new(kind: :cast, type: Types.normalize(node[:type]), args: [operand], extra: node)
        else
          raise Error.new('42846', "cannot cast type #{operand.type} to #{target}")
        end
      end
      if source_name == target_name
        return operand if operand.type == target
      end
      if (cast = registered_cast(source_name, target_name))
        converted = host_cast_expression(cast, operand, target, target_array, node)
        return converted if target_host || !node[:type_mod]
        # The cast's result is then cast to the modifier, as PostgreSQL's length coercion is (host-types.md §5.2).
        return node.merge(expr: { kind: :resolved_expression, expression: converted })
      end
      if target_host
        # A string constant is read here; a NULL of no type takes the target's without a cast.
        return host_constant(operand, target) if string_constant?(operand)
        if %w[unknown null].include?(operand.type) && operand.kind != :param
          return operand.kind == :literal ? Expression.new(kind: :literal, type: target, value: nil) : operand.dup.tap { |typed| typed.type = target }
        end
        unless STRING_TYPES.include?(source_name) || %w[unknown null].include?(operand.type)
          raise Error.new('42846', "cannot cast #{operand.type} to #{target}")
        end
        return Expression.new(kind: :cast, type: target, args: [operand], extra: node)
      end
      if text_target && target_name == 'bpchar'
        # The output is a text, and the padding a cast of that text.
        output = Expression.new(kind: :cast, type: 'text', args: [operand], extra: { kind: :cast, type: 'text', host_output: true })
        return node.merge(expr: { kind: :resolved_expression, expression: output })
      end
      if text_target || %w[text bpchar varchar].include?(target_name)
        return Expression.new(kind: :cast, type: Types.normalize(node[:type]), args: [operand], extra: node.merge(host_output: true))
      end
      raise Error.new('42846', "cannot cast type #{operand.type} to #{target}")
    end

    def string_constant?(expression)
      expression.kind == :literal && expression.value.is_a?(String) && (expression.extra&.dig(:untyped) || expression.type == 'unknown')
    end

    def host_cast_expression(cast, operand, target, array, node)
      @applied_casts&.push([cast.source, cast.target])
      Expression.new(kind: :host_cast, type: target, value: cast.function, args: [operand],
                     extra: { array: array, node: node, cast: cast })
    end

    def evaluate(expression, row, group = nil)
      case expression.kind
      when :host_cast
        function = expression.value
        unless expression.extra[:array]
          # A call of the cast's function: its cost is charged before its strict NULL check, as
          # any host call's is (extensibility.md §4.2), then a NULL operand yields NULL.
          charge_checked(function.cost) unless function.self_charged?
          value = evaluate(expression.args[0], row, group)
          return nil if value.nil?
          return bind_host_result(function, function.call_one(value))
        end
        # An element-wise array cast is a cast node (one operator_eval) calling the function per
        # present element (host-types.md §5.2); an implicit unifying conversion charges only the calls.
        charge_checked if expression.extra[:node]
        value = evaluate(expression.args[0], row, group)
        return nil if value.nil?
        if expression.extra[:array]
          return ArrayValue.new(value.map { |element| element.nil? ? nil : host_cast_call(function, element) },
                                element_type: expression.type.delete_suffix('[]'), dimensions: value.dimensions, lower_bounds: value.lower_bounds)
        end
        host_cast_call(function, value)
      when :host_call
        value = bind_host_result(expression.value, super)
        return value unless collatable_type?(expression.type)
        CollationRules.wrap(value, expression.instance_variable_get(:@native_collation))
      when :host_typmod_input
        charge_checked(2)
        text = evaluate(expression.args.first, row, group)
        return nil if text.nil?
        return read_host_text(text, expression.value, expression.extra[:typmod], expression.extra[:array])
      when :host_typmod
        host_apply_typmod(evaluate(expression.args[0], row, group), expression.value, expression.extra[:typmod], true)
      when :cast
        if expression.extra.is_a?(Hash) && (expression.extra[:host_argument] || expression.extra[:unify])
          return cast_value(evaluate(expression.args.first, row, group), expression.type, source_type: expression.args.first.type)
        end
        return super unless expression.extra.is_a?(Hash) && expression.extra[:host_output]
        # anynonarray || text renders the host value through its output, not a registered cast.
        value = evaluate(expression.args[0], row, group)
        if value.is_a?(ArrayValue)
          charge_checked
          return render_host_elements(value, expression)
        end
        if value.nil?
          charge_checked
          return nil
        end
        return super unless value.is_a?(HostValue)
        charge_checked
        explicit_modifier(render_value(value, expression.args.first.type, meter: true), expression.type, expression.extra[:type_mod])
      when :binary
        if Resolution::COMPARISONS.include?(expression.value) && expression.args.any? { |arg| host_scalar_type?(arg.type) }
          charge_checked
          left, right = expression.args.map { |arg| evaluate(arg, row, group) }
          scalar_work(expression.value, left, right)
          return Types.binary(expression.value, left, right, type: expression.type)
        end
        super
      else super
      end
    end

    # Each element's output, under the target's length.
    def render_host_elements(array, expression)
      target, source = expression.type.delete_suffix('[]'), expression.args.first.type.delete_suffix('[]')
      elements = array.map do |element|
        next if element.nil?
        explicit_modifier(cast_value(render_value(element, source, meter: true), target, source_type: 'text'), target, expression.extra[:type_mod])
      end
      ArrayValue.new(elements, element_type: target, dimensions: array.dimensions, lower_bounds: array.lower_bounds)
    end

    # The MIN/MAX fold over host values compares each input with the running extreme, metered as
    # GREATEST/LEAST meter theirs (cost.md "Aggregate folds").
    # --- host aggregates (extensibility.md §4.2.3) ------------------------------------------------------

    # Host ordered sets stream the sorted spool through the same transition
    # as resident groups. Other host aggregates use the evaluated path.
    def spill_aggregate_supported?(node)
      if host_aggregate_name?(node[:name])
        return node[:within_group] && host_registry.aggregates[node[:name]].any?(&:ordered_set?)
      end
      super
    end
    private :spill_aggregate_supported?

    def host_aggregate_name?(name)
      aggregates = host_registry.aggregates
      !aggregates.empty? && aggregates.key?(name.to_s.downcase)
    end

    # The spilling min/max fold charges a host comparison as the evaluated fold does.
    def minmax_fold_work(running, value)
      return super unless running.is_a?(HostValue) && value.is_a?(HostValue)
      scalar_work('<', running, value) unless value.lane.is_a?(Decimal)
    end

    def aggregate_state(expression, group = [])
      return host_aggregate_state(expression, group) if expression.extra.is_a?(Hash) && expression.extra[:host_aggregate]
      if %w[min max].include?(expression.value) && host_scalar_type?(expression.args.first.type)
        return extreme_state(expression.value) { |extreme, value| minmax_fold_work(extreme, value) }
      end
      super
    end

    # A host kernel's result bound to its declared type: a host type's value from a lane, a built-in
    # value as is (bytes as bytea, a string as text).
    def host_bind_lane(type, value)
      return nil if value.nil?
      host = host_type(type)
      if host
        return host.value(value.lane) if value.is_a?(HostValue)
        return host.value(value)
      end
      HostFunction.lane_result(type, value.is_a?(HostValue) ? value.lane : value)
    end

    def host_scalar_type?(type) = type.is_a?(String) && !type.end_with?('[]') && host_type?(type)

    # A comparison of two host values charges as a bytea pair (cost.md "varlen_compare",
    # host-types.md §10): varlen_compare × (W − 1) over the shorter body; IS [NOT] DISTINCT FROM none.
    def scalar_work(operator, left, right)
      if left.is_a?(HostValue) && right.is_a?(HostValue)
        # A decimal-class value is compared as the decimal it holds.
        return super(operator, left.lane, right.lane) if left.lane.is_a?(Decimal) && right.lane.is_a?(Decimal)
        return unless %w[= <> != < <= > >=].include?(operator)
        a, b = left.body, right.body
        return unless a && b
        # Only a varbytes value compares as bytea; a bytes(n) value is a fixed-width scalar (§10).
        return if [left, right].any? { |value| (cls = value.key_type&.cls) && cls != TypeDirectory::CLASS_VARBYTES }
        width = [a.bytesize, b.bytesize].min
        charge_checked(width - 1) if width > 1
        return
      end
      super
    end

    def decimal_work(operator, left, right)
      return super unless left.is_a?(HostValue) && right.is_a?(HostValue)
      super(operator, left.lane, right.lane)
    end

    def host_cast_call(function, value)
      charge_checked(function.cost) unless function.self_charged?
      bind_host_result(function, function.call_one(value))
    end

    # A kernel's result for a declared host type, bound to the registered type (host-types.md §3).
    def bind_host_result(function, value)
      return value if value.nil?
      host = host_type(function.result)
      return value unless host
      unless value.is_a?(HostValue) && value.type_name == host.name
        raise Error.new('22000', "host function #{function.name} returned #{Types.infer(value)}, expected #{host.name}")
      end
      return value if value.host_type.equal?(host)
      host.check_lane(value.lane)
      host.value(value.lane)
    end

    def expression_work(expression)
      if expression.is_a?(Expression) && expression.kind == :cast && expression.extra.is_a?(Hash) && expression.extra[:host_argument]
        return expression_work(expression.args.first)
      end
      return super unless expression.is_a?(Expression) && expression.kind == :host_cast
      expression.value.cost + expression_work(expression.args[0])
    end

    # EXPLAIN: a host operator keeps its spelling as a call, a registered cast is its function's
    # call (array_cast(…) element-wise), a host constant its quoted output (host-types.md §4).
    def plan_expression(expression)
      case expression.kind
      when :host_call
        if expression.extra.is_a?(Hash) && (op = expression.extra[:operator])
          args = expression.args.map { |argument| plan_expression(argument) }
          return args.size == 1 ? "(#{op} #{args.first})" : "(#{args.join(" #{op} ")})"
        end
      when :host_typmod
        inner = expression.args[0]
        inner = inner.args[0] if inner.kind == :cast && inner.extra.is_a?(Hash) && inner.extra[:host_identity]
        host = expression.value
        suffix = expression.extra[:array] ? '[]' : ''
        return "cast(#{plan_expression(inner)} as #{host.name}#{host.typmod_text(expression.extra[:typmod])}#{suffix})"
      when :host_cast
        inner = plan_expression(expression.args[0])
        return expression.extra[:array] ? "array_cast(#{inner})" : "#{expression.value.name}(#{inner})"
      when :literal
        value = expression.value
        if value.is_a?(HostValue) || (value.is_a?(ArrayValue) && host_involved?(expression.type.to_s))
          return plan_string(Types.format(value, expression.type))
        end
      end
      super
    end

    # --- host function and operator resolution (host-types.md §6.2, extensibility.md §4.2.2) ----------

    BUILTIN_CATEGORIES = {
      'i16' => ['N', false], 'i32' => ['N', false], 'i64' => ['N', false], 'decimal' => ['N', false],
      'f32' => ['N', false], 'f64' => ['N', true], 'boolean' => ['B', true], 'text' => ['S', true],
      'bpchar' => ['S', false], 'bytea' => ['U', false], 'uuid' => ['U', false], 'timestamp' => ['D', false],
      'timestamptz' => ['D', true], 'date' => ['D', false], 'time' => ['D', false], 'interval' => ['T', true],
      'json' => ['U', false], 'jsonb' => ['U', false], 'jsonpath' => ['U', false]
    }.freeze
    COMPARISON_OPERATORS = %w[= <> != < <= > >=].freeze

    def type_category(type)
      return ['A', false] if type.end_with?('[]')
      if (host = host_type(type))
        return [host.category, host.preferred]
      end
      return ['R', false] if Types::RANGES.key?(type)
      return ['P', false] if type == 'record'
      BUILTIN_CATEGORIES.fetch(type, ['U', false])
    end

    # EXCLUDE and its integrity check compare stored values with the same
    # registered overlap operator and strict NULL rule as a SQL predicate.
    def exclusion_match?(op, left, right)
      return false if left.nil? || right.nil?
      return Types.binary(op, left, right, type: 'boolean') == true unless op == '&&' && left.is_a?(HostValue)
      args = [left, right].map { |v| Expression.new(kind: :literal, type: v.type_name, value: v) }
      evaluate(build_host_call(resolve_host_operator(op, *args), args), []) == true
    end

    def host_text_operator?(op)
      op.include?('like') || op.include?('similar') || %w[~ ~* !~ !~* ~~ ~~* !~~ !~~*].include?(op)
    end

    OPERATOR_DECLINES = %w[42883 42804 42725 0A000].freeze
    # The symbols whose built-in rows the argument types choose among.
    RANKED_OPERATORS = %w[+ - * / % & | # << >>].freeze

    # The operator that a call's operands select, or nil (host-types.md §6.2). An operand of unknown
    # type is first read as the other's type, where an operator takes that pair as it is.
    def resolve_host_operator(symbol, *operands)
      prefix = operands.length == 1
      entries = prefix ? host_registry.prefix_operators_for(symbol) : host_registry.operators_for(symbol)
      return if entries.empty?
      arguments = operands.map { |operand| host_call_argument(operand) }
      return if !prefix && HostTypeRegistration::PREDICATE_OPERATORS.include?(symbol) && operands.none? { |operand| host_involved?(operand.type) }
      forms = HostCallForm.all(entries, operands.length, nil, false, host_registry.tiers)
      known = arguments.reject { |argument| argument.unknown? || argument.string? }
      same = forms.find { |form| form.slots == [known.first.type] * 2 } if !prefix && known.length == 1
      binding = select_host_call(symbol, same ? [same] : forms, arguments, operator: symbol)
      binding.literal = false if binding && same
      binding
    end

    # Ranks the host operators of a symbol with the built-in ones (builtin-registration.md D1). The
    # block resolves a built-in operator over the operands as written, or over converted ones. Answers
    # a HostBinding or what the block answered.
    def rank_operators(symbol, left, right, &builtin)
      unless [left, right].any? { |operand| host_involved?(operand.type) }
        return yield(nil) if host_registry.operators_for(symbol).empty?
        return rank_plain_operators(symbol, left, right, &builtin)
      end
      host = resolve_host_operator(symbol, left, right)
      return host if host && host.score.zero? && !host.literal
      begin
        answer, cost = builtin_over_host_operands(symbol, left, right, &builtin)
      rescue Error => error
        raise unless OPERATOR_DECLINES.include?(error.sqlstate)
        return host if host
        raise Error.new('42883', "operator does not exist: #{left.type} #{symbol} #{right.type}")
      end
      host && !host.literal && host.score < cost ? host : answer
    end

    def rank_plain_operators(symbol, left, right)
      begin
        # A generic operator has no built-in rows.
        unless FunctionCatalog::OPERATOR_SLOTS.key?(symbol) || HostTypeRegistration::OVERLOADABLE_OPERATORS.include?(symbol) || host_text_operator?(symbol)
          raise Error.new('42883', "operator does not exist: #{left.type} #{symbol} #{right.type}")
        end
        answer = yield(nil)
      rescue Error => error
        raise unless OPERATOR_DECLINES.include?(error.sqlstate)
        host = resolve_host_operator(symbol, left, right) or raise
        return host
      end
      cost = builtin_operator_cost(symbol, left, right)
      return answer if cost.zero?
      host = begin
        resolve_host_operator(symbol, left, right)
      rescue Error
        nil
      end
      host && !host.literal && host.score < cost ? host : answer
    end

    # What the built-in rows of a symbol cost its operands (arg-coercion.md §4).
    def builtin_operator_cost(symbol, *operands)
      return 0 unless RANKED_OPERATORS.include?(symbol)
      sources = operands.map { |operand| host_call_argument(operand) }
      costs = (FunctionCatalog::OPERATOR_SLOTS[symbol] || []).select { |slots| slots.length == operands.length }.filter_map do |slots|
        slots.each_with_index.sum do |slot, index|
          source = sources[index]
          next 0 if source.unknown? || source.string? || ArgCoercion.slot_matches?(slot, source.type)
          found = ArgCoercion.cheapest(source.source) { |to| Functions.family(to) == slot } or break
          found.first
        end
      end
      costs.min || 0
    end

    # The built-in operators over operands of which one is a host value: as written, where the
    # operator takes any array or renders the value (host-types.md §4), then with each host operand
    # converted by its one implicit cast into the operator's families (§5.2).
    def builtin_over_host_operands(symbol, left, right)
      if symbol == '||' && host_text_concatenable?(left, right)
        return [yield(host_text_concatenation(left, right)), 0]
      end
      declined = nil
      if %w[@> <@ && ||].include?(symbol) && [left, right].any? { |operand| operand.type.end_with?('[]') }
        begin
          return [yield(adopt_array_operands(left, right)), 0]
        rescue Error => error
          raise unless OPERATOR_DECLINES.include?(error.sqlstate) || error.sqlstate == '22P02'
          declined = error
        end
      end
      cost = 0
      converted = [left, right].each_with_index.map do |operand, index|
        cast = builtin_family_cast(operand.type, symbol, index) or next operand
        cost += cast.cost
        host_cast_expression(cast, operand, cast.target, false, nil)
      end
      declined ||= Error.new('42883', "operator does not exist: #{left.type} #{symbol} #{right.type}")
      raise declined if cost.zero?
      begin
        return [yield(host_text_concatenation(*converted)), cost] if symbol == '||' && host_text_concatenable?(*converted)
        [yield(converted), cost + builtin_operator_cost(symbol, *converted)]
      rescue Error => error
        raise unless OPERATOR_DECLINES.include?(error.sqlstate)
        raise declined
      end
    end

    def adopt_array_operands(left, right)
      return [left, host_constant(right, left.type)] if left.type.end_with?('[]') && host_call_argument(right).string?
      return [host_constant(left, right.type), right] if right.type.end_with?('[]') && host_call_argument(left).string?
      elements = [left, right].map { |operand| operand.type.sub(/(\[\])+\z/, '') }.reject { |type| %w[unknown null].include?(type) }
      if elements.uniq.length > 1
        raise Error.new('42883', "operator does not exist: #{left.type} and #{right.type} are not an array and a compatible element or array")
      end
      [left, right]
    end

    # The key side of the JSON operators, whose rows the catalog does not hold.
    JSON_KEY_SLOTS = { '?' => [%w[jsonb text]], '->' => [%w[jsonb text], %w[jsonb integer]], '->>' => [%w[jsonb text], %w[jsonb integer]] }.freeze

    def builtin_family_cast(type, symbol, index)
      return unless host_type?(type)
      rows = (FunctionCatalog::OPERATOR_SLOTS[symbol] || JSON_KEY_SLOTS[symbol] || []).select { |slots| slots.length == 2 }
      families = rows.empty? && host_text_operator?(symbol) ? ['text'] : rows.map { |slots| slots[index] }
      casts = host_registry.casts.values.select do |cast|
        cast.context == :implicit && cast.source == type && !host_type?(cast.target) && families.include?(Functions.family(cast.target))
      end
      casts.first if casts.length == 1
    end

    # The opclass of a GiST key column of a host type registered with one (host-types.md §7).
    def host_gist_opclass_of(type)
      host = host_type(type.to_s)
      host&.gist
    end

    def gist_equality_class?(type) = super && host_gist_opclass_of(type).nil?

    # A host GiST bound (host-types.md §7.2): `col SYMBOL q`, resolved to a host operator the opclass
    # lists with `col` its uncast left operand and `q` a constant or parameter.
    # The other direction requires a registered commutator on the swapped types.
    def host_gist_term(term, key, opclass)
      if term.kind == :binary && term.value == '=' && opclass.operators.include?(['=', key.type])
        a, b = term.args
        a, b = b, a if same_key_expression?(key, b)
        return ['=', b] if same_key_expression?(key, a) && gist_operand?(b)
      end
      return nil unless term.kind == :host_call && term.value.strict && term.value.volatility != :volatile
      if (positions = opclass.predicates[term.value.name])
        positions.sort.each do |position|
          next unless same_key_expression?(key, term.args[position])
          probes = term.args.each_with_index.filter_map { |e, i| e unless i == position }
          next unless probes.all? { |e| predicate_operand?(e) }
          return [term.value.name, probes.size == 1 ? probes.first : Expression.new(kind: :gist_probe, type: 'record', args: probes)]
        end
      end
      return nil unless (symbol = term.extra&.dig(:operator))
      left, right = term.args
      return nil unless left && right
      if same_key_expression?(key, right) && gist_operand?(left)
        symbol = term.extra[:commutator]
        return nil unless symbol && host_registry.operators_for(symbol).any? { |op| op.left == right.type && op.right == left.type }
        left, right = right, left
      end
      return nil unless same_key_expression?(key, left) && gist_operand?(right)
      return nil unless opclass.operators.include?([symbol, right.type])
      [symbol, right]
    end

    # The other arguments of a registered predicate are literals, parameters or
    # columns of an earlier relation (gist.md §6.1).
    def predicate_operand?(expression)
      expression = expression.args.first while %i[collate host_conversion].include?(expression.kind)
      %i[literal param].include?(expression.kind) || sibling_column?(expression)
    end

    def host_text_concatenable?(left, right)
      text = ->(operand) { %w[text bpchar].include?(operand.type) || unknown_operand?(operand) }
      scalar_host = ->(operand) { !operand.type.end_with?('[]') && host_type?(operand.type) }
      scalar_host.call(left) && text.call(right) || scalar_host.call(right) && text.call(left)
    end

    def host_text_concatenation(left, right)
      [left, right].map do |operand|
        next operand unless host_type?(operand.type)
        Expression.new(kind: :cast, type: 'text', args: [operand], extra: { kind: :cast, type: 'text', host_output: true })
      end
    end

    # The binary node handed on to the built-in resolution: an operand holding a subquery is passed
    # compiled (compiling it again would run it twice); any other is recompiled from its node.
    def host_rebuilt_binary(node, left, right, converted)
      changes = {}
      changes[:left] = { kind: :resolved_expression, expression: left } if converted || host_resolve_operand?(node[:left])
      changes[:right] = { kind: :resolved_expression, expression: right } if converted || host_resolve_operand?(node[:right])
      changes.empty? ? node : node.merge(changes)
    end

    # An operand compiles once: anything but a leaf passes on resolved, so nesting stays linear.
    def host_resolve_operand?(node)
      node.is_a?(Hash) && !SLOT_KEPT_KINDS.include?(node[:kind]) && !%i[column outer].include?(node[:kind])
    end

    def host_subquery_node?(node)
      case node
      when Hash
        return true if %i[subquery exists array_query in_query quantified].include?(node[:kind]) || node[:query]
        node.each_value.any? { |value| host_subquery_node?(value) }
      when Array then node.any? { |value| host_subquery_node?(value) }
      else false
      end
    end

    # An operand of no type of its own: a NULL, a parameter, or a bare string constant.
    def unknown_operand?(operand) = host_call_argument(operand).then { |argument| argument.unknown? || argument.string? }

    def builtin_operator_symbol?(op) = %w[<< >> && @> <@ &< &> -|- + - * / % || & | #].include?(op)

    def compile_host_comparison(op, left, right)
      lt, rt = left.type, right.type
      return nil if lt == rt
      left_host, right_host = host_type(lt), host_type(rt)
      return nil unless left_host || right_host
      return nil if %w[unknown null].include?(lt) || %w[unknown null].include?(rt)
      if [left, right].any? { |operand| host_call_argument(operand).string? }
        host, literal = left_host ? [left_host, right] : [right_host, left]
        if host.session_read&.call(literal.value.to_s)
          literal.extra = literal.extra.merge(session_input: true)
          literal.value = host.parse(literal.value)
          literal.type = host.name
          return [left, right]
        end
        return nil
      end
      to_right = registered_cast(lt, rt)
      to_left = registered_cast(rt, lt)
      to_right = nil unless to_right&.context == :implicit
      to_left = nil unless to_left&.context == :implicit
      if to_right && !to_left
        left = host_cast_expression(to_right, left, rt, false, nil)
      elsif to_left && !to_right
        right = host_cast_expression(to_left, right, lt, false, nil)
      else
        name = left_host ? lt : rt
        raise Error.new('42883', "cannot compare a #{name} value with a non-#{name} value")
      end
      [left, right]
    end

    # --- unification (host-types.md §5.3) ------------------------------------------------------------

    UNIFYING_KINDS = %i[call case array].freeze
    UNIFYING_CALLS = %w[coalesce greatest least].freeze
    ADOPTING_CATEGORIES = %w[U D T].freeze

    def untyped_string_node?(node)
      Types.untyped_string?(node)
    end

    def null_node?(node) = node.is_a?(Hash) && node[:kind] == :literal && node[:value].nil? && %w[null unknown].include?(node[:type].to_s)

    def host_involved?(type)
      return false if host_registry.types.empty? || !type.is_a?(String)
      host_type?(type.sub(/(\[\])+\z/, ''))
    end

    # A common type a bare string literal is read as (rather than staying text).
    def literal_adopting?(type)
      return false if type.nil? || %w[unknown null text].include?(type)
      return true if type.end_with?('[]') || Types::RANGES.key?(type) || host_involved?(type)
      ADOPTING_CATEGORIES.include?(BUILTIN_CATEGORIES.fetch(type, ['N'])[0])
    end

    def unify_form(node)
      case node[:kind]
      when :call then node[:name].to_s.upcase
      when :case then 'CASE/WHEN'
      else 'ARRAY'
      end
    end

    # The inputs of a unifying form as [nodes, rebuild] — rebuild takes the replacement nodes.
    def unify_inputs(node)
      case node[:kind]
      when :call
        name = node[:name].to_s.downcase
        return nil unless UNIFYING_CALLS.include?(name) && !node[:over] && !node[:filter] && node[:args].is_a?(Array)
        [node[:args], ->(nodes) { node.merge(args: nodes) }]
      when :case
        branches = node[:branches]
        values = branches.map { |branch| branch.is_a?(Array) ? branch[1] : branch[:then] }
        inputs = values + [node[:else]].compact
        rebuild = lambda do |nodes|
          new_branches = branches.each_with_index.map do |branch, index|
            branch.is_a?(Array) ? [branch[0], nodes[index]] : branch.merge(then: nodes[index])
          end
          node.merge(branches: new_branches, else: node[:else] ? nodes[branches.length] : nil)
        end
        [inputs, rebuild]
      when :array
        args = node[:args] || node[:elements]
        return nil unless args.is_a?(Array) && !args.empty?
        [args, ->(nodes) { node.merge(args: nodes, elements: nil).compact }]
      end
    end

    def compile_unifying(node, columns)
      inputs, rebuild = unify_inputs(node)
      return nil unless inputs
      literal = inputs.any? { |input| untyped_string_node?(input) }
      return nil if !literal && host_registry.types.empty?
      compiled = inputs.map { |input| compile(input, columns) }
      typed = inputs.each_index.reject { |index| untyped_string_node?(inputs[index]) || %w[unknown null].include?(compiled[index].type) }
      types = typed.map { |index| compiled[index].type }
      return super_resolved(rebuild, compiled) if types.empty?
      form = unify_form(node)
      target = if types.any? { |type| host_involved?(type) }
                 host_select_common_type(form, types)
               else
                 begin
                   types.reduce { |a, b| common_type(a, b) }
                 rescue Error
                   nil
                 end
               end
      return super_resolved(rebuild, compiled) unless target
      if literal && literal_adopting?(target)
        inputs.each_index do |index|
          next unless untyped_string_node?(inputs[index])
          compiled[index] = Expression.new(kind: :literal, type: target, value: cast_value(inputs[index][:value], target, source_type: 'text'),
                                           extra: { kind: :literal })
        end
      end
      if host_involved?(target) || types.any? { |type| host_involved?(type) }
        typed.each do |index|
          expression = compiled[index]
          next if expression.type == target
          compiled[index] = host_unify_conversion(expression, target)
        end
      end
      super_resolved(rebuild, compiled)
    end

    def super_resolved(rebuild, compiled)
      rebuild.call(compiled.map { |expression| { kind: :resolved_expression, expression: expression } })
    end

    def host_unify_conversion(expression, target)
      source_name, source_array = host_cast_types(expression.type)
      target_name, target_array = host_cast_types(target)
      return expression if source_name == target_name
      cast = registered_cast(source_name, target_name)
      raise Error.new('42846', "could not convert type #{expression.type} to #{target}") unless cast
      host_cast_expression(cast, expression, target, target_array && source_array, nil)
    end

    def host_type_category(type)
      return ['A', false] if type.end_with?('[]')
      type_category(type)
    end

    # PostgreSQL's select_common_type over the implicit casts.
    def host_select_common_type(form, types)
      candidate = types.first
      types.drop(1).each do |type|
        next if type == candidate
        if host_type_category(type)[0] != host_type_category(candidate)[0]
          raise Error.new('42804', "#{form} types #{candidate} and #{type} cannot be matched")
        end
        if !host_type_category(candidate)[1] && implicitly_reaches?(candidate, type) && !implicitly_reaches?(type, candidate)
          candidate = type
        end
      end
      types.each do |type|
        next if type == candidate || implicitly_reaches?(type, candidate)
        raise Error.new('42846', "#{form} could not convert type #{type} to #{candidate}")
      end
      candidate
    end

    def implicitly_reaches?(source, target)
      return true if source == target
      source_array, target_array = source.end_with?('[]'), target.end_with?('[]')
      return false if source_array != target_array
      return implicitly_reaches?(source[0...-2], target[0...-2]) if source_array
      cast = registered_cast(source, target)
      return cast.context == :implicit if cast
      return false if host_type?(source) || host_type?(target)
      Types.promote(source, target) == target
    rescue Error
      false
    end

    def common_type(left, right)
      return super unless host_involved?(left.to_s) || host_involved?(right.to_s)
      return right if %w[unknown null].include?(left)
      return left if %w[unknown null].include?(right) || left == right
      host_select_common_type('UNION', [left, right])
    end

    # An implicit conversion of a value to a host type (a set-operation column, a recursive term).
    def timezone_type?(type)
      host_type(type)&.session_read || super
    end

    def type_contains_timestamptz?(type, seen = {})
      host_type(type)&.codec == 'timestamptz_io' || super
    end

    def validate_index_dependencies(expression)
      reject_index_dependency if expression.kind == :literal && expression.extra&.dig(:session_input)
      if expression.kind == :cast && expression.type == 'text' && expression.args.first.kind == :row
        reject_index_dependency if json_zoned_argument?(expression.args.first)
      end
      if expression.kind == :cast && (read = host_type(expression.type)&.session_read)
        source = expression.args.first
        reject_index_dependency if source.type == 'text' && (source.kind != :literal || source.value && read.call(source.value))
      end
      super
    end

    def render_value(value, type = nil, meter: false)
      if value.is_a?(HostValue) && value.host_type&.codec == 'timestamptz_io'
        return render_value(Types.from_storage_value('timestamptz', value.lane), 'timestamptz', meter: meter)
      end
      super
    end

    def cast_value(value, type, source_type: nil)
      if type == 'text' && value.is_a?(HostValue) && value.host_type&.codec == 'timestamptz_io'
        return render_value(value, source_type, meter: true)
      end
      if (value.is_a?(HostValue) || value.is_a?(ArrayValue)) && (host_involved?(type.to_s) || value.is_a?(HostValue) && registered_cast(value.type_name, type.to_s))
        converted = host_convert_value(value, type)
        return converted unless converted.equal?(NOT_CONVERTED)
      end
      super
    rescue Error => error
      error.subject = value if value.is_a?(String)
      raise
    end

    NOT_CONVERTED = Object.new.freeze

    def host_convert_value(value, type)
      target_name, = host_cast_types(type)
      if value.is_a?(ArrayValue)
        return NOT_CONVERTED unless type.end_with?('[]')
        return host_array_from_text(value, host_type(target_name)) if host_type(target_name) && value.any? { |element| element.is_a?(String) }
        return value unless value.any? { |element| element.is_a?(HostValue) && element.type_name != target_name }
        elements = value.map { |element| element.is_a?(HostValue) ? host_convert_scalar(element, target_name) : element }
        return ArrayValue.new(elements, element_type: target_name, dimensions: value.dimensions, lower_bounds: value.lower_bounds)
      end
      return NOT_CONVERTED if type.end_with?('[]')
      host_convert_scalar(value, target_name)
    end

    def host_convert_scalar(value, target_name)
      return value if value.type_name == target_name
      cast = registered_cast(value.type_name, target_name)
      raise Error.new('42846', "cannot cast type #{value.type_name} to #{target_name}") unless cast
      host_cast_call(cast.function, value)
    end

    # --- a bare string literal of a set-operation arm (host-types.md §5.3 step 1) --------------------

    def select_set(stmt)
      super(adopt_set_literals(stmt))
    end

    def adopt_recursive_literals(cte)
      body = cte[:query]
      if body.is_a?(Hash) && plain_select?(body[:right]) && body[:right][:columns].any? { |item| untyped_string_node?(item[:expr]) }
        anchor = static_arm_types(body[:left])
        if anchor
          return cte.merge(query: body.merge(right: adopt_arm_literals(body[:right], anchor)))
        end
      end
      cte
    end

    # `x op ANY (ARRAY['…', …])`: the constructor's bare literals take x's adopting type.
    # x op ANY/ALL (array) of a host type and a built-in one: the implicit registered cast in one
    # direction converts the scalar or the array (element-wise), as a comparison does (§5.2).
    def host_quantified_conversion(node, columns)
      return nil if host_registry.casts.empty? || !node[:right].is_a?(Hash) || node[:right][:query] || node[:right][:kind] == :subquery
      return nil if host_subquery_node?(node[:left]) || host_subquery_node?(node[:right])
      left, right = compile(node[:left], columns), compile(node[:right], columns)
      return nil unless right.type.to_s.end_with?('[]')
      element = right.type.to_s[0...-2]
      return nil if element == left.type || !(host_involved?(element) || host_involved?(left.type))
      if (cast = registered_cast(element, left.type)) && cast.context == :implicit
        right = host_cast_expression(cast, right, "#{left.type}[]", true, node)
      elsif (cast = registered_cast(left.type, element)) && cast.context == :implicit
        left = host_unify_conversion(left, element)
      elsif host_type?(element) && string_constant?(left)
        left = host_constant(left, element)
      else
        return nil
      end
      node.merge(left: { kind: :resolved_expression, expression: left }, right: { kind: :resolved_expression, expression: right })
    end

    # CASE x WHEN 'lit': a bare string literal compared with a host operand reads as the operand's type.
    # `CASE x WHEN v` tests `x = v`, each tested branch evaluating x again (cost.md §3).
    # The conditions resolve before the results take a common type.
    def resolve_case_conditions(node, columns)
      branches = node[:branches].map do |branch|
        condition, value = branch.is_a?(Array) ? branch : [branch[:when], branch[:then]]
        next [condition, value] if condition[:kind] == :resolved_expression
        test = compile(condition, columns)
        unless %w[boolean null unknown].include?(test.type)
          raise boolean_argument_error(condition, columns, "argument of CASE/WHEN must be type boolean, not type #{test.type}")
        end
        [{ kind: :resolved_expression, expression: test }, value]
      end
      node.merge(branches: branches)
    end

    def search_case(node)
      whens = SourcePosition.part(node, :whens)
      branches = node[:branches].each_with_index.map do |branch, index|
        condition, value = branch.is_a?(Array) ? branch : [branch[:when], branch[:then]]
        [SourcePosition.mark({ kind: :binary, op: '=', left: node[:operand], right: condition }, whens&.[](index)), value]
      end
      node.merge(operand: nil, branches: branches)
    end

    def adopt_quantified_literals(node, columns)
      array = node[:right]
      return nil unless array.is_a?(Hash) && array[:kind] == :array && array[:args].is_a?(Array) && !array[:args].empty?
      elements = array[:args]
      return nil unless elements.any? { |element| untyped_string_node?(element) }
      return nil unless elements.all? { |element| untyped_string_node?(element) || null_node?(element) }
      return nil if host_subquery_node?(node[:left])
      type = compile(node[:left], columns).type
      return nil unless literal_adopting?(type) && !type.end_with?('[]') && !Types::RANGES.key?(type)
      adopted = elements.map do |element|
        untyped_string_node?(element) ? SourcePosition.keep(element, { kind: :cast, expr: element, type: type, type_mod: nil, adopted_literal: true }) : element
      end
      node.merge(right: array.merge(args: adopted))
    end

    def plain_select?(arm) =arm.is_a?(Hash) && arm[:kind] == :select && arm[:columns].is_a?(Array)

    def static_arm_types(arm)
      view_query_columns(arm, nil, @outer.flat_map(&:first)).map { |column| column[:type] }
    rescue Error, StandardError
      nil
    end

    def adopt_set_literals(stmt)
      left, right = stmt[:left], stmt[:right]
      left_literal = plain_select?(left) && left[:columns].any? { |item| untyped_string_node?(item[:expr]) }
      right_literal = plain_select?(right) && right[:columns].any? { |item| untyped_string_node?(item[:expr]) }
      return stmt unless left_literal || right_literal
      if right_literal && (types = static_arm_types(left))
        stmt = stmt.merge(right: adopt_arm_literals(right, types))
      end
      if left_literal && (types = static_arm_types(right))
        stmt = stmt.merge(left: adopt_arm_literals(left, types))
      end
      stmt
    end

    def adopt_arm_literals(arm, types)
      columns = arm[:columns].each_with_index.map do |item, index|
        type = types[index]
        next item unless untyped_string_node?(item[:expr]) && literal_adopting?(type)
        cast_value(item[:expr][:value], type, source_type: 'text')
        item.merge(expr: SourcePosition.keep(item[:expr], { kind: :cast, expr: item[:expr], type: type, type_mod: nil, adopted_literal: true }))
      rescue Error => error
        raise place_value_error(error, item[:expr])
      end
      arm.merge(columns: columns)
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
      return export_unregistered_column(column, composite) { |plain| super(plain, composite: composite) } if !host && column[:host_storage]
      return super unless host
      stand_in = HostStandIn.for_type(host, host_typmod_of(column), array: array)
      constant = !array && !composite && !column[:generated] && !column[:identity] && host_constant_default(column)
      exported = constant ? column.merge(default: nil) : column
      result = super(exported.merge(type: stand_in, type_mod: nil, typmod: nil), composite: composite)
      result[:type] = stand_in
      result[:host] = stand_in.host
      result.merge!(stand_in.storage_modifier)
      if constant
        # A constant default is written in its class's value codec (format.md v70, host-types.md §8).
        value = constant[0]
        result[:default] = value.nil? ? nil : HostStandIn.to_storage(stand_in, value)
        result[:default_expr] = nil
      end
      result
    end

    # A column whose host type is not registered is written back as it was read (host-types.md §2.3).
    def export_unregistered_column(column, composite)
      stand_in = column[:host_storage]
      constant = column[:host_default]
      result = yield column.merge(type: stand_in, type_mod: nil, typmod: nil, default: constant ? nil : column[:default])
      result.merge!(type: stand_in, host: stand_in.host, **stand_in.storage_modifier)
      result[:default] = constant[0] if constant
      result
    end

    # [value] of a host column's constant default (a bare literal, or the value one was read
    # as from the file), or nil when the default is an expression.
    def host_constant_default(column)
      literal = column[:default]
      return nil unless literal.is_a?(Hash) && literal[:kind] == :literal
      return [nil] if literal[:value].nil?
      return nil unless literal[:value].is_a?(String) || literal[:value].is_a?(HostValue)
      host = host_type(column[:type])
      typmod = host_column_typmod(column)
      # The typmod applies when the default is stored in a row, and the value need not fit the class a
      # class rule gives the use, so that use keeps the expression (host-types.md §8).
      return nil if typmod && host.class_rule
      value = if literal[:value].is_a?(HostValue)
                literal[:value]
              elsif typmod && host.typmod_input
                read_host_text(literal[:value], host, typmod, false)
              else
                cast_value(literal[:value], column[:type], source_type: 'text')
              end
      [value]
    rescue Error
      nil
    end

    # A domain over a host type persists its base as the host type's reference, with the base's typmod
    # (format.md type directory, host-types.md §8).
    def domain_storage_list
      super.map do |entry|
        base = entry[:base].to_s
        array = base.end_with?('[]')
        host = host_type(array ? base[0...-2] : base)
        domain = @domains[entry[:name]]
        # A domain over a type that is not registered is written back as it was read (host-types.md §2.3).
        next domain[:host_storage] ? entry.merge(base: domain[:host_storage]) : entry unless host
        mod = domain[:base_mod]
        typmod = mod.is_a?(Hash) ? mod[:host] : nil
        entry.merge(base: HostStandIn.for_type(host, typmod, array: array))
      end
    end

    def import_domains(entries)
      typmods = {}
      mapped = entries.map do |entry|
        base = entry[:base]
        next entry unless base.is_a?(HostStandIn)
        name = base.end_with?('[]') ? "#{base.host[:name]}[]" : base.host[:name]
        typmods[entry[:name]] = base.host[:typmod]
        entry.merge(base: name)
      end
      result = super(mapped)
      entries.each { |entry| @domains[entry[:name]][:host_storage] = entry[:base] if entry[:base].is_a?(HostStandIn) }
      typmods.each do |name, typmod|
        next unless typmod && (domain = @domains[name])
        mod = { precision: nil, scale: nil, host: typmod }
        domain[:base_mod] = mod
        domain[:type_mod] = mod if domain[:base] == domain[:type]
      end
      result
    end

    def attach_storage(storage = nil, **options)
      HostRegistry.with_current(host_registry, self) { super }
    end

    def import_storage(state)
      HostRegistry.with_current(host_registry, self) do
        super
      end
    end

    def import_column(column)
      type = column[:type]
      return super unless type.is_a?(HostStandIn)
      host = type.host
      result = super
      result[:type] = type.end_with?('[]') ? "#{host[:name]}[]" : host[:name]
      result[:type_mod] = host[:typmod] ? { precision: nil, scale: nil, host: host[:typmod] } : nil
      # A class-rule column keys in the class of its use, as at CREATE TABLE (host_tag_typmod_columns),
      # before any key metadata is built from the imported columns.
      if host[:typmod] && (registered = host_type(host[:name])) && registered.class_rule
        result[:type] = HostTypmodName.new(result[:type], host[:typmod])
      end
      # A constant default decoded from value-codec bytes is a literal of the host type, not its stand-in.
      default = result[:default]
      if default.is_a?(Hash) && default[:kind] == :literal && default[:type].equal?(type)
        result[:default] = default.merge(type: type.end_with?('[]') ? "#{host[:name]}[]" : host[:name])
      end
      result[:host_storage] = type
      result[:host_default] = [column[:default]] if column.key?(:default) && column[:default] != :none
      result
    end

    # Two host operands reconciled by an implicit cast: the converted operand is wrapped in its cast
    # where it is a real expression (a pseudo element or subquery column converts at comparison).
    def validate_comparison(left, right)
      lt, rt = left.type.to_s, right.type.to_s
      if lt != rt && !host_registry.casts.empty? && (host_type?(lt) || host_type?(rt))
        unless %w[unknown null].include?(lt) || %w[unknown null].include?(rt)
          forward = registered_cast(lt, rt)
          backward = registered_cast(rt, lt)
          forward = nil unless forward&.context == :implicit
          backward = nil unless backward&.context == :implicit
          if forward && !backward
            wrap_host_cast_in_place(left, forward, rt)
          elsif backward && !forward
            wrap_host_cast_in_place(right, backward, lt)
          else
            name = host_type?(lt) ? lt : rt
            raise Error.new('42883', "cannot compare a #{name} value with a non-#{name} value")
          end
          return
        end
      end
      super
    end

    def ensure_comparable_type(type, seen = {})
      if (host = host_type(type)) && !host.comparable?
        raise Error.new('42883', "operator does not exist: #{type} is not comparable", subject: type)
      end
      super
    end
    public :ensure_comparable_type

    # A row's fields take no implicit cast (host-types.md §5.2).
    def validate_row_field(left, right)
      lt, rt = left.type.to_s, right.type.to_s
      if lt != rt && !%w[unknown null].intersect?([lt, rt]) && (host_type?(lt) || host_type?(rt))
        raise Error.new('42883', "operator does not exist: #{lt} = #{rt}")
      end
      super
    end

    def membership_cast(fields, columns, row_value)
      return super if row_value

      field, column = fields.first, columns.first
      return super if field.type == column[:type] || !host_involved?(field.type) && !host_involved?(column[:type])
      cast = registered_cast(column[:type], field.type)
      cast if cast&.context == :implicit
    end

    # Every value converts before one is compared, and the calls are paid for
    # together (host-types.md §5.2).
    def cast_members(rows, cast)
      function = cast.function
      converted = rows.map { |row| row.first.nil? ? row : [bind_host_result(function, function.call_one(row.first))] }
      count = rows.count { |row| !row.first.nil? }
      charge_checked(function.cost * count) if count.positive? && !function.self_charged?
      converted
    end

    def wrap_host_cast_in_place(expression, cast, target)
      return if %i[element source].include?(expression.kind)
      inner = expression.dup
      expression.kind = :host_cast
      expression.type = target
      expression.value = cast.function
      expression.args = [inner]
      expression.extra = { array: false, cast: cast }
    end

    # A host type's name belongs to the environment (host-types.md §2.2).
    def dispatch(statement)
      require_index_opclasses(statement) if statement.is_a?(Hash) && statement[:kind] == :create_index
      if statement.is_a?(Hash) && !host_registry.types.empty?
        name = statement[:name]
        case statement[:kind]
        when :create_type, :create_enum, :create_domain
          raise Error.new('42710', "type \"#{name}\" already exists") if host_type?(name.to_s)
        when :create_table
          host_refuse_incomparable_keys(statement)
          result = super
          host_tag_typmod_columns if host_registry.types.each_value.any?(&:class_rule)
          return result
        when :create_index then host_refuse_incomparable_index(statement)
        when :drop_type
          raise Error.new('2BP01', "cannot drop type #{name} because the environment requires it") if host_type?(name.to_s)
        when :drop_domain, :alter_type
          raise Error.new('42809', "#{name} is not a domain") if host_type?(name.to_s) && statement[:kind] == :drop_domain
          raise Error.new('42809', "#{name} is not an enum") if host_type?(name.to_s)
        end
      end
      result = super
      if statement.is_a?(Hash) && HOST_TAGGED_KINDS.include?(statement[:kind]) && host_registry.types.each_value.any?(&:class_rule)
        host_tag_typmod_columns
      end
      result
    end

    def host_incomparable?(type)
      host = host_type(type.to_s.sub(/(\[\])+\z/, ''))
      host && (!host.comparable? || host.form == :jsonb)
    end

    # A not-comparable type has no B-tree key: a primary key, UNIQUE or B-tree index over it is
    # 0A000, a GIN index over an array of it 42883 (host-types.md §2.3).
    def host_refuse_incomparable_keys(statement)
      columns = statement[:columns]
      return unless columns.is_a?(Array)
      types = columns.to_h { |column| [column[:name], column[:type]] }
      keyed = columns.select { |column| column[:primary_key] || column[:unique] }.map { |column| column[:name] }
      (statement[:constraints] || []).each do |constraint|
        keyed.concat(Array(constraint[:columns])) if %i[primary_key unique].include?(constraint[:kind])
      end
      keyed.each do |name|
        type = types[name]
        next unless type && host_incomparable?(type)
        raise Error.new('0A000', "type #{type} has no key: it cannot be a primary key or unique column")
      end
    end

    # An index key names only operator classes a host registered for its type.
    def require_index_opclasses(statement)
      stored = @tables[statement[:table]] || @tables[statement[:table].to_s.sub(/\Amain\./, '')]
      return unless stored.is_a?(Hash) && stored[:columns]
      require_opclasses(stored, (statement[:method] || 'btree').to_s, statement[:elements])
    end

    def require_opclasses(table, method, elements)
      Array(elements).each do |element|
        next unless (name = element[:opclass])
        raise Error.new('42704', "access method does not exist: #{method}") unless %w[btree gin gist].include?(method)
        column = element[:expr][:kind] == :column && table[:columns].find { |candidate| candidate[:name] == element[:expr][:name] }
        raise Error.new('42703', "column does not exist: #{element[:expr][:name]}") if element[:expr][:kind] == :column && !column
        if method == 'gist'
          type = column ? column[:type] : compile(element[:expr], table_columns(table)).type
          opclass = host_registry.gist_class(type, name)
        elsif column && method == 'gin'
          opclass = host_registry.gin[column[:type]]
        end
        next if opclass && opclass.name == name
        raise Error.new('42704', "operator class \"#{name}\" does not exist for access method \"#{method}\"")
      end
    end

    def host_refuse_incomparable_index(statement)
      stored = @tables[statement[:table]] || @tables[statement[:table].to_s.sub(/\Amain\./, '')]
      return unless stored.is_a?(Hash) && stored[:columns]
      Array(statement[:columns]).each do |name|
        column = stored[:columns].find { |candidate| candidate[:name] == name }
        next unless column && host_incomparable?(column[:type])
        next if statement[:method] && statement[:method].to_s != 'btree' && host_type(column[:type].to_s.sub(/(\[\])+\z/, '')).comparable?
        if statement[:method].to_s == 'gin' && column[:type].to_s.end_with?('[]')
          raise Error.new('42883', "type #{column[:type]} has no equality for a GIN index")
        end
        raise Error.new('0A000', "type #{column[:type]} has no key: it cannot be indexed")
      end
    end

    # GIN and GiST admit a host type by its class (layout-classes.md §13.7 7i): the element class of a
    # GIN array, the scalar `=` GiST opclass of a constant-width class.
    def auxiliary_type_gate(method, type)
      base = type.to_s.sub(/(\[\])+\z/, '')
      host = host_type(base)
      return super unless host
      raise Error.new('42883', "could not identify an equality operator for type #{host.name}") unless host.comparable?
      raise Error.new('0A000', "unsupported index on #{type}") if method == 'gin' ? host.form == :jsonb && !type.to_s.end_with?('[]') : host.form == :decimal
      if method == 'gin'
        return if host_registry.gin.key?(type)
        raise Error.new('42704', "#{type} has no GIN operator class") unless type.to_s.end_with?('[]')
        return
      end
      return if host.gist
      cls = host.cls
      if type.is_a?(HostTypmodName) && (stand_in = host_registry.stand_in(String.new(type), type.typmod))
        cls = stand_in.host[:cls] # a class rule: the class of the use's typmod (§13.7 7i)
      end
      raise Error.new('42704', "#{type} has no supported GiST operator class") if type.to_s.end_with?('[]') || [TypeDirectory::CLASS_VARBYTES, TypeDirectory::CLASS_JSONB].include?(cls)
    end
    private :auxiliary_type_gate

    HOST_TAGGED_KINDS = %i[create_table create_table_as alter_table select_into].freeze

    # A column of a host type with a class rule carries its typmod on its type name, so every key
    # encoding of the column (statistics, keys, bounds) takes the class of its use.
    def host_tag_typmod_columns
      @tables.each_value { |table| host_tag_columns(table) if table.is_a?(Hash) && table[:columns].is_a?(Array) }
    end

    def host_tag_columns(table)
      table[:columns].each do |column|
        next if column.frozen? || column[:type].is_a?(HostTypmodName)
        typmod = host_column_typmod(column)
        next unless typmod && (host = host_type(column[:type].to_s.delete_suffix('[]'))) && host.class_rule
        column[:type] = HostTypmodName.new(column[:type], typmod)
      end
    end

    # Runs before ALTER TABLE checks constraints and builds indexes over a new or retyped column.
    def validate_definition(table)
      host_tag_columns(table) if host_registry.types.each_value.any?(&:class_rule)
      super
    end

    # A host value in JSON is a string of its output (host-types.md §4).
    def json_image_text(value, type, expression = nil, pretty: false)
      return JsonValue.escape(render_value(value, type, meter: true)) if value.is_a?(HostValue)
      super
    end

    # An assignment converts by a registered implicit or assignment cast (host-types.md §5.2).
    def context_assignable?(expression, target)
      return true if host_assignable?(Types.normalize(expression.type).to_s, target.to_s)
      super
    end

    def read_host_text(text, host, typmod, array)
      return host.parse(text, typmod) unless array
      Types.parse_array(text, host.name) { |part| host.parse(part, typmod) }
    end

    def assign(value, column, source = nil)
      if value.is_a?(String) && (mod = host_column_typmod(column)) &&
         (input_host = host_type(column[:type].to_s.delete_suffix('[]')))&.typmod_input
        array = column[:type].end_with?('[]')
        value = read_host_text(value, input_host, mod, array)
        source = Expression.new(kind: :source, type: column[:type])
        # An array's elements were read under the modifier, in the literal's own reading.
        return deferring_host_typmod { assign(value, column, source) } if array
      end
      if source && (target = column[:type]).is_a?(String) && host_assignable?(Types.normalize(source.type).to_s, target)
        value = host_assign_value(value, Types.normalize(source.type).to_s, target) unless value.nil?
        source = Expression.new(kind: :source, type: target)
      end
      result = super(value, column, source)
      if result.is_a?(ArrayValue) && column[:type].to_s.end_with?('[]') && (element_host = host_type(column[:type].to_s.delete_suffix('[]'))) &&
         result.any? { |element| element.is_a?(String) }
        # An ARRAY[...] of bare literals stored to a host array reads each element by the type's input.
        result = host_array_from_text(result, element_host)
      end
      if !result.nil? && !@host_typmod_deferred && !column[:type].to_s.end_with?('[]') &&
         (typmod = host_column_typmod(column)) && (host = host_type(column[:type].to_s))
        result = host_apply_typmod(result, host, typmod, false)
      end
      result
    end

    # A store calls a host type's modifier for every value, whatever expression it came from
    # (host-types.md §2.5).
    def store_created_rows(rows, columns)
      modified = columns.each_index.filter_map do |index|
        typmod = host_column_typmod(columns[index])
        [index, host_type(columns[index][:type].to_s.delete_suffix('[]')), typmod] if typmod
      end
      return super if modified.empty?

      super(rows.map do |row|
        row = row.to_a.dup
        modified.each { |index, host, typmod| row[index] = host_apply_typmod(row[index], host, typmod, false) }
        row
      end, columns)
    end

    # A conversion that ends in the modifier has applied it.
    def store_retyped(table, value, column, conversion)
      return super unless conversion.kind == :host_typmod
      deferring_host_typmod { super }
    end

    def host_array_from_text(array, host)
      elements = array.map do |element|
        if element.is_a?(ArrayValue) then host_array_from_text(element, host)
        elsif element.is_a?(String) then cast_value(element, host.name, source_type: 'text')
        else element
        end
      end
      ArrayValue.new(elements, element_type: host.name, dimensions: array.dimensions, lower_bounds: array.lower_bounds)
    end

    # A value through the registered cast from its static type (element-wise over an array).
    def host_assign_value(value, source, target)
      return nil if value.nil?
      if source.end_with?('[]')
        return value unless value.is_a?(ArrayValue)
        elements = value.map { |element| host_assign_value(element, source[0...-2], target[0...-2]) }
        return ArrayValue.new(elements, element_type: target[0...-2], dimensions: value.dimensions, lower_bounds: value.lower_bounds)
      end
      target_name = target.sub(/\(.*\)\z/, '')
      return value if value.is_a?(HostValue) && value.type_name == target_name
      source = value.type_name if value.is_a?(HostValue)
      cast = registered_cast(source, target_name)
      return value unless cast
      host_cast_call(cast.function, value)
    end

    # A write's expression converts in a node of its own.
    def assignment_cast(expression, column)
      source, target = Types.normalize(expression.type).to_s, column[:type].to_s
      return super unless !source.end_with?('[]') && host_assignable?(source, target) && !site_bare_literal?(expression)
      host_cast_expression(registered_cast(source, target.sub(/\(.*\)\z/, '')), expression, target, false, nil)
    end

    def host_assignable?(source, target)
      return false if host_registry.casts.empty? || source == target
      source_array, target_array = source.end_with?('[]'), target.end_with?('[]')
      return false if source_array != target_array
      return host_assignable?(source[0...-2], target[0...-2]) if source_array
      cast = registered_cast(source, target.sub(/\(.*\)\z/, ''))
      !!cast && %i[implicit assignment].include?(cast.context)
    end

    private

    # --- constant folding of immutable host code (planner.md §3.7) ----------------------------------

    def fold_admitted?(expression)
      case expression.kind
      when :host_call then expression.value.volatility == :immutable
      when :host_cast then expression.value.volatility == :immutable && !expression.extra[:array]
      when :host_conversion then !array_conversion?(expression)
      when :host_typmod, :host_typmod_input then true
      when :binary
        return false if expression.value == '||' && expression.args.any? { |arg| host_type(arg.type)&.codec == 'timestamptz_io' }
        super
      when :cast
        type, source = expression.type.to_s, expression.args&.first&.type.to_s
        if host_involved?(type) || host_involved?(source)
          return false if host_type(source)&.codec == 'timestamptz_io' && type == 'text'
          return false if (read = host_type(type)&.session_read) && source == 'text' && read.call(expression.args.first.value.to_s)
          return !type.end_with?(']') && !source.end_with?(']')
        end
        super
      else super
      end
    end

    def fold_value?(value, type)
      return super unless host_involved?(type.to_s)
      return false if host_type(type.to_s.delete_suffix('[]'))&.codec == 'timestamptz_io'
      return true if value.nil?
      return value.is_a?(HostValue) unless type.to_s.end_with?('[]')
      value.is_a?(Array) && value.all? { |item| item.nil? || item.is_a?(HostValue) }
    end

    def literal_adapts?(expression, target)
      return true if expression.value.is_a?(String) && host_type?(target)
      super
    end
  end
end
JedNative::Engine.prepend(JedNative::HostEngine)

module JedNative
  # A host aggregate's name is an aggregate's wherever the current environment registers it.
  module HostAggregateNames
    # The SQL call's arity disambiguates a scalar from a preloaded
    # aggregate sharing its name, before grouping or clause checks.
    def aggregate_call?(node)
      name = node[:name]
      return false unless aggregate?(name)
      entries = HostRegistry.current.aggregates[name]
      return true unless entries && !entries.empty?
      count = (node[:args] || []).count { |a| a[:kind] != :star } + Array(node[:within_group]).size
      return true if node[:within_group] || entries.any? { |entry| entry.takes_count?(count) }
      engine = HostRegistry.engine
      !engine || !engine.host_functions_named(name).any? { |entry| entry.takes_count?(count) }
    end

    def aggregate?(name)
      super || begin
        aggregates = HostRegistry.current.aggregates
        !aggregates.empty? && aggregates.key?(name.to_s.downcase)
      end
    end
  end
  Functions.singleton_class.prepend(HostAggregateNames)
end

module JedNative
  # Statement typing (the metadata pass) of host constructs reads the compiled expression's type, and
  # a bare string literal beside an adopting type is read as that type (host-types.md §5.3).
  module HostBindings
    # Binding a cursor's parameters converts text through host inputs: the engine's registry is current.
    def bind(params)
      return super unless @engine.respond_to?(:with_host_registry)
      @engine.with_host_registry { super }
    end

    def resolve_expression(node, scope, wanted = nil)
      return super unless node.is_a?(Hash)
      return Types.normalize(node[:type]) if node[:kind] == :cast && node[:adopted_literal]
      return super if @engine.host_registry.empty?
      case node[:kind]
      when :unary
        op = node[:op].to_s
        candidates = @engine.host_registry.prefix_operators_for(op)
        return super if candidates.empty?
        operand = binding_operand(node[:expr], scope)
        return super if op == '-' && !@engine.host_involved?(operand.type)
        binding = @engine.resolve_host_operator(op, operand)
        return settle_host_call(binding, [node[:expr]]) if binding
        super
      when :binary
        op = node[:op].to_s.downcase
        comparison = HostEngine::COMPARISON_OPERATORS.include?(op)
        overloadable = HostTypeRegistration::OVERLOADABLE_OPERATORS.include?(op) || !@engine.host_registry.operators_for(op).empty?
        return super unless comparison || overloadable
        left, right = binding_operand(node[:left], scope), binding_operand(node[:right], scope)
        host = @engine.host_involved?(left.type) || @engine.host_involved?(right.type)
        return super if !host && HostTypeRegistration::PREDICATE_OPERATORS.include?(op)
        if host && comparison
          # A parameter compared with a host operand takes the operand's type.
          constrain(node[:left], right.type) if host_param?(node[:left]) && @engine.host_involved?(right.type)
          constrain(node[:right], left.type) if host_param?(node[:right]) && @engine.host_involved?(left.type)
          return 'boolean'
        end
        return super if comparison
        answer = @engine.rank_operators(op, left, right) do |converted|
          next super(node, scope, wanted) unless converted
          super(node.merge(left: binding_source(node[:left], left, converted[0]), right: binding_source(node[:right], right, converted[1])), scope, wanted)
        end
        answer.is_a?(HostBinding) ? settle_host_call(answer, [node[:left], node[:right]]) : answer
      else super
      end
    end

    # An operand that resolution converted, typed as the conversion's result.
    def binding_source(node, operand, converted)
      converted.equal?(operand) ? node : { kind: :cast, expr: node, type: converted.type, type_mod: nil }
    end

    def host_param?(node) = node.is_a?(Hash) && node[:kind] == :param

    # A host-typed parameter takes a host value of its type, or text through the type's input.
    def coerce(value, type, *rest, **options)
      host = !value.nil? && type.is_a?(String) && @engine.host_type(type)
      return super unless host
      if value.is_a?(HostValue)
        raise Error.new('42804', "parameter value is incompatible with #{host.name}") unless value.type_name == host.name
        host.check_lane(value.lane)
        return host.value(value.lane)
      end
      raise Error.new('42804', "parameter value is incompatible with #{host.name}") unless value.is_a?(String) && !value.is_a?(Bytea)
      @engine.cast_value(value, type, source_type: 'text')
    end

    def binding_operand(node, scope)
      type = expression(node, scope)
      if node.is_a?(Hash) && node[:kind] == :literal
        Expression.new(kind: :literal, type: type, value: node[:value], extra: { untyped: node[:untyped] })
      else
        Expression.new(kind: :source, type: type)
      end
    end

    # NULLIF's bare string literal beside a host operand reads as the operand's type (host-types.md §5).
    def function(node, scope, wanted)
      if node[:name] == 'nullif' && node[:args].is_a?(Array) && node[:args].length == 2 &&
         node[:args].any? { |arg| @engine.untyped_string_node?(arg) }
        types = node[:args].map { |arg| @engine.untyped_string_node?(arg) || @engine.null_node?(arg) ? nil : expression(arg, scope) }
        adopted = types.compact.find { |type| @engine.literal_adopting?(type) }
        if adopted
          args = node[:args].map do |arg|
            @engine.untyped_string_node?(arg) ? SourcePosition.keep(arg, { kind: :cast, expr: arg, type: adopted, type_mod: nil, adopted_literal: true }) : arg
          end
          return super(node.merge(args: args), scope, wanted)
        end
      end
      begin
        super
      rescue Error => error
        # A built-in call retries a host argument through its implicit cast to a built-in type, as
        # compilation does (host-types.md §6.2).
        raise unless error.sqlstate == '42883' && node[:args].is_a?(Array) && !node[:over]
        implicit = @engine.host_registry.casts.values.select { |cast| cast.context == :implicit && @engine.host_type?(cast.source) && !@engine.host_type?(cast.target) }
        raise if implicit.empty?
        converted = false
        args = node[:args].map do |arg|
          next arg unless arg.is_a?(Hash) && !%i[param literal].include?(arg[:kind])
          cast = implicit.find { |candidate| candidate.source == expression(arg, scope).to_s }
          next arg unless cast
          converted = true
          { kind: :cast, expr: arg, type: cast.target, type_mod: nil }
        end
        raise unless converted
        super(node.merge(args: args), scope, wanted)
      end
    end

    def unify(nodes, scope, wanted = nil, comparison: false, untyped: nil)
      if nodes.any? { |node| @engine.untyped_string_node?(node) }
        types = nodes.map { |node| @engine.untyped_string_node?(node) || @engine.null_node?(node) ? nil : expression(node, scope) }
        adopted = types.compact.find { |type| @engine.literal_adopting?(type) }
        if adopted
          nodes = nodes.map do |node|
            next node unless @engine.untyped_string_node?(node)
            SourcePosition.keep(node, { kind: :cast, expr: node, type: adopted, type_mod: nil, adopted_literal: true })
          end
        end
      end
      # A wanted type (an enclosing cast's) does not join a host input's common type.
      if wanted && !@engine.host_involved?(wanted.to_s) &&
         nodes.any? { |node| !@engine.untyped_string_node?(node) && !@engine.null_node?(node) && @engine.host_involved?(expression(node, scope).to_s) }
        wanted = nil
      end
      super(nodes, scope, wanted, comparison: comparison, untyped: untyped)
    end

    def statement(node, outer = [], targets = nil)
      if node.is_a?(Hash) && %i[set_operation setop].include?(node[:kind])
        node = host_adopt_set_literals(node, outer, targets)
      end
      super(node, outer, targets)
    end

    def host_adopt_set_literals(node, outer, targets)
      left, right = node[:left], node[:right]
      literal = ->(arm) { @engine.plain_select?(arm) && arm[:columns].any? { |item| @engine.untyped_string_node?(item[:expr]) } }
      if literal.call(right) && !literal.call(left)
        types = statement(left, outer, targets).map { |column| column[:type] }
        node = node.merge(right: @engine.adopt_arm_literals(right, types))
      elsif literal.call(left) && !literal.call(right)
        types = statement(right, outer, targets).map { |column| column[:type] }
        node = node.merge(left: @engine.adopt_arm_literals(left, types))
      end
      node
    end
  end
  ParameterBindings.prepend(HostBindings)

  # A point cursor decodes its row when pulled, after the statement returned: host values decode
  # under the environment's registry, as inside Engine#run.
  module HostPointRows
    private

    def pull
      environment = @plan&.environment
      return super unless environment.respond_to?(:host) && !environment.host.types.empty?
      HostRegistry.with_current(environment.host) { super }
    end
  end
  PointRows.prepend(HostPointRows)
end
