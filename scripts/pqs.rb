# frozen_string_literal: true

# scripts/pqs.rb — the in-harness expression generator and evaluator behind the `pqs` (pivoted
# query synthesis) metamorphic scenario of scripts/norec_gen.rb (spec/design/conformance.md §8.1).
#
# PQS (Rigger & Su, OSDI 2020) picks a row of a table — the pivot — builds a random predicate,
# evaluates it on the pivot in the test harness, and rectifies it so that it is TRUE there: `p` when
# it evaluated TRUE, `NOT (p)` when FALSE, `(p) IS NULL` when NULL. The engine must return the pivot
# for the rectified predicate. Because this evaluator is total over the subset below, the scenario
# goes one step further: it evaluates the predicate on every row, so each query's expected rows are
# known exactly by construction (the pivot among them), and projected expressions are checked value
# by value.
#
# The subset (conformance.md §8.1 is the contract; keep the two in step):
#   types      i32 (column a), i64 (column b), text (column c, C collation), boolean (column d),
#              time (column e), and NULL of each (typed: NULL::i32, NULL::text, NULL::boolean,
#              NULL::time)
#   integer    literals -20..20, unary -, + - * / %, abs, coalesce, nullif, greatest, least,
#              CASE WHEN … THEN … ELSE … END, length(text)
#   text       literals from a fixed non-empty ASCII set, ||, upper, lower, coalesce, CASE
#   time       TIME '…' literals from a fixed set (00:00:00 and 24:00:00 among them), ± interval
#              'N minutes' (wrapping modulo a day, time.md §6), coalesce
#   boolean    literals, = <> < <= > >= on integers, on text and on times, AND OR NOT,
#              IS [NOT] NULL, IS [NOT] DISTINCT FROM (integers, times), BETWEEN (integers, times),
#              IN (list), LIKE with % and _
#
# Semantics are PostgreSQL's: NULL propagates through operators and functions; AND / OR / NOT are
# Kleene; IN is NULL when nothing matches and the value or a list element is NULL; integer division
# truncates toward zero and % takes the dividend's sign; text compares by bytes. An expression that
# could raise anywhere on the table — a zero divisor, or an intermediate integer outside the i32
# range (the narrowest type an operand may have) — is discarded and drawn again, so no generated
# query depends on evaluation order or short-circuiting, which SQL leaves open.

module PQS
  INT_MIN = -2**31
  INT_MAX = 2**31 - 1
  TEXTS = %w[a ab abc B Ba z zz x_y Qq].freeze
  LIKE_PATTERNS = %w[a% %b% _ __ %z a_c %].freeze
  DAY_US = 86_400_000_000
  TIMES_US = [0, 1_500_000, 3_600_000_000, 45_296_500_000, 45_296_500_001, 82_800_000_000,
              86_399_999_999, DAY_US].freeze

  # A time of day in microseconds since midnight, compared numerically, rendered as time_out.
  TimeV = Struct.new(:us) do
    include Comparable

    def <=>(other) = us <=> other.us

    def to_s
      h, rem = us.divmod(3_600_000_000)
      m, rem = rem.divmod(60_000_000)
      sec, frac = rem.divmod(1_000_000)
      base = format("%02d:%02d:%02d", h, m, sec)
      frac.zero? ? base : "#{base}.#{format('%06d', frac).sub(/0+\z/, '')}"
    end
  end

  # An evaluation error: the expression is discarded.
  class Raise < StandardError; end

  # A node: `sql` renders it; `ev` evaluates it on a row hash {a:, b:, c:, d:}.
  Node = Struct.new(:sql, :type, :ev)

  module_function

  def chk(v)
    raise Raise if v.is_a?(Integer) && (v < INT_MIN || v > INT_MAX)

    v
  end

  def k_and(x, y)
    return false if x == false || y == false
    return nil if x.nil? || y.nil?

    true
  end

  def k_or(x, y)
    return true if x == true || y == true
    return nil if x.nil? || y.nil?

    false
  end

  def k_not(x) = x.nil? ? nil : !x

  def cmp(op, x, y)
    return nil if x.nil? || y.nil?

    c = x <=> y
    case op
    when "=" then c.zero?
    when "<>" then !c.zero?
    when "<" then c.negative?
    when "<=" then c <= 0
    when ">" then c.positive?
    when ">=" then c >= 0
    end
  end

  def tdiv(x, y)
    raise Raise if y.zero?

    q = x.abs / y.abs
    (x.negative? ^ y.negative?) ? -q : q
  end

  def like(s, pat)
    re = pat.chars.map { |ch| { "%" => ".*", "_" => "." }.fetch(ch) { Regexp.escape(ch) } }.join
    s.match?(/\A#{re}\z/m)
  end

  def lit(v, type)
    return Node.new("NULL::#{{ int: 'i32', text: 'text', bool: 'boolean', time: 'time' }[type]}", type, ->(_r) {}) if v.nil?

    sql = case type
          when :int then v.negative? ? "(#{v})" : v.to_s
          when :text then "'#{v}'"
          when :time then "TIME '#{v}'"
          else v.to_s
          end
    Node.new(sql, type, ->(_r) { v })
  end

  # Random expression generators. `d` is the remaining depth; a leaf is a column or a literal.
  class Gen
    def initialize(rng)
      @rng = rng
    end

    def pick(arr) = arr.sample(random: @rng)

    def chance(p) = @rng.rand < p

    def node(type, d)
      case type
      when :int then int(d)
      when :text then text(d)
      when :time then time(d)
      else bool(d)
      end
    end

    def time(d)
      if d <= 0 || chance(0.3)
        return case @rng.rand(5)
               when 0, 1 then Node.new("e", :time, ->(r) { r[:e] })
               when 2 then PQS.lit(nil, :time)
               else PQS.lit(TimeV.new(pick(TIMES_US)), :time)
               end
      end
      case @rng.rand(3)
      when 0
        x = time(d - 1)
        n = pick([-1500, -90, -1, 1, 30, 60, 1440])
        Node.new("(#{x.sql} + interval '#{n} minutes')", :time, lambda { |r|
          (v = x.ev.(r)).nil? ? nil : TimeV.new((v.us + n * 60_000_000) % DAY_US)
        })
      when 1
        x = time(d - 1)
        y = time(d - 1)
        Node.new("coalesce(#{x.sql}, #{y.sql})", :time, lambda { |r|
          u = x.ev.(r)
          v = y.ev.(r)
          u.nil? ? v : u
        })
      else
        Node.new("e", :time, ->(r) { r[:e] })
      end
    end

    def int(d)
      if d <= 0 || chance(0.25)
        return case @rng.rand(5)
               when 0 then Node.new("a", :int, ->(r) { r[:a] })
               when 1 then Node.new("b", :int, ->(r) { r[:b] })
               when 2 then PQS.lit(nil, :int)
               else PQS.lit(@rng.rand(-20..20), :int)
               end
      end
      case @rng.rand(11)
      when 0
        x = int(d - 1)
        Node.new("(- #{x.sql})", :int, ->(r) { (v = x.ev.(r)).nil? ? nil : PQS.chk(-v) })
      when 1, 2
        x = int(d - 1)
        y = int(d - 1)
        op = pick(%w[+ - *])
        Node.new("(#{x.sql} #{op} #{y.sql})", :int, lambda { |r|
          u = x.ev.(r)
          v = y.ev.(r)
          u.nil? || v.nil? ? nil : PQS.chk(u.send(op, v))
        })
      when 3
        x = int(d - 1)
        y = int(d - 1)
        op = pick(%w[/ %])
        Node.new("(#{x.sql} #{op} #{y.sql})", :int, lambda { |r|
          u = x.ev.(r)
          v = y.ev.(r)
          raise PQS::Raise if v&.zero?
          next nil if u.nil? || v.nil?

          q = PQS.tdiv(u, v)
          PQS.chk(op == "/" ? q : u - v * q)
        })
      when 4
        x = int(d - 1)
        Node.new("abs(#{x.sql})", :int, ->(r) { (v = x.ev.(r)).nil? ? nil : PQS.chk(v.abs) })
      when 5
        x = int(d - 1)
        y = int(d - 1)
        Node.new("coalesce(#{x.sql}, #{y.sql})", :int, lambda { |r|
          u = x.ev.(r)
          v = y.ev.(r)
          u.nil? ? v : u
        })
      when 6
        x = int(d - 1)
        y = int(d - 1)
        Node.new("nullif(#{x.sql}, #{y.sql})", :int, lambda { |r|
          u = x.ev.(r)
          v = y.ev.(r)
          !u.nil? && !v.nil? && u == v ? nil : u
        })
      when 7
        x = int(d - 1)
        y = int(d - 1)
        f = pick(%w[greatest least])
        Node.new("#{f}(#{x.sql}, #{y.sql})", :int, lambda { |r|
          vs = [x.ev.(r), y.ev.(r)].compact
          vs.empty? ? nil : (f == "greatest" ? vs.max : vs.min)
        })
      when 8
        c = bool(d - 1)
        x = int(d - 1)
        y = int(d - 1)
        Node.new("CASE WHEN #{c.sql} THEN #{x.sql} ELSE #{y.sql} END", :int, lambda { |r|
          cv = c.ev.(r)
          u = x.ev.(r)
          v = y.ev.(r)
          cv == true ? u : v
        })
      else
        t = text(d - 1)
        Node.new("length(#{t.sql})", :int, ->(r) { (v = t.ev.(r)).nil? ? nil : v.length })
      end
    end

    def text(d)
      if d <= 0 || chance(0.3)
        return case @rng.rand(4)
               when 0, 1 then Node.new("c", :text, ->(r) { r[:c] })
               when 2 then PQS.lit(nil, :text)
               else PQS.lit(pick(TEXTS), :text)
               end
      end
      case @rng.rand(5)
      when 0
        x = text(d - 1)
        y = text(d - 1)
        Node.new("(#{x.sql} || #{y.sql})", :text, lambda { |r|
          u = x.ev.(r)
          v = y.ev.(r)
          u.nil? || v.nil? ? nil : u + v
        })
      when 1
        x = text(d - 1)
        f = pick(%w[upper lower])
        Node.new("#{f}(#{x.sql})", :text, ->(r) { (v = x.ev.(r)).nil? ? nil : (f == "upper" ? v.upcase : v.downcase) })
      when 2
        x = text(d - 1)
        y = text(d - 1)
        Node.new("coalesce(#{x.sql}, #{y.sql})", :text, ->(r) { (u = x.ev.(r)).nil? ? y.ev.(r) : (y.ev.(r); u) })
      when 3
        c = bool(d - 1)
        x = text(d - 1)
        y = text(d - 1)
        Node.new("CASE WHEN #{c.sql} THEN #{x.sql} ELSE #{y.sql} END", :text, lambda { |r|
          cv = c.ev.(r)
          u = x.ev.(r)
          v = y.ev.(r)
          cv == true ? u : v
        })
      else
        Node.new("c", :text, ->(r) { r[:c] })
      end
    end

    def bool(d)
      if d <= 0 || chance(0.15)
        return case @rng.rand(4)
               when 0, 1 then Node.new("d", :bool, ->(r) { r[:d] })
               when 2 then PQS.lit(nil, :bool)
               else PQS.lit(chance(0.5), :bool)
               end
      end
      case @rng.rand(10)
      when 0, 1
        ty = pick(%i[int int text time])
        x = node(ty, d - 1)
        y = node(ty, d - 1)
        op = pick(%w[= <> < <= > >=])
        Node.new("(#{x.sql} #{op} #{y.sql})", :bool, ->(r) { PQS.cmp(op, x.ev.(r), y.ev.(r)) })
      when 2
        x = bool(d - 1)
        y = bool(d - 1)
        op = pick(%w[AND OR])
        Node.new("(#{x.sql} #{op} #{y.sql})", :bool, lambda { |r|
          u = x.ev.(r)
          v = y.ev.(r)
          op == "AND" ? PQS.k_and(u, v) : PQS.k_or(u, v)
        })
      when 3
        x = bool(d - 1)
        Node.new("(NOT #{x.sql})", :bool, ->(r) { PQS.k_not(x.ev.(r)) })
      when 4
        x = node(pick(%i[int text bool time]), d - 1)
        neg = chance(0.5)
        Node.new("(#{x.sql} IS #{neg ? 'NOT ' : ''}NULL)", :bool, ->(r) { x.ev.(r).nil? ^ neg })
      when 5
        ty = pick(%i[int int time])
        x = node(ty, d - 1)
        y = node(ty, d - 1)
        neg = chance(0.5)
        Node.new("(#{x.sql} IS #{neg ? 'NOT ' : ''}DISTINCT FROM #{y.sql})", :bool, lambda { |r|
          u = x.ev.(r)
          v = y.ev.(r)
          distinct = u.nil? || v.nil? ? !(u.nil? && v.nil?) : u != v
          distinct ^ neg
        })
      when 6
        ty = pick(%i[int int time])
        x = node(ty, d - 1)
        lo = node(ty, d - 1)
        hi = node(ty, d - 1)
        Node.new("(#{x.sql} BETWEEN #{lo.sql} AND #{hi.sql})", :bool, lambda { |r|
          v = x.ev.(r)
          PQS.k_and(PQS.cmp(">=", v, lo.ev.(r)), PQS.cmp("<=", v, hi.ev.(r)))
        })
      when 7
        x = int(d - 1)
        items = Array.new(@rng.rand(1..4)) { chance(0.2) ? nil : @rng.rand(-20..20) }
        list = items.map { |v| PQS.lit(v, :int).sql }.join(", ")
        neg = chance(0.3)
        Node.new("(#{x.sql} #{neg ? 'NOT ' : ''}IN (#{list}))", :bool, lambda { |r|
          v = x.ev.(r)
          res = if v.nil? then nil
                elsif items.include?(v) then true
                elsif items.include?(nil) then nil
                else false
                end
          neg ? PQS.k_not(res) : res
        })
      when 8
        x = text(d - 1)
        pat = pick(LIKE_PATTERNS)
        neg = chance(0.3)
        Node.new("(#{x.sql} #{neg ? 'NOT ' : ''}LIKE '#{pat}')", :bool, lambda { |r|
          v = x.ev.(r)
          res = v.nil? ? nil : PQS.like(v, pat)
          neg ? PQS.k_not(res) : res
        })
      else
        Node.new("d", :bool, ->(r) { r[:d] })
      end
    end
  end

  # Draw a node of `type` that evaluates without error on every row; nil after `tries` attempts.
  def draw(gen, type, depth, rows, tries: 50)
    tries.times do
      n = gen.node(type, depth)
      begin
        rows.each { |r| n.ev.(r) }
        return n
      rescue Raise
        next
      end
    end
    nil
  end

  def render(v)
    v.nil? ? "NULL" : v.to_s
  end
end
