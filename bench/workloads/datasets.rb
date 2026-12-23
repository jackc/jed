# frozen_string_literal: true

# File order and types are shared by the streaming normalizer and all three loaders.
module Workloads
  module_function

  def integer_field(value, scale)
    return value if value.is_a?(Integer) && scale == 1
    return nil if value.nil? || value.empty?
    raise ArgumentError unless /\A[+-]?\d+(?:\.\d+)?\z/.match?(value)

    n = Rational(value) * scale
    raise ArgumentError unless n.denominator == 1
    n.to_i
  end

  def table(dir, name, definition, rows, indexed)
    fields = definition.split
    columns = fields.map do |field|
      {"name" => field.sub(/\A[*+#%]/, ""),
       "type" => field.match?(/\A[*+#%]/) ? "i64" : "text", "primary_key" => field.start_with?("*")}
    end
    indexes = fields.grep(/^\+/).map do |f|
      {"name" => "ix_#{name}_#{f[1..]}", "columns" => [f[1..]]}
    end
    indexes << {"name" => "ix_recent", "columns" => %w[project_id updated id]} if name == "issues"
    if name == "trips"
      indexes << {"name" => "ix_start", "columns" => ["started"]}
      indexes << {"name" => "ix_pickup", "columns" => ["pickup", "cents"]}
    end
    indexes.clear unless indexed
    path = File.join(dir, "#{name}.csv")
    count = 0
    CSV.open(path, "w") do |out|
      rows.each do |row|
        count += 1
        abort "#{name} row #{count} has #{row.size} fields, expected #{fields.size}" unless row.size == fields.size
        out << row.each_with_index.map do |v, i|
          next if v.nil?
          if columns[i]["type"] == "text"
            abort "NUL in #{name} row #{count}" if v.include?("\0")
            "=#{v}"
          else
            integer_field(v, fields[i].start_with?("%") ? 100 : 1)
          end
        rescue ArgumentError
          abort "invalid #{name}.#{columns[i]['name']} at row #{count}"
        end
      end
    end
    abort "empty table #{name}" if count.zero?
    {"name" => name, "column" => columns, "index" => indexes, "rows" => count,
     "input_sha256" => Digest::SHA256.file(path).hexdigest}
  end

  def query(name, dataset, sql, smoke)
    {"name" => name, "dataset" => dataset, "sql" => sql, "kind" => "query", "seed" => 402,
     "warmup" => 1, "iterations" => smoke ? 1 : 3,
     "setup_sql_override" => {"postgres" => ["SET statement_timeout = #{timeout * 1000}"]}}
  end

  def tracker_cases(dataset, tracker, smoke)
    plan = TomlRB.load_file("bench/workloads/issues/queries.toml")
    project = {"gen" => "int_uniform", "min" => 1, "max" => tracker.projects}
    cases = plan.fetch("queries").map do |key, sql|
      params = case key
               when "dashboard" then []
               when "search" then [project.merge("max" => 2)]
               when "detail" then [project.merge("max" => tracker.issues)]
               when "recent" then [project, project.merge("min" => 20_000, "max" => 20_455)]
               else [project]
               end
      entry = query("issues_#{key}", dataset, sql, smoke)
      entry.delete("setup_sql_override") if key == "dashboard"
      entry.merge("param" => params,
        "kind" => key == "dashboard" ? "cold_open" : "query", "iterations" => smoke ? 2 : 20)
    end
    plan.fetch("reports").each do |key, sql|
      report = query("issues_#{key}", dataset, sql, smoke)
      if %w[team_cte team_flat triage].include?(key)
        cases << report.merge("name" => "issues_first_#{key}", "warmup" => 0, "iterations" => 1)
      end
      cases << report
    end
    cases + edits(TomlRB.load_file("bench/workloads/issues/write.toml").fetch("write"), smoke)
  end

  # A cached set of normalized CSVs is immutable. Each run gets its own
  # corpus directory with links for bench-setup, never CSVs in the report.
  def dataset(suite, scale, indexed, staging)
    smoke = scale == "smoke"
    dataset = "workload_#{suite}_#{scale}#{'_scan' unless indexed}"
    sources = [__FILE__]
    if suite == "issues"
      tracker = Tracker.new(scale)
      schema = Tracker::TABLES
      sources.concat(%w[generator.rb distributions.toml vocabulary.toml schema.toml].map { |f| "#{Tracker::ROOT}/#{f}" })
      cases = tracker_cases(dataset, tracker, smoke)
    else
      dir = Taxi.source(scale)
      checksums = Taxi.check(dir)
      sources.concat(%w[bench/workloads/taxi.rb bench/workloads/taxi.toml])
      schema = Taxi::PLAN.fetch("tables")
      cases = Taxi::PLAN.fetch("queries").map { |key, sql| query("taxi_#{key}", dataset, sql, smoke) }
    end
    key = Digest::SHA256.hexdigest([dataset, checksums, *sources.map { |f| Digest::SHA256.file(f).hexdigest }].to_json)
    cache = "#{DATA}/inputs/#{key}"
    manifest = "#{cache}/tables.json"
    if File.file?(manifest)
      tables = JSON.parse(File.read(manifest))
    else
      FileUtils.mkdir_p(cache)
      tables = schema.map do |name, definition|
        rows = tracker ? tracker.rows(name) : Taxi.rows(name, dir)
        table(cache, name, definition, rows, indexed).merge("analyze" => true)
      end
      File.write("#{manifest}.tmp", JSON.pretty_generate(tables))
      File.rename("#{manifest}.tmp", manifest)
    end
    if suite == "taxi" && !smoke
      count = tables.find { |t| t["name"] == "trips" }.fetch("rows")
      abort "wrong normalized trip count" unless count == Taxi::COUNTS.fetch(scale)
    end
    tables.each do |t|
      file = "#{t.fetch('name')}.csv"
      path = File.absolute_path("#{cache}/#{file}")
      abort "invalid cached file #{path}" unless Digest::SHA256.file(path).hexdigest == t.fetch("input_sha256")
      File.symlink(path, "#{staging}/#{file}")
    end
    [{"name" => dataset, "table" => tables}, cases, checksums]
  end

  def edits(plan, smoke)
    rows = smoke ? 20 : 100
    iterations = smoke ? 2 : 50
    setup = plan.fetch("setup").map { |sql| sql.gsub("@rows", rows.to_s) }
    common = {"dataset" => "scratch", "seed" => 754, "setup_sql" => setup,
              "setup_sql_override" => {"sqlite" => setup.map { |s| s.gsub("bigint PRIMARY KEY", "INTEGER PRIMARY KEY") }}}
    params = [{"gen" => "serial", "start" => rows + 1}, {"gen" => "text", "min_len" => 24, "max_len" => 72},
              {"gen" => "int_uniform", "min" => 1, "max" => rows}]
    writes = %w[create comment report_during_edit].map do |key|
      op = key == "create" ? "create" : "comment"
      verify = plan.fetch("verify_#{op}").gsub("@rows", rows.to_s).gsub("@samples", (1 + iterations).to_s)
      entry = common.merge("name" => "issues_#{key}", "kind" => "transaction", "warmup" => 1,
                           "iterations" => iterations, "expect_rows_per_iter" => 1, "param" => params,
                           "step" => plan.fetch(op), "verify_sql" => verify)
      entry["observer_sql"] = plan.fetch("observer") if key == "report_during_edit"
      entry
    end
    writes << common.merge("name" => "issues_import", "kind" => "write_durable", "sql" => plan.fetch("import"),
                           "param" => params.take(2), "batch" => smoke ? 20 : 10_000, "warmup" => 0, "iterations" => 1)
  end
end
