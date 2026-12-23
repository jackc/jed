# frozen_string_literal: true

require "net/http"
require "tmpdir"
require_relative "setup"

module Workloads
  module Taxi
    module_function

    def get(url)
      response = Net::HTTP.get_response(URI(url))
      abort "NYC download failed (#{response.code}): #{url}" unless response.is_a?(Net::HTTPSuccess)
      response.body
    end

    def fetch(scale)
      target = source(scale)
      if File.file?("#{target}/source.json")
        check(target)
        puts "Verified cached #{target}"
        return
      end
      FileUtils.mkdir_p(ROOT)
      Dir.mktmpdir("download-", ROOT) do |tmp|
        # Sort by Socrata row ID so OFFSET pages and generated trip IDs are stable.
        base = "#{URL}?$order=:id"
        if scale == "medium"
          base += "&$where=" + URI.encode_www_form_component("tpep_pickup_datetime >= '2023-01-01' AND tpep_pickup_datetime < '2023-02-01'")
        end
        limit = scale == "small" ? 10_000 : 100_000
        rows = 0
        File.open("#{tmp}/taxi.csv", "wb") do |out|
          header = nil
          loop do
            page = get("#{base}&$limit=#{limit}&$offset=#{rows}")
            fields, data = page.split("\n", 2)
            header ||= fields
            abort "unexpected CSV header" unless header == fields && CSV.parse_line(fields).map(&:downcase) == HEADERS["trips"]
            out.puts fields if rows.zero?
            break if data.to_s.empty?

            # TLC trip fields are numbers, timestamps and single-letter flags.
            out.puts data
            count = data.each_line.count
            rows += count
            puts "#{rows} trips"
            break if scale == "small" || count < limit
          end
        end
        abort "unexpected trip count #{rows}" unless rows == COUNTS.fetch(scale)
        File.binwrite("#{tmp}/zones.csv", get(ZONES))
        zones = self.rows("zones", tmp).count
        abort "unexpected zone count #{zones}" unless zones == 265
        manifest = {"source" => base, "lookup" => ZONES, "scale" => scale, "rows" => rows, "zones" => zones, "sha256" => hashes(tmp)}
        verify(scale, manifest)
        File.write("#{tmp}/source.json", JSON.pretty_generate(manifest))
        FileUtils.mkdir_p(target)
        # Publish the manifest last, after both files have been written.
        %w[taxi.csv zones.csv source.json].each { |file| File.rename("#{tmp}/#{file}", "#{target}/#{file}") }
        puts JSON.pretty_generate(manifest)
      end
    end
  end
end

suite, scale = ARGV
abort "expected taxi --scale small, medium or large" unless suite == "taxi" && Workloads::Taxi::COUNTS.key?(scale)
Workloads.lock { Workloads::Taxi.fetch(scale) }
