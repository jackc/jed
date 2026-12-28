# The integrity-check reference (spec/design/integrity-check.md): an independent fourth voice for the
# report every core's `integrity_check` returns. Loaded by verify.rb, whose decoder helpers it reuses
# (meta selection, page reads, leaf and value decoding, key encoding), and run as
#
#   ruby spec/fileformat/verify.rb --integrity-check [--quick] [--max-findings N] FILE…
#
# It checks a file as a freshly opened handle would see it: meta selection, the catalog, and the free
# list's chain must load (as `open` requires), and everything after that is a finding, not an error.
# It covers the checks it can evaluate without SQL. Index agreement for an expression or partial index
# whose text falls outside the subset expr.rb evaluates is listed under `reference_unchecked` (not part
# of the cross-core report), as is a constraint the reference cannot evaluate (integrity-check.md §6).

require "json"

INTEGRITY_DIR = File.join(__dir__, "integrity")
INTEGRITY_REGISTRY = File.join(__dir__, "..", "integrity", "findings.toml")

# A page at this depth or deeper (the root is depth 0) is page_corrupt without being read: no valid
# tree over u32 pages comes near it, and the cores walk with bounded native stacks
# (integrity-check.md §5.2).
INTEGRITY_MAX_TREE_DEPTH = 256

class IntegrityCheck
  # Raised by the overflow fetch when a chain names a page the walk already reached.
  class ReachedTwice < StandardError
    attr_reader :page

    def initialize(page)
      @page = page
      super("page #{page} reached twice")
    end
  end

  # Raised by the overflow fetch when a chain names a page outside the body range.
  class OutOfRange < StandardError
    attr_reader :page

    def initialize(page)
      @page = page
      super("page #{page} out of range")
    end
  end

  def initialize(image, level: "full", max_findings: 100, constraints: false)
    @image = image
    @level = level
    @constraints = constraints
    @tables = {}
    @index_clean = {}
    @index_entries = {}
    @max = max_findings
    @findings = []
    @skipped = []
    @unchecked = []
    @truncated = false
    @reached = Set.new
    @rows = 0
    @damaged = false
    @free_chain_pages = 0
  end

  def run
    # verify.rb's decoder bookkeeping; a decode that raised may have left it set.
    $reached = nil
    $claimed = nil
    @ps = @image.byteslice(8, 4).unpack1("N")
    @meta = select_meta(@image, @ps)
    unlock_image(@image, @ps, @meta) if @meta[:suite] == 1
    @first = first_body
    catalog = load_catalog
    catch(:truncated) do
      check_sequences(catalog[:sequences])
      tables = catalog[:tables].sort_by { |t| t[:name].b }
      tables.each { |t| check_table(t) }
      tables.each { |t| check_constraints(t) } if @constraints
      check_free_list
      if !@damaged && @meta[:live] != @reached.size
        add("live_count_mismatch", detail: "meta records #{@meta[:live]} live pages, #{@reached.size} are reachable")
      end
    end
    { findings: @findings, truncated: @truncated, skipped: @skipped,
      pages: @reached.size + @free_chain_pages, rows: @rows, reference_unchecked: @unchecked }
  ensure
    $enc = nil
    $ctypes = nil
  end

  private

  def add(kind, object: nil, page: nil, key: nil, detail: "")
    if !@max.zero? && @findings.size == @max
      @truncated = true
      throw :truncated
    end
    @findings << { kind: kind, database: "main", object: object, page: page, key: key&.unpack1("H*"), detail: detail }
  end

  # The catalog as `open` loads it: any failure here is an open failure, not a finding (the check runs
  # on an open handle, integrity-check.md §1). The catalog tree's nodes, and the overflow pages of
  # its entries' bodies, are live, so they are reached first (format v56).
  def load_catalog
    $ctypes = {}
    visit = ->(page) { raise "catalog page #{page} reached twice" unless @reached.add?(page) }
    cat = decode_catalog(read_catalog_entries(@image, @ps, @meta[:root_page], visit))
    { types: cat[:types], sequences: cat[:sequences], tables: cat[:tables] }
  end

  def check_sequences(sequences)
    sequences.sort_by { |s| s[:name].b }.each do |s|
      next if s[:last_value].between?(s[:min_value], s[:max_value])

      add("sequence_out_of_range", object: s[:name],
                                   detail: "value #{s[:last_value]} outside [#{s[:min_value]}, #{s[:max_value]}]")
    end
  end

  # Record a page as reached. Returns false (after reporting) when the walk must not read it.
  def reach(object, page)
    unless page >= @first && page < @meta[:page_count]
      add("page_out_of_range", object: object, page: page,
                               detail: "page #{page} outside [#{@first}, #{@meta[:page_count]})")
      return false
    end
    unless @reached.add?(page)
      add("page_reached_twice", object: object, page: page, detail: "page #{page} is already part of the database")
      return false
    end
    true
  end

  def check_table(t)
    rows = []
    walk = BtreeWalk.new(self, t[:name], leaf_columns(t[:columns], t[:pk]))
    damaged = !walk.run(t[:root_data_page]) { |page, key, values| rows << check_row(t, page, key, values) }
    damaged ||= rows.any?(&:nil?)
    if !damaged && t[:row_count] != rows.size
      add("row_count_mismatch", object: t[:name],
                                detail: "catalog records #{t[:row_count]} rows, the tree holds #{rows.size}")
    end
    @damaged ||= damaged
    @tables[t[:name]] = { table: t, rows: damaged ? nil : rows }
    t[:indexes].sort_by { |ix| ix[:name].b }.each { |ix| check_index(t, ix, damaged ? nil : rows) }
  end

  # Decode one row; nil when a value does not decode (the row's table is then unreadable). An
  # overflow pointer out of range or already reached names that page; any other failure of an
  # external value is its chain's, reported at the row's leaf.
  def check_row(t, page, key, values)
    @rows += 1
    row = values.each_with_index.map do |(type, raw), ci|
      next nil if raw.nil?

      column = "column #{t[:columns][ci][:name]}"
      begin
        col = t[:columns][ci]
        # A fixed-width decimal slot (format.md v51) is an unscaled integer, not the decimal codec.
        next decode_fixed_decimal(col, raw.byteslice(1..)) if fixed_decimal_width(col)

        v, = decode_value(type, raw, 0, overflow_fetch)
        v
      rescue ReachedTwice, OutOfRange => e
        kind = e.is_a?(ReachedTwice) ? "page_reached_twice" : "page_out_of_range"
        add(kind, object: t[:name], page: e.page, key: key, detail: "#{column}: #{e.message}")
        return nil
      rescue StandardError => e
        external = [TAG_EXTERNAL, TAG_EXTERNAL_COMP].include?(raw.getbyte(0))
        kind = external ? "overflow_chain_corrupt" : "value_undecodable"
        add(kind, object: t[:name], page: page, key: key, detail: "#{column}: #{e.message}")
        return nil
      end
    end
    unless t[:pk].empty?
      # A key column holding a value its key encoding rejects (a NULL) cannot be this row's key either.
      want = begin
        t[:pk].map { |pi| key_body(t[:columns][pi][:type], row[pi], t[:columns][pi][:collation]) }.join.b
      rescue StandardError
        nil
      end
      unless want == key
        add("row_key_not_primary_key", object: t[:name], page: page, key: key,
                                       detail: "stored key is not the row's primary-key encoding")
      end
    end
    [key, row]
  end

  def overflow_fetch
    lambda do |p|
      raise OutOfRange, p unless p >= @first && p < @meta[:page_count]
      raise ReachedTwice, p unless @reached.add?(p)

      read_page(@image, @ps, p)
    end
  end

  # An index whose walk reported anything, even an order or bounds finding, is not checked for
  # agreement: its own lookups cannot be trusted to find what it holds (integrity-check.md §5.2).
  def check_index(t, ix, rows)
    before = @findings.size
    entries = []
    if ix[:kind] == "gist"
      walk = GistWalk.new(self, ix[:name], gist_opclasses_for(t, ix))
      readable = walk.run(ix[:root_page])
      entries = walk.entries
      count = entries.size
    else
      walk = BtreeWalk.new(self, ix[:name], nil, gin: ix[:kind] == "gin")
      readable = walk.run(ix[:root_page]) { |_page, key, _values| entries << key }
      count = ix[:kind] == "gin" ? walk.postings : entries.size
    end
    @damaged ||= !readable
    @index_clean[ix[:name]] = readable && @findings.size == before
    @index_entries[ix[:name]] = entries
    return unless @level == "full"

    return skip(ix[:name], "table_unreadable") if rows.nil?
    return skip(ix[:name], "index_unreadable") unless readable && @findings.size == before

    asts = begin
      [ix[:predicate] && StoredExpr.parse(ix[:predicate])] +
        ix[:cols].map { |c| c.is_a?(Hash) ? StoredExpr.parse(c[:expr]) : nil }
    rescue StoredExpr::Unsupported
      return @unchecked << { object: ix[:name], check: "index_agreement" }
    end

    # Derive every row's entries before reporting, so an expression outside the subset leaves the
    # index unchecked rather than half-reported.
    derived = begin
      rows.map do |key, row|
        [key, derive_entries(t, ix, asts[0], key, row)]
      rescue StoredExpr::EvalError => e
        [key, e]
      end
    rescue StoredExpr::Unsupported
      return @unchecked << { object: ix[:name], check: "index_agreement" }
    end
    found = 0
    derived.each do |key, want|
      if want.is_a?(StoredExpr::EvalError)
        add("index_entry_error", object: ix[:name], key: key, detail: "#{want.code}: #{want.message}")
        next
      end
      want.each do |entry|
        if index_holds?(ix, entries, entry)
          found += 1
        else
          add("index_entry_missing", object: ix[:name], key: key, detail: "no entry for the row")
        end
      end
    end
    return if count == found

    add("index_entry_count_mismatch", object: ix[:name],
                                      detail: "index holds #{count} entries, #{found} derive from rows")
  end

  # The entries one row derives, in entry order (integrity-check.md §3.4): a B-tree's entry key, a GIN
  # index's [term, storage key] postings in term order, a GiST index's [bound, storage key] leaf entry.
  def derive_entries(t, ix, predicate, key, row)
    case ix[:kind]
    when "gin"
      terms = []
      ix[:cols].each_with_index do |ci, pos|
        tag = ix[:cols].size > 1 ? [pos].pack("C") : "".b
        gin_posting_prefixes(t[:columns][ci][:type], row[ci], t[:columns][ci][:host]).each { |term| terms << (tag + term).b }
      end
      terms.sort.map { |term| [term, key] }
    when "gist"
      # The predicate first, as the write path evaluates it, then the NULL rule (gist.md §4.1).
      return [] if predicate && !StoredExpr.filter?(predicate, t[:columns], row)
      ops = gist_opclasses_for(t, ix)
      bound = gist_leaf_bound(t, ix, ops, row)
      bound ? [[gist_encode_bound(ops, bound).b, key]] : []
    else
      return [] if predicate && !StoredExpr.filter?(predicate, t[:columns], row)

      [index_entry_key(t, ix, key, row)]
    end
  end

  # Whether the index holds a derived entry, found as the core's lookup finds it: a B-tree or GiST
  # entry by equality; a GIN posting in the first run at or after `term ‖ k`, decoded with the term's
  # length (an undecodable run holds nothing).
  def index_holds?(ix, entries, entry)
    case ix[:kind]
    when "gin"
      term, k = entry
      run = entries.bsearch { |r| r >= term + k }
      return false unless run&.start_with?(term)

      begin
        gin_decode_run(term.bytesize, run).include?(k)
      rescue StandardError
        false
      end
    when "gist" then entries.include?(entry)
    else
      @entry_sets ||= {}
      (@entry_sets[ix[:name]] ||= entries.to_set).include?(entry)
    end
  end

  # --- constraints (integrity-check.md §3.4) ---------------------------------------------------------

  def check_constraints(t)
    rows = @tables[t[:name]][:rows]
    named = (t[:checks] || []).map { |c| [c[:name], 0, c] } +
            t[:indexes].select { |ix| ix[:unique] }.map { |ix| [ix[:name], 1, ix] } +
            (t[:fks] || []).map { |fk| [fk[:name], 2, fk] } +
            (t[:exclusions] || []).map { |ex| [ex[:name], 3, ex] }
    named = named.sort_by { |name, kind, _| [name.b, kind] }
    return ([t[:name]] + named.map(&:first)).each { |o| skip(o, "table_unreadable") } if rows.nil?

    check_columns(t, rows)
    named.each do |name, kind, c|
      case kind
      when 0 then check_check(t, rows, c)
      when 1 then check_unique(t, c)
      when 2 then check_foreign_key(t, rows, c)
      else check_exclusion(t, rows, c)
      end
    rescue StoredExpr::Unsupported
      @unchecked << { object: name, check: "constraints" }
    end
  end

  # Findings gathered before reporting, so a value outside what the reference evaluates leaves the
  # whole object unchecked rather than half-reported.
  def report_all(found)
    found.each { |kind, object, key, detail| add(kind, object: object, key: key, detail: detail) }
  end

  def check_columns(t, rows)
    found = []
    rows.each do |key, row|
      t[:columns].each_with_index do |c, ci|
        # A virtual generated column's slot is never read (generated-columns.md §9).
        next if c[:virtual]

        # At most one finding per column value, the first that applies (integrity-check.md §3.4).
        v = row[ci]
        if v.nil? && (c[:not_null] || c[:pk])
          found << ["not_null_violation", t[:name], key, "column #{c[:name]} is NULL"]
        elsif !not_null_fields_hold?(c[:type], v)
          found << ["not_null_violation", t[:name], key, "column #{c[:name]} holds NULL in a NOT NULL field"]
        elsif !v.nil? && !typmod_fixed?(c, v)
          found << ["typmod_violation", t[:name], key, "column #{c[:name]} exceeds its typmod"]
        elsif (failure = c[:domain] ? domain_failure(c[:domain], v) : base_domain_failure(c[:type], v))
          found << [failure[0], t[:name], key, "column #{c[:name]}: #{failure[1]}"]
        end
      end
    end
    report_all(found)
  rescue StoredExpr::Unsupported
    @unchecked << { object: t[:name], check: "constraints" }
  end

  # Whether a value holds no NULL in a composite field declared NOT NULL, descending into each field
  # of a non-NULL composite and each element of a non-NULL array as store coercion does (§3.4).
  def not_null_fields_hold?(type, v)
    return true if v.nil?
    if (elem = array_elem(type))
      return (v.is_a?(Hash) ? v[:elements] : v).all? { |e| not_null_fields_hold?(elem, e) }
    end
    if (fields = composite_fields(type))
      return fields.each_with_index.all? { |f, i| v[i].nil? ? !f[:not_null] : not_null_fields_hold?(f[:type], v[i]) }
    end

    true
  end

  # The check plan of a domain use `decl` (`d` or `d[]`, ../design/domain.md §3) applied to a stored
  # value: nil when it passes, else [kind, detail]. A domain over another domain is its chain: the
  # innermost base's own plan first, then NOT NULL at any level, then each level's checks, innermost
  # first, each level's in name order.
  def domain_failure(decl, v)
    if decl.end_with?("[]")
      return nil if v.nil?

      (v.is_a?(Hash) ? v[:elements] : v).each do |e|
        failure = domain_failure(decl.delete_suffix("[]"), e)
        return failure if failure
      end
      return nil
    end
    chain = [$dtypes.fetch(decl)]
    chain << $dtypes[chain.last[:base]] while $dtypes.key?(chain.last[:base])
    base = chain.last[:base]
    unless v.nil?
      failure = base.end_with?("[]") && $dtypes.key?(base.delete_suffix("[]")) ? domain_failure(base, v) : base_domain_failure(base, v)
      return failure if failure
    end
    return ["domain_violation", "domain #{decl} does not allow null values"] if v.nil? && chain.any? { |d| d[:not_null] }

    value_col = [{ name: "value", type: erase_domain_decl(decl)[0] }]
    chain.reverse_each do |d|
      d[:checks].each do |cname, text, _not_valid|
        ok = StoredExpr.truth(StoredExpr.value_of(StoredExpr.parse(text), value_col, [v]))
        return ["domain_violation", "value for domain #{decl} violates check constraint #{cname}"] if ok == false
      rescue StoredExpr::EvalError => e
        return ["domain_check_error", "#{e.code}: #{e.message}"]
      end
    end
    nil
  end

  # The check plan of a type that is no domain use but may hold one: a composite's domain-typed
  # fields (directly or nested), or the elements of an array of such composites.
  def base_domain_failure(type, v)
    return nil if v.nil?
    if (elem = array_elem(type))
      (v.is_a?(Hash) ? v[:elements] : v).each do |e|
        failure = base_domain_failure(elem, e)
        return failure if failure
      end
      return nil
    end
    (composite_fields(type) || []).each_with_index do |f, i|
      failure = f[:domain] ? domain_failure(f[:domain], v[i]) : base_domain_failure(f[:type], v[i])
      return failure if failure
    end
    nil
  end

  # An EXCLUDE constraint (../design/gist.md §7): each participating row — its predicate TRUE, no
  # element NULL, no `&&` element empty — conflicts with a row of lesser storage key when every element
  # comparison holds. Pairwise here; the cores probe the backing index, which a clean walk makes equal.
  def check_exclusion(t, rows, ex)
    ix = t[:indexes].find { |i| i[:name] == ex[:index] }
    predicate = ix[:predicate] && StoredExpr.parse(ix[:predicate])
    return skip(ex[:name], "index_unreadable") unless @index_clean[ix[:name]]

    found = []
    seen = []
    rows.each do |key, row|
      takes_part = begin
        (predicate.nil? || StoredExpr.filter?(predicate, t[:columns], row)) &&
          ex[:elements].none? { |ci, op| row[ci].nil? || (op == "&&" && row[ci] == :empty) }
      rescue StoredExpr::EvalError
        false
      end
      next unless takes_part

      if seen.any? { |other| exclusion_conflict?(ex, row, other) }
        found << ["exclusion_violation", ex[:name], key, "the row conflicts with a row of lesser storage key"]
      end
      seen << row
    end
    report_all(found)
  end

  def exclusion_conflict?(ex, a, b)
    ex[:elements].all? do |ci, op|
      op == "&&" ? ranges_overlap?(a[ci], b[ci]) : a[ci] == b[ci]
    end
  end

  # Two non-empty ranges overlap unless one ends before the other begins (an unbounded side never does).
  def ranges_overlap?(a, b)
    before = lambda do |x, y|
      next false if x[:upper].nil? || y[:lower].nil?

      x[:upper] < y[:lower] || (x[:upper] == y[:lower] && !(x[:upper_inc] && y[:lower_inc]))
    end
    !before.call(a, b) && !before.call(b, a)
  end

  # Whether the column's write-time typmod coercion leaves the stored value unchanged (and does not
  # raise): a scalar against the column's typmod, each array element against the array's element
  # typmod, each composite field against its field's (../design/integrity-check.md §3.4).
  def typmod_fixed?(c, v) = value_typmod_fixed?(c[:type], c, v)

  def value_typmod_fixed?(type, c, v)
    return true if v.nil?
    if (elem = array_elem(type))
      elems = v.is_a?(Hash) ? v[:elements] : v
      return elems.all? { |e| value_typmod_fixed?(elem, c, e) }
    end
    if (fields = composite_fields(type))
      return fields.each_with_index.all? { |f, i| value_typmod_fixed?(f[:type], f, v[i]) }
    end

    case type
    when "text"
      c[:varchar_len].nil? || v.length <= c[:varchar_len]
    when "bpchar"
      # A char(n) value is exactly n characters (the coercion pads or cuts — bpchar.md §8).
      c[:varchar_len].nil? || v.length == c[:varchar_len]
    when "decimal"
      return true if c[:precision].nil?

      m = v.match(/\A-?(\d+)(?:\.(\d+))?\z/) or raise StoredExpr::Unsupported, "decimal #{v}"
      # The display scale is max(s, 0); a negative scale's integer is a multiple of 10^|s|; and the
      # unscaled integer value × 10^s is below 10^p in magnitude (decimal.md §2, v61).
      s = c[:scale]
      frac = m[2] || ""
      return false unless frac.size == [s, 0].max

      u = (m[1] + frac).to_i
      if s.negative?
        u, r = u.divmod(10**-s)
        return false unless r.zero?
      end
      u < 10**c[:precision]
    when "timestamp", "timestamptz"
      p = c[:temporal]&.dig(:precision)
      return true if p.nil? || v >= 2**63 - 1 || v <= -(2**63)

      unit = 10**(6 - p)
      half = unit / 2
      rounded = v >= 0 ? (v + half) / unit * unit : -((-v + half) / unit * unit)
      rounded == v
    when "time"
      # A time(p) value is a multiple of 10^(6-p) µs: rounding (half up from midnight) would change
      # any other (../design/time.md §4).
      p = c[:temporal]&.dig(:precision)
      p.nil? || (v % 10**(6 - p)).zero?
    when "interval"
      raise StoredExpr::Unsupported, "interval typmod" if c[:temporal]

      true
    else
      true
    end
  end

  def check_check(t, rows, c)
    ast = StoredExpr.parse(c[:expr])
    found = []
    rows.each do |key, row|
      ok = StoredExpr.truth(StoredExpr.value_of(ast, t[:columns], row))
      found << ["check_violation", c[:name], key, "the row fails the check"] if ok == false
    rescue StoredExpr::EvalError => e
      found << ["check_error", c[:name], key, "#{e.code}: #{e.message}"]
    end
    report_all(found)
  end

  # Adjacent entries of a unique index with equal, NULL-free key prefixes.
  def check_unique(t, ix)
    return skip(ix[:name], "index_unreadable") unless @index_clean[ix[:name]]

    types = index_element_types(t, ix)
    orders = index_orders(ix)
    found = []
    prev = nil
    @index_entries[ix[:name]].each do |entry|
      prefix, has_null, skey = split_index_entry(entry, types, orders)
      if prev && !has_null && prefix == prev
        found << ["unique_violation", ix[:name], skey, "the key repeats the previous entry's"]
      end
      prev = has_null ? nil : prefix
    end
    report_all(found)
  end

  # Each key element's type: a column's, or an expression's result type.
  def index_element_types(t, ix)
    ix[:cols].map do |c|
      if c.is_a?(Hash)
        StoredExpr.value_of(StoredExpr.parse(c[:expr]), t[:columns], Array.new(t[:columns].size)).first
      else
        coll = t[:columns][c][:collation]
        raise StoredExpr::Unsupported, "collated key" if coll && coll != "C"

        t[:columns][c][:type]
      end
    end
  end

  # [key prefix, whether an element is NULL, storage key] of an ordered index entry.
  def split_index_entry(entry, types, orders)
    pos = 0
    has_null = false
    types.each_with_index do |type, i|
      present, null = ordered_slot_tags(*orders[i])
      tag = entry.getbyte(pos)
      pos += 1
      if tag == null
        has_null = true
        next
      end
      raise StoredExpr::Unsupported, "bad slot tag" unless tag == present

      pos = skip_key_body(type, entry, pos, orders[i][0])
    end
    [entry.byteslice(0, pos), has_null, entry.byteslice(pos..)]
  end

  def skip_key_body(type, buf, pos, desc)
    if enum_labels(type)
      # enum-sortkey-terminated (encoding.md §2.17): the body ends at its only 0x00.
      flip = desc ? 0xFF : 0
      loop do
        b = buf.getbyte(pos) or raise StoredExpr::Unsupported, "truncated enum key"
        pos += 1
        return pos if (b ^ flip).zero?
      end
    end
    case type
    when "text", "bpchar", "bytea"
      flip = desc ? 0xFF : 0
      loop do
        b = buf.getbyte(pos) ^ flip
        pos += 1
        next unless b.zero?

        n = buf.getbyte(pos) ^ flip
        pos += 1
        return pos if n == 0x01
      end
    when "uuid" then pos + 16
    when "boolean" then pos + 1
    else
      w = WIDTH[type] or raise StoredExpr::Unsupported, "key of #{type}"
      pos + w
    end
  end

  def check_foreign_key(t, rows, fk)
    ref = @tables[fk[:ref_table]]
    return skip(fk[:name], "table_unreadable") if ref[:rows].nil?

    rt = ref[:table]
    # The referenced key as the write path picks it: the primary key over the same column set, else
    # the first unique index (name order) over exactly that set.
    by_pk = rt[:pk].sort == fk[:ref].sort
    via = by_pk ? nil : rt[:indexes].sort_by { |ix| ix[:name].b }.find { |ix| ix[:unique] && ix[:cols].sort == fk[:ref].sort }
    raise StoredExpr::Unsupported, "foreign key target" if via.nil? && !by_pk
    return skip(fk[:name], "index_unreadable") if via && !@index_clean[via[:name]]

    target = via ? via[:cols] : rt[:pk]

    full = (fk[:actions] & 0x40) != 0
    keys = via ? @index_entries[via[:name]] : ref[:rows].map(&:first).to_set
    found = []
    rows.each do |key, row|
      vals = fk[:local].map { |ci| row[ci] }
      nulls = vals.count(&:nil?)
      next if nulls == vals.size || (nulls.positive? && !full)

      ok = nulls.zero? && begin
        bodies = target.map do |rci|
          i = fk[:ref].index(rci)
          ref_key_body(rt[:columns][rci], t[:columns][fk[:local][i]], vals[i])
        end
        if bodies.include?(nil)
          false
        elsif via
          prefix = bodies.each_with_index.map { |b, i| ordered_slot_tags(*index_orders(via)[i])[0].chr.b + b }.join.b
          keys.any? { |e| e.start_with?(prefix) }
        else
          keys.include?(bodies.join.b)
        end
      end
      found << ["foreign_key_violation", fk[:name], key, "no referenced row"] unless ok
    end
    report_all(found)
  end

  # The referenced column's key body for a referencing value; nil when the value is outside the
  # referenced type (no row can hold it).
  def ref_key_body(ref_col, local_col, v)
    coll = ref_col[:collation]
    raise StoredExpr::Unsupported, "collated foreign key" if coll && coll != "C"

    if StoredExpr::INT_RANK.key?(ref_col[:type])
      raise StoredExpr::Unsupported, "foreign key over #{local_col[:type]}" unless StoredExpr::INT_RANK.key?(local_col[:type])
      return nil unless StoredExpr::INT_RANGE[ref_col[:type]].cover?(v)
    elsif ref_col[:type] != local_col[:type]
      raise StoredExpr::Unsupported, "foreign key from #{local_col[:type]} to #{ref_col[:type]}"
    end
    key_body(ref_col[:type], v)
  end

  def skip(object, reason)
    @skipped << { object: object, reason: reason }
  end

  public

  attr_reader :image, :ps

  def page_ok?(object, page) = reach(object, page)

  def finding(kind, **args) = add(kind, **args)

  # Walk one B+tree depth-first in child order (format.md *Interior node*), checking page
  # verification, node types, uniform leaf depth, strict key order within a node, and that every key
  # lies in the bounds its parent's separators give it. Yields each leaf record in key order. Returns
  # false when any part of the tree could not be read (integrity-check.md §5.2).
  class BtreeWalk
    def initialize(check, object, columns, gin: false)
      @check = check
      @object = object
      @columns = columns
      @gin = gin
      @leaf_depth = nil
      @readable = true
      @postings = 0
    end

    # A GIN tree's postings, counted from its runs' tails (integrity-check.md §3.2).
    attr_reader :postings

    def run(root, &block)
      @block = block
      visit(root, 0, nil, nil) unless root.zero?
      @readable
    end

    private

    def visit(page, depth, lo, hi)
      unless @check.page_ok?(@object, page)
        @readable = false
        return
      end
      return corrupt(page, "deeper than any valid tree") if depth >= INTEGRITY_MAX_TREE_DEPTH

      begin
        pg = read_page(@check.image, @check.ps, page)
      rescue StandardError => e
        return corrupt(page, e.message)
      end
      case pg[:type]
      when PAGE_INTERIOR
        begin
          children, seps = parse_interior(pg, page)
        rescue StandardError => e
          return corrupt(page, e.message)
        end
        check_keys(page, seps, lo, hi)
        children.each_with_index do |(child, tag), i|
          $enc[:tags][child] = tag if $enc && !child.zero? # bound for this read (verify.rb visit_child)
          visit(child, depth + 1, i.zero? ? lo : seps[i - 1], i == seps.size ? hi : seps[i])
        end
      when PAGE_LEAF
        @leaf_depth ||= depth
        if depth != @leaf_depth
          @check.finding("tree_depth_uneven", object: @object, page: page,
                                              detail: "leaf at depth #{depth}, others at #{@leaf_depth}")
        end
        begin
          keys, regions, info = parse_pax_leaf(pg[:payload], pg[:item_count], @columns || [])
        rescue StandardError => e
          return corrupt(page, e.message)
        end
        keys = keys.map(&:b)
        check_keys(page, keys, lo, hi)
        check_canonical(page, pg, keys, regions, info)
        if @gin
          begin
            @postings += keys.sum { |key| gin_run_postings(key) }
          rescue StandardError => e
            return corrupt(page, e.message)
          end
        end
        keys.each_with_index do |key, i|
          values = (@columns || []).each_with_index.map { |c, ci| [c[:type], raw_value(regions[ci], i)] }
          @block&.call(page, key, values)
        end
      else
        @readable = false
        @check.finding("page_type_wrong", object: @object, page: page,
                                          detail: "page type #{pg[:type]} in a B-tree")
      end
    end

    # The leaf's content-dependent choices (format.md "Leaf node": the longest key prefix, stored
    # exactly when it saves bytes; each region's smallest kind, kind 0 on a tie) are the writer's: its
    # key section and every stored region equal the encoding of its own keys and stored values
    # (integrity-check.md §3.2). The fixed_key flag and key length are the page's own.
    def check_canonical(page, pg, keys, regions, info)
      fixed = (info[:flags] & LEAF_FIXED_KEY) != 0
      want = begin
        encode_leaf(@columns || [], keys, leaf_region_vals(regions, keys.size), fixed).first
      rescue StandardError
        nil
      end
      return if want && pg[:payload].byteslice(0, want.bytesize) == want

      @check.finding("leaf_not_canonical", object: @object, page: page,
                                           detail: "the leaf is not the writer's encoding of its keys and values")
    end

    def corrupt(page, message)
      @readable = false
      @check.finding("page_corrupt", object: @object, page: page, detail: message)
    end

    # At most one keys_unordered and one separator_violation per page.
    def check_keys(page, keys, lo, hi)
      unless keys.each_cons(2).all? { |a, b| (a <=> b) == -1 }
        @check.finding("keys_unordered", object: @object, page: page, detail: "keys do not ascend strictly")
      end
      return if keys.all? { |k| (lo.nil? || (k <=> lo) >= 0) && (hi.nil? || (k <=> hi) == -1) }

      @check.finding("separator_violation", object: @object, page: page,
                                            detail: "a key lies outside the bounds its parent gives it")
    end

    # An interior's children as [page, tag] pairs resolved through the selected meta's remap list
    # (verify.rb interior_children; deferred-interior.md §9.3), and its separators.
    def parse_interior(pg, page)
      n = pg[:item_count]
      payload = pg[:payload]
      children = interior_children(pg, page)
      pos = (n + 1) * ($enc ? 4 + TAG_LEN : 4)
      ends = (0...n).map do
        e, pos = take(payload, pos, 4)
        e.unpack1("N")
      end
      raise "interior separator directory not ascending" unless ends.each_cons(2).all? { |a, b| a <= b }
      raise "interior key blob overruns page" if pos + (ends.last || 0) > payload.bytesize

      seps = ends.each_with_index.map do |e, i|
        lo = i.zero? ? 0 : ends[i - 1]
        payload.byteslice(pos + lo, e - lo).b
      end
      [children, seps]
    end

    # The stored bytes of record i's value in a parsed leaf region, re-tagged for decode_value (a
    # fixed slot is untagged on the page); nil for NULL.
    def raw_value(region, i)
      if region[:width]
        w = region[:width]
        return nil if (region[:bitmap].getbyte(i / 8) & (0x80 >> (i % 8))) != 0

        "\x00".b + region[:body].byteslice(i * w, w)
      else
        lo = i.zero? ? 0 : region[:ends][i - 1]
        len = region[:ends][i] - lo
        len.zero? ? nil : region[:body].byteslice(lo, len)
      end
    end
  end

  # Walk a GiST R-tree (gist.md §4.1): page verification, node types, uniform leaf depth, every bound
  # decoding under the index's opclasses, and each interior bound containing every bound in its child
  # (integrity-check.md §3.2). Collects the leaf entries as [bound bytes, storage key].
  class GistWalk
    attr_reader :entries

    def initialize(check, object, ops)
      @check = check
      @object = object
      @ops = ops
      @leaf_depth = nil
      @readable = true
      @entries = []
    end

    def run(root)
      visit(root, 0, nil) unless root.zero?
      @readable
    end

    private

    def visit(page, depth, parent_bound)
      unless @check.page_ok?(@object, page)
        @readable = false
        return
      end
      if depth >= INTEGRITY_MAX_TREE_DEPTH
        @readable = false
        return @check.finding("page_corrupt", object: @object, page: page, detail: "deeper than any valid tree")
      end
      begin
        pg = read_page(@check.image, @check.ps, page)
        items = parse(pg)
      rescue StandardError => e
        @readable = false
        return @check.finding("page_corrupt", object: @object, page: page, detail: e.message)
      end
      if items.nil?
        @readable = false
        return @check.finding("page_type_wrong", object: @object, page: page,
                                                 detail: "page type #{pg[:type]} in a GiST tree")
      end
      leaf = pg[:type] == PAGE_GIST_LEAF
      if leaf
        @leaf_depth ||= depth
        if depth != @leaf_depth
          @check.finding("tree_depth_uneven", object: @object, page: page,
                                              detail: "leaf at depth #{depth}, others at #{@leaf_depth}")
        end
      end
      if parent_bound && !items.all? { |bound, _, _| gist_bound_contains?(@ops, parent_bound, bound) }
        @check.finding("gist_bounds_violation", object: @object, page: page,
                                                detail: "a bound lies outside its parent's bound for this page")
      end
      if leaf
        items.each { |_, raw, skey| @entries << [raw, skey] }
      else
        items.each { |bound, _, child| visit(child, depth + 1, bound) }
      end
    end

    # [decoded bound, bound bytes, storage key or child page] per entry; nil for another page type.
    def parse(pg)
      payload = pg[:payload]
      pos = 0
      return nil unless [PAGE_GIST_LEAF, PAGE_GIST_INTERIOR].include?(pg[:type])
      raise "invalid GiST node fanout" unless pg[:item_count].between?(1, GIST_FANOUT)

      (0...pg[:item_count]).map do
        bl, pos = take(payload, pos, 2)
        raw, pos = take(payload, pos, bl.unpack1("n"))
        bound = gist_decode_bound(@ops, raw.b)
        if pg[:type] == PAGE_GIST_LEAF
          sl, pos = take(payload, pos, 2)
          skey, pos = take(payload, pos, sl.unpack1("n"))
          [bound, raw.b, skey.b]
        else
          cp, pos = read_ptr(payload, pos)
          [bound, raw.b, cp]
        end
      end
    end
  end

  private

  # The free list as the space-accounting check sees it (integrity-check.md §3.3). Each chain page
  # counts toward `pages` once it is read and verified.
  def check_free_list
    chain = []
    page = @meta[:free_head]
    entries = []
    until page.zero?
      if page < @first || page >= @meta[:page_count] || chain.include?(page)
        add("free_list_corrupt", page: page, detail: "free-list chain names page #{page}")
        break
      end
      add("free_page_live", page: page, detail: "free-list page #{page} is reachable") if @reached.include?(page)
      begin
        pg = read_page(@image, @ps, page)
        raise "not a free-list page" unless pg[:type] == 7
        raise "invalid free-list count" if pg[:item_count] > pg[:payload].bytesize / 4
      rescue StandardError => e
        add("free_list_corrupt", page: page, detail: e.message)
        break
      end
      chain << page
      @free_chain_pages += 1
      entries.concat(pg[:payload].byteslice(0, pg[:item_count] * 4).unpack("N*"))
      page = pg[:next_page]
    end
    protected = (@meta[:protected] || []).to_set
    seen = Set.new
    entries.each do |p|
      if p < @first || p >= @meta[:page_count]
        add("free_page_out_of_range", page: p, detail: "free page #{p} outside [#{@first}, #{@meta[:page_count]})")
      elsif !seen.add?(p)
        add("free_page_duplicate", page: p, detail: "free page #{p} listed twice")
      elsif @reached.include?(p)
        add("free_page_live", page: p, detail: "free page #{p} is reachable")
      elsif protected.include?(p)
        add("free_page_manifest_dependency", page: p, detail: "free page #{p} is a dependency of the generation")
      end
    end
    chain
  end
end

# The cross-core part of a report (integrity-check.md §4): everything but `detail` and the
# reference's own `reference_unchecked` list.
def integrity_contract(report)
  { findings: report[:findings].map { |f| f.except(:detail) }, truncated: report[:truncated],
    skipped: report[:skipped], pages: report[:pages], rows: report[:rows] }
end

def integrity_check_files(args)
  level = args.delete("--quick") ? "quick" : "full"
  constraints = !args.delete("--constraints").nil?
  max = 100
  if (i = args.index("--max-findings"))
    max = Integer(args[i + 1])
    args.slice!(i, 2)
  end
  failed = false
  args.each do |path|
    report = IntegrityCheck.new(File.binread(path), level: level, max_findings: max, constraints: constraints).run
    failed ||= !report[:findings].empty?
    puts JSON.generate({ file: path, **report })
  rescue StandardError => e
    failed = true
    puts JSON.generate({ file: path, open_failed: e.message })
  end
  exit(failed ? 1 : 0)
end

# --- damaged fixtures (integrity-check.md §6) --------------------------------
#
# Each fixture is a from-scratch golden with one deterministic damage, its expected reports beside it
# (`<name>.json`, one per configuration). Semantic damage recomputes the page or meta checksum, so the
# logical checks, not the checksum, must catch it. Every damage leaves a file that opens: no catalog,
# free-list chain, meta, or first-child interior page is touched (open reads those).

# 40 rows under even ids, so a row can be re-keyed into a gap without breaking key order. At a
# 256-byte page the table and its index are each an interior root over several leaves.
INTEGRITY_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("v", "i32"), col("note", "text")],
  indexes: [{ name: "t_v_idx", cols: [1] }],
  rows: (1..40).map { |i| [i * 2, (i * 37) % 101, "row #{i}"] }
}.freeze

# The I3 table: an expression index, a partial index, a GIN over an i32[] and a GiST over an i32range,
# each several pages deep at a 256-byte page (indexes in name order). Some rows have a NULL or empty
# array, and some a NULL range, which derive no GIN postings or GiST entry.
INTEGRITY_U_TABLE = {
  name: "u",
  columns: [col("id", "i32", pk: true), col("v", "i32"), col("tags", "i32[]"), col("span", "i32range")],
  indexes: [{ name: "u_span_gist", cols: [3], kind: "gist" },
            { name: "u_tags_gin", cols: [2], kind: "gin" },
            { name: "u_v1_idx", cols: [{ expr: "v + 1" }] },
            { name: "u_vp_idx", cols: [1], predicate: "v < 50" }],
  # 42 rows: a v52 leaf of this table is full at 13 or 14 rows, and the last two rows leave a leaf
  # with room to re-encode a row whose v no longer fits base plus offsets (expr_overflow).
  rows: (1..42).map do |i|
    tags = if (i % 11).zero? then nil
           elsif (i % 13).zero? then []
           else [i % 5, i % 7, i % 3]
           end
    [i * 2, (i * 37) % 101, tags, (i % 9).zero? ? nil : rng(i, i + 2 + (i % 4))]
  end
}.freeze

# The I4 tables: a parent `p` with NOT NULL, varchar, decimal (a fixed-width `amt numeric(6,2)` and a
# variable-width `wide numeric(40,2)`) and timestamp typmods, two CHECKs and two
# UNIQUE constraints, and a child `c` with foreign keys to p's primary key, to its unique code, and
# (MATCH FULL) to its unique (pid, code). A file the engine would never write: `bad` lists rows that
# break constraints (integrity_constraint_tables), with every index built from the stored rows.
def integrity_constraint_tables(bad: {}, child_bad: {})
  p_rows = (1..30).map do |i|
    [i, "c#{i}", "n#{i}", format("%d.25", i), i * 1_000_000, i, format("%d.50", i)]
  end
  bad.each { |i, changes| changes.each { |ci, v| p_rows[i - 1][ci] = v } }
  c_rows = (1..30).map do |i|
    ab = (i % 5).zero? ? [nil, nil] : [i, "c#{i}"]
    [i, (i % 30) + 1, "c#{((i * 7) % 30) + 1}", *ab]
  end
  child_bad.each { |i, changes| changes.each { |ci, v| c_rows[i - 1][ci] = v } }
  [{ name: "c",
     columns: [col("id", "i32", pk: true), col("pid", "i32"), col("pcode", "text"), col("a", "i32"),
               col("b", "text")],
     fks: [{ name: "c_ab_fkey", local: [3, 4], ref_table: "p", ref: [0, 1], actions: 0x40 },
           { name: "c_pcode_fkey", local: [2], ref_table: "p", ref: [1] },
           { name: "c_pid_fkey", local: [1], ref_table: "p", ref: [0] }],
     rows: c_rows },
   { name: "p",
     columns: [col("pid", "i32", pk: true), col("code", "text"), col("name", "text", not_null: true, varchar_len: 5),
               col("amt", "decimal", precision: 6, scale: 2), col("ts", "timestamp", temporal: temporal(precision: 0)),
               col("qty", "i32"), col("wide", "decimal", precision: 40, scale: 2)],
     checks: [{ name: "p_qty_check", expr: "qty >= 0" }, { name: "p_qty_next_check", expr: "qty + 1 > 0" }],
     indexes: [{ name: "p_code_key", cols: [1], unique: true, constraint: true },
               { name: "p_pid_code_key", cols: [0, 1], unique: true, constraint: true }],
     rows: p_rows }]
end

# The typmod_nested tables (../design/integrity-check.md §3.4, ../design/array.md §13): typmods inside
# arrays and composite fields. `a` holds decimal(3,1)[], varchar(2)[] and timestamp(0)[] columns, `b`
# a composite whose fields are a decimal(3,1), a decimal(3,1)[] and a varchar(2)[]. Row 1 of each is
# clean, as is the all-NULL / NULL-element row; every other row holds one element or field the write
# path would change: a's 2 at scale 2, 3 over varchar(2), 4 not whole seconds, 5 an element of a 2-D
# value at scale 2; b's 2 the scalar field at scale 2, 3 an array-field element with three integer
# digits, 4 an array-field element over varchar(2). A file the engine would never write.
INTEGRITY_TYPMOD_TYPES = [
  ctype("c", [field("n", "decimal", precision: 3, scale: 1), field("xs", "decimal[]", precision: 3, scale: 1),
              field("ws", "text[]", varchar_len: 2)])
].freeze

INTEGRITY_TYPMOD_TABLES = [
  { name: "a",
    columns: [col("id", "i32", pk: true), col("xs", "decimal[]", precision: 3, scale: 1),
              col("vs", "text[]", varchar_len: 2), col("ts", "timestamp[]", temporal: temporal(precision: 0))],
    rows: [[1, ["1.5", nil], ["ab"], [1_000_000]],
           [2, ["1.25"], nil, nil],
           [3, nil, %w[ab abc], nil],
           [4, nil, nil, [2_000_000, 1_500_000]],
           [5, { dims: [1, 2], lbounds: [1, 1], elements: ["1.0", "2.22"] }, nil, nil],
           [6, [nil], [nil], nil]] },
  { name: "b",
    columns: [col("id", "i32", pk: true), col("r", "c")],
    rows: [[1, ["1.5", ["2.5", nil], ["ab"]]],
           [2, ["1.25", nil, nil]],
           [3, [nil, ["123.4"], nil]],
           [4, [nil, nil, ["abc"]]],
           [5, [nil, nil, nil]]] }
].freeze

# The typmod_time table (../design/integrity-check.md §3, ../design/time.md §4): a time(2) column and
# a time(0)[] column. Row 1 is clean (24:00:00 is a whole second), row 4 all NULL; row 2's t is not a
# multiple of 10 ms and row 3 holds an array element with a fraction. A file the engine would never
# write.
INTEGRITY_TIME_TYPMOD_TABLES = [
  { name: "tm",
    columns: [col("id", "i32", pk: true), col("t", "time", temporal: temporal(precision: 2)),
              col("ts", "time[]", temporal: temporal(precision: 0))],
    rows: [[1, 36_000_120_000, [86_400_000_000, nil]],
           [2, 36_000_125_000, nil],
           [3, nil, [1_000_000, 1_500_000]],
           [4, nil, nil]] }
].freeze

# The typmod_decimal_scales table (../design/integrity-check.md §3, ../design/decimal.md §2/§6a, format
# v61): a 16-byte slot (`big numeric(20,2)`), a negative-scale slot (`h numeric(3,-2)`), a slot whose
# scale exceeds its precision (`f numeric(2,5)`), a variable-width negative-scale column
# (`v numeric(40,-1)`), and a composite field `n numeric(4,-1)`. Rows 1 and 8 are clean; each other
# row holds one value the write path would change: 2 a 16-byte slot of 10^22 (over 10^20), 3 a slot
# of 1000 hundreds (over 10^3), 4 a slot of 100 (over 10^2), 5 an integer that is not a multiple of
# 10, 6 a value at display scale 1, 7 a field that is not a multiple of 10. A file the engine would
# never write.
INTEGRITY_DECIMAL_SCALE_TYPES = [ctype("c2", [field("n", "decimal", precision: 4, scale: -1)])].freeze

INTEGRITY_DECIMAL_SCALE_TABLES = [
  { name: "w",
    columns: [col("id", "i32", pk: true), col("big", "decimal", precision: 20, scale: 2),
              col("h", "decimal", precision: 3, scale: -2), col("f", "decimal", precision: 2, scale: 5),
              col("v", "decimal", precision: 40, scale: -1), col("r", "c2")],
    rows: [[1, "123456789012345678.90", "12300", "0.00012", "1230", ["12340"]],
           [2, "10000000000000000000000.00", nil, nil, nil, nil],
           [3, nil, "100000", nil, nil, nil],
           [4, nil, nil, "0.00100", nil, nil],
           [5, nil, nil, nil, "1235", nil],
           [6, nil, nil, nil, "1230.0", nil],
           [7, nil, nil, nil, nil, ["12345"]],
           [8, nil, nil, nil, nil, nil]] }
].freeze

# The I6 constraint tables (../design/integrity-check.md §3.4). `x` carries three EXCLUDE constraints
# (../design/gist.md §7): a GiST `(room WITH =, span WITH &&)`, a partial GiST `(span WITH &&) WHERE
# (b > 0)`, and a btree `(a WITH =, c WITH =)`. `y` carries a NOT NULL domain, a CHECK domain, a
# domain over it, an array of a domain, a domain whose check can overflow, a composite with a NOT NULL
# field and a domain field, and a composite nesting it. The cores build them via
#   CREATE DOMAIN posint AS i32 CHECK (VALUE > 0)
#   CREATE DOMAIN nn AS i32 NOT NULL
#   CREATE DOMAIN small AS posint CHECK (VALUE < 100)
#   CREATE DOMAIN inc AS i32 CHECK (VALUE + 1 > 0)
#   CREATE TYPE pr AS (a i32 NOT NULL, b posint)
#   CREATE TYPE wrap AS (inner pr, note text)
# A broken file is one the engine never writes: rows that break each rule, indexes built from them.
INTEGRITY_EXT_TYPES = [
  dtype("inc", "i32", checks: [["inc_check", "value + 1 > 0", false]]),
  dtype("nn", "i32", not_null: "nn_not_null"),
  dtype("posint", "i32", checks: [["posint_check", "value > 0", false]]),
  dtype("small", "posint", checks: [["small_check", "value < 100", false]]),
  ctype("pr", [field("a", "i32", not_null: true), field("b", "posint")]),
  ctype("wrap", [field("inner", "pr"), field("note", "text")])
].freeze

def integrity_ext_tables(broken:)
  x_rows = [[1, 101, rng(10, 20), 1, 1, "x"], [4, nil, rng(10, 20), nil, nil, "x"],
            [5, 101, :empty, 2, 1, nil], [6, 103, rng(1, 5), 5, 3, "y"]]
  y_rows = [[1, 1, 1, 1, [1, 2], [1, 2], [[1, 3], "a"], 1], [2, 5, nil, nil, nil, nil, nil, nil],
            [10, 6, 2, 3, [], [4, nil], [nil, "z"], nil]]
  if broken
    # x: 2 overlaps 1 in room 101 (b = 0: not in the partial one); 3 repeats 1's (a, c) and, b > 0,
    # overlaps its span; 7 conflicts under all three, with more than one lesser row each.
    x_rows += [[2, 101, rng(15, 25), 0, 2, "x"], [3, 102, rng(10, 20), 1, 1, "x"],
               [7, 101, rng(18, 22), 3, 3, "y"]]
    # y: 3 a NULL nn; 4 p fails posint; 5 s fails small (the outer level); 6 s fails posint (the
    # inner level); 7 an array element fails posint; 8 a NULL NOT NULL field; 9 a field fails posint;
    # 11 that NULL at depth two; 12 inc's check overflows; 13 a NULL nn and a failing p together.
    y_rows += [[3, nil, 1, 1, nil, nil, nil, nil], [4, 1, 0, nil, nil, nil, nil, nil],
               [5, 1, nil, 150, nil, nil, nil, nil], [6, 1, nil, 0, nil, nil, nil, nil],
               [7, 1, nil, nil, [1, -1], nil, nil, nil], [8, 1, nil, nil, nil, [nil, 2], nil, nil],
               [9, 1, nil, nil, nil, [1, -2], nil, nil], [11, 1, nil, nil, nil, nil, [[nil, 1], "z"], nil],
               [12, 1, nil, nil, nil, nil, nil, 2**31 - 1], [13, nil, -5, nil, nil, nil, nil, nil]]
  end
  [{ name: "x",
     columns: [col("id", "i32", pk: true), col("room", "i32"), col("span", "i32range"), col("b", "i32"),
               col("a", "i32"), col("c", "text")],
     indexes: [{ name: "x_a_c_excl", cols: [4, 5] },
               { name: "x_room_span_excl", cols: [1, 2], kind: "gist" },
               { name: "x_span_excl", cols: [2], kind: "gist", predicate: "b > 0",
                 where: ->(row) { !row[3].nil? && row[3] > 0 } }],
     exclusions: [{ name: "x_a_c_excl", index: "x_a_c_excl", elements: [[4, "="], [5, "="]] },
                  { name: "x_room_span_excl", index: "x_room_span_excl", elements: [[1, "="], [2, "&&"]] },
                  { name: "x_span_excl", index: "x_span_excl", elements: [[2, "&&"]] }],
     rows: x_rows.sort_by(&:first) },
   { name: "y",
     columns: [col("id", "i32", pk: true), col("n", "nn"), col("p", "posint"), col("s", "small"),
               col("ps", "posint[]"), col("r", "pr"), col("w", "wrap"), col("i", "inc")],
     rows: y_rows.sort_by(&:first) }]
end

INTEGRITY_CONSTRAINT_RUNS = [{ level: "quick", max_findings: 100, constraints: true },
                             { level: "full", max_findings: 100, constraints: true }].freeze

INTEGRITY_DEFAULT_RUNS = [{ level: "quick", max_findings: 100 }, { level: "full", max_findings: 100 }].freeze

# A materialized view (v63, ../design/materialized-views.md §5) over INTEGRITY_TABLE: its table half
# `m` holds the same 40 rows under synthetic rowids 0..39 with an index on v, so its trees are several
# pages deep. The check walks a materialized view's table half and indexes as a table's.
INTEGRITY_MATVIEW_TABLES = [
  INTEGRITY_TABLE.merge(indexes: []),
  { name: "m", columns: [col("id", "i32"), col("v", "i32"), col("note", "text")],
    indexes: [{ name: "m_v_idx", cols: [1] }], rows: INTEGRITY_TABLE[:rows] }
].freeze
INTEGRITY_MATVIEW_VIEWS = [
  { name: "m", columns: %w[id v note], definition: "select id , v , note from t",
    deps: [{ kind: 0, name: "t", columns: %w[id note v] }], materialized: true, populated: true }
].freeze

# A table whose primary key is a `text` column: a leaf stores a text key member (it is not
# key-derivable, format.md v52 "Leaf node"), so a row whose stored key and stored value disagree is
# `row_key_not_primary_key`. 60 rows keyed "key 001".."key 060", so a key can move into the gap
# above it ("key 005" -> "key 005~") without breaking key order; an index on v keeps several leaves to agree with.
INTEGRITY_TEXT_PK_TABLE = {
  name: "s",
  columns: [col("k", "text", pk: true), col("v", "i32")],
  indexes: [{ name: "s_v_idx", cols: [1] }],
  rows: (1..60).map { |i| [format("key %03d", i), (i * 37) % 101] }
}.freeze

# The bit-region table (format v72): two bool columns over several 256-byte leaves, f mixed, g NULL
# every fifth row.
INTEGRITY_BOOL_TABLE = {
  name: "b",
  columns: [col("id", "i32", pk: true), col("f", "boolean"), col("g", "boolean")],
  rows: (1..300).map { |i| [i, i.even?, (i % 5).zero? ? nil : (i % 3).zero?] }
}.freeze

INTEGRITY_FIXTURES = [
  { name: "clean", damage: nil },
  { name: "leaf_checksum", damage: :leaf_checksum },
  { name: "leaf_keys_swapped", damage: :leaf_keys_swapped,
    runs: INTEGRITY_DEFAULT_RUNS + [{ level: "full", max_findings: 2 }] },
  { name: "row_rekeyed", damage: :row_rekeyed },
  { name: "index_entry_dropped", damage: :index_entry_dropped },
  { name: "index_entry_extra", damage: :index_entry_extra },
  { name: "index_keys_swapped", damage: :index_keys_swapped },
  { name: "row_count_wrong", damage: :none, table: INTEGRITY_TABLE.merge(row_count: 41) },
  { name: "live_count_wrong", damage: :live_count_wrong },
  { name: "free_page_live", damage: :free_page_live },
  { name: "tree_shares_page", damage: :tree_shares_page },
  { name: "u_clean", damage: nil, table: INTEGRITY_U_TABLE },
  { name: "gin_posting_dropped", damage: :gin_posting_dropped, table: INTEGRITY_U_TABLE },
  { name: "gin_posting_extra", damage: :gin_posting_extra, table: INTEGRITY_U_TABLE },
  { name: "gin_run_malformed", damage: :gin_run_malformed, table: INTEGRITY_U_TABLE },
  { name: "gin_empty_item_dropped", damage: :gin_empty_item_dropped, table: INTEGRITY_U_TABLE },
  { name: "gist_entry_dropped", damage: :gist_entry_dropped, table: INTEGRITY_U_TABLE },
  { name: "gist_bound_shrunk", damage: :gist_bound_shrunk, table: INTEGRITY_U_TABLE },
  { name: "expr_entry_wrong", damage: :expr_entry_wrong, table: INTEGRITY_U_TABLE },
  { name: "expr_overflow", damage: :expr_overflow, table: INTEGRITY_U_TABLE },
  { name: "partial_entry_extra", damage: :partial_entry_extra, table: INTEGRITY_U_TABLE },
  { name: "constraints_clean", damage: nil, tables: integrity_constraint_tables, runs: INTEGRITY_CONSTRAINT_RUNS },
  { name: "constraints_broken", damage: nil, runs: INTEGRITY_CONSTRAINT_RUNS + [{ level: "quick", max_findings: 3, constraints: true }],
    tables: integrity_constraint_tables(
      # 3: NULL name; 4: name over varchar(5); 5: wide at scale 1 (a variable-width decimal; a fixed
      # slot cannot hold another scale); 6: amt's slot over decimal(6,2);
      # 7: ts not whole seconds; 8: qty fails p_qty_check; 9: qty + 1 overflows; 10: code repeats 11's.
      bad: { 3 => { 2 => nil }, 4 => { 2 => "toolong" }, 5 => { 6 => "5.5" }, 6 => { 3 => "12345.25" },
             7 => { 4 => 7_500_000 }, 8 => { 5 => -1 }, 9 => { 5 => 2**31 - 1 }, 10 => { 1 => "c11" } },
      # 2: no parent 99; 3: no code zz; 4: MATCH FULL with b NULL; 6: (6, c7) is no parent's pair.
      child_bad: { 2 => { 1 => 99 }, 3 => { 2 => "zz" }, 4 => { 4 => nil }, 6 => { 4 => "c7" } }
    ) },
  { name: "constraints_parent_unreadable", damage: :parent_leaf_checksum, tables: integrity_constraint_tables,
    runs: INTEGRITY_CONSTRAINT_RUNS },
  { name: "constraints_unique_unreadable", damage: :unique_keys_swapped, tables: integrity_constraint_tables,
    runs: INTEGRITY_CONSTRAINT_RUNS },
  { name: "typmod_nested", damage: nil, types: INTEGRITY_TYPMOD_TYPES, tables: INTEGRITY_TYPMOD_TABLES,
    runs: INTEGRITY_CONSTRAINT_RUNS },
  { name: "typmod_time", damage: nil, types: [], tables: INTEGRITY_TIME_TYPMOD_TABLES,
    runs: INTEGRITY_CONSTRAINT_RUNS },
  { name: "typmod_decimal_scales", damage: nil, types: INTEGRITY_DECIMAL_SCALE_TYPES,
    tables: INTEGRITY_DECIMAL_SCALE_TABLES, runs: INTEGRITY_CONSTRAINT_RUNS },
  { name: "constraints_ext_clean", damage: nil, types: INTEGRITY_EXT_TYPES, page_size: 1024,
    tables: integrity_ext_tables(broken: false), runs: INTEGRITY_CONSTRAINT_RUNS },
  { name: "constraints_ext_broken", damage: nil, types: INTEGRITY_EXT_TYPES, page_size: 1024,
    tables: integrity_ext_tables(broken: true), runs: INTEGRITY_CONSTRAINT_RUNS },
  { name: "text_pk_clean", damage: nil, table: INTEGRITY_TEXT_PK_TABLE },
  { name: "text_pk_rekeyed", damage: :text_pk_rekeyed, table: INTEGRITY_TEXT_PK_TABLE },
  { name: "leaf_prefix_short", damage: :leaf_prefix_short, table: INTEGRITY_TEXT_PK_TABLE },
  { name: "leaf_region_kind_wrong", damage: :leaf_region_kind_wrong },
  { name: "bool_region_plain", damage: :bool_region_plain, table: INTEGRITY_BOOL_TABLE },
  { name: "matview_clean", damage: nil, tables: INTEGRITY_MATVIEW_TABLES, views: INTEGRITY_MATVIEW_VIEWS },
  { name: "matview_index_entry_dropped", damage: :matview_index_entry_dropped,
    tables: INTEGRITY_MATVIEW_TABLES, views: INTEGRITY_MATVIEW_VIEWS }
].freeze

# The materialized-view fixtures' damage: the second entry of m_v_idx's second leaf is dropped, so
# under full the row it derives from is index_entry_missing and the counts disagree.
def integrity_matview_damage(image, ps, roots, damage)
  return image if damage.nil?
  raise "unknown materialized-view integrity damage #{damage}" unless damage == :matview_index_entry_dropped

  index_leaves = integrity_leaves(image, ps, roots["m_v_idx"])
  raise "the materialized view's index needs several leaves" unless index_leaves.size >= 2

  pg = read_page(image, ps, index_leaves[1])
  keys, = parse_pax_leaf(pg[:payload], pg[:item_count], [])
  integrity_write_index_leaf(image, ps, index_leaves[1], keys.dup.tap { |k| k.delete_at(1) })
  image
end

# The bit-region fixture's damage: b's last leaf (with room) writes its f column as the plain kind 0
# region, although kind 7 is smaller. The rows read as before, so only leaf_not_canonical reports it.
def integrity_bool_damage(image, ps, roots, damage)
  raise "unknown bool integrity damage #{damage}" unless damage == :bool_region_plain

  leaves = integrity_leaves(image, ps, roots["b"])
  raise "the bool table needs several leaves" unless leaves.size >= 2

  rewrite_leaf(image, ps, leaves.last, leaf_table_cols(INTEGRITY_BOOL_TABLE), forge: { plain: [1] })
  image
end

# Table and index root pages by name, from a plaintext from-scratch catalog of tables (and the table
# halves of materialized views).
def integrity_roots(image, ps)
  roots = {}
  cat = decode_catalog(read_catalog_entries(image, ps, select_meta(image, ps)[:root_page]))
  raise "integrity fixtures carry only tables" unless (cat[:types] + cat[:sequences]).empty? &&
                                                      cat[:views].all? { |v| v[:materialized] }

  cat[:tables].each do |entry|
    roots[entry[:name]] = entry[:root_data_page]
    entry[:indexes].each { |ix| roots[ix[:name]] = ix[:root_page] }
  end
  roots
end

# The leaf pages of a plaintext B+tree, in key order.
def integrity_leaves(image, ps, root)
  pg = read_page(image, ps, root)
  return [root] if pg[:type] == PAGE_LEAF

  (0..pg[:item_count]).flat_map { |i| integrity_leaves(image, ps, pg[:payload].byteslice(i * 4, 4).unpack1("N")) }
end

# Rewrite an index leaf (a v52 leaf with no value columns) to hold exactly `keys`, in the order
# given, encoded by the writer's rules (the shared prefix of the smallest and largest key).
def integrity_write_index_leaf(image, ps, page, keys)
  rewrite_leaf(image, ps, page, []) { |old, _vals| old.replace(keys.map(&:b)) }
end

def integrity_fixture_image(fx)
  # 256-byte pages keep trees several pages deep; a fixture whose rows are too wide says otherwise.
  ps = fx[:page_size] || 256
  image = build_image(fx[:types] || [], [], fx[:tables] || [fx[:table] || INTEGRITY_TABLE], ps,
                      views: fx[:views] || [])
  # A fixture with types is undamaged: its findings are in its stored values.
  return image if fx[:types]

  roots = integrity_roots(image, ps)
  return integrity_matview_damage(image, ps, roots, fx[:damage]) if roots.key?("m")
  return integrity_u_damage(image, ps, roots, fx[:damage]) if roots.key?("u")
  return integrity_constraint_damage(image, ps, roots, fx[:damage]) if roots.key?("p")
  return integrity_text_pk_damage(image, ps, roots, fx[:damage]) if roots.key?("s")
  return integrity_bool_damage(image, ps, roots, fx[:damage]) if roots.key?("b")

  table_cols = leaf_table_cols(fx[:table] || INTEGRITY_TABLE)
  table_leaves = integrity_leaves(image, ps, roots["t"])
  index_leaves = integrity_leaves(image, ps, roots["t_v_idx"])
  raise "the table needs an interior root over several leaves" unless table_leaves.size >= 3 && index_leaves.size >= 2

  case fx[:damage]
  when nil, :none
    nil
  when :leaf_checksum
    # The last byte of t's second leaf flips; its checksum no longer matches.
    off = table_leaves[1] * ps + ps - 1
    image.setbyte(off, image.getbyte(off) ^ 0x01)
  when :leaf_keys_swapped
    # t's second leaf stores its first two rows under each other's keys. The id column is elided
    # (v52), so each row now reads as the other's id: the keys are out of order, and under full the
    # index entries no longer match the rows.
    rewrite_leaf(image, ps, table_leaves[1], table_cols) { |keys, _vals| keys[0], keys[1] = keys[1], keys[0] }
  when :row_rekeyed
    # The second row of t's second leaf moves into the gap above its id (an odd id: still in order).
    # The id column is elided (v52), so the row reads as that odd id: its key is still its primary
    # key, and only the index, under full, no longer agrees with it.
    rewrite_leaf(image, ps, table_leaves[1], table_cols) do |keys, _vals|
      keys[1] = encode_int(4, decode_int(4, keys[1]) + 1)
    end
  when :index_entry_dropped
    # The index's second leaf loses its second entry.
    pg = read_page(image, ps, index_leaves[1])
    keys, = parse_pax_leaf(pg[:payload], pg[:item_count], [])
    integrity_write_index_leaf(image, ps, index_leaves[1], keys.dup.tap { |k| k.delete_at(1) })
  when :index_entry_extra
    # The index's last leaf gains an entry no row derives: v = 1000 (above every v) for id 1000.
    pg = read_page(image, ps, index_leaves.last)
    keys, = parse_pax_leaf(pg[:payload], pg[:item_count], [])
    extra = "\x00".b + key_body("i32", 1000) + key_body("i32", 1000)
    integrity_write_index_leaf(image, ps, index_leaves.last, keys + [extra])
  when :index_keys_swapped
    # The index's second leaf stores its first two entries in the wrong order: under full, its
    # agreement is skipped (index_unreadable) rather than probed.
    pg = read_page(image, ps, index_leaves[1])
    keys, = parse_pax_leaf(pg[:payload], pg[:item_count], [])
    keys[0], keys[1] = keys[1], keys[0]
    integrity_write_index_leaf(image, ps, index_leaves[1], keys)
  when :live_count_wrong
    # The selected meta records one live page fewer than the catalog root reaches.
    slot = select_meta(image, ps)[:slot]
    image[slot * ps + 56, 4] = u32(page_u32(image, ps, slot, 56) - 1)
    refresh_meta_crc(image, ps, slot)
  when :free_page_live
    # A new free-list page at the end of the file names t's second leaf.
    slot = select_meta(image, ps)[:slot]
    index = image.bytesize / ps
    image << "\x00".b * ps
    write_page(image, ps, index, 7, 1, 0, u32(table_leaves[1]))
    image[slot * ps + 24, 4] = u32(index + 1)
    image[slot * ps + 28, 4] = u32(index)
    refresh_meta_crc(image, ps, slot)
  when :leaf_region_kind_wrong
    # t's last leaf (one row, with room) writes its v column as base plus offsets although the plain
    # region is smaller: the row reads as before, so only leaf_not_canonical reports it.
    rewrite_leaf(image, ps, table_leaves.last, table_cols, forge: { offsets: [1] })
  when :tree_shares_page
    # t's root names the index's first leaf as its second child, in place of its own second leaf.
    set_page_u32(image, ps, roots["t"], PAGE_HEADER + 4, index_leaves[0])
  else
    raise "unknown integrity damage #{fx[:damage]}"
  end
  image
end

# The leaf pages of a plaintext GiST tree in child order, as [page, entries] with each entry the raw
# [bound, storage key] pair.
def integrity_gist_leaves(image, ps, root)
  pg = read_page(image, ps, root)
  pos = 0
  items = (0...pg[:item_count]).map do
    bl, pos = take(pg[:payload], pos, 2)
    bound, pos = take(pg[:payload], pos, bl.unpack1("n"))
    if pg[:type] == PAGE_GIST_LEAF
      sl, pos = take(pg[:payload], pos, 2)
      skey, pos = take(pg[:payload], pos, sl.unpack1("n"))
      [bound.b, skey.b]
    else
      cp, pos = take(pg[:payload], pos, 4)
      [bound.b, cp.unpack1("N")]
    end
  end
  return [[root, items]] if pg[:type] == PAGE_GIST_LEAF

  items.flat_map { |_, child| integrity_gist_leaves(image, ps, child) }
end

# The keys of a plaintext index leaf.
def integrity_index_keys(image, ps, page)
  pg = read_page(image, ps, page)
  parse_pax_leaf(pg[:payload], pg[:item_count], [])[0].map(&:b)
end

def integrity_u_damage(image, ps, roots, damage)
  table_leaves = integrity_leaves(image, ps, roots["u"])
  gin_leaves = integrity_leaves(image, ps, roots["u_tags_gin"])
  gist_root = read_page(image, ps, roots["u_span_gist"])
  raise "u's trees need several pages" unless table_leaves.size >= 3 && gin_leaves.size >= 2 &&
                                              gist_root[:type] == PAGE_GIST_INTERIOR
  case damage
  when nil
    nil
  when :gin_posting_dropped
    # The first run of three or more storage keys in the GIN's first leaf loses its second key.
    # (A v64 i32 element's posting prefix is 5 bytes: the category byte 0x00 and the 4-byte key.)
    keys = integrity_index_keys(image, ps, gin_leaves[0])
    at = keys.index { |run| gin_decode_run(5, run).size >= 3 }
    postings = gin_decode_run(5, keys[at])
    postings.delete_at(1)
    keys[at] = gin_encode_run(keys[at].byteslice(0, 5), postings)
    integrity_write_index_leaf(image, ps, gin_leaves[0], keys)
  when :gin_posting_extra
    # The first run of two or more keys in the GIN's second leaf gains an odd id no row has.
    keys = integrity_index_keys(image, ps, gin_leaves[1])
    at = (1...keys.size).find { |i| gin_decode_run(5, keys[i]).size >= 2 } # not the leaf's first: its key is a separator
    postings = gin_decode_run(5, keys[at])
    postings.insert(1, key_body("i32", decode_int(4, postings[0]) + 1))
    keys[at] = gin_encode_run(keys[at].byteslice(0, 5), postings)
    integrity_write_index_leaf(image, ps, gin_leaves[1], keys)
  when :gin_empty_item_dropped
    # The empty item's run (posting prefix 0x02, v64 — gin.md §4) loses its first storage key, so an
    # empty-array row's posting is missing. Its prefix sorts after every element's, so it lives in the
    # GIN's last leaf; it is not that leaf's first run (whose key is a separator).
    leaf = gin_leaves[-1]
    keys = integrity_index_keys(image, ps, leaf)
    at = (1...keys.size).find { |i| keys[i].getbyte(0) == 0x02 && gin_decode_run(1, keys[i]).size >= 2 }
    raise "the GIN's last leaf needs a non-first empty-item run of two or more keys" unless at

    postings = gin_decode_run(1, keys[at])
    postings.delete_at(0)
    keys[at] = gin_encode_run(GIN_CAT_EMPTY_ITEM, postings)
    integrity_write_index_leaf(image, ps, leaf, keys)
  when :gin_run_malformed
    # The GIN's first leaf's second run records a body longer than the run itself.
    keys = integrity_index_keys(image, ps, gin_leaves[0])
    keys[1] = keys[1].byteslice(0, keys[1].bytesize - 2) + u16(0xFFFF)
    integrity_write_index_leaf(image, ps, gin_leaves[0], keys)
  when :gist_entry_dropped
    # The GiST's second leaf loses its second entry; every bound above it still contains the rest.
    page, items = integrity_gist_leaves(image, ps, roots["u_span_gist"])[1]
    items.delete_at(1)
    payload = items.map { |bound, skey| u16(bound.bytesize) + bound + u16(skey.bytesize) + skey }.join.b
    image[page * ps + PAGE_HEADER, ps - PAGE_HEADER] = payload + "\x00".b * (ps - PAGE_HEADER - payload.bytesize)
    write_page(image, ps, page, PAGE_GIST_LEAF, items.size, 0, "".b)
  when :gist_bound_shrunk
    # The GiST root's bound for its first child starts one past the lowest lower bound beneath it.
    # The root's first entry is u16 length, then the range body: flags, then the lower bound's i32.
    off = roots["u_span_gist"] * ps + PAGE_HEADER + 3
    image[off, 4] = encode_int(4, decode_int(4, image.byteslice(off, 4)) + 1)
    refresh_body_crc(image, ps, roots["u_span_gist"])
  when :expr_entry_wrong
    # The expression index's largest entry (v + 1 of the row with the largest v) holds v + 2.
    leaf = integrity_leaves(image, ps, roots["u_v1_idx"]).last
    keys = integrity_index_keys(image, ps, leaf)
    last = keys.last
    keys[-1] = "\x00".b + encode_int(4, decode_int(4, last.byteslice(1, 4)) + 1) + last.byteslice(5..)
    integrity_write_index_leaf(image, ps, leaf, keys)
  when :expr_overflow
    # The second row of u's last leaf holds v = 2147483647, so its v + 1 overflows. (The last leaf:
    # the others are full, and its v region is no longer base plus offsets.)
    # The leaf is re-encoded by the writer's rules: v's region is no longer base plus offsets.
    rewrite_leaf(image, ps, table_leaves.last, leaf_table_cols(INTEGRITY_U_TABLE)) do |_keys, vals|
      vals[1][1] = encode_int(4, 2**31 - 1)
    end
  when :partial_entry_extra
    # The partial index's last leaf gains, at its end, the entry of row id 4 (v = 74, not < 50).
    leaf = integrity_leaves(image, ps, roots["u_vp_idx"]).last
    keys = integrity_index_keys(image, ps, leaf)
    integrity_write_index_leaf(image, ps, leaf, keys + ["\x00".b + key_body("i32", 74) + key_body("i32", 4)])
  else
    raise "unknown integrity damage #{damage}"
  end
  image
end

def integrity_constraint_damage(image, ps, roots, damage)
  case damage
  when nil
    nil
  when :parent_leaf_checksum
    # The last byte of p's second leaf flips: p is unreadable, so its constraints and the foreign keys
    # into it are skipped.
    leaf = integrity_leaves(image, ps, roots["p"])[1]
    image.setbyte(leaf * ps + ps - 1, image.getbyte(leaf * ps + ps - 1) ^ 0x01)
  when :unique_keys_swapped
    # p_code_key's second leaf stores its first two entries in the wrong order: its uniqueness and
    # c_pcode_fkey, which looks codes up through it, are skipped.
    leaf = integrity_leaves(image, ps, roots["p_code_key"])[1]
    keys = integrity_index_keys(image, ps, leaf)
    keys[0], keys[1] = keys[1], keys[0]
    integrity_write_index_leaf(image, ps, leaf, keys)
  else
    raise "unknown integrity damage #{damage}"
  end
  image
end

# The text-primary-key fixture's damage: the second row of s's second leaf is stored under the key of
# its value plus "~", which still sorts below the next row's. The leaf stores k (a text member is
# never elided), so the row decodes as before and its storage key is no longer its primary-key
# encoding: row_key_not_primary_key. Under full, the index entry the row derives carries the moved
# storage key, which the index does not hold: index_entry_missing and a count mismatch.
def integrity_text_pk_damage(image, ps, roots, damage)
  return image if damage.nil?

  leaves = integrity_leaves(image, ps, roots["s"])
  raise "the text-keyed table needs several leaves" unless leaves.size >= 3

  if damage == :leaf_prefix_short
    # s's last leaf (the one with room) stores its keys' shared prefix one byte short of the longest:
    # the keys read as before, so only leaf_not_canonical reports it.
    pg = read_page(image, ps, leaves.last)
    _, _, info = parse_pax_leaf(pg[:payload], pg[:item_count], leaf_table_cols(INTEGRITY_TEXT_PK_TABLE))
    raise "the last leaf stores no prefix" if info[:prefix].to_s.empty?

    rewrite_leaf(image, ps, leaves.last, leaf_table_cols(INTEGRITY_TEXT_PK_TABLE),
                 forge: { prefix_len: info[:prefix].bytesize - 1 })
    return image
  end
  raise "unknown text-primary-key integrity damage #{damage}" unless damage == :text_pk_rekeyed

  rewrite_leaf(image, ps, leaves[1], leaf_table_cols(INTEGRITY_TEXT_PK_TABLE)) do |keys, _vals|
    k = INTEGRITY_TEXT_PK_TABLE[:rows].map(&:first).find { |v| key_body("text", v).b == keys[1].b }
    raise "the second row's key is not a fixture key" if k.nil?

    keys[1] = key_body("text", "#{k}~").b
  end
  image
end

def integrity_expected(fx, image)
  runs = (fx[:runs] || INTEGRITY_DEFAULT_RUNS).map do |run|
    report = IntegrityCheck.new(image, level: run[:level], max_findings: run[:max_findings],
                                constraints: run[:constraints] || false).run
    { **run, report: integrity_contract(report) }
  end
  "#{JSON.pretty_generate({ fixture: "#{fx[:name]}.jed", runs: runs })}\n"
end

def generate_integrity_fixtures
  Dir.mkdir(INTEGRITY_DIR) unless Dir.exist?(INTEGRITY_DIR)
  INTEGRITY_FIXTURES.each do |fx|
    image = integrity_fixture_image(fx)
    File.binwrite(File.join(INTEGRITY_DIR, "#{fx[:name]}.jed"), image)
    File.write(File.join(INTEGRITY_DIR, "#{fx[:name]}.json"), integrity_expected(fx, image))
  end
  puts "wrote #{INTEGRITY_FIXTURES.size} integrity fixtures"
end

# The damaged fixtures are byte-identical to their generator and report what their .json records;
# every clean golden checks with no findings at either level.
# The registry (spec/integrity/findings.toml) is well-formed, and every finding the fixtures expect has a
# registered kind setting exactly the fields its entry names (`key?`: optional).
def verify_integrity_registry(reports)
  require "bundler/setup"
  require "toml-rb"
  registry = TomlRB.load_file(INTEGRITY_REGISTRY)
  checks = %w[generation trees space agreement constraints]
  kinds = {}
  registry.fetch("finding").each do |f|
    fail!("findings.toml: duplicate kind #{f["kind"]}") if kinds.key?(f["kind"])
    fail!("findings.toml: #{f["kind"]}: unknown check #{f["check"]}") unless checks.include?(f["check"])
    fail!("findings.toml: #{f["kind"]}: bad fields") unless (f["fields"] - %w[object page key key?]).empty?
    fail!("findings.toml: #{f["kind"]}: fresh must be a boolean") unless [true, false].include?(f["fresh"])
    kinds[f["kind"]] = f
  end
  reasons = registry.fetch("skip").map { |s| s["reason"] }
  fail!("findings.toml: duplicate skip reason") unless reasons.uniq == reasons
  reports.each do |name, report|
    report[:findings].each do |f|
      entry = kinds[f[:kind]] or fail!("integrity/#{name}: unregistered kind #{f[:kind]}")
      fail!("integrity/#{name}: #{f[:kind]} is not a fresh-open finding") unless entry["fresh"]
      %w[object page key].each do |field|
        set = !f[field.to_sym].nil?
        next if entry["fields"].include?("#{field}?")
        fail!("integrity/#{name}: #{f[:kind]} #{set ? "sets" : "lacks"} #{field}") unless set == entry["fields"].include?(field)
      end
    end
    report[:skipped].each do |s|
      fail!("integrity/#{name}: unregistered skip reason #{s[:reason]}") unless reasons.include?(s[:reason])
    end
  end
end

def verify_integrity(goldens)
  reports = []
  INTEGRITY_FIXTURES.each do |fx|
    image = integrity_fixture_image(fx)
    path = File.join(INTEGRITY_DIR, "#{fx[:name]}.jed")
    fail!("integrity/#{fx[:name]}.jed: missing or stale (regenerate)") unless File.exist?(path) && File.binread(path) == image
    json = File.join(INTEGRITY_DIR, "#{fx[:name]}.json")
    fail!("integrity/#{fx[:name]}.json: missing or stale (regenerate)") unless File.exist?(json) && File.read(json) == integrity_expected(fx, image)
    (fx[:runs] || INTEGRITY_DEFAULT_RUNS).each do |run|
      reports << [fx[:name], IntegrityCheck.new(image, level: run[:level], max_findings: run[:max_findings],
                                constraints: run[:constraints] || false).run]
    end
  end
  verify_integrity_registry(reports)
  goldens.each do |fx|
    image = File.binread(File.join(fixtures_dir, fx[:file]))
    %w[quick full].each do |level|
      report = IntegrityCheck.new(image, level: level, max_findings: 0, constraints: level == "full").run
      fail!("#{fx[:file]}: #{level} integrity check reports #{report[:findings].first}") unless report[:findings].empty?
    end
  end
end

# --- GIN posting runs and GiST bounds (integrity-check.md §3.2, §3.4) -------------------------------

def gin_gap_keys(run, last_end)
  raise "a GIN posting run is malformed" if last_end < 9 || last_end == run.bytesize - 2

  value = run.byteslice(last_end - 8, 8).unpack1("Q>")
  keys = [[value].pack("Q>")]
  pos = last_end
  while pos < run.bytesize - 2
    gap = 0
    shift = 0
    loop do
      raise "a GIN posting run is malformed" if pos >= run.bytesize - 2 || shift >= 64

      byte = run.getbyte(pos)
      pos += 1
      gap |= (byte & 0x7f) << shift
      raise "a GIN posting run is malformed" if byte.zero?
      break if byte < 128

      shift += 7
    end
    raise "a GIN posting run is malformed" if gap > value

    value -= gap
    keys << [value].pack("Q>")
  end
  keys.reverse
end

# Every shared and suffix length fits one byte within a bounded front-coded run.
def gin_front_lengths(body, at)
  shared, suffix = body.byteslice(at, 2).bytes
  raise "a GIN posting run is malformed" unless suffix && shared < 128 && at + 2 + suffix <= body.bytesize && shared + suffix > 0

  [shared, suffix]
end

# Count the maximum plus the complete entries in the body, without a term decoder.
def gin_run_postings(run)
  n = run.bytesize
  raise "a GIN posting run is malformed" if n < 4

  trailer = run.byteslice(n - 2, 2).unpack1("n")
  body_len = trailer & 0x7fff
  raise "a GIN posting run is malformed" if n - 2 - body_len < 2 || (body_len.positive? && n > GIN_RUN_MAX_BYTES)
  return gin_gap_keys(run, n - 2 - body_len).size if trailer >= 0x8000

  body = run.byteslice(n - 2 - body_len, body_len)
  at = 0
  count = 1
  while at < body.bytesize
    _, suffix = gin_front_lengths(body, at)
    at += 2 + suffix
    count += 1
  end
  count
end

# A run's storage keys, ascending, given its term's length (gin.md §4.5; the cores' run decoder).
def gin_decode_run(term_len, run)
  n = run.bytesize
  raise "a GIN posting run is malformed" if n < term_len + 3

  trailer = run.byteslice(n - 2, 2).unpack1("n")
  body_len = trailer & 0x7fff
  last_end = n - 2 - body_len
  raise "a GIN posting run is malformed" if last_end <= term_len || (body_len.positive? && n > GIN_RUN_MAX_BYTES)
  if trailer >= 0x8000
    raise "a GIN posting run is malformed" unless last_end - term_len == 8

    return gin_gap_keys(run, last_end)
  end

  last = run.byteslice(term_len, last_end - term_len)
  body = run.byteslice(last_end, body_len)
  keys = []
  at = 0
  while at < body.bytesize
    shared, suffix = gin_front_lengths(body, at)
    at += 2
    prev = keys.last || last
    raise "a GIN posting run is malformed" if shared > prev.bytesize
    raise "a GIN posting run is malformed" if suffix.positive? && prev.getbyte(shared) == body.getbyte(at)

    key = prev.byteslice(0, shared) + body.byteslice(at, suffix)
    at += suffix
    raise "a GIN posting run is malformed" if keys.last && keys.last >= key

    keys << key
  end
  raise "a GIN posting run is malformed" if keys.last && keys.last >= last
  raise "a GIN posting run is malformed" if !keys.empty? && last.bytesize == 8 && keys.all? { |key| key.bytesize == 8 }

  keys << last
end

# Decode a GiST tuple bound (gist.md §4.1, §6): per opclass a range body or a `[min, max]` pair of
# length-prefixed key bytes, consuming the bytes exactly.
def gist_decode_bound(ops, raw)
  pos = 0
  bound = ops.map do |op|
    if op[:kind] == :range
      v, pos = decode_range_body(op[:elem], raw, pos)
      v
    elsif op[:kind] == :host
      hl, pos = take(raw, pos, 2)
      hb, pos = take(raw, pos, hl.unpack1("n"))
      hb.b
    else
      ml, pos = take(raw, pos, 2)
      min, pos = take(raw, pos, ml.unpack1("n"))
      xl, pos = take(raw, pos, 2)
      max, pos = take(raw, pos, xl.unpack1("n"))
      [min.b, max.b]
    end
  end
  raise "GiST bound has trailing bytes" unless pos == raw.bytesize

  bound
end

# Whether a decoded tuple bound contains another, per component: range `@>` (bounds compared through
# their order-preserving key encodings), scalar `[min, max]` bytewise, a host bound (v67) when the
# host's union leaves it unchanged.
def gist_bound_contains?(ops, outer, inner)
  ops.each_index.all? do |k|
    a = outer[k]
    b = inner[k]
    if ops[k][:kind] == :range
      next true if b == :empty
      next false if a == :empty

      elem = ops[k][:elem]
      bound = ->(v, side, lower) { encode_range_key_bound(+"".b, elem, v, side, lower) }
      bound.(a, :lower, true) <= bound.(b, :lower, true) && bound.(b, :upper, false) <= bound.(a, :upper, false)
    elsif ops[k][:kind] == :host
      # A host bound covers another when the host's union adds nothing to it.
      gist_comp_union(ops[k], a, b) == a
    else
      a[0] <= b[0] && b[1] <= a[1]
    end
  end
end
