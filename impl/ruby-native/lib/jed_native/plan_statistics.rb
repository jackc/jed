# frozen_string_literal: true

module JedNative
  # One base table as the planner sees it: its catalog entry, resident tree
  # facts, and the current statistics of each column (statistics.md §6).
  class PlanTable
    attr_reader :stored, :offset, :nullable, :engine

    # A table by the name it has among those of the engine, for a planner that waits for another version.
    Named = Struct.new(:name, :offset, :nullable)

    def initialize(engine, stored, offset, nullable: false)
      @engine = engine
      @stored = stored
      @offset = offset
      @nullable = nullable
      @statistics = {}
    end

    def name = @stored[:name]
    def columns = @stored[:columns]
    def column_type(ordinal) = @stored[:columns][ordinal][:type]
    def rows = @stored[:rows].length

    def height
      primary = @stored[:native_primary_metadata]
      primary ? primary[:height] || 0 : rows.zero? ? 0 : 1
    end

    def nodes
      primary = @stored[:native_primary_metadata]
      primary ? primary[:node_count] || 0 : rows.zero? ? 0 : 1
    end

    # An attached database's table plans full scans only.
    def attachment?
      database = @stored[:database]
      !database.nil? && !%w[main temp].include?(database)
    end

    def primary_key = @primary_key ||= @engine.send(:primary_ordinals, @stored)

    def local(global)
      ordinal = global - @offset
      ordinal if ordinal >= 0 && ordinal < columns.length
    end

    # Whether the table has been analyzed.
    def statistics? = !@stored[:storage_statistics].to_a.empty?

    def fact(ordinal)
      @facts ||= (@stored[:storage_statistics] || []).to_h { |entry| [entry[:column], entry] }
      @facts[ordinal]
    end

    # nil when the column has no usable facts.
    def statistics(ordinal)
      return @statistics[ordinal] if @statistics.key?(ordinal)

      fact = fact(ordinal)
      usable = fact && !(fact[:analyzed_rows].zero? && !rows.zero?)
      @statistics[ordinal] = usable ? ColumnStatistics.new(self, ordinal, fact) : nil
    end

    def codec = @codec ||= @engine.send(:statistics_codec)

    def key_body(ordinal, value)
      column = columns[ordinal]
      codec.key_body(column[:type], value, column[:collation] == 'C' ? nil : column[:collation])
    end

    def storage_value(ordinal, value) = @engine.send(:statistics_value, column_type(ordinal), value)
  end

  # Column facts scaled from the analyzed population to the current row count.
  class ColumnStatistics
    # A value's position in the column's key order. `beyond` is -1 or 1 for an
    # integer outside the column's type, which has no key.
    Probe = Struct.new(:key, :value, :beyond)

    attr_reader :fact, :rows, :nulls, :nonnull, :ndv, :average_width, :mcv, :residual

    def initialize(table, ordinal, fact)
      @table = table
      @ordinal = ordinal
      @fact = fact
      @rows = table.rows
      @nulls = [EstimateMath.scale(@rows, fact[:null_count], fact[:analyzed_rows]), @rows].min
      @nonnull = @rows - @nulls
      analyzed = fact[:analyzed_rows] - fact[:null_count]
      @ndv = scaled_distinct(fact[:distinct_count], analyzed)
      @average_width = (fact[:width_sum] + analyzed - 1) / analyzed if analyzed.positive?
      remaining = @nonnull
      sampled = 0
      @mcv = (fact[:mcv] || []).map do |value, frequency|
        count = [EstimateMath.scale(@rows, frequency, fact[:sample_rows]), remaining].min
        remaining -= count
        sampled += frequency
        [value, count]
      end
      @residual = remaining
      @complete = !fact[:stale] && fact[:sample_rows] == fact[:analyzed_rows] && sampled == fact[:sample_nonnull_rows]
    end

    # Every current value is one of the most common values.
    def complete? = @complete

    def histogram = @fact[:histogram] || []
    def common_values = @mcv.map(&:first)

    def average_equality
      EstimateMath.scale(@nonnull, 1, [1, @ndv].max)
    end

    def mcv_keys = @mcv_keys ||= @mcv.map { |value, count| [@table.key_body(@ordinal, value), count] }

    def equality_rows(probe)
      return 0 unless probe.beyond.zero?

      match = mcv_keys.find { |key, _| key == probe.key }
      return match[1] if match
      return 0 if @complete

      EstimateMath.scale(@residual, 1, [1, (@ndv || 0) - @mcv.length].max)
    end

    def comparison_rows(operator, probe)
      case operator
      when '=' then equality_rows(probe)
      when '<>' then @nonnull - equality_rows(probe)
      when '<' then less_rows(probe, false)
      when '<=' then less_rows(probe, true)
      when '>' then @nonnull - less_rows(probe, true)
      when '>=' then @nonnull - less_rows(probe, false)
      end
    end

    def paired_rows(lower, lower_operator, upper, upper_operator)
      unless lower.beyond.zero? && upper.beyond.zero?
        return [comparison_rows(lower_operator, lower), comparison_rows(upper_operator, upper)].min
      end

      common = mcv_keys.sum do |key, count|
        above = lower_operator == '>=' ? key >= lower.key : key > lower.key
        below = upper_operator == '<=' ? key <= upper.key : key < upper.key
        above && below ? count : 0
      end
      spread = if histogram.length >= 2
        histogram_rows(position(upper, upper_operator == '<=') - position(lower, lower_operator == '>'))
      else
        EstimateMath.scale(@residual, 1, 200)
      end
      [common + spread, @nonnull].min
    end

    private

    def scaled_distinct(distinct, analyzed)
      return nil unless distinct
      return 0 if analyzed.zero?

      if distinct * EstimatorData::STATISTICS_NDV_SCALE_DENOMINATOR > analyzed * EstimatorData::STATISTICS_NDV_SCALE_NUMERATOR
        distinct = EstimateMath.scale(@nonnull, distinct, analyzed)
      end
      [distinct, @nonnull].min
    end

    def less_rows(probe, inclusive)
      return @nonnull if probe.beyond.positive?
      return 0 if probe.beyond.negative?

      common = mcv_keys.sum { |key, count| (inclusive ? key <= probe.key : key < probe.key) ? count : 0 }
      spread = histogram.length >= 2 ? histogram_rows(position(probe, inclusive)) : EstimateMath.scale(@residual, 1, 3)
      [common + spread, @nonnull].min
    end

    def histogram_keys = @histogram_keys ||= histogram.map { |value| @table.key_body(@ordinal, value) }

    def histogram_rows(span)
      parts = (histogram.length - 1) * EstimatorData::STATISTICS_INTERPOLATION_SCALE
      [EstimateMath.scale(@residual, [span, 0].max, parts), @residual].min
    end

    # The share of the histogram below a value, in units of one bucket divided
    # by the interpolation scale (statistics.md §6.2).
    def position(probe, inclusive)
      scale = EstimatorData::STATISTICS_INTERPOLATION_SCALE
      keys = histogram_keys
      below = keys.bsearch_index { |key| key >= probe.key } || keys.length
      through = keys.bsearch_index { |key| key > probe.key } || keys.length
      type = Types.normalize(@table.column_type(@ordinal))
      engine = @table.engine
      return (inclusive ? through : below) * scale unless engine.send(:statistics_interpolating?, type)
      return (inclusive ? through - 1 : below) * scale if below < through
      return 0 if below.zero?
      return (keys.length - 1) * scale if below == keys.length

      value = @table.storage_value(@ordinal, probe.value)
      offset = engine.send(:statistics_bucket_offset, type, histogram[below - 1], value, histogram[below], scale)
      (below - 1) * scale + (offset || scale)
    end
  end
end
