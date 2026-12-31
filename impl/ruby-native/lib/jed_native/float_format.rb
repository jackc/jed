# frozen_string_literal: true

module JedNative
  module FloatFormat
    module_function
    def render(value, width = 64)
      return 'NaN' if value.nan?
      return value.positive? ? 'Infinity' : '-Infinity' if value.infinite?
      negative = value.negative? || value.zero? && (1.0 / value).negative?
      return negative ? '-0' : '0' if value.zero?
      width == 32 ? render_f32(value.abs, negative) : render_f64(value, negative)
    end

    # Ruby writes the shortest digits too. It also accepts a decimal that lies exactly between two floats, which
    # PostgreSQL does not, but a decimal of at most 17 digits can lie there only from 2**53 on. Larger values than
    # 1e15, which Ruby writes in two ways, are left to the search.
    def render_f64(value, negative)
      size = value.abs
      return searched(size, negative, 64) if size >= 1e15
      text = value.to_s
      return text.sub('.0e', 'e') if size < 1e-4
      text.end_with?('.0') ? text.byteslice(0, text.bytesize - 2) : text
    end

    # The nearest decimal of 6, 7, 8 or 9 digits, the first that lies between the midpoints to the floats beside it.
    # An f64 holds these midpoints exactly, so a decimal that reads as one of them is left to the exact search.
    def render_f32(value, negative)
      fraction, exponent = Math.frexp(value)
      return searched(value, negative, 32) if fraction == 0.5 || exponent < -125
      half = Math.ldexp(1.0, exponent - 25)
      lower, upper, places = value - half, value + half, 5
      while places < 9
        text = Kernel.format('%.*e', places, value)
        read = text.to_f
        return searched(value, negative, 32) if read == lower || read == upper
        if read > lower && read < upper
          mark = text.index('e')
          return written(text.byteslice(0, mark).delete('.').sub(/0+\z/, ''), text.byteslice(mark + 1..).to_i, negative, 6)
        end
        places += 1
      end
      searched(value, negative, 32)
    end

    # Search exact decimal candidates inside the float's open rounding interval.
    # Open endpoints reproduce PostgreSQL's shortest output, including midpoint
    # cases where the host's usual Float#to_s chooses a different representation.
    def searched(value, negative, width)
      if width == 32
        bits = [value].pack('g').unpack1('N')
        mantissa = bits & 0x7fffff
        exponent = (bits >> 23) & 255
        lower_tight = mantissa.zero? && exponent > 1
        mantissa |= 1 << 23 if exponent.positive?
        power = exponent.zero? ? -149 : exponent - 150
      else
        bits = [value].pack('G').unpack1('Q>')
        mantissa = bits & ((1 << 52) - 1)
        exponent = (bits >> 52) & 2047
        lower_tight = mantissa.zero? && exponent > 1
        mantissa |= 1 << 52 if exponent.positive?
        power = exponent.zero? ? -1074 : exponent - 1075
      end
      unit = power.negative? ? Rational(1, 1 << -power) : Rational(1 << power)
      exact = mantissa * unit
      lower = exact - unit / (lower_tight ? 4 : 2)
      upper = exact + unit / 2
      # Digit count of the exact rational locates its leading decimal exponent.
      top = exact.numerator.to_s.length - exact.denominator.to_s.length
      top -= 1 if exact < power10(top)
      digits = nil
      n = 1
      loop do
        q = top - n + 1
        factor = power10(q)
        scaled = exact / factor
        lo = scaled.floor
        hi = lo + 1
        lo_inside = lo * factor > lower
        hi_inside = hi * factor < upper
        if lo_inside || hi_inside
          pick = if lo_inside && hi_inside
                   remainder = scaled - lo
                   remainder < Rational(1, 2) || (remainder == Rational(1, 2) && lo.even?) ? lo : hi
                 elsif lo_inside then lo else hi
                 end
          digits = pick.to_s
          top = q + digits.length - 1
          digits = digits.sub(/0+\z/, '')
          break
        end
        n += 1
      end
      written(digits, top, negative, width == 32 ? 6 : 15)
    end

    # The digits after a sign, with an exponent below 1e-4 and from the threshold on.
    def written(digits, top, negative, threshold)
      sign = negative ? '-' : ''
      if top < -4 || top >= threshold
        fraction = digits.length > 1 ? '.' + digits[1..] : ''
        sign + digits[0] + fraction + 'e' + (top.negative? ? '-' : '+') + top.abs.to_s.rjust(2, '0')
      elsif top.negative?
        sign + '0.' + '0' * (-top - 1) + digits
      elsif top + 1 >= digits.length
        sign + digits + '0' * (top + 1 - digits.length)
      else
        sign + digits[0, top + 1] + '.' + digits[top + 1..]
      end
    end
    def power10(power) = power.negative? ? Rational(1, 10**-power) : Rational(10**power)
  end
end
