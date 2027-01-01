# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# The shared corpus pins rows, errors and cost. These tests pin what it cannot see: that joins run by
# column where they should, and that they answer and charge exactly as the row lanes do wherever a limit
# falls.
module NativeCompiledJoinsTests
  module_function

  Off = { :@native_compilation_disabled => true }.freeze
  On = { :@native_compilation_immediate => true }.freeze
  # The row lanes in their compiled form.
  Rows = { :@native_compilation_immediate => true, :@native_columns_disabled => true }.freeze

  # Counts how the column lane left each join it was asked about.
  module Observed
    TALLY = Hash.new(0)
    def join_attempt(plan, role)
      held = @underway.held_inputs&.key?(plan)
      super.tap { |done| TALLY[done ? role : !held && @underway.held_inputs&.key?(plan) ? :declined : :skipped] += 1 }
    end
  end
  JedNative::Engine.prepend(Observed)

  # Counts the subqueries that a column program looks up.
  module Lookups
    TALLY = Hash.new(0)
    def query_members(expression) = super.tap { |members| TALLY[members ? :members : :no_members] += 1 }
    def existence_table(join) = super.tap { |table| TALLY[table ? :existence : :no_existence] += 1 }
  end
  JedNative::Engine.prepend(Lookups)

  # Counts the rows that were tested one after another for an EXISTS that compares more than its key, and what
  # a program found among many.
  module Candidates
    TALLY = Hash.new(0)
    def found_by_column?(row) = super.tap { TALLY[:row] += 1 }
    def build = super.tap { TALLY[:row] += 1 }
  end
  JedNative::ExistenceProbes::BucketProbe.prepend(Candidates)
  module IndexedRuns
    def any?(...) = super.tap { |found| Candidates::TALLY[found] += 1 }
  end
  JedNative::ExistenceProbes::RunTest.prepend(IndexedRuns)

  # Counts how the bodies of correlated subqueries ran.
  module Bodies
    TALLY = Hash.new(0)
    def correlated_result(plan) = super.tap { |result| TALLY[result ? :program : :block] += 1 }
  end
  JedNative::Engine.prepend(Bodies)

  # Counts the sorts of one table that ran by column.
  module Sorts
    TALLY = Hash.new(0)
    def column_sort(...) = super.tap { |done| TALLY[!!done] += 1 }
  end
  JedNative::Engine.prepend(Sorts)

  # Counts the scans whose subqueries ran for their first row, under a limit.
  module FirstSubqueries
    TALLY = Hash.new(0)
    def run_first_subqueries(...) = super.tap { |ran| TALLY[!!ran] += 1 }
  end
  JedNative::Engine.prepend(FirstSubqueries)

  # Counts the folds of a scan that tests its rows with a subquery.
  module StagedFolds
    TALLY = Hash.new(0)
    def staged_groups(...) = super.tap { |rows| TALLY[!rows.nil?] += 1 }
  end
  JedNative::Engine.prepend(StagedFolds)

  # Counts the blocks whose joined rows were grouped or told apart by column.
  module Groups
    TALLY = Hash.new(0)
    def grouped_columns(...) = super.tap { |groups| TALLY[!groups.nil?] += 1 }
    def distinct_by_column(...) = super.tap { |rows| TALLY[!rows.nil?] += 1 }
  end
  JedNative::Engine.prepend(Groups)

  # Counts the scans that were narrowed and projected by column though the row lanes hold their rows first.
  module Scans
    TALLY = Hash.new(0)
    def project_scan(...) = super.tap { |done| TALLY[done == true] += 1 }
  end
  JedNative::Engine.prepend(Scans)

  # Counts the scans that a run of a join takes from an earlier one.
  module Kept
    TALLY = Hash.new(0)
    def input(_, index, *, &)
      TALLY[known(index) ? :kept : :read] += 1
      super
    end
  end
  JedNative::KeptJoin.prepend(Kept)

  # The memory account of the last statement. A cursor runs its statement on an engine of its own.
  module Accounts
    LAST = []
    def initialize(...)
      super
      LAST[0] = self
    end
  end
  JedNative::QueryMemoryAccount.prepend(Accounts)

  def assert(value, message) = (raise(message) unless value)

  def fill(database)
    random = Random.new(5)
    session = database.session
    session.execute('CREATE TABLE t (id i32 PRIMARY KEY, a i32, b i64, c text, d numeric(12,2), flag boolean, free numeric)')
    session.execute('CREATE TABLE u (id i32 PRIMARY KEY, a i32, wide i64, c text, d numeric(12,2), flag boolean)')
    session.execute('CREATE TABLE pairs (k i32, v i32, PRIMARY KEY (k, v))')
    session.execute('CREATE INDEX ON u (a)')
    maybe = ->(text) { random.rand(7).zero? ? 'NULL' : text }
    name = -> { "'#{%w[a bb été xxxxxxxxxxxxxxxxxxxxxxxx].sample(random: random)}#{random.rand(9)}'" }
    (1..300).each_slice(100) do |ids|
      session.execute("INSERT INTO t VALUES #{ids.map { |id| "(#{id}, #{maybe[random.rand(120)]}, #{maybe[[random.rand(150), 10**12].sample(random: random)]}, #{maybe[name[]]}, #{random.rand(90)}.25, #{maybe[random.rand(2).zero?]}, #{random.rand(5)}.5#{[nil, 0, 25][id % 3]})" }.join(', ')}")
    end
    session.execute("INSERT INTO u VALUES #{(1..90).map { |id| "(#{id}, #{maybe[random.rand(60)]}, #{maybe[random.rand(120)]}, #{maybe[name[]]}, #{random.rand(90)}.25, #{maybe[random.rand(2).zero?]})" }.join(', ')}")
    session.execute("INSERT INTO pairs VALUES #{(0...80).map { |v| "(#{v % 20}, #{v})" }.join(', ')}")
    session.execute('CREATE TABLE runs (id i32 PRIMARY KEY, k i32, v i32, c text)')
    session.execute('CREATE INDEX ON runs (k)')
    session.execute("INSERT INTO runs SELECT x, x % 4, x, 'n' || x FROM generate_series(1, 700) x")
    session.execute('CREATE TABLE owners (id uuid PRIMARY KEY, name text)')
    session.execute('CREATE TABLE things (id uuid PRIMARY KEY, owner uuid, other uuid, n i32)')
    session.execute('CREATE INDEX ON things (owner)')
    uuid = ->(number) { format("'%08x-0000-4000-8000-%012x'", number * 2_654_435_761 % (1 << 32), number) }
    session.execute("INSERT INTO owners VALUES #{(1..60).map { |id| "(#{uuid[id]}, 'o#{id}')" }.join(', ')}")
    session.execute("INSERT INTO things VALUES #{(1..320).map { |id| "(#{uuid[id + 40]}, #{maybe[uuid[id * 7 % 70]]}, #{maybe[uuid[id % 90]]}, #{id % 13})" }.join(', ')}")
    session.close
  end

  def stores
    JedNative.memory do |database|
      fill(database)
      yield database, :memory
    end
    Dir.mktmpdir('jed-compiled-joins-') do |directory|
      path = File.join(directory, 'joins.jed')
      JedNative.create(path) { |database| fill(database) }
      JedNative.open(path) { |database| yield database, :file }
    end
  end

  QUERIES = [
    # Hash joins: unique and repeated keys, two keys, text, outer joins, conditions beside the key.
    'SELECT count(*), sum(t.b), min(u.c) FROM t JOIN u ON t.a = u.id',
    'SELECT u.a, count(*), sum(t.d) FROM t JOIN u ON t.a = u.a GROUP BY u.a',
    'SELECT count(*), sum(t.id) FROM t JOIN u ON t.b = u.wide AND t.flag = u.flag WHERE t.d + u.d > 20',
    'SELECT t.c, count(u.id) FROM t LEFT JOIN u ON t.c = u.c AND u.a > 10 GROUP BY t.c',
    'SELECT t.id, u.c, u.d FROM t LEFT JOIN u ON t.a = u.a AND t.d < u.d',
    'SELECT u.id, t.id FROM t RIGHT JOIN u ON t.c = u.c AND t.id < 100',
    'SELECT count(*), sum(t.a), sum(u.a) FROM t FULL JOIN u ON t.b = u.wide',
    # Lookups by primary key and by index.
    'SELECT count(*), sum(u.a) FROM t LEFT JOIN u ON t.b = u.id AND u.flag',
    'SELECT t.id, u.c FROM u JOIN t ON t.id = u.wide WHERE u.d > 30 AND t.flag',
    'SELECT count(*), max(u.c) FROM t JOIN u ON u.a = t.a WHERE t.id < 80',
    'SELECT count(*), sum(p.v) FROM t JOIN pairs p ON p.k = t.a',
    # Pairs of rows.
    'SELECT count(*) FROM t JOIN u ON t.a < u.a WHERE t.id < 40',
    'SELECT count(*), sum(t.a) FROM t CROSS JOIN pairs p WHERE t.id < 20',
    # Several steps, and inputs that are not tables.
    'SELECT x.flag, count(*), sum(t.b) FROM t JOIN u x ON t.a = x.id JOIN u y ON x.a = y.id GROUP BY x.flag',
    'SELECT t.id, x.id, y.id FROM t LEFT JOIN u x ON t.a = x.id LEFT JOIN u y ON x.a = y.a',
    'SELECT count(*), sum(g.n) FROM t JOIN (SELECT a, count(*) AS n FROM u GROUP BY a) g ON g.a = t.a',
    # Rows for a later stage, and rows projected as they are joined.
    'SELECT t.id, u.d FROM t JOIN u ON t.a = u.id ORDER BY t.b, t.id, u.id LIMIT 9',
    'SELECT t.id, sum(u.d) OVER (ORDER BY t.id, u.id) FROM t JOIN u ON t.a = u.a',
    'SELECT DISTINCT t.flag, u.c FROM t JOIN u ON t.a = u.id ORDER BY 1, 2',
    "SELECT t.id * 2, coalesce(u.c, 'none') FROM t LEFT JOIN u ON t.a = u.id",
    # The rows that LIMIT and OFFSET leave.
    'SELECT t.id, u.c, t.c FROM t LEFT JOIN u ON t.a = u.id LIMIT 30 OFFSET 250',
    'SELECT t.id * 2, u.d FROM t LEFT JOIN u ON t.a = u.a ORDER BY t.c DESC NULLS LAST, u.d LIMIT 70',
    'SELECT t.id, u.id FROM t JOIN u ON t.a = u.id ORDER BY t.free, u.d DESC, t.id LIMIT 5 OFFSET 3',
    # Values that raise, or that have no typed column.
    'SELECT sum(1000 / (t.a - 7)) FROM t JOIN u ON t.a = u.id',
    'SELECT count(*) FROM t JOIN u ON t.a = u.id AND 1000 / (t.a - 7) > 1',
    'SELECT sum(t.free) FROM t JOIN u ON t.a = u.id',
    'SELECT 1000 / (t.a - 7), count(*) FROM t JOIN u ON t.a = u.id GROUP BY 1',
    # A relation looked up by key, one of whose own conditions has no program.
    'SELECT t.id, u.id FROM u JOIN t ON t.id = u.id WHERE u.id < 25 AND t.a > 5 AND t.a::f32 > 60',
    # Relations that an index finds as a whole.
    'SELECT t.id, u.id, u.c FROM u JOIN t ON t.b = u.wide WHERE u.a = 7',
    'SELECT count(*), sum(t.b) FROM t LEFT JOIN u ON t.c = u.c AND u.a < 20',
    # Keys that are uuids.
    'SELECT o.name, count(*), sum(h.n), min(h.other) FROM things h JOIN owners o ON o.id = h.owner GROUP BY o.name',
    'SELECT h.id, o.id, o.name FROM things h LEFT JOIN owners o ON o.id = h.other ORDER BY h.other DESC, h.id LIMIT 20',
    'SELECT o.id, h.id FROM owners o FULL JOIN things h ON h.other = o.id AND h.owner <> o.id',
    'SELECT owner, count(*), max(other) FROM things WHERE id > owner GROUP BY owner',
    'SELECT DISTINCT owner FROM things UNION SELECT other FROM things'
  ].freeze

  # Joins without hash keys, whose ON clause begins with an equality.
  KEYED_LOOPS = [
    'SELECT count(*), sum(u.id) FROM t JOIN u ON lower(t.c) = lower(u.c)',
    'SELECT t.id, u.id FROM t LEFT JOIN u ON t.a % 40 = u.a % 40',
    'SELECT u.id, t.id FROM t RIGHT JOIN u ON t.d = u.a + 0.25',
    'SELECT count(*), sum(t.a) FROM t FULL JOIN u ON t.free * 2 = u.id',
    'SELECT t.id, u.id FROM t FULL JOIN u ON lower(t.c) = lower(u.c) AND t.a % 9 < (u.a + t.id) % 9',
    'SELECT count(*) FROM t JOIN u ON 1000 / (t.a - 7) = u.id'
  ].freeze

  # Joins of what other statements answer, more than one of them or between tables.
  COMPUTED_INPUTS = [
    'WITH g AS MATERIALIZED (SELECT a, max(c) AS c FROM u GROUP BY a) SELECT t.id, x.c, y.c FROM t JOIN g x ON x.a = t.a LEFT JOIN g y ON y.a = t.a + 1',
    'SELECT v.k, count(t.id), min(u.c) FROM t JOIN (VALUES (1, true), (2, false)) v(k, f) ON v.f = t.flag JOIN u ON u.id = t.a GROUP BY v.k',
    # The scan before the derived table pays for its pattern, and pays again where the row lanes take the join over.
    "SELECT t.id, x.b FROM t JOIN (SELECT id, b FROM t ORDER BY id LIMIT 90) x ON t.b = x.b WHERE t.c ~ 'x[2-5]'"
  ].freeze

  # Decimals of any scale, in conditions, folds, projections and sorts.
  FREE_DECIMALS = [
    [:fold, 'SELECT count(*), sum(t.free), avg(t.free * 2) FROM t LEFT JOIN u ON t.a = u.id AND t.free > u.d'],
    [:rows, 'SELECT DISTINCT t.free, u.id FROM t RIGHT JOIN u ON t.a = u.id WHERE t.free < u.a OR t.free IS NULL'],
    [:project, 'SELECT t.id, t.free, u.c FROM t JOIN u ON t.a = u.id WHERE t.free > 2.5'],
    [:sort, 'SELECT t.id, t.free FROM t JOIN u ON t.a = u.id ORDER BY u.d, t.free DESC, t.id LIMIT 90'],
    [:project, 'WITH x AS (SELECT a, sum(free) AS s FROM t GROUP BY a) SELECT p.a, p.s FROM x p JOIN x q ON p.a = q.a + 1 WHERE p.s > q.s']
  ].freeze

  # Groups that a file database makes while it looks each row up by a primary key.
  PROBED_GROUPS = [
    'SELECT u.c, count(*) FROM t JOIN u ON t.a = u.id GROUP BY u.c',
    'SELECT t.a, u.c, count(*) FROM t JOIN u ON t.a = u.id GROUP BY u.c, t.a',
    'SELECT u.flag, sum(t.d), count(t.b) FROM t JOIN u ON t.a = u.id GROUP BY u.flag'
  ].freeze

  # Folds of a join whose rows a WHERE tests first.
  PICKED_GROUPS = [
    'SELECT count(*), sum(t.d) FROM t JOIN u ON t.a = u.id WHERE t.b > u.a',
    'SELECT u.flag, count(*), max(t.b) FROM t LEFT JOIN u ON t.a = u.id WHERE u.id IS NULL OR t.b > u.wide GROUP BY u.flag'
  ].freeze

  # Groups and distinct rows of a join that hold more than running totals.
  JOINED_GROUPS = [
    'SELECT u.c, count(DISTINCT t.c), count(DISTINCT t.d) FROM t JOIN u ON t.a = u.id GROUP BY u.c',
    'SELECT u.flag, t.a % 5, count(*), sum(t.d), avg(t.b), max(t.id) FROM t LEFT JOIN u ON t.a = u.id GROUP BY ROLLUP (u.flag, t.a % 5)',
    'SELECT u.c, count(*) FILTER (WHERE t.flag), sum(t.free), min(t.b) FROM t RIGHT JOIN u ON t.a = u.id GROUP BY u.c',
    'SELECT count(DISTINCT t.d), sum(DISTINCT t.b) FROM t JOIN u ON t.a = u.id',
    'SELECT t.a, max(t.d), max(t.free) FROM t JOIN u ON t.a = u.id GROUP BY t.a',
    'SELECT DISTINCT u.c, t.d FROM t JOIN u ON t.a = u.id ORDER BY t.d DESC, u.c',
    'SELECT DISTINCT lower(t.c), t.a % 7 FROM t LEFT JOIN u ON t.a = u.id',
    # Aggregates that keep or sort their inputs.
    "SELECT t.a, string_agg(t.c, ','), array_agg(u.d ORDER BY t.b DESC, t.id), count(*) FROM t JOIN u ON t.a = u.id GROUP BY t.a",
    'SELECT u.flag, percentile_cont(0.3) WITHIN GROUP (ORDER BY t.d), percentile_disc(0.9) WITHIN GROUP (ORDER BY u.c DESC), mode() WITHIN GROUP (ORDER BY t.b) FROM t JOIN u ON t.a = u.id GROUP BY u.flag',
    "SELECT t.flag, json_agg(t.free), jsonb_agg_strict(t.c ORDER BY u.c), array_agg(DISTINCT u.c) FROM t LEFT JOIN u ON t.a = u.id GROUP BY GROUPING SETS ((t.flag), ())",
    'SELECT percentile_disc(0.5) WITHIN GROUP (ORDER BY t.c), sum(t.free ORDER BY t.b), jsonb_agg(DISTINCT t.d) FROM t JOIN u ON t.a = u.id'
  ].freeze

  # Sorts of one table and of a join, whose rows differ in size.
  SORTS = [
    'SELECT * FROM t ORDER BY b LIMIT 7',
    'SELECT id, c, d FROM t WHERE a > 3 ORDER BY c DESC NULLS LAST, d LIMIT 40 OFFSET 30',
    'SELECT c, free FROM t ORDER BY free, id DESC LIMIT 90',
    'SELECT id, c FROM t ORDER BY d',
    'SELECT t.id, u.c, t.c FROM t JOIN u ON t.a = u.id ORDER BY u.c, t.d DESC',
    'SELECT t.c, u.c FROM t LEFT JOIN u ON t.a = u.id ORDER BY t.c DESC, t.id LIMIT 70',
    'SELECT x.c FROM (SELECT t.id, u.c FROM t JOIN u ON t.a = u.id ORDER BY t.b, t.id LIMIT 40) x JOIN u ON u.id = x.id ORDER BY 1'
  ].freeze

  SEMI_JOINS = [
    'SELECT count(*), sum(t.b) FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.a = t.a)',
    'SELECT t.id FROM t WHERE NOT EXISTS (SELECT 1 FROM u WHERE u.c = t.c AND u.d > 30)',
    'SELECT t.flag, count(*) FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.a = t.a AND u.flag = t.flag) GROUP BY t.flag',
    'SELECT count(*) FROM t WHERE t.id < 50 OR EXISTS (SELECT 1 FROM u WHERE u.wide = t.b)',
    'SELECT count(*), sum(t.a) FROM t WHERE t.a IN (SELECT a FROM u WHERE d > 20)',
    'SELECT t.id FROM t WHERE t.c NOT IN (SELECT c FROM u WHERE c IS NOT NULL)',
    'SELECT count(*) FROM t WHERE t.a NOT IN (SELECT a FROM u)',
    'SELECT count(*) FROM t WHERE t.a NOT IN (SELECT a FROM u WHERE id < 0)',
    'SELECT count(*) FROM t WHERE t.b IN (SELECT a FROM u) AND t.flag',
    'SELECT t.id, t.b FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.a = t.a) ORDER BY t.b, t.id LIMIT 9',
    'SELECT DISTINCT t.flag, t.a FROM t WHERE t.a IN (SELECT a FROM u) ORDER BY 1, 2',
    'SELECT DISTINCT t.flag FROM t WHERE NOT EXISTS (SELECT 1 FROM u WHERE u.a = t.a)',
    # A condition over joined rows that no program tests.
    'SELECT count(*), sum(t.b) FROM t JOIN u ON t.a = u.id WHERE t.b > (SELECT min(p.v) FROM pairs p WHERE p.k = u.a)',
    # A subquery that fails when a row reaches it, and one that no row reaches.
    'SELECT count(*) FROM t WHERE t.a IN (SELECT 100 / (id - 7) FROM u)',
    'SELECT count(*) FROM t WHERE t.id < 0 AND t.a IN (SELECT 100 / (id - 7) FROM u)',
    'SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.a = t.a AND 100 / (u.id - 7) > 1)',
    'SELECT count(*) FROM owners o WHERE EXISTS (SELECT 1 FROM things h WHERE h.other = o.id)',
    'SELECT h.n FROM things h WHERE h.other NOT IN (SELECT id FROM owners)',
    'SELECT t.id, count(*) FROM t WHERE NOT EXISTS (SELECT 1 FROM u WHERE u.c = t.c) GROUP BY t.id',
    # Rows that fail give their bytes back before the first that asks for a table, and before the second table.
    'SELECT count(*), sum(t.d) FROM t WHERE t.id > 60 AND EXISTS (SELECT 1 FROM u WHERE u.a = t.a) AND NOT EXISTS (SELECT 1 FROM u WHERE u.wide = t.b)',
    'SELECT t.id, t.c FROM t WHERE t.id % 5 = 4 AND EXISTS (SELECT 1 FROM u WHERE u.a = t.a) AND NOT EXISTS (SELECT 1 FROM u WHERE u.wide = t.b)'
  ].freeze

  # An EXISTS that compares more than the key: rows of a bucket, a long bucket, and terms of several types.
  CANDIDATES = [
    'SELECT count(*), sum(t.b) FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.a = t.a AND u.wide <> t.b)',
    'SELECT t.id FROM t WHERE NOT EXISTS (SELECT 1 FROM u WHERE t.flag = u.flag AND t.id < u.id AND u.wide > t.b)',
    'SELECT t.flag, count(*) FROM t WHERE EXISTS (SELECT 1 FROM t x WHERE x.flag = t.flag AND x.c > t.c AND x.b < 100 AND x.d <> t.d) GROUP BY t.flag',
    'SELECT count(*) FROM t WHERE t.id > 50 AND NOT EXISTS (SELECT 1 FROM t x WHERE x.c = t.c AND x.free > t.free AND x.id <> t.id)',
    'SELECT count(*) FROM owners o WHERE EXISTS (SELECT 1 FROM things h WHERE h.other = o.id AND h.id > o.id)'
  ].freeze

  # The same by an index, whose rows are tested one after another and then many at once.
  INDEXED_CANDIDATES = [
    'SELECT t.id FROM t WHERE t.id IN (1, 2, 3, 300) AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.k = t.id AND r.v <> t.a AND r.v < 0)',
    'SELECT t.id FROM t WHERE t.id IN (1, 2, 3, 300) AND EXISTS (SELECT 1 FROM runs r WHERE r.k = t.id AND r.v > t.b AND r.c <> t.c)',
    "SELECT t.id FROM t WHERE t.id IN (1, 2, 3, 300) AND EXISTS (SELECT 1 FROM runs r WHERE r.k = t.id AND r.v <> t.a AND r.c LIKE '%9' AND upper(r.c) <> 'N')",
    'SELECT t.id FROM t WHERE t.id IN (1, 2, 3, 300) AND EXISTS (SELECT 1 FROM runs r WHERE r.k = t.id AND r.v > 400)'
  ].freeze

  CORRELATED = [
    # Rows found by the primary key, by a range of it, by an index, by an index that holds all that is read,
    # and by reading the table.
    'SELECT t.id, (SELECT u.c FROM u WHERE u.id = t.a) FROM t WHERE t.id < 90',
    'SELECT t.id, (SELECT sum(p.v) FROM pairs p WHERE p.k = t.a) FROM t WHERE t.id < 90',
    'SELECT t.id, (SELECT max(u.d) FROM u WHERE u.a = t.a AND u.flag) FROM t WHERE t.id < 90',
    'SELECT t.id, (SELECT count(*) FROM u WHERE u.a = t.a) FROM t WHERE t.id < 90',
    'SELECT t.id, (SELECT coalesce(sum(u.a), -1) * 2 FROM u WHERE u.a = t.a + 1) FROM t WHERE t.id < 90',
    'SELECT t.id, (SELECT count(u.c) FROM u WHERE u.wide > t.b) FROM t WHERE t.id < 40',
    'SELECT t.id, (SELECT sum(u.d) FROM u WHERE u.a = t.a) FROM t WHERE t.id < 90',
    'SELECT t.id, (SELECT min(u.id) FROM u WHERE u.a = t.a AND u.wide > 60) FROM t WHERE t.id < 90 ORDER BY t.c, t.id LIMIT 30',
    # Tests of rows, in a block of one relation and of several.
    'SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.a = t.a AND u.d > t.d + 1)',
    'SELECT t.id FROM t WHERE t.id < 90 AND t.b NOT IN (SELECT u.wide FROM u WHERE u.a = t.a)',
    'SELECT count(*) FROM t JOIN pairs p ON p.v = t.id WHERE EXISTS (SELECT 1 FROM u WHERE u.a = t.a AND u.id > p.k)',
    # LATERAL bodies: rows, a fold, and the first few in an order.
    'SELECT t.id, l.c FROM t CROSS JOIN LATERAL (SELECT u.c FROM u WHERE u.a = t.a AND u.d < 60) l WHERE t.id < 90',
    'SELECT count(*), sum(l.n) FROM t CROSS JOIN LATERAL (SELECT count(*) AS n FROM u WHERE u.a = t.a) l',
    'SELECT t.id, l.id FROM t LEFT JOIN LATERAL (SELECT u.id FROM u WHERE u.a = t.a ORDER BY u.d DESC, u.id LIMIT 1) l ON true WHERE t.id < 90',
    # Rows found by a uuid.
    'SELECT h.n, (SELECT o.name FROM owners o WHERE o.id = h.owner) FROM things h',
    'SELECT o.name, (SELECT sum(h.n) FROM things h WHERE h.owner = o.id) FROM owners o',
    # What a program does not do itself: ordered aggregates, groups, HAVING, DISTINCT and a computed sort.
    "SELECT t.id, (SELECT json_agg(json_build_object('c', u.c, 'd', u.d + t.d) ORDER BY u.d DESC, u.id) FROM u WHERE u.a = t.a) FROM t WHERE t.id < 90",
    "SELECT t.id, (SELECT string_agg(u.c || t.c, ',' ORDER BY u.id) FILTER (WHERE u.wide > t.b) FROM u WHERE u.a = t.a AND u.d < 80) FROM t WHERE t.id < 90",
    'SELECT t.id, (SELECT u.flag FROM u WHERE u.a >= t.a AND u.a < t.a + 9 GROUP BY u.flag ORDER BY count(*) DESC, u.flag LIMIT 1) FROM t WHERE t.id < 90',
    'SELECT t.id, (SELECT count(DISTINCT u.c) FROM u WHERE u.a = t.a HAVING count(*) > t.a % 3) FROM t WHERE t.id < 90',
    'SELECT t.id, ARRAY(SELECT DISTINCT u.wide % 7 FROM u WHERE u.a > t.a ORDER BY 1) FROM t WHERE t.id < 90',
    'SELECT t.id, l.x FROM t CROSS JOIN LATERAL (SELECT u.d * 2 AS x FROM u WHERE u.a = t.a ORDER BY u.d - t.d, u.id LIMIT 2) l WHERE t.id < 90',
    # Computed arguments and projections, with and without a condition beside the key.
    'SELECT t.id, (SELECT max(u.wide * 2) FROM u WHERE u.a = t.a) FROM t WHERE t.id < 90',
    'SELECT t.id, (SELECT min(u.wide - t.b) FROM u WHERE u.id = t.a) FROM t WHERE t.id < 90',
    'SELECT t.id, (SELECT upper(u.c) || t.c FROM u WHERE u.id = t.a AND u.wide > 9) FROM t WHERE t.id < 90',
    "SELECT t.id, l.x FROM t CROSS JOIN LATERAL (SELECT u.c || t.c AS x FROM u WHERE u.a = t.a AND u.wide % 3 > 0) l WHERE t.id < 90",
    # Recursive terms that read only the rows added last.
    'WITH RECURSIVE n(i, s) AS (SELECT id, c FROM t WHERE id < 4 UNION ALL SELECT i + 4, s FROM n WHERE i < 60) SELECT i, s FROM n',
    'WITH RECURSIVE n(i) AS (SELECT 1 UNION SELECT (i * 3 + 1) % 50 FROM n) SELECT count(*), sum(i) FROM n',
    # A sort that keeps the first rows it meets, and one that keeps none.
    'SELECT t.id, ARRAY(SELECT u.id FROM u WHERE u.id > t.id ORDER BY u.id + 0 LIMIT 2) FROM t WHERE t.id < 40',
    'SELECT t.id, ARRAY(SELECT u.id FROM u WHERE u.id > t.id ORDER BY u.id + 0 LIMIT 0) FROM t WHERE t.id < 40'
  ].freeze

  # Bodies over several relations, one of which does not depend on the row around the body.
  CORRELATED_JOINS = [
    'SELECT t.id, (SELECT count(*) FROM u JOIN pairs p ON p.v = u.id WHERE u.a = t.a) FROM t WHERE t.id < 90',
    'SELECT t.id, (SELECT sum(p.v) FROM u JOIN pairs p ON p.v = u.id AND p.k > t.a WHERE u.d < 80) FROM t WHERE t.id < 40',
    'SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM u LEFT JOIN pairs p ON p.v = u.id WHERE u.a = t.a AND p.k IS NULL)',
    'SELECT t.id, l.c, l.v FROM t CROSS JOIN LATERAL (SELECT u.c, p.v FROM pairs p JOIN u ON p.v = u.wide WHERE u.a = t.a ORDER BY p.v, u.id LIMIT 2) l WHERE t.id < 90',
    'SELECT t.id, (SELECT max(1000 / (p.v - 7)) FROM u JOIN pairs p ON p.v = u.id WHERE u.a = t.a) FROM t WHERE t.id < 90'
  ].freeze

  # Set operations over arms that have the types of the result.
  FILTERED = [
    'SELECT count(*), sum(t.b) FROM t WHERE t.d > (SELECT avg(d) FROM u)',
    'SELECT t.a, count(*), max(t.d) FROM t WHERE t.b < (SELECT max(a) FROM u WHERE wide > (SELECT min(wide) FROM u)) GROUP BY t.a',
    'SELECT t.id, t.c FROM t WHERE t.id > (SELECT avg(id) FROM u)',
    'SELECT t.id, t.b FROM t WHERE t.b > (SELECT min(b) FROM t) ORDER BY t.b DESC, t.id LIMIT 7',
    'SELECT t.id, t.c FROM t WHERE t.b <> (SELECT max(b) FROM t) AND t.id > (SELECT min(id) FROM u) ORDER BY t.c, t.id',
    'SELECT t.id FROM t WHERE t.a + 0 IN (SELECT a FROM u WHERE flag)',
    'SELECT t.id FROM t WHERE t.a NOT IN (SELECT a FROM u WHERE a IS NOT NULL) ORDER BY t.b, t.id LIMIT 5',
    'SELECT count(*), sum(t.a) FROM t WHERE t.a NOT IN (SELECT a FROM u WHERE d > 20)',
    # These read all their rows before they test one, which only a memory limit can tell.
    'SELECT count(DISTINCT t.a) FROM t WHERE t.b > (SELECT avg(b) FROM t)',
    'SELECT DISTINCT t.a FROM t WHERE t.b > (SELECT avg(b) FROM t)',
    # A later row asks for the value, after some have failed or passed.
    'SELECT t.id FROM t WHERE t.a > 12 AND t.b > (SELECT avg(b) FROM t)',
    'SELECT t.c, count(*) FROM t WHERE t.b > (SELECT avg(b) FROM t) AND t.a IN (SELECT a FROM u WHERE flag) GROUP BY t.c',
    'SELECT t.id, row_number() OVER (ORDER BY t.b, t.id) FROM t WHERE t.d > 20 AND t.b > (SELECT avg(b) FROM t) AND t.a IN (SELECT a FROM u)',
    'SELECT DISTINCT t.c FROM t WHERE t.id > 30 AND t.b > (SELECT avg(b) FROM t)',
    'SELECT count(*) FROM t WHERE t.id < 5 OR t.b > (SELECT avg(b) FROM t)'
  ].freeze

  # Under a limit the WHERE of these waits for the whole join. Where its first row does not ask for the subquery,
  # or a condition can fail, it is tested row by row. So it is where the subquery depends on the row.
  FILTERED_JOINS = [
    'SELECT count(*), sum(t.b) FROM t JOIN u ON t.a = u.id WHERE t.d > (SELECT avg(d) FROM u)',
    'SELECT t.id, u.id FROM t LEFT JOIN u ON t.a = u.id WHERE t.b > (SELECT avg(b) FROM t) ORDER BY t.b DESC, t.id LIMIT 6',
    'SELECT u.flag, count(*) FROM t JOIN u ON t.a = u.a WHERE t.b NOT IN (SELECT a FROM u WHERE a IS NOT NULL) GROUP BY u.flag',
    'SELECT t.id, u.c FROM t JOIN u ON t.a = u.id WHERE u.a IN (SELECT a FROM t) LIMIT 30',
    'SELECT DISTINCT u.c FROM t JOIN u ON t.a = u.id WHERE t.b > 5 AND u.a IN (SELECT a FROM t WHERE b > (SELECT min(b) FROM t))',
    'SELECT count(*) FROM t JOIN u ON t.a = u.id WHERE t.id < 0 AND u.a IN (SELECT a FROM t)',
    'SELECT count(*) FROM t JOIN u ON t.a = u.id WHERE t.id > 50 AND u.a IN (SELECT a FROM t)',
    'SELECT count(*) FROM t JOIN u ON t.a = u.id WHERE 100 / t.id < 50 AND u.a IN (SELECT a FROM t)',
    'SELECT count(*) FROM t JOIN u ON t.a = u.id WHERE EXISTS (SELECT 1 FROM pairs WHERE pairs.k = u.a AND pairs.v < 60)',
    'SELECT t.id, u.c FROM t JOIN u ON t.a = u.id WHERE t.b > (SELECT sum(v) FROM pairs WHERE k = u.a) ORDER BY t.id'
  ].freeze

  # Joins that hold more than their joined rows: computed sort keys, and texts of which each group keeps one.
  MEASURED_JOINS = [
    [:sort, 'SELECT t.id, u.c FROM t JOIN u ON t.a = u.id ORDER BY t.b + u.wide, t.id LIMIT 9'],
    [:sort, 'SELECT t.c, u.d FROM t LEFT JOIN u ON t.a = u.id ORDER BY t.b % 7 DESC, u.d * 2 LIMIT 30 OFFSET 4'],
    [:sort, 'SELECT t.id, t.d - u.d FROM t JOIN u ON t.a = u.id ORDER BY t.d - u.d'],
    [:sort, 'SELECT t.id FROM t JOIN u ON t.a = u.id ORDER BY CASE WHEN t.b > 9 THEN t.b * 2 ELSE 0 END, t.c || u.c, t.d - u.d'],
    [:fold, 'SELECT u.flag, min(t.c), max(u.c), max(t.d), count(*) FROM t JOIN u ON t.a = u.id GROUP BY u.flag'],
    [:fold, 'SELECT min(t.c), max(t.c) FROM t LEFT JOIN u ON t.a = u.id']
  ].freeze

  # Joins with conditions, keys and projections that may fail for some row, though none here does.
  FALLIBLE_JOINS = [
    [:project, "SELECT t.id, u.c FROM t JOIN u ON t.a = u.id WHERE t.b % 3 = 0 AND u.c LIKE '%x%'"],
    [:fold, 'SELECT count(*), sum(t.a) FROM t CROSS JOIN u WHERE t.a + u.a = 20 AND t.id < 100'],
    [:project, 'SELECT t.id, u.id FROM t JOIN u ON t.a BETWEEN u.a AND u.a + 2 AND 100 / u.id > 1 WHERE t.id < 100'],
    [:fold, 'SELECT 100 / t.id, count(*) FROM t JOIN u ON t.a = u.id GROUP BY 100 / t.id'],
    [:project, "SELECT t.id * 2 + u.a, coalesce(u.c, 'none') FROM t LEFT JOIN u ON t.a = u.id LIMIT 200 OFFSET 5"]
  ].freeze

  # The same with a row that does fail, before and after a ceiling would stop the join.
  FAILING_JOINS = [
    'SELECT t.id, u.c FROM t JOIN u ON t.a = u.id WHERE 100 / (t.id - 200) < 5',
    'SELECT count(*) FROM u JOIN t ON t.a = u.id AND 100 / (t.id - 40) < 5',
    'SELECT 100 / (t.id - 200), count(*) FROM t JOIN u ON t.a = u.id GROUP BY 1',
    'SELECT t.id, 100 / (t.id - 200) FROM t JOIN u ON t.a = u.id ORDER BY t.id LIMIT 100'
  ].freeze

  # Scans whose rows are held under a ceiling before the filter tests them.
  HELD_SCANS = [
    'SELECT t.id FROM t WHERE t.a IN (SELECT a FROM u WHERE flag) AND t.b > 9',
    'SELECT t.c, t.id, t.c FROM t WHERE t.b > 9 AND NOT EXISTS (SELECT 1 FROM u WHERE u.id = t.a AND u.flag)',
    'SELECT t.d FROM t WHERE t.id > 40 AND t.a = ANY (SELECT a FROM u)',
    # Under a memory limit a text that is read but not projected would have to be measured.
    "SELECT t.id FROM t WHERE t.c < 'x' AND t.a IN (SELECT a FROM u)"
  ].freeze

  # Subqueries among the projections, the last of which some rows do not ask for.
  PROJECTED = [
    'SELECT t.id, t.a IN (SELECT a FROM u) FROM t',
    'SELECT t.id, t.c NOT IN (SELECT c FROM u WHERE c IS NOT NULL) FROM t WHERE t.a > 3 LIMIT 150',
    'SELECT t.id, CASE WHEN t.id > 40 THEN t.a IN (SELECT a FROM u WHERE wide > 20) END FROM t'
  ].freeze

  SETS = [
    'SELECT a, c FROM t UNION SELECT a, c FROM u',
    'SELECT a FROM t UNION ALL SELECT a FROM u ORDER BY 1 LIMIT 20',
    'SELECT a, flag FROM t INTERSECT SELECT a, flag FROM u',
    'SELECT c FROM t EXCEPT SELECT c FROM u',
    'SELECT a FROM t EXCEPT ALL SELECT a FROM u',
    '(SELECT d FROM t INTERSECT ALL SELECT d FROM u) UNION SELECT d FROM u'
  ].freeze

  # Bodies that fail for some row: with two rows for one value, and with a value that raises.
  FAILING = [
    'SELECT t.id, (SELECT u.id FROM u WHERE u.a = t.a) FROM t',
    'SELECT t.id, (SELECT max(1000 / (u.id - 7)) FROM u WHERE u.a = t.a + 0) FROM t',
    'SELECT t.id, (SELECT 1000 / (count(*) - 3) FROM u WHERE u.a = t.a) FROM t'
  ].freeze

  def outcome(database, sql, options, runs: 1)
    session = database.session
    options.each { |name, value| name.start_with?('@') ? session.engine.instance_variable_set(name, value) : session.public_send("#{name}=", value) }
    rows = result = before = nil
    Accounts::LAST.clear
    runs.times do
      before = session.lifetime_cost
      rows = []
      result = begin
        cursor = session.query(sql)
        cursor.each { |row| rows << row.to_a }
        [:ok, cursor.cost]
      rescue JedNative::Error => error
        [error.sqlstate]
      end
    end
    [*result, Accounts::LAST[0]&.peak, session.lifetime_cost - before, rows.map { |row| row.map { |value| [value, value.class] } }]
  ensure
    session&.close
  end

  def same_answers(database, sql, options)
    expected = outcome(database, sql, Off.merge(options))
    actual = outcome(database, sql, On.merge(options))
    # Which rows a cursor hands out before a ceiling stops it depends on the lane.
    expected = outcome(database, sql, Rows.merge(options)) if expected != actual && expected[0] != :ok
    assert(actual == expected, "#{sql} with #{options}: #{actual.inspect[0, 300]} is not #{expected.inspect[0, 300]}")
    actual
  end

  # `part` of `parts` of the queries, on one store.
  def limits_fall_where_they_did(only, part, parts)
    random = Random.new(7)
    stores do |database, store|
      next unless store == only
      (QUERIES + KEYED_LOOPS + COMPUTED_INPUTS + SORTS + MEASURED_JOINS.map(&:last) + FALLIBLE_JOINS.map(&:last) + FAILING_JOINS + HELD_SCANS + PROJECTED + PROBED_GROUPS + PICKED_GROUPS + JOINED_GROUPS + FREE_DECIMALS.map(&:last) + SEMI_JOINS + CANDIDATES + INDEXED_CANDIDATES + CORRELATED + CORRELATED_JOINS + FILTERED + FILTERED_JOINS + SETS + FAILING).each_with_index do |sql, index|
        next unless index % parts == part
        cost = same_answers(database, sql, {})[-2]
        [cost, cost + 1, 1 + random.rand(cost), 1 + random.rand(cost)].each { |ceiling| same_answers(database, sql, max_cost: ceiling) }
        peak = same_answers(database, sql, max_query_memory_bytes: 10_000_000)[-3]
        # A limit also decides whether rows stay in a heap, so a statement can fail with more than it holds without one.
        [3000, peak - 1, peak, peak * 21 / 20].each { |bytes| same_answers(database, sql, max_query_memory_bytes: bytes) if bytes.positive? }
        peak = same_answers(database, sql, max_query_memory_bytes: 10_000_000, max_cost: 10_000_000)[-3]
        [peak - 1, peak].each { |bytes| same_answers(database, sql, max_query_memory_bytes: bytes, max_cost: 10_000_000) if bytes.positive? }
        [256, 5000].each { |bytes| same_answers(database, sql, work_mem: bytes) }
        same_answers(database, sql, max_query_memory_bytes: 10_000_000, work_mem: 20_000)
      end
    end
  end

  # A body that keeps the first rows of a scan leaves its heap at a row wider than its share of the memory (spill.md §4.1).
  def bodies_leave_their_heap_where_the_block_does
    stores do |database, _|
      [[90, 18, 4], [45, 15, 2]].each do |rows, groups, wide|
        database.execute('CREATE TABLE notes (id i32 PRIMARY KEY, a i32, body text)')
        database.execute("INSERT INTO notes SELECT x, x % #{groups}, repeat('w', CASE WHEN x % #{wide} = 0 THEN 60 ELSE x % 5 END) FROM generate_series(1, #{rows}) x")
        sql = 'SELECT u.id, ARRAY(SELECT n.body FROM notes n WHERE n.a = u.id ORDER BY n.body DESC, n.id LIMIT 1) FROM u LIMIT 8'
        peak = same_answers(database, sql, max_query_memory_bytes: 10_000_000)[-3]
        (-40..80).step(4) { |more| same_answers(database, sql, max_query_memory_bytes: peak + more) }
        (100..700).step(40) { |bytes| same_answers(database, sql, max_query_memory_bytes: 10_000_000, work_mem: bytes) }
        database.execute('DROP TABLE notes')
      end
    end
  end

  # A statement that reaches its ceiling with its last charge still answers, also where that charge is for an inner row
  # that a condition drops.
  def last_charges_are_not_tested
    stores do |database, _|
      ['SELECT DISTINCT t.a, count(*) FROM t JOIN u ON u.id = t.a WHERE t.id IN (1, 2, 3, 5, 8, 13, 21) AND u.id < 0 GROUP BY t.a',
       'SELECT t.b, count(*) FROM t JOIN u ON u.id = t.a WHERE t.id IN (1, 2, 3, 5, 8, 13, 21) AND u.a < 20 GROUP BY t.b',
       'SELECT t.b, u.c FROM t JOIN u ON u.id = t.a WHERE t.id IN (1, 2, 3, 5, 8, 13, 21) AND u.a < 20'].each do |sql|
        cost = same_answers(database, sql, {})[-2]
        1.upto(80) { |less| same_answers(database, sql, max_cost: cost - less) if cost > less }
      end
    end
  end

  # Which joins leave by which way, already on the first run over enough rows, and with a ceiling.
  def joins_run_by_column
    stores do |database, store|
      [[:fold, QUERIES[0]], [:fold, QUERIES[7]], [:fold, QUERIES[13]], [:project, QUERIES[4]], [:sort, QUERIES[16]], [:rows, QUERIES[17]], [:project, QUERIES[20]], [:sort, QUERIES[21]], [:rows, SEMI_JOINS[12]],
       *%i[project fold fold sort project].zip(QUERIES[-7, 5]), *FREE_DECIMALS].each do |role, sql|
        [{}, { max_cost: 10_000_000 }].each do |options|
          Observed::TALLY.clear
          outcome(database, sql, options, runs: 1)
          assert(Observed::TALLY.except(:skipped) == { role => 1 }, "#{store} ran #{sql} as #{Observed::TALLY}")
        end
      end
      [[:existence, SEMI_JOINS[0]], [:existence, SEMI_JOINS[1]], [:members, SEMI_JOINS[4]], [:members, SEMI_JOINS[5]]].each do |kind, sql|
        Lookups::TALLY.clear
        outcome(database, sql, On)
        assert(Lookups::TALLY == { kind => 1 }, "#{store} tested #{sql} with #{Lookups::TALLY}")
      end
      every_limit = [{}, { max_cost: 10_000_000 }, { max_query_memory_bytes: 10_000_000, max_cost: 10_000_000 }]
      CANDIDATES.product(every_limit) do |sql, options|
        [Lookups::TALLY, Candidates::TALLY].each(&:clear)
        outcome(database, sql, On.merge(options))
        assert(Lookups::TALLY == { existence: 1 } && Candidates::TALLY.empty?, "#{store} tested #{sql} with #{options} by #{Lookups::TALLY} and #{Candidates::TALLY}")
      end
      INDEXED_CANDIDATES.product(every_limit) do |sql, options|
        Candidates::TALLY.clear
        outcome(database, sql, On.merge(options))
        assert(Candidates::TALLY.any? && !Candidates::TALLY.key?(nil), "#{store} tested #{sql} with #{options} by #{Candidates::TALLY}")
      end
      CORRELATED.each do |sql|
        [{}, { max_cost: 10_000_000 }].each do |options|
          Bodies::TALLY.clear
          outcome(database, sql, On.merge(options))
          assert(Bodies::TALLY.keys == [:program], "#{store} ran the bodies of #{sql} by #{Bodies::TALLY}")
        end
      end
      CORRELATED_JOINS.first(4).each do |sql|
        [{}, { max_cost: 10_000_000 }].each do |options|
          Kept::TALLY.clear
          outcome(database, sql, On.merge(options))
          assert(Kept::TALLY[:kept] > Kept::TALLY[:read], "#{store} kept the scans of #{sql} as #{Kept::TALLY}")
        end
      end
      Observed::TALLY.clear
      outcome(database, QUERIES[23], On)
      assert(Observed::TALLY[:declined] == 1, "#{store} did not hand a failing join to the row lanes")
    end
  end

  # Under a query-memory limit a join runs by column where it accounts for its rows as the row lanes do.
  def joins_account_for_their_rows
    stores do |database, store|
      [[:fold, QUERIES[1]], [:fold, QUERIES[3]], [:project, QUERIES[4]], [:fold, QUERIES[7]], [:sort, QUERIES[16]], [:rows, QUERIES[17]], [:rows, QUERIES[18]], [:sort, SORTS[4]], [:sort, SORTS[5]],
       *MEASURED_JOINS, *PROBED_GROUPS.map { |sql| [:fold, sql] }, *PICKED_GROUPS.map { |sql| [:measured, sql] }].each do |role, sql|
        Observed::TALLY.clear
        outcome(database, sql, On.merge(max_query_memory_bytes: 10_000_000))
        assert(Observed::TALLY[role] == 1, "#{store} ran #{sql} under a memory limit as #{Observed::TALLY}")
      end
      (KEYED_LOOPS.first(4) + COMPUTED_INPUTS).each do |sql|
        [{}, { max_cost: 10_000_000 }, { max_query_memory_bytes: 10_000_000 }].each do |options|
          Observed::TALLY.clear
          outcome(database, sql, On.merge(options))
          assert(Observed::TALLY.except(:skipped, :declined).values.sum == 1, "#{store} ran #{sql} with #{options} as #{Observed::TALLY}")
        end
      end
      JOINED_GROUPS.each do |sql|
        Groups::TALLY.clear
        outcome(database, sql, On.merge(max_query_memory_bytes: 10_000_000))
        assert(Groups::TALLY == { true => 1 }, "#{store} ran #{sql} under a memory limit as #{Groups::TALLY}")
      end
      [{ max_cost: 10_000_000 }, { max_query_memory_bytes: 10_000_000 }].each do |options|
        FILTERED.each_with_index do |sql, index|
          FirstSubqueries::TALLY.clear
          outcome(database, sql, On.merge(options))
          assert(FirstSubqueries::TALLY[true].positive? == (index < FILTERED.length - 1 || options.key?(:max_cost)), "#{store} ran the subquery of #{sql} with #{options} as #{FirstSubqueries::TALLY}")
        end
      end
      FILTERED_JOINS.last(2).each do |sql|
        [{ max_cost: 10_000_000 }, { max_query_memory_bytes: 10_000_000 }].each do |options|
          Observed::TALLY.clear
          outcome(database, sql, On.merge(options))
          assert(Observed::TALLY.except(:skipped) == { rows: 1 }, "#{store} ran #{sql} with #{options} as #{Observed::TALLY}")
        end
      end
      SEMI_JOINS.values_at(0, 2, 4, 6, 7, 8, 19).each do |sql|
        [{ max_cost: 10_000_000 }, { max_query_memory_bytes: 10_000_000, max_cost: 10_000_000 }].each do |options|
          StagedFolds::TALLY.clear
          outcome(database, sql, On.merge(options))
          assert(StagedFolds::TALLY == { true => 1 }, "#{store} folded #{sql} with #{options} as #{StagedFolds::TALLY}")
        end
      end
      %i[measured sort measured project rows].zip(FILTERED_JOINS) do |role, sql|
        [{ max_cost: 10_000_000 }, { max_query_memory_bytes: 10_000_000 }, { max_query_memory_bytes: 10_000_000, max_cost: 10_000_000 }].each do |options|
          Observed::TALLY.clear
          outcome(database, sql, On.merge(options))
          assert(Observed::TALLY.except(:skipped) == { role => 1 }, "#{store} ran #{sql} with #{options} as #{Observed::TALLY}")
        end
      end
      FALLIBLE_JOINS.each do |role, sql|
        [{ max_cost: 10_000_000 }, { max_query_memory_bytes: 10_000_000 }].each do |options|
          Observed::TALLY.clear
          outcome(database, sql, On.merge(options))
          assert([{ role => 1 }, { measured: 1 }].include?(Observed::TALLY.except(:skipped)), "#{store} ran #{sql} with #{options} as #{Observed::TALLY}")
        end
      end
      HELD_SCANS.each_with_index do |sql, index|
        [{ max_cost: 10_000_000 }, { max_cost: 10_000_000, max_query_memory_bytes: 10_000_000 }].each do |options|
          Scans::TALLY.clear
          outcome(database, sql, On.merge(options))
          assert(Scans::TALLY == { options.length == 1 || index < 3 => 1 }, "#{store} projected #{sql} with #{options} as #{Scans::TALLY}")
        end
      end
      PROJECTED.each do |sql|
        [{ max_cost: 10_000_000 }, { max_query_memory_bytes: 10_000_000 }].each do |options|
          Lookups::TALLY.clear
          outcome(database, sql, On.merge(options))
          assert(Lookups::TALLY == { members: 1 }, "#{store} looked up #{sql} with #{options} as #{Lookups::TALLY}")
        end
      end
      SORTS.first(4).each do |sql|
        Sorts::TALLY.clear
        outcome(database, sql, On.merge(max_query_memory_bytes: 10_000_000))
        assert(Sorts::TALLY == { true => 1 }, "#{store} ran #{sql} under a memory limit as #{Sorts::TALLY}")
      end
      CORRELATED_JOINS.first(4).each do |sql|
        Kept::TALLY.clear
        outcome(database, sql, On.merge(max_query_memory_bytes: 10_000_000))
        assert(Kept::TALLY[:kept] > Kept::TALLY[:read], "#{store} kept the scans of #{sql} under a memory limit as #{Kept::TALLY}")
      end
      (CORRELATED[1, 7] + CORRELATED.values_at(8, 9, 11, 13, 16, 17, 19, 21, 22, 24, 25)).each do |sql|
        [{}, { max_cost: 10_000_000 }].each do |options|
          Bodies::TALLY.clear
          outcome(database, sql, On.merge(max_query_memory_bytes: 10_000_000, **options))
          assert(Bodies::TALLY[:program] > 20, "#{store} ran the bodies of #{sql} under a memory limit and #{options} by #{Bodies::TALLY}")
        end
      end
    end
  end

  # A fold of plain columns adds them up as a whole, without a program for the joined rows.
  def columns_fold_whole
    JedNative.memory do |database|
      fill(database)
      wholes = []
      watch = TracePoint.new(:return) { |event| wholes << event.return_value if event.method_id == :bulk? && event.self.is_a?(JedNative::JoinColumns::JoinPlan) }
      watch.enable { outcome(database, 'SELECT count(*), sum(t.b) FROM t JOIN u ON t.a = u.id', On) }
      assert(wholes.any? && wholes.all?, 'a join did not fold whole columns')
    end
  end

  # Half the rows of a leaf join twice, so that there are as many joined rows as the leaf has.
  def as_many_joined_rows_as_a_leaf_has
    stores do |database|
      session = database.session
      session.execute('CREATE TABLE half (id i32 PRIMARY KEY, k i32, v text)')
      session.execute('CREATE TABLE twice (id i32 PRIMARY KEY, k i32)')
      session.execute("INSERT INTO half SELECT g, g % 2, 'v' || g FROM generate_series(1, 100) AS x(g)")
      session.execute('INSERT INTO twice VALUES (1, 1), (2, 1), (3, 5)')
      session.close
      same_answers(database, 'SELECT array_agg(h.v ORDER BY h.id) FROM half h JOIN twice t ON h.k = t.k', {})
      same_answers(database, 'SELECT array_agg(h.v) FROM half h JOIN twice t ON h.k = t.k LEFT JOIN twice u ON u.id = t.id', {})
    end
  end

  # A fold that keeps failing by column takes the joined rows instead.
  def declined_joins_are_given_up
    JedNative.memory do |database|
      fill(database)
      Observed::TALLY.clear
      outcome(database, QUERIES[23], On, runs: 5)
      assert(Observed::TALLY[:declined] == JedNative::JoinColumns::MAX_DECLINES && Observed::TALLY[:rows].positive?, 'a failing fold was tried again and again')
    end
  end

  def run
    joins_run_by_column
    joins_account_for_their_rows
    columns_fold_whole
    as_many_joined_rows_as_a_leaf_has
    declined_joins_are_given_up
    last_charges_are_not_tested
    bodies_leave_their_heap_where_the_block_does
    puts 'ruby-native compiled joins: lanes, accounts, spilling and fallback passed'
  end
end

# compiled_join_limits_test.rb runs the long part, limits_fall_where_they_did.
NativeCompiledJoinsTests.run if $PROGRAM_NAME == __FILE__
