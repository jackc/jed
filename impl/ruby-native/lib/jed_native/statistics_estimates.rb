# frozen_string_literal: true

module JedNative
  # Statistics are already resident catalog facts. All interpolation uses exact
  # integer fractions; no sampled row or index leaf is read while planning.
  module StatisticsEstimates
    private

    INTERPOLATING_TYPES = %w[i16 i32 i64 date time timestamp timestamptz decimal].freeze

    # The types with an exact numeric distance between values.
    def statistics_interpolating?(type) = INTERPOLATING_TYPES.include?(type)

    # floor(S × (v - lo) / (hi - lo)), exactly. Dates and times compare
    # by their stored integers, whose ±infinity sentinels are the extremes.
    def statistics_bucket_offset(type, low, value, high, scale)
      if type == 'decimal'
        low, value, high = [low, value, high].map { |item| Decimal.parse(item) }
        offset = statistics_rational(value) - statistics_rational(low)
        width = statistics_rational(high) - statistics_rational(low)
        return nil if width <= 0 || offset.negative?
        return (scale * offset / width).floor.clamp(0, scale)
      end
      return nil unless [low, value, high].all? { |item| item.is_a?(Integer) }
      return nil if high <= low || value < low || value >= high
      scale * (value - low) / (high - low)
    end

    def statistics_rational(decimal) = Rational(decimal.coefficient, 10**decimal.scale)

  end
  Engine.prepend(StatisticsEstimates)
end
