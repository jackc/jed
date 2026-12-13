using System.Text.Json;
using Jed;

internal static class IntegrityTests
{
    internal static async Task Run(string root)
    {
        var files = Directory.GetFiles(Path.Combine(root, "spec/fileformat/integrity"), "*.json").Order(StringComparer.Ordinal);
        var count = 0; var failures = 0;
        foreach (var file in files)
        {
            using var json = JsonDocument.Parse(await File.ReadAllBytesAsync(file));
            var expected = json.RootElement;
            var name = expected.GetProperty("fixture").GetString()!;
            try
            {
                var bytes = await File.ReadAllBytesAsync(Path.Combine(Path.GetDirectoryName(file)!, name));
                await using var database = await Database.OpenStoreAsync(new MemoryBlockStore(bytes));
                foreach (var run in expected.GetProperty("runs").EnumerateArray())
                {
                    var level = run.GetProperty("level").GetString()!;
                    var options = new IntegrityCheckOptions(level == "quick" ? IntegrityLevel.Quick : IntegrityLevel.Full,
                        run.TryGetProperty("constraints", out var check) && check.GetBoolean(), run.GetProperty("max_findings").GetInt32());
                    var actual = await database.IntegrityCheckAsync("main", options);
                    var report = run.GetProperty("report");
                    static string? Text(JsonElement obj, string key) => obj.GetProperty(key).GetString();
                    var expectedFindings = report.GetProperty("findings").EnumerateArray().Select(item =>
                        $"{Text(item,"kind")}:{Text(item,"database")}:{Text(item,"object")}:{item.GetProperty("page")}:{Text(item,"key")}");
                    var actualFindings = actual.Findings.Select(item =>
                        $"{item.Kind}:{item.Database}:{item.Object}:{item.Page}:{(item.Key is null ? null : Convert.ToHexStringLower(item.Key))}");
                    var expectedSkips = report.GetProperty("skipped").EnumerateArray().Select(item => $"{Text(item,"object")}:{Text(item,"reason")}");
                    var actualSkips = actual.Skipped.Select(item => $"{item.Object}:{item.Reason}");
                    var want = $"{report.GetProperty("pages")} {report.GetProperty("rows")} {report.GetProperty("truncated").GetBoolean()} {string.Join(',', expectedFindings)} {string.Join(',', expectedSkips)}";
                    var got = $"{actual.Pages} {actual.Rows} {actual.Truncated} {string.Join(',', actualFindings)} {string.Join(',', actualSkips)}";
                    if (want != got)
                    {
                        Console.Error.WriteLine($"{name} {level} expected {want}, got {got}");
                        failures++;
                    }
                    count++;
                }
            }
            catch (Exception error) { failures++; Console.Error.WriteLine($"{name} {error}"); }
        }
        if (failures != 0 || count == 0) throw new InvalidDataException($"{failures} integrity-check mismatches in {count} runs");
        Console.WriteLine($"PASS {count} shared integrity-check reports");
    }
}
