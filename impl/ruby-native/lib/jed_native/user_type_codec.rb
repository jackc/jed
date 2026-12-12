# frozen_string_literal: true

module JedNative
  # The enum sort-key assignment pin (spec/design/enum.md §3): a key strictly between `lo` and `hi`
  # (either nil = no neighbor). Keys are binary strings; every byte 01..FF, the last not 01.
  module EnumKeys
    module_function

    def between(lo, hi)
      return "\x80".b if lo.nil? && hi.nil?
      return after(lo) if hi.nil?
      return before(hi) if lo.nil?

      pad = ->(i) { i < lo.bytesize ? lo.getbyte(i) : 0x01 }
      n = 0
      n += 1 while pad.(n) == hi.getbyte(n)
      a = pad.(n)
      b = hi.getbyte(n)
      if b - a >= 2
        hi.byteslice(0, n) + [(a + b) / 2].pack("C")
      elsif hi.bytesize > n + 1
        hi.byteslice(0, n + 1)
      else
        hi.byteslice(0, n) + [a].pack("C") + (n + 1 < lo.bytesize ? after(lo.byteslice((n + 1)..)) : "\x80".b)
      end
    end

    def after(k)
      return [k.getbyte(0) + 1].pack("C") if k.getbyte(0) < 0xFF

      "\xFF".b + (k.bytesize > 1 ? after(k.byteslice(1..)) : "\x80".b)
    end

    def before(k)
      b = k.getbyte(0)
      return [b - 1].pack("C") if b >= 0x03
      return "\x01\x80".b if b == 0x02

      "\x01".b + before(k.byteslice(1..))
    end
  end

  # Enum-type (catalog group 8, v57) and domain (group 9, v58) entries, and the domain erasure of
  # columns and fields (spec/design/enum.md §4, domain.md §7, format.md).
  module UserTypeCodec
    # The catalog's user types in scope for the value codec: composites by fields, enums by
    # [label, key] pairs in key order, domains by their entry hash.
    def set_types(types)
      types ||= []
      @ctypes = types.select { |t| t[:fields] }.to_h { |t| [t[:name], t[:fields]] }
      @etypes = types.select { |t| t[:labels] }.to_h { |t| [t[:name], t[:labels]] }
      @dtypes = types.select { |t| t[:domain] }.to_h { |t| [t[:name], t] }
      self
    end

    def enum_labels(type) = (@etypes || {})[type.to_s]

    # A GIN array_ops element type (gin.md §3, §4.6): every scalar key type, an enum, a keyable
    # composite (no jsonb, json, or array-of-composite field, recursively), and jsonb.
    def gin_element_admitted?(elem)
      return false unless elem

      FileFormat::GIN_ELEMENT_TYPES.include?(elem) || !enum_labels(elem).nil? || elem == "jsonb" ||
        gin_keyable_composite?(elem, 0)
    end

    def gin_keyable_composite?(type, depth)
      fields = composite_fields(type) or return false
      return false if depth > 64

      fields.all? do |field|
        ftype = field[:type].to_s
        elem = array_elem(ftype)
        next false if %w[json jsonb jsonpath].include?(ftype)
        next !composite_fields(elem) && !%w[json jsonb jsonpath].include?(elem) if elem
        composite_fields(ftype) ? gin_keyable_composite?(ftype, depth + 1) : true
      end
    end

    # The element term of an enum, composite, or jsonb element: its own key, cut at 128 bytes (§4.6).
    def gin_user_element_term(elem_type, e)
      key = elem_type == "jsonb" ? jsonb_order_key(e) : key_body(elem_type, e)
      key.byteslice(0, FileFormat::GIN_JSONB_MAX_TERM_BYTES)
    end

    # jsonb-order-preserving (encoding.md §2.13) over a tagged node: the root empty array is 0x01,
    # every other root its node encoding.
    def jsonb_order_key(node)
      return "\x01".b if node[0] == :arr && node[1].empty?

      out = +"".b
      jsonb_order_node(node, out)
      out
    end

    def jsonb_order_node(node, out)
      case node[0]
      when :null then out << "\x02".b
      when :str then out << "\x03".b << enc_terminated(node[1].b)
      when :num then out << "\x04".b << encode_decimal_key(node[1])
      when :bool then out << (node[1] ? "\x06".b : "\x05".b)
      when :arr
        out << "\x07".b << [node[1].size].pack("N")
        node[1].each { |child| jsonb_order_node(child, out) }
      when :obj
        out << "\x08".b << [node[1].size].pack("N")
        # Canonical member order: shorter key first, then bytewise (json.md §2.3).
        node[1].sort_by { |key, _| [key.bytesize, key.b] }.each do |key, child|
          out << enc_terminated(key.b)
          jsonb_order_node(child, out)
        end
      else raise "bad jsonb node #{node.inspect}"
      end
    end

    def enum_sort_key(type, label)
      label = label.label if label.respond_to?(:label)
      pair = enum_labels(type).find { |l, _| l == label } or raise "#{label.inspect} is no label of enum #{type}"
      pair[1]
    end

    def enum_type_entry_body(et)
      out = +"".b
      out << u32(et[:labels].size)
      et[:labels].each do |label, key|
        out << [label.bytesize].pack("C") << label.b << [key.bytesize].pack("C") << key.b
      end
      out
    end

    def decode_enum_type_entry(name, buf, pos)
      cb, pos = take(buf, pos, 4)
      labels = []
      cb.unpack1("N").times do
        lb, pos = take(buf, pos, 1)
        raise "enum label longer than 63 bytes" if lb.getbyte(0) > 63

        label, pos = take(buf, pos, lb.getbyte(0))
        label = label.dup.force_encoding("UTF-8")
        raise "enum label is not valid UTF-8" unless label.valid_encoding?

        kb, pos = take(buf, pos, 1)
        key, pos = take(buf, pos, kb.getbyte(0))
        raise "malformed enum sort key" if key.empty? || key.bytes.include?(0) || key.getbyte(-1) == 0x01
        raise "enum sort keys are not strictly ascending" if labels.any? && (labels.last[1] <=> key) != -1
        raise "duplicate enum label" if labels.any? { |l, _| l == label }

        labels << [label.freeze, key.b.freeze]
      end
      [{ name: name.dup.force_encoding("UTF-8"), labels: labels }, pos]
    end

    # The erasure of a declared type string (domain.md §2): [erased type, typmod hash] for a domain
    # `d` or `d[]`, else nil.
    def erase_domain_decl(type, dtypes = @dtypes || {})
      element = type.end_with?("[]")
      name = element ? type.delete_suffix("[]") : type
      d = dtypes[name] or return nil
      base, tm = erase_domain_decl(d[:base], dtypes) ||
                 [d[:base], { precision: d[:precision], scale: d[:scale], varchar_len: d[:varchar_len],
                              temporal: d[:temporal] }]
      if element
        # An array of a domain over a host type stays a host stand-in (its element class and typmod).
        return [HostStandIn.make("#{base}[]", base.host), tm] if base.is_a?(HostStandIn)

        return ["#{base}[]", tm]
      end

      [base, tm]
    end

    def domain_column_bytes(c)
      out = +"".b
      flags = c[:not_null] ? 0b10 : 0
      flags |= 0b100_0000 if c[:collation]
      gtext = generated_text(c)
      flags |= 0b1000_1000 if gtext
      dn = c[:domain].delete_suffix("[]")
      if c[:domain].end_with?("[]")
        out << [15, flags, 22].pack("CCC") << length16(dn) << dn.b
        out << length16(gtext) << gtext.b if gtext
      else
        flags |= 0b1000 if c[:default_expr]
        out << [22, flags].pack("CC") << length16(dn) << dn.b
        text = gtext || c[:default_expr]
        out << length16(text) << text.b if text
      end
      write_generated_deps(out, c) if gtext
      out << length16(c[:collation]) << c[:collation].b if c[:collation]
      out
    end

    def domain_entry_body(d)
      out = +"".b
      base = d[:base]
      bname = base.delete_suffix("[]")
      if (@dtypes || {}).key?(bname)
        out << [15].pack("C") if base.end_with?("[]")
        out << [22].pack("C") << length16(bname) << bname.b
      elsif (elem = array_elem(base))
        out << [15].pack("C")
        push_array_element_type(out, elem, d)
      elsif (relem = range_elem(base))
        out << [17].pack("C") << scalar_ref(relem)
      elsif enum_labels(base)
        out << [21].pack("C") << length16(base) << base.b
      elsif composite_fields(base)
        out << [14].pack("C") << length16(base) << base.b
      else
        out << scalar_ref(base, d)
      end
      flags = (d[:not_null] ? 1 : 0) | (d[:default] ? 2 : 0) | (d[:collation] ? 4 : 0)
      out << [flags].pack("C")
      out << length16(d[:not_null]) << d[:not_null].b if d[:not_null]
      out << length16(d[:default]) << d[:default].b if d[:default]
      out << length16(d[:collation]) << d[:collation].b if d[:collation]
      checks = (d[:checks] || []).sort_by { |check| check[0].b }
      out << u16(checks.size)
      checks.each do |cname, text, not_valid, deps|
        flags = (not_valid ? 1 : 0) | (deps && !deps.empty? ? 2 : 0)
        out << length16(cname) << cname.b << [flags].pack("C") << length16(text) << text.b
        write_host_deps(out, deps) if flags.anybits?(2)
      end
      out
    end

    def decode_domain_entry(name, buf, pos)
      cb, pos = take(buf, pos, 1)
      code = cb.getbyte(0)
      precision = scale = varchar_len = tm = nil
      case code
      when 22, 14, 21
        base, pos = take_str(buf, pos)
      when TypeDirectory::TYPE_REF_SCALAR
        base, btm, _slot, pos = read_type_ref(buf, pos)
        precision, scale, varchar_len, tm = btm.values_at(:precision, :scale, :varchar_len, :temporal)
      when 15
        if buf.getbyte(pos) == 22
          pos += 1
          bn, pos = take_str(buf, pos)
          base = "#{bn}[]"
        else
          elem, etm, pos = read_array_element_type(buf, pos)
          base = "#{elem}[]"
          precision, scale, varchar_len, tm = etm.values_at(:precision, :scale, :varchar_len, :temporal)
        end
      when 17
        base, pos = read_range_elem(buf, pos)
      else
        raise "domain base type code #{code} is retired or unknown"
      end
      fb, pos = take(buf, pos, 1)
      flags = fb.getbyte(0)
      raise "reserved domain flag set" if (flags & ~0b111) != 0

      not_null = default = collation = nil
      not_null, pos = take_str(buf, pos) if (flags & 1) != 0
      default, pos = take_str(buf, pos) if (flags & 2) != 0
      collation, pos = take_str(buf, pos) if (flags & 4) != 0
      nb, pos = take(buf, pos, 2)
      checks = []
      nb.unpack1("n").times do
        cname, pos = take_str(buf, pos)
        cf, pos = take(buf, pos, 1)
        raise "reserved domain check flag set" if (cf.getbyte(0) & ~3) != 0

        text, pos = take_str(buf, pos)
        raise "domain check names are not strictly ascending" if checks.any? && checks.last[0].b >= cname.b
        raise "a domain check has the NOT NULL constraint's name" if cname == not_null

        check = [cname, text, cf.getbyte(0).anybits?(1)]
        if cf.getbyte(0).anybits?(2)
          deps, pos = read_host_deps(buf, pos)
          check << deps
        end
        checks << check
      end
      [{ name: name.dup.force_encoding("UTF-8"), base: base, domain: true, not_null: not_null, default: default,
         collation: collation, checks: checks, precision: precision, scale: scale,
         varchar_len: varchar_len, temporal: tm }, pos]
    end

    # After a catalog is read: every domain chain ends (no cycle, no dangling name), and every domain
    # use of a column or field is erased to its base with the base's typmod.
    # A table entry decoded in the write path names a domain column by its domain; erase it to its
    # base and typmod (as a catalog load does) against the types in scope.
    def erase_domain_columns(columns)
      return columns if (@dtypes || {}).empty?

      columns.map do |m|
        next m unless m[:domain] && m[:type] == m[:domain]

        erased = erase_domain_decl(m[:domain]) or next m
        m.merge(erased[1].compact).merge(type: erased[0])
      end
    end

    def erase_decoded_domains(types, tables)
      domains = @dtypes = types.select { |t| t[:domain] }.to_h { |t| [t[:name], t] }
      domains.each_key do |dn|
        seen = []
        cur = dn
        while (d = domains[cur])
          raise "a cycle of domain bases" if seen.include?(cur)

          seen << cur
          cur = d[:base].delete_suffix("[]")
        end
      end
      erase = lambda do |m|
        return m unless m[:domain]

        erased = erase_domain_decl(m[:domain]) or raise "type code 22 names no domain #{m[:domain]}"
        raise "an array of a domain over an array" if m[:domain].end_with?("[]") && erased[0].end_with?("[][]")

        m.merge(erased[1]).merge(type: erased[0])
      end
      types.each do |t|
        next unless t[:fields]

        t[:fields] = t[:fields].map(&erase)
        @ctypes[t[:name]] = t[:fields]
      end
      tables.each { |t| t[:columns] = t[:columns].map(&erase) }
    end
  end

  class FileFormat
    include UserTypeCodec
  end
end
