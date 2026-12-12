# frozen_string_literal: true

module JedNative
  class FileFormat
    # SQL definitions are keyed by their full signature. A missing kernel
    # affects use, not decoding. Preserve the validated body on a rewrite.
    CAT_FUNCTION = 11
    CAT_OPERATOR = 12
    CAT_AGGREGATE = 13
    CAT_CAST = 14

    def function_entry(defn)
      name = defn.fetch(:name)
      key = "#{name}(#{defn.fetch(:args).join(',')})"
      out = +"".b
      write = ->(str) { out << length16(str) << str.b }
      write.call(name)
      out << u16(defn[:params].size)
      defn[:params].each do |param|
        out << ((param[:variadic] ? 1 : 0) | (param[:name] ? 2 : 0) | (param[:default] ? 4 : 0))
        write.call(param[:name]) if param[:name]
        write.call(param[:type])
        write.call(param[:default]) if param[:default]
      end
      write.call(defn[:result])
      out << defn[:returns]
      if defn[:returns] == 2
        out << u16(defn[:columns].size)
        defn[:columns].each { |column| column.each { |str| write.call(str) } }
      end
      write.call(defn[:kernel])
      out << u32(defn[:version])
      decode_definition(CAT_FUNCTION, key, out)
    end

    def decode_definition(group, key, body)
      pos = 0
      number = lambda do |size|
        bytes, pos = take(body, pos, size)
        bytes.unpack1({ 1 => "C", 2 => "n", 4 => "N" }.fetch(size))
      end
      string = lambda do |optional = false, wide = false|
        length = number.call(wide ? 4 : 2)
        bytes, pos = take(body, pos, length)
        raise "invalid definition field" unless bytes.force_encoding("UTF-8").valid_encoding? && (optional || !bytes.empty?)
        bytes
      end
      name = string.call
      definition = { group: group, name: name, body: body }
      case group
      when CAT_FUNCTION
        params = Array.new(number.call(2)) do
          flags = number.call(1)
          raise "invalid function parameter flags" if flags > 7
          { variadic: flags.anybits?(1), name: (string.call if flags.anybits?(2)), type: string.call,
            default: (string.call if flags.anybits?(4)) }
        end
        args = params.map { |param| param[:type] }
        result = string.call(true)
        mode = number.call(1)
        raise "invalid function result" if mode > 3 || result.empty? != (mode == 2)
        if mode == 2
          columns = Array.new(number.call(2)) { [string.call, string.call] }
          raise "empty TABLE result" if columns.empty?
          definition[:columns] = columns
        end
        definition.merge!(params: params, result: result, returns: mode, kernel: string.call, version: number.call(4))
      when CAT_OPERATOR
        args = [string.call(true), string.call]
        definition.merge!(function: string.call, commutator: string.call(true), negator: string.call(true), restrict: number.call(1))
        raise "invalid operator" if definition[:restrict] > 2 || !Lexer.operator_symbol?(name)
      when CAT_AGGREGATE
        args = Array.new(number.call(2)) { string.call }
        step, state, final = Array.new(3) { string.call(true) }
        flags = number.call(1)
        if flags.anybits?(128)
          raise "invalid kernel aggregate" unless flags == 128 && [step, state, final].all?(&:empty?)
          definition[:kernel] = string.call
        else
          if step.empty? || state.empty? || (flags & 6) == 4 || (flags & 48) == 32 || (flags & 18) == 18
            raise "invalid aggregate flags"
          end
          definition.merge!(step: step, state: state, final: final, flags: flags)
          definition[:initial] = string.call(true, true) if flags.anybits?(1)
          if flags.anybits?(2)
            definition.merge!(moving_step: string.call, inverse: string.call, moving_state: string.call, moving_final: string.call(true))
          end
          definition[:moving_initial] = string.call(true, true) if flags.anybits?(4)
          definition[:combine] = string.call if flags.anybits?(8)
          if flags.anybits?(16)
            definition[:direct] = number.call(2)
            raise "invalid direct argument count" if definition[:direct] >= args.size
          end
        end
      when CAT_CAST
        args = [name, string.call]
        definition.merge!(function: string.call, context: number.call(1))
        raise "invalid cast context" if definition[:context] > 2
      end
      raise "trailing definition bytes" unless pos == body.bytesize
      signature = group == CAT_CAST ? args.join(",") : "#{name}(#{args.join(',')})"
      raise "definition key mismatch" unless signature.b == key.b
      definition.merge(key: signature, args: args)
    end
  end
end
