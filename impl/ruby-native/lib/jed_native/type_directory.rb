# frozen_string_literal: true

require "set"

module JedNative
  # The per-file type directory (format v74, format.md *Type directory entry*, *Type reference*;
  # layout-classes.md §13.8). Catalog group 10 holds one entry per scalar type the catalog references,
  # preloaded or host, keyed by the type's name; every scalar reference is code 26 ‖ u16 index ‖ i32
  # typmod, the index the entry's 0-based rank in name order.
  module TypeDirectory
    TYPE_REF_SCALAR = 26
    PRELOADED_TYPE_VERSION = 1
    TYPE_DIR_FLAG_PAIRS = 0x20
    HOST_FLAG_GIST = 0x40
    INTERVAL_NO_PRECISION = 0xFFFF

    CLASS_VARBYTES = 0
    CLASS_BOOL = 1
    CLASS_INT16 = 2
    CLASS_INT32 = 3
    CLASS_INT64 = 4
    CLASS_FLOAT32 = 5
    CLASS_FLOAT64 = 6
    CLASS_BYTES = 7
    CLASS_INTERVAL = 8
    CLASS_DECIMAL = 9
    CLASS_JSONB = 10
    CLASS_CODES = (0..10).to_a.freeze
    HOST_CLASSES = CLASS_CODES
    HOST_INT_CLASSES = { CLASS_INT16 => "i16", CLASS_INT32 => "i32", CLASS_INT64 => "i64" }.freeze
    HOST_KIND_CUSTOM_KEY = 0x07
    HOST_KIND_NOT_COMPARABLE = 0x18

    # The preloaded types (spec/types/scalars.toml, layout_classes.toml): class code, n for bytes(n),
    # and the flags of their equality/order/key rules (custom → bits 0–2, none → bits 3–4).
    PRELOADED = {
      "i16" => [CLASS_INT16, nil, 0], "i32" => [CLASS_INT32, nil, 0], "i64" => [CLASS_INT64, nil, 0],
      "boolean" => [CLASS_BOOL, nil, 0], "text" => [CLASS_VARBYTES, nil, 0],
      "bpchar" => [CLASS_VARBYTES, nil, 0x07], "decimal" => [CLASS_DECIMAL, nil, 0],
      "bytea" => [CLASS_VARBYTES, nil, 0], "uuid" => [CLASS_BYTES, 16, 0],
      "timestamp" => [CLASS_INT64, nil, 0], "timestamptz" => [CLASS_INT64, nil, 0],
      "interval" => [CLASS_INTERVAL, nil, 0], "f32" => [CLASS_FLOAT32, nil, 0], "f64" => [CLASS_FLOAT64, nil, 0],
      "date" => [CLASS_INT32, nil, 0], "time" => [CLASS_INT64, nil, 0], "json" => [CLASS_VARBYTES, nil, 0x18],
      "jsonb" => [CLASS_JSONB, nil, 0], "jsonpath" => [CLASS_VARBYTES, nil, 0x18]
    }.to_h do |name, (cls, width, flags)|
      [name, { name: name, component: "", version: PRELOADED_TYPE_VERSION, cls: cls, width: width, flags: flags }.freeze]
    end.freeze

    # spec/types/datetime_units.toml interval qualifier codes → the qualifier's least field.
    INTERVAL_QUALIFIER_LEAST = { 1 => "year", 2 => "month", 3 => "day", 4 => "hour", 5 => "minute", 6 => "second",
                                 7 => "month", 8 => "hour", 9 => "minute", 10 => "second", 11 => "minute",
                                 12 => "second", 13 => "second" }.freeze

    def self.preloaded?(type) = PRELOADED.key?(type)

    def self.lane_value(cls) = HOST_INT_CLASSES.key?(cls) ? :int : (cls == CLASS_BOOL ? :bool : :bytes)

    # A class code and its n: n only for bytes(n).
    def self.dir_class(cls, width) = [cls, cls == CLASS_BYTES ? width : nil]

    def self.class_bytes(cls, width)
      out = [cls].pack("C")
      out << [width].pack("C") if cls == CLASS_BYTES
      out
    end

    # A preloaded type's typmod packed into a reference's i32 from a member's typmod fields (§13.8
    # item 5); −1 for none and for every type that takes none.
    def self.pack_typmod(type, m)
      case type
      when "text", "bpchar" then m[:varchar_len] || -1
      when "decimal" then m[:precision] ? (m[:precision] << 16) | ((m[:scale] || 0) & 0xFFFF) : -1
      when "timestamp", "timestamptz", "time" then m[:temporal]&.dig(:precision) || -1
      when "interval"
        fields = m[:temporal]&.dig(:fields) || 0
        prec = m[:temporal]&.dig(:precision)
        fields.zero? && prec.nil? ? -1 : (fields << 16) | (prec || INTERVAL_NO_PRECISION)
      else -1
      end
    end

    NO_TYPMOD = { precision: nil, scale: nil, varchar_len: nil, temporal: nil }.freeze

    # The typmod fields a preloaded type's packed typmod stands for; a value pack_typmod never writes
    # for the type is corrupt.
    def self.unpack_typmod(type, v)
      return NO_TYPMOD if v == -1

      case type
      when "text", "bpchar"
        raise "invalid #{type} typmod #{v}" unless v.between?(1, 10_485_760)

        NO_TYPMOD.merge(varchar_len: v)
      when "decimal"
        p = v >> 16
        s = [v & 0xFFFF].pack("n").unpack1("s>")
        raise "invalid decimal typmod #{v}" unless p.between?(1, 1000) && s.between?(-1000, 1000)

        NO_TYPMOD.merge(precision: p, scale: s)
      when "timestamp", "timestamptz", "time"
        raise "invalid #{type} typmod #{v}" unless v.between?(0, 6)

        NO_TYPMOD.merge(temporal: { fields: 0, precision: v })
      when "interval"
        fields = v >> 16
        prec = v & 0xFFFF
        raise "invalid interval typmod #{v}" if fields.zero? && prec == INTERVAL_NO_PRECISION
        raise "invalid interval typmod #{v}" unless prec == INTERVAL_NO_PRECISION || prec <= 6
        unless fields.zero?
          least = INTERVAL_QUALIFIER_LEAST[fields] or raise "invalid interval typmod #{v}"
          raise "invalid interval typmod #{v}" if prec != INTERVAL_NO_PRECISION && least != "second"
        end
        NO_TYPMOD.merge(temporal: { fields: fields, precision: prec == INTERVAL_NO_PRECISION ? nil : prec })
      else
        raise "type #{type} takes no typmod, the reference has #{v}"
      end
    end

    # The directory of a catalog being encoded. A collecting directory records each reference's
    # identity and the class of each typmod it uses, and writes index 0; build! turns it into the
    # writing directory (each name's rank) and returns its entries as [name, body] pairs.
    class Writer
      attr_reader :uses, :index

      def initialize
        @uses = {}
        @index = nil
      end

      def collecting? = @index.nil?

      def ref(ident, typmod, use_cls = ident[:cls], use_width = ident[:width])
        out = [TYPE_REF_SCALAR].pack("C")
        if @index
          out << [@index.fetch(ident[:name]), typmod].pack("nl>")
          return out
        end
        u = (@uses[ident[:name]] ||= { ident: ident, pairs: {} })
        raise "type #{ident[:name]} is referenced with two identities" unless u[:ident] == ident

        use = TypeDirectory.dir_class(use_cls, use_width)
        add_pair(u, typmod, use) if typmod >= 0 && use != [ident[:cls], ident[:width]]
        out << [0, typmod].pack("nl>")
      end

      # Take the uses another collecting directory recorded.
      def merge(uses)
        uses.each do |name, other|
          use = (@uses[name] ||= { ident: other[:ident], pairs: {} })
          raise "type #{name} is referenced with two identities" unless use[:ident] == other[:ident]

          other[:pairs].each { |typmod, cls| add_pair(use, typmod, cls) }
        end
      end

      def build!
        names = @uses.keys.sort_by(&:b)
        raise Error.new("0A000", "a catalog names more than 65535 scalar types") if names.size > 0xFFFF

        @index = names.each_with_index.to_h
        names.map do |n|
          u = @uses[n]
          id = u[:ident]
          body = [id[:component].bytesize].pack("n") + id[:component].b + [id[:version]].pack("N") +
                 TypeDirectory.class_bytes(id[:cls], id[:width])
          pairs = u[:pairs].sort_by(&:first)
          body << [id[:flags] | (pairs.empty? ? 0 : TYPE_DIR_FLAG_PAIRS)].pack("C")
          unless pairs.empty?
            body << [pairs.size].pack("n")
            pairs.each { |tm, (cls, width)| body << [tm].pack("l>") << TypeDirectory.class_bytes(cls, width) }
          end
          [n, body]
        end
      end

      private

      def add_pair(use, typmod, cls)
        raise "type #{use[:ident][:name]}(#{typmod}) is referenced with two classes" if use[:pairs].key?(typmod) && use[:pairs][typmod] != cls

        use[:pairs][typmod] = cls
      end
    end

    # One directory entry's body, validated as a reader must. Returns a slot hash; `preloaded:` marks
    # an entry that names this jed's preloaded type exactly.
    def self.decode_entry(name, body)
      take = lambda do |pos, n|
        raise "unexpected end of a type directory entry" if pos + n > body.bytesize

        [body.byteslice(pos, n), pos + n]
      end
      cl, pos = take.call(0, 2)
      component, pos = take.call(pos, cl.unpack1("n"))
      vb, pos = take.call(pos, 4)
      cb, pos = take.call(pos, 1)
      cls = cb.getbyte(0)
      raise "type #{name}: unknown class #{cls}" unless CLASS_CODES.include?(cls)

      width = nil
      if cls == CLASS_BYTES
        wb, pos = take.call(pos, 1)
        width = wb.getbyte(0)
        raise "type #{name}: bytes width 0" if width.zero?
      end
      fb, pos = take.call(pos, 1)
      flags = fb.getbyte(0)
      raise "type #{name}: invalid decimal typmod flag" if flags.anybits?(0x80) && (cls != CLASS_DECIMAL || component.empty?)

      pairs = {}
      if flags.anybits?(TYPE_DIR_FLAG_PAIRS)
        nb, pos = take.call(pos, 2)
        raise "type #{name}: a pair flag with no pairs" if nb.unpack1("n").zero?

        prev = nil
        nb.unpack1("n").times do
          tb, pos = take.call(pos, 4)
          tm = tb.unpack1("l>")
          raise "type #{name}: a negative pair typmod" if tm.negative?
          raise "type #{name}: pairs are not ascending" if prev && tm <= prev

          prev = tm
          pc, pos = take.call(pos, 1)
          pcls = pc.getbyte(0)
          pw = nil
          if pcls == CLASS_BYTES
            pwb, pos = take.call(pos, 1)
            pw = pwb.getbyte(0)
            raise "type #{name}: bytes width 0" if pw.zero?
          end
          raise "type #{name}: pair class #{pcls} is not one a host may claim" unless HOST_CLASSES.include?(pcls)
          raise "type #{name}: a pair names the entry's class" if [pcls, pw] == [cls, width]
          raise "type #{name}: a pair class of another lane value" if lane_value(pcls) != lane_value(cls)

          pairs[tm] = [pcls, pw]
        end
      end
      raise "trailing bytes in the type directory entry #{name}" unless pos == body.bytesize

      name = name.dup.force_encoding("UTF-8")
      component = component.force_encoding("UTF-8")
      kind = flags & 0x1F
      gist = flags.anybits?(HOST_FLAG_GIST)
      slot = { name: name, component: component, version: vb.unpack1("N"), cls: cls, width: width,
               flags: flags & ~TYPE_DIR_FLAG_PAIRS, pairs: pairs, used: false, typmods: Set.new }
      if component.empty?
        want = PRELOADED[name] or raise "type #{name}: an empty component id on a type that is not preloaded"
        raise "type #{name}: class-rule pairs on a preloaded type" unless pairs.empty?
        unless slot.slice(:name, :component, :version, :cls, :width, :flags) == want
          # A preloaded entry that differs from this jed's type: no host type can stand in for a class a
          # host may not claim (format.md *Type directory entry*, "Resolution").
          raise Error.new("XX002", "type #{name} is not available") unless HOST_CLASSES.include?(cls)

          return slot.merge(preloaded: false, unavailable: true, gist: gist, kind: kind)
        end
        return slot.merge(preloaded: true)
      end
      raise "invalid host type name #{name.inspect}" unless name.b.match?(/\A[a-z_][a-z0-9_]*\z/) && name.bytesize <= 63
      raise "host type name #{name.inspect} is a built-in type name" if PRELOADED.key?(name)
      raise "host type #{name}: class #{cls} is not one a host may claim" unless HOST_CLASSES.include?(cls)
      raise "host type #{name}: kind #{kind}" unless kind.zero? ||
                                                    ([HOST_KIND_CUSTOM_KEY, HOST_KIND_NOT_COMPARABLE].include?(kind) && cls == CLASS_VARBYTES)
      raise "host type #{name}: class-rule pairs on a custom-key, non-comparable or GiST type" if !pairs.empty? && (kind != 0 || gist)

      slot.merge(preloaded: false, gist: gist, kind: kind)
    end
  end
end
