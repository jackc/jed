# frozen_string_literal: true

require "time"

module Workloads
  module Taxi
    module_function

    PLAN = TomlRB.load_file("bench/workloads/taxi.toml")
    HEADERS = {
      "trips" => %w[vendorid tpep_pickup_datetime tpep_dropoff_datetime passenger_count trip_distance
                    ratecodeid store_and_fwd_flag pulocationid dolocationid payment_type fare_amount
                    extra mta_tax tip_amount tolls_amount improvement_surcharge total_amount congestion_surcharge airport_fee],
      "zones" => %w[locationid borough zone service_zone]
    }.freeze
    URL = "https://data.cityofnewyork.us/resource/4b4i-vvec.csv"
    ZONES = "https://d37ci6vzurychx.cloudfront.net/misc/taxi_zone_lookup.csv"
    ROOT = "bench/data/workloads/nyc-2023"
    COUNTS = {"small" => 10_000, "medium" => 3_066_726, "large" => 38_310_226}.freeze
    SMALL_SHA = "db2643d3ca5c3df7b6a4b44807db88c8e09876f5596e34a0d12fd764d85c87c4"
    ZONES_SHA = "1a99e105092230f8620f301edcca7f80d3080642ff404d28ed957d3fa222c8ed"

    def verify(scale, manifest)
      hashes = manifest.fetch("sha256")
      abort "wrong taxi scale or count" unless manifest.fetch("scale") == scale && manifest.fetch("rows") == COUNTS.fetch(scale)
      abort "NYC zone lookup changed" unless hashes.fetch("zones.csv") == ZONES_SHA
      abort "NYC small sample changed" if scale == "small" && hashes.fetch("taxi.csv") != SMALL_SHA
    end

    def source(scale)
      scale == "smoke" ? "bench/workloads/fixtures" : "#{ROOT}/#{scale}"
    end

    def hashes(dir)
      %w[taxi.csv zones.csv].to_h { |file| [file, Digest::SHA256.file("#{dir}/#{file}").hexdigest] }
    end

    def check(dir)
      return hashes(dir) if dir == source("smoke")
      path = "#{dir}/source.json"
      abort "Missing #{path}. Run mise run bench:workloads:fetch taxi --scale #{File.basename(dir)}" unless File.file?(path)
      expected = JSON.parse(File.read(path))
      verify(File.basename(dir), expected)
      abort "Changed taxi files in #{dir}" unless expected.fetch("sha256") == hashes(dir)
      expected.fetch("sha256")
    end

    def rows(name, dir)
      file = name == "trips" ? "taxi.csv" : "zones.csv"
      Enumerator.new do |out|
        CSV.open("#{dir}/#{file}", "r", encoding: "bom|utf-8") do |csv|
          header = csv.shift.map(&:downcase)
          indexes = HEADERS.fetch(name).map { |key| header.index(key) || abort("missing #{key} in #{file}") }
          csv.each.with_index(1) do |record, id|
            abort "wrong column count in #{file}, row #{id}" unless record.size == header.size
            fields = record.values_at(*indexes)
            if name == "trips"
              # Treat local timestamps as wall times, independent of host time zone.
              start, finish = fields.values_at(1, 2)
              elapsed = if start && finish
                          Time.iso8601("#{finish}Z").to_i - Time.iso8601("#{start}Z").to_i
                        end
              out << [id, *fields, elapsed]
            else
              out << fields
            end
          rescue ArgumentError
            abort "bad timestamp in #{file}, row #{id}"
          end
        end
      end
    end
  end
end
