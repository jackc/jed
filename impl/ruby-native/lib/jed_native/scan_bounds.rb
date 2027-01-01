# frozen_string_literal: true

module JedNative
  # Turns a planned access into the key ranges it opens (cost.md §3, indexes.md
  # §5.1). Resolving a bound is unmetered. A bound source that no key can equal
  # empties an equality and widens a range; NULL empties both.
  module ScanBounds
    # An interval of storage-key bytes. A nil end is open.
    KeyBound = Struct.new(:low, :low_inclusive, :high, :high_inclusive) do
      def point? = !low.nil? && low_inclusive && high_inclusive && low == high

      def empty?
        return false if low.nil? || high.nil?
        order = low <=> high
        order.positive? || order.zero? && !(low_inclusive && high_inclusive)
      end

      # The same keys as a half-open range [lower, upper).
      def lower = low.nil? || low_inclusive ? low : low + "\0".b
      def upper = high.nil? || !high_inclusive ? high : high + "\0".b

      # At an equal key the exclusive end wins.
      def raise_low(key, inclusive)
        order = low && key <=> low
        self.low, self.low_inclusive = key, inclusive if order.nil? || order.positive? || order.zero? && !inclusive
        self
      end

      def lower_high(key, inclusive)
        order = high && key <=> high
        self.high, self.high_inclusive = key, inclusive if order.nil? || order.negative? || order.zero? && !inclusive
        self
      end

      def clip(other)
        result = dup
        result.raise_low(other.low, other.low_inclusive) if other.low
        result.lower_high(other.high, other.high_inclusive) if other.high
        result
      end
    end

    # One key column: its codec type, collation, and sort order in an index.
    KeySlot = Struct.new(:codec, :type, :collation, :descending, :nulls_first) do
      def present = codec.ordered_slot_tags(descending, nulls_first).first
      def tagged(body) = [present].pack('C') + (descending ? body.unpack('C*').map! { |byte| byte ^ 255 }.pack('C*') : body)
    end

    MAX_KEY_SET_POINTS = 65_536

    # The ranges of storage keys a primary-key access reads, ascending. `left` is
    # the joined row a probe's sibling columns read.
    def primary_ranges(stored, access, left = nil)
      return [KeyBound.new] if access.full?
      slots = primary_key_slots(stored)
      return primary_set_ranges(access, slots, left) if access.interval_set?
      prefix = primary_equality_prefix(access, slots, left)
      return [] unless prefix
      return [prefix] if prefix.is_a?(KeyBound)
      return [KeyBound.new(prefix, true, prefix, true)] if access.equalities.length == access.key_count
      bound = prefix_bound(prefix)
      (access.range&.terms || []).each do |term|
        key, inclusive = bound_key(slots[access.equalities.length], term.op, term.source, left)
        return [] if key == :empty
        next unless key
        endpoint = prefix + key
        if %w[> >=].include?(term.op)
          endpoint = prefix_successor(endpoint) unless inclusive
          return [] unless endpoint
          bound.raise_low(endpoint, true)
        else
          endpoint = prefix_successor(endpoint) if inclusive
          bound.lower_high(endpoint, false) if endpoint
        end
      end
      bound.empty? ? [] : [bound]
    end

    # The ranges of index keys an ordered index access reads, in index order.
    def index_ranges(stored, access, left = nil)
      slots = index_key_slots(stored, access.name)
      return index_set_ranges(stored, access, slots, left) if access.interval_set?
      prefix = ''.b
      access.equalities.each_with_index do |equality, position|
        agreed = agreed_key(slots[position], equality.sources, left)
        return [] unless agreed
        prefix += slots[position].tagged(agreed)
      end
      if access.endpoint
        bound = under_prefix(prefix, slot_interval(KeyBound.new, slots[access.equalities.length]))
      elsif access.range
        logical = logical_interval(access.range.terms, slots[access.equalities.length], left)
        return [] unless logical
        bound = under_prefix(prefix, slot_interval(logical, slots[access.equalities.length]))
      else
        bound = prefix_bound(prefix)
      end
      bound.empty? ? [] : [bound]
    end

    # A bound source's value, or :unknown when it cannot be computed.
    def bound_value(source, left)
      return source.value if source.kind == :literal
      return left[source.value[1]] if source.kind == :outer && source.extra.is_a?(Hash) && source.extra[:native_sibling]
      unmetered_storage_scope { evaluate(source, EMPTY_BOUND_ROW) }
    rescue Error => error
      # A stored value that cannot be read is not a bound that cannot be computed.
      raise if error.sqlstate == 'XX001'
      :unknown
    end
    EMPTY_BOUND_ROW = [].freeze

    private

    def primary_key_slots(stored)
      metadata = stored[:native_primary_metadata]
      metadata[:types].each_index.map { |index| KeySlot.new(stored[:native_primary_codec], metadata[:types][index], metadata[:collations]&.[](index)) }
    end

    def index_key_slots(stored, name)
      metadata = stored[:native_secondary_metadata].fetch(name)
      metadata[:types].each_index.map do |index|
        KeySlot.new(stored[:native_secondary_codec], metadata[:types][index], metadata[:collations]&.[](index), *metadata[:orders][index])
      end
    end

    def prefix_bound(prefix)
      prefix.empty? ? KeyBound.new : KeyBound.new(prefix, true, prefix_successor(prefix), false)
    end

    # A term's key in ascending order and whether its own endpoint belongs to
    # the range; :empty when no key can satisfy it, nil when it has no key.
    def bound_key(slot, operator, source, left)
      bound_value_key(slot, operator, bound_value(source, left))
    end

    # Whether every key of the slot's type satisfies a term.
    def every_key?(slot, term)
      value = bound_value(term.source, nil)
      return false if value == :unknown || value.nil?
      value = normalize_scan_bound(slot.type, value)
      value != :unmatchable && scan_term_bound(slot.type, term.op, value) == :drop
    end

    def bound_value_key(slot, operator, value)
      return if value == :unknown
      return :empty if value.nil?
      value = normalize_scan_bound(slot.type, value)
      return if value == :unmatchable
      adjusted = scan_term_bound(slot.type, operator, value)
      return if adjusted == :drop
      return :empty if adjusted == :empty
      operator, value = adjusted
      [slot.codec.key_body(slot.type, statistics_value(slot.type, value), slot.collation).b, %w[= >= <=].include?(operator)]
    rescue Error
      nil
    end

    # The one key all of a column's equalities name, or nil.
    def agreed_key(slot, sources, left)
      agreed = nil
      sources.each do |source|
        key, = bound_key(slot, '=', source.expression, left)
        return if key.nil? || key == :empty || agreed && agreed != key
        agreed = key
      end
      agreed
    end

    # The bytes of the equalities on a primary key's leading columns. Nil: no
    # row. A KeyBound: a float the key cannot hold leaves the prefix before it.
    def primary_equality_prefix(access, slots, left)
      prefix = ''.b
      access.equalities.each_with_index do |equality, position|
        slot = slots[position]
        agreed = nil
        equality.sources.each do |source|
          key, = bound_key(slot, '=', source.expression, left)
          return if key == :empty
          return PlanFacts::FLOAT_TYPES.include?(slot.type) ? prefix_bound(prefix) : nil if key.nil?
          return if agreed && agreed != key
          agreed = key
        end
        equality.ranges.each do |term|
          key, inclusive = bound_key(slot, term.op, term.source, left)
          return if key == :empty
          next unless key
          order = agreed <=> key
          order = -order if %w[< <=].include?(term.op)
          return if order.negative? || order.zero? && !inclusive
        end
        prefix += agreed
      end
      prefix
    end

    # The keys that satisfy every term, or nil when none can.
    def logical_interval(terms, slot, left)
      bound = KeyBound.new
      terms.each do |term|
        key, inclusive = bound_key(slot, term.op, term.source, left)
        return if key == :empty || key.nil? && term.op == '='
        next unless key
        bound.raise_low(key, inclusive) if %w[= > >=].include?(term.op)
        bound.lower_high(key, inclusive) if %w[= < <=].include?(term.op)
      end
      bound unless bound.empty?
    end

    # The keys an `= ANY` source names, in element order, or nil when its
    # subquery has not run: the set then widens to every key.
    def point_keys(slot, source, left)
      if source.kind == :query_membership
        rows = membership_rows(source) or return
        values = rows.map(&:first)
      elsif source.kind == :array
        values = source.args.map { |element| bound_value(element, left) }
      else
        values = bound_value(source, left)
        return [] unless values.is_a?(Array)
      end
      values.filter_map do |value|
        key, = bound_value_key(slot, '=', value)
        key unless key.nil? || key == :empty
      end
    end

    def key_point(key) = KeyBound.new(key, true, key, true)

    # Each interval of a member's set and its clip, as canonical intervals.
    def member_intervals(member, slot, left)
      clip = member.clip.empty? ? KeyBound.new : logical_interval(member.clip, slot, left)
      return [] unless clip
      return [clip] unless member.intervals
      found = []
      member.intervals.each do |interval|
        own = interval.terms.empty? ? KeyBound.new : logical_interval(interval.terms, slot, left)
        next unless own
        own = own.clip(clip)
        if interval.array
          keys = point_keys(slot, interval.array, left)
          keys ? keys.each { |key| found << key_point(key).clip(own) } : found << own
        else
          found << own
        end
      end
      # Points of a bytes(n) host type are seeks of their own in every core, but for the class of uuid.
      merge_key_bounds(found.reject(&:empty?), fixed_key?(slot) && [nil, 16].include?(host_type(slot.type)&.width))
    end

    # A point member's distinct keys, ascending; nil when they are unknown.
    def member_points(member, slot, left)
      clip = member.clip.empty? ? KeyBound.new : logical_interval(member.clip, slot, left)
      return [] unless clip
      return [clip.low] unless member.intervals
      keys = []
      member.intervals.each do |interval|
        own = interval.terms.empty? ? KeyBound.new : logical_interval(interval.terms, slot, left)
        next unless own
        own = own.clip(clip) if interval.array
        points = interval.array ? point_keys(slot, interval.array, left) : [own.low]
        return unless points
        within = interval.array ? own : clip
        keys.concat(points.reject { |key| key_point(key).clip(within).empty? })
      end
      keys.uniq.sort
    end

    # The points of a tuple's members as key prefixes in byte order, the last
    # member's intervals when it is a range, and how many members were read. A
    # later member that would take the product over the cap ends the walk.
    def expand_key_prefixes(members, slots, left, tagged:)
      prefixes, final, consumed = [''.b], nil, 0
      members.each_with_index do |member, position|
        slot = slots[position]
        points = member.point ? member_points(member, slot, left) : nil
        break if member.point && points.nil?
        intervals = member_intervals(member, slot, left) unless member.point
        count = (points || intervals).length
        return [[], nil, 0] if count.zero?
        break if position.positive? && count > 1 && count > MAX_KEY_SET_POINTS / prefixes.length
        consumed += 1
        if intervals
          final = intervals
          break
        end
        points = points.map { |key| slot.tagged(key) }.sort if tagged
        prefixes = prefixes.flat_map { |prefix| points.map { |key| prefix + key } }
      end
      [prefixes, final, consumed]
    end

    def primary_set_ranges(access, slots, left)
      return member_intervals(access.members.first, slots.first, left) if access.key_count == 1
      prefixes, final, consumed = expand_key_prefixes(access.members, slots, left, tagged: false)
      ranges = prefixes.flat_map do |prefix|
        if final
          final.filter_map { |interval| bare_interval(prefix, interval) }
        else
          [consumed == access.key_count ? key_point(prefix) : prefix_bound(prefix)]
        end
      end
      merge_key_bounds(ranges.reject(&:empty?), slots.all? { |slot| fixed_key?(slot) })
    end

    # A final member's interval below a bare key prefix.
    def bare_interval(prefix, interval)
      bound = prefix_bound(prefix)
      if interval.low
        low = prefix + interval.low
        low = prefix_successor(low) unless interval.low_inclusive
        return unless low
        bound.low, bound.low_inclusive = low, true
      end
      if interval.high
        high = prefix + interval.high
        bound.high, bound.high_inclusive = interval.high_inclusive ? prefix_successor(high) : high, false
      end
      bound
    end

    def index_set_ranges(stored, access, slots, left)
      prefixes, final, consumed = expand_key_prefixes(access.members, slots, left, tagged: true)
      ranges = prefixes.flat_map do |prefix|
        next [prefix_bound(prefix)] unless final
        final.map { |interval| under_prefix(prefix, slot_interval(interval, slots[consumed - 1])) }.reject(&:empty?)
      end
      ranges = ranges.sort_by.with_index { |range, index| [range.low || ''.b, index] }
      fixed = slots.all? { |slot| fixed_key?(slot) }
      fixed && ranges.length > 1 ? merge_key_bounds(ranges, true) : ranges
    end

    # A column's logical interval as its index slot stores it: the region of
    # present values, tightened by each end. A descending slot swaps the ends.
    def slot_interval(logical, slot)
      tag = [slot.present].pack('C')
      bound = KeyBound.new(tag, true, prefix_successor(tag), false)
      ends = []
      ends << [logical.low, logical.low_inclusive, true] if logical.low
      ends << [logical.high, logical.high_inclusive, false] if logical.high
      ends.each do |key, inclusive, low|
        body = slot.tagged(key)
        if low != !!slot.descending
          body = prefix_successor(body) unless inclusive
          return KeyBound.new(tag, true, tag, false) unless body
          bound.raise_low(body, true)
        else
          body = prefix_successor(body) if inclusive
          bound.lower_high(body, false) if body
        end
      end
      bound
    end

    def under_prefix(prefix, bound)
      KeyBound.new(prefix + (bound.low || ''.b), bound.low.nil? || bound.low_inclusive,
                   bound.high ? prefix + bound.high : prefix_successor(prefix), bound.high && bound.high_inclusive || false)
    end

    # Joins intervals that overlap or touch. Between fixed-width keys, closed
    # intervals whose ends are neighbours touch too.
    def merge_key_bounds(bounds, fixed)
      ordered = bounds.sort_by.with_index { |bound, index| [bound.low ? 1 : 0, bound.low || ''.b, bound.low_inclusive ? 0 : 1, index] }
      ordered.each_with_object([]) do |bound, merged|
        current = merged.last
        if current.nil? || !touching?(current, bound, fixed)
          merged << bound.dup
        elsif current.high && (bound.high.nil? || (order = bound.high <=> current.high).positive? || order.zero? && bound.high_inclusive)
          current.high, current.high_inclusive = bound.high, bound.high && bound.high_inclusive
        end
      end
    end

    def touching?(current, following, fixed)
      return true if current.high.nil? || following.low.nil?
      order = following.low <=> current.high
      return true if order.negative? || order.zero? && (current.high_inclusive || following.low_inclusive)
      fixed && current.high_inclusive && following.low_inclusive && prefix_successor(current.high) == following.low
    end

    # A host type's keys are as wide as its layout class (layout-classes.md §3).
    def fixed_key?(slot) = !slot.codec.fixed_width(slot.type).nil?
  end
  Engine.include(ScanBounds)
end
