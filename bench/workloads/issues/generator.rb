# frozen_string_literal: true

require "date"

module Workloads
  class Tracker
    ROOT = __dir__
    SETTINGS = TomlRB.load_file("#{ROOT}/distributions.toml")
    WORDS = TomlRB.load_file("#{ROOT}/vocabulary.toml")
    TABLES = TomlRB.load_file("#{ROOT}/schema.toml").fetch("tables")
    THREADS = SETTINGS.fetch("threads").flat_map { |n, length| [length] * n }
    attr_reader :issues, :projects

    def initialize(scale)
      size = SETTINGS.fetch("scales").fetch(scale)
      @orgs = size.fetch("organizations")
      @issues = size.fetch("issues")
      @projects = @orgs * 10
      @today = (Date.iso8601(SETTINGS.fetch("reference_date")) - Date.new(1970, 1, 1)).to_i
    end

    # Recompute the same issue when streaming its child tables. No in-memory graph.
    def each_issue
      rng = Random.new(SETTINGS.fetch("seed"))
      @issues.times do |n|
        # Four of every five tickets go to the two busy projects in an org.
        org = (n / 5) % @orgs
        slot = n % 5 == 4 ? 2 + (n / (@orgs * 5)) % 8 : rng.rand(2)
        project = org * 10 + slot + 1
        rank = (n * 37 + (n / 100) * 11 + 17) % 100
        priority = rank >= 95 ? 3 : rank >= 80 ? 2 : rank >= 20 ? 1 : 0
        age = slot == 9 ? 900 + rng.rand(500) : rng.rand(1400) * rng.rand(100) / 100
        created = @today - age
        updated = created + rng.rand(slot == 9 ? 30 : age + 1)
        closed = rng.rand(100) < (age > 180 ? 80 : 45)
        status = closed ? 0 : [1, 1, 1, 1, 2, 2, 3][rng.rand(7)]
        team = slot % 4
        author = org * 40 + team * 10 + rng.rand(10) + 1
        yield n + 1, project, author, priority, status, created, updated, THREADS.fetch(rank)
      end
    end

    def rows(name)
      Enumerator.new do |out|
        case name
        when "organizations"
          1.upto(@orgs) { |i| out << [i, "Organization #{i}"] }
        when "people"
          1.upto(@orgs * 40) { |i| out << [i, "User #{i}"] }
        when "teams", "memberships"
          (@orgs * 4).times do |t|
            if name == "teams"
              out << [t + 1, t / 4 + 1, "Team #{t + 1}"]
            else
              (12 + t % 2).times { |j| out << [t + 1, t / 4 * 40 + (t * 10 + j) % 40 + 1] }
            end
          end
        when "projects"
          @projects.times { |p| out << [p + 1, p / 10 + 1, p / 10 * 4 + p % 10 % 4 + 1, "Project #{p + 1}"] }
        when "milestones"
          (@projects * 3).times { |i| out << [i + 1, i / 3 + 1, "Release #{i % 3 + 1}"] }
        when "labels"
          (@orgs * 50).times do |i|
            label = i % 50
            out << [i + 1, i / 50 + 1, WORDS.fetch("labels")[label] || "component-#{label}"]
          end
        else
          children(name, out)
        end
      end
    end

    def children(name, out)
      serial = 0
      each_issue do |id, project, author, priority, status, created, updated, length|
        org = (project - 1) / 10
        case name
        when "issues"
          title = "#{pick('actions', id)} #{pick('subjects', id)}"
          out << [id, project, author, (project - 1) * 3 + id % 3 + 1, status, priority, title, created, updated]
        when "comments"
          length.times do |j|
            serial += 1
            # 70% of replies come from four regulars per forty people.
            user = serial % 10 < 7 ? serial % 4 : 4 + (serial / 10 + j) % 36
            out << [serial, id, org * 40 + user + 1, body(serial, id), created + (updated - created) * (j + 1) / length]
          end
        when "issue_labels"
          SETTINGS.fetch("label_counts")[id % 10].times do |j|
            label = j < 2 && (priority >= 2 || id.even?) ? j : 2 + (id + j) % 48
            out << [id, org * 50 + label + 1]
          end
        when "assignments"
          SETTINGS.fetch("assignee_counts")[id % 10].times do |j|
            out << [id, org * 40 + (author - 1 + j) % 40 + 1]
          end
        when "activity"
          15.times do |j|
            serial += 1
            out << [serial, id, j.zero? ? "created" : pick("events", 1 + (id + j) % 5), created + (updated - created) * j / 14]
          end
        when "dependencies"
          out << [id, id - 1] if [2, 3, 4].include?(id % 10)
        else
          raise "unknown tracker table #{name}"
        end
      end
    end

    def pick(key, i)
      list = WORDS.fetch(key)
      list[i % list.size]
    end

    def body(n, id)
      reply = pick("replies", n)
      return reply unless (n % 5).zero?
      trace = "  at projects/render.rb:#{id} in 'refresh'\n"
      "#{reply}\nSee https://example.test/issues/#{id}\n```\n#{trace * (n % 100 == 0 ? 75 : 2)}```"
    end
  end
end
