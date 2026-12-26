# frozen_string_literal: true

# Generator contracts not observable through a timed query.
require "tmpdir"
require_relative "setup"
require_relative "run"

def check(condition, message)
  raise message unless condition
end

tracker = Workloads::Tracker.new("smoke")
tables = Workloads::Tracker::TABLES.keys.to_h do |name|
  rows = tracker.rows(name).to_a
  check(rows == tracker.rows(name).to_a, "unstable #{name}")
  [name, rows]
end
projects = tables.fetch("projects").to_h { |id, org, team, _| [id, [org, team]] }
milestones = tables.fetch("milestones").to_h { |id, project, _| [id, project] }
issues = tables.fetch("issues")
tickets = issues.to_h { |id, project, *_| [id, project] }
issues.each do |_, project, author, milestone, _, _, _, created, updated|
  check(milestones.fetch(milestone) == project, "wrong release")
  check(tables.fetch("memberships").include?([projects.fetch(project).last, author]), "reporter outside team")
  check(created <= updated, "issue chronology")
end
check(tickets.values.count { |p| p <= 2 } == 240, "hot projects")
comments = tables.fetch("comments")
check(comments.size == 3000 && comments.count { |c| c[2] <= 4 } == 2100, "prolific users")
counts = comments.map { |c| c[1] }.tally
check(counts.size < tracker.issues && counts.values.max > 100, "thread skew")
comments.each do |_, issue, _, _, posted|
  created, updated = issues.fetch(issue - 1).last(2)
  check(posted.between?(created, updated), "comment chronology")
end
%w[issue_labels assignments dependencies memberships].each do |name|
  edges = tables.fetch(name)
  check(edges.uniq == edges, "duplicate #{name}")
end
check(tables.fetch("dependencies").all? { |id, other| tickets.key?(other) && other < id }, "dependency cycle")
medium = Workloads::Tracker.new("medium")
check(medium.issues == 10_000 && medium.projects == 500, "medium scale")
check(Workloads::Tracker::THREADS.sum == 1000 && Workloads::Tracker::THREADS.size == 100, "thread schedule")

# COUNT(DISTINCT issue) hides intermediate multiplicity. Keep the replay
# controls distinct even when their final answer checksums still match.
release_projects = medium.rows("milestones").filter_map do |id, project, name|
  [id, project] if name == "Release 2" && project <= 20
end.to_h
assignments = medium.rows("assignments").map(&:first).tally
labels_per_issue = Hash.new(0)
label_counts = Hash.new(0)
medium.rows("issue_labels").each do |issue, label|
  labels_per_issue[issue] += 1
  label_counts[label] += 1
end
release_counts = [[0, 0, 0], [0, 0, 0]]
medium.rows("issues").each do |id, _, _, milestone, *_|
  project = release_projects[milestone]
  next unless project
  counts = release_counts[(project - 1) / 10]
  n = assignments.fetch(id, 0)
  counts[0] += 1
  counts[1] += n
  counts[2] += n * labels_per_issue[id]
end
check(release_counts == [[67, 27, 54], [67, 79, 393]], "release assignment and label skew")
frequencies = medium.rows("labels").filter_map do |id, org, name|
  [name, label_counts[id]] if org == 2 && %w[bug feature].include?(name)
end.to_h
check(frequencies == {"bug" => 96, "feature" => 10}, "release label frequency")

rows = Workloads::Taxi.rows("trips", Workloads::Taxi.source("smoke")).to_a
check(rows.size == 8 && rows.first.last == 720 && rows[2].last == -60, "taxi durations")
check(Workloads.integer_field("10.01", 100) == 1001, "money rounding")
begin
  Workloads.integer_field("0.001", 100)
  raise "accepted fractional cents"
rescue ArgumentError
  # Expected.
end

Dir.mktmpdir do |dir|
  schema = Workloads::Taxi::PLAN.fetch("tables").fetch("trips")
  indexed = Workloads.table(dir, "trips", schema, rows, true)
  scan = Workloads.table(dir, "trips", schema, rows, false)
  check(indexed.fetch("index").size == 2 && scan.fetch("index").empty?, "taxi index choice")
  check(indexed.fetch("input_sha256") == scan.fetch("input_sha256"), "indexes changed rows")
end

reports = Workloads.tracker_cases("fixture", tracker, true).to_h { |b| [b["name"], b] }
%w[team_cte team_flat triage].each do |name|
  first = reports.fetch("issues_first_#{name}")
  warm = reports.fetch("issues_#{name}")
  check(first["sql"] == warm["sql"] && first["warmup"].zero? && warm["warmup"].positive?, "first and repeat")
end
check(reports.fetch("issues_team_cte")["sql"].scan(/\bJOIN\b/).size == 7, "lost eight-table report")
check(reports.fetch("issues_release")["sql"].scan(/\bJOIN\b/).size == 9, "lost ten-table report")
%w[handoffs ownership].each do |name|
  check(reports.fetch("issues_#{name}")["sql"].scan(/\bJOIN\b/).size == 5, "lost six-table CTE")
end
cases = Workloads.tracker_cases("medium", medium, false)
BenchRun.schedule(cases, 100)
cases.each do |b|
  if b["kind"] == "query" && !b["name"].start_with?("issues_first_")
    sample = b["param"].to_a.empty? ? 1 : 8
    check(b.values_at("time_ms", "check_iterations") == [100, sample], "read budget for #{b['name']}")
  else
    check(!b.key?("time_ms") && !b.key?("check_iterations"), "fixed schedule for #{b['name']}")
  end
end
puts "Application generator and query checks passed"
