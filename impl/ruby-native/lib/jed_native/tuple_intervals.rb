# frozen_string_literal: true

module JedNative
  # A tuple bound is a product of encoded point prefixes, followed by at most
  # one range member. Keep member points separate until the entire tuple is
  # encoded: adjacent points in an earlier member have different suffixes.
  module TupleIntervals
    MAX_KEY_SET_PROBES = 65_536

    private

    # A host-typed key element keys as its layout class's scalar (indexes.md §5.1).
    def tuple_scalar_key?(type)
      FileFormat::STORAGE_WIDTH.key?(type) || %w[text bytea decimal interval].include?(type) || host_scalar_type?(type)
    end

    def tuple_point_source?(expression, key)
      if expression.kind == :binary && %w[and or].include?(expression.value)
        flags = expression.args.map { |part| tuple_point_source?(part, key) }
        return expression.value == 'or' ? flags.all? : flags.any?
      end
      return true if %i[quantified query_membership].include?(expression.kind)
      key_comparisons(key, [expression]).any? { |operator, _| operator == '=' }
    end

    def tuple_member_encoder(stored, name, position)
      metadata = name ? stored[:native_secondary_metadata][name] : stored[:native_primary_metadata]
      codec = name ? stored[:native_secondary_codec] : stored[:native_primary_codec]
      type, collation = metadata[:types][position], metadata[:collations][position]
      lambda do |value|
        bytes = codec.key_body(type, statistics_value(type, value), collation)
        bytes
      end
    end

    def tuple_source_points(expression, key, encoder)
      if expression.kind == :binary && expression.value == 'or'
        return or_disjuncts(expression).flat_map { |part| tuple_source_points(part, key, encoder) }
      end
      if expression.kind == :binary && expression.value == 'and'
        point, clip = expression.args
        point, clip = clip, point unless tuple_point_source?(point, key)
        points = tuple_source_points(point, key, encoder)
        intervals = reduce_intervals(clip, key, encoder)
        return points.select { |bytes| intervals.any? { |lower, upper| (!lower || bytes >= lower) && (!upper || bytes < upper) } }
      end
      if expression.kind == :quantified
        source = expression.args[1]
        values = source.kind == :array ? source.args.map { |argument| evaluate(argument, []) } : evaluate(source, []) || []
        return values.flat_map { |value| point_interval(value, key.type, encoder).map(&:first) }
      end
      if expression.kind == :query_membership
        return expression.extra[:rows].flat_map { |row| point_interval(row.first, key.type, encoder).map(&:first) }
      end
      comparison = key_comparisons(key, [expression]).find { |operator, _| operator == '=' }
      comparison ? point_interval(evaluate(comparison[1], []), key.type, encoder).map(&:first) : []
    end

    def tuple_member_intervals(member, encoder, order)
      key, source, clips = member.values_at(:key, :source, :clips)
      if member[:point]
        equality = clips.find { |clip| key_comparisons(key, [clip]).any? { |operator, _| operator == '=' } }
        points = tuple_source_points(equality || source, key, encoder).uniq.sort
        restrictions = equality ? [source, *clips].compact : clips
        restrictions.each do |expression|
          intervals = reduce_intervals(expression, key, encoder)
          points.select! { |bytes| intervals.any? { |lower, upper| (!lower || bytes >= lower) && (!upper || bytes < upper) } }
        end
        if order
          descending, nulls_first = order
          tag = [descending ? (nulls_first ? 255 : 254) : (nulls_first ? 1 : 0)].pack('C')
          points.map! { |point| tag + (descending ? tuple_reverse_bytes(point) : point) }
          points.sort!
        end
        return points.map { |point| [point, prefix_successor(point)] }
      end
      intervals = source ? reduce_intervals(source, key, encoder) : [[nil, nil]]
      clips.each { |clip| intervals = intersect_intervals(intervals, reduce_intervals(clip, key, encoder)) }
      if order
        descending, nulls_first = order
        tag = [descending ? (nulls_first ? 255 : 254) : (nulls_first ? 1 : 0)].pack('C')
        intervals = intervals.map do |lower, upper|
          if descending
            [upper ? prefix_successor(tag + tuple_reverse_bytes(upper)) : tag,
             lower ? prefix_successor(tag + tuple_reverse_bytes(lower)) : prefix_successor(tag)]
          else
            [lower ? tag + lower : tag, upper ? tag + upper : prefix_successor(tag)]
          end
        end
        intervals = merge_intervals(intervals)
      end
      intervals
    end

    def tuple_reverse_bytes(bytes)
      bytes.bytes.map { |byte| byte ^ 255 }.pack('C*')
    end

    def tuple_scan_intervals(stored, access)
      prefixes, result, product = [''.b], nil, 1
      access[:tuple_members].each_with_index do |member, position|
        if expression_nodes(member[:source]).any? { |term| term.kind == :query_membership && term.extra[:native_unfolded] }
          break
        end
        encoder = tuple_member_encoder(stored, access[:name], position)
        order = access[:name] && stored[:native_secondary_metadata][access[:name]][:orders][position]
        intervals = tuple_member_intervals(member, encoder, order)
        return [] if intervals.empty?
        break if position.positive? && intervals.length > 1 && product * intervals.length > MAX_KEY_SET_PROBES
        product *= intervals.length
        if member[:point]
          prefixes = prefixes.flat_map { |prefix| intervals.map { |lower, _| prefix + lower } }
        else
          result = prefixes.flat_map do |prefix|
            intervals.map do |lower, upper|
              [lower ? prefix + lower : prefix.empty? ? nil : prefix,
               upper ? prefix + upper : prefix_successor(prefix)]
            end
          end
          break
        end
      end
      result ||= prefixes.map { |prefix| [prefix.empty? ? nil : prefix, prefix_successor(prefix)] }
      merge_intervals(result)
    end

  end
  Engine.prepend(TupleIntervals)
end
