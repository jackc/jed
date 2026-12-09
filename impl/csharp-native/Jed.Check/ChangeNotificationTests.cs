using Jed;

// change-notifications.md §5: data_version and the commit hook over one handle (a host-API surface
// the corpus cannot reach; api.md is per core). Mirrors impl/rust/tests/change_notifications.rs;
// another process's commits are the process corpus's change_notifications.process.toml.
internal static class ChangeNotificationTests
{
    private static string Render(CommitEvent e)
    {
        var tables = e.Tables is null ? "?" : e.Tables.Count == 0 ? "-" : string.Join(',', e.Tables);
        return $"{e.Database} {e.Txid} {tables}{(e.SchemaChanged ? " schema" : "")}";
    }
    private static async Task<List<string>> Record(Database database)
    {
        var log = new List<string>();
        await database.SetCommitHookAsync(e => { lock (log) log.Add(Render(e)); });
        return log;
    }
    private static string[] Take(List<string> log) { lock (log) { var items = log.ToArray(); log.Clear(); return items; } }
    private static void Same(string[] expected, string[] actual, string what) => Corpus.Equal(string.Join("; ", expected), string.Join("; ", actual), what);

    internal static async Task Run()
    {
        await CommitsReportTheirTables();
        await SequenceDdlChangesTheSchema();
        await BlocksAndRollbacks();
        await MainAndAttachment();
        await HookMayCommit();
        await ReplacingAndRemoving();
        Console.WriteLine("PASS change notifications: table sets, schema changes, blocks, attachments, reentrant hooks and data_version");
    }

    private static async Task CommitsReportTheirTables()
    {
        await using var database = await Database.CreateInMemoryAsync();
        await using var session = database.CreateSession();
        await session.ExecuteAsync("CREATE TABLE t (id i64 PRIMARY KEY, v i64)");
        await session.ExecuteAsync("CREATE TABLE u (id i64 PRIMARY KEY, t_id i64 REFERENCES t ON DELETE CASCADE)");
        await session.ExecuteAsync("CREATE SEQUENCE s");
        var b = await database.DataVersionAsync();
        var log = await Record(database);
        await session.ExecuteAsync("INSERT INTO t VALUES (1, 1), (2, 2)");
        await session.ExecuteAsync("INSERT INTO u VALUES (10, 1)");
        await session.ExecuteAsync("DELETE FROM t WHERE id = 99");
        await session.ExecuteAsync("UPDATE t SET v = v WHERE id = 2");
        await session.ExecuteAsync("DELETE FROM t WHERE id = 1");
        await session.ExecuteAsync("CREATE INDEX t_v ON t (v)");
        await session.QueryFirstOrDefaultAsync("SELECT nextval('s')");
        await session.ExecuteAsync("ALTER TABLE u RENAME TO w");
        await session.ExecuteAsync("DROP TABLE w");
        await session.ExecuteAsync("DELETE FROM t");
        Same([$"main {b + 1} t", $"main {b + 2} u", $"main {b + 3} t", $"main {b + 4} t,u", $"main {b + 5} - schema",
            $"main {b + 6} -", $"main {b + 7} u,w schema", $"main {b + 8} w schema", $"main {b + 9} t"], Take(log), "commit table sets");
        Corpus.Equal(b + 9, await database.DataVersionAsync(), "data_version after commits");
    }

    private static async Task SequenceDdlChangesTheSchema()
    {
        await using var database = await Database.CreateInMemoryAsync();
        await using var session = database.CreateSession();
        var b = await database.DataVersionAsync();
        var log = await Record(database);
        await session.ExecuteAsync("CREATE SEQUENCE s");
        await session.QueryFirstOrDefaultAsync("SELECT nextval('s')");
        await session.QueryFirstOrDefaultAsync("SELECT setval('s', 10)");
        await session.ExecuteAsync("ALTER SEQUENCE s RESTART");
        await session.ExecuteAsync("ALTER SEQUENCE s INCREMENT BY 2");
        await session.ExecuteAsync("ALTER SEQUENCE s RENAME TO s2");
        await session.ExecuteAsync("DROP SEQUENCE s2");
        Same([$"main {b + 1} - schema", $"main {b + 2} -", $"main {b + 3} -", $"main {b + 4} -", $"main {b + 5} - schema",
            $"main {b + 6} - schema", $"main {b + 7} - schema"], Take(log), "sequence commits");
    }

    private static async Task BlocksAndRollbacks()
    {
        await using var database = await Database.CreateInMemoryAsync();
        await using var session = database.CreateSession();
        await session.ExecuteAsync("CREATE TABLE b (id i64 PRIMARY KEY)");
        await session.ExecuteAsync("CREATE TABLE a (id i64 PRIMARY KEY)");
        var v = await database.DataVersionAsync();
        var log = await Record(database);
        await session.ExecuteAsync("BEGIN");
        await session.ExecuteAsync("INSERT INTO b VALUES (1)");
        await session.ExecuteAsync("INSERT INTO a VALUES (1)");
        await session.ExecuteAsync("CREATE TABLE c (id i64 PRIMARY KEY)");
        Corpus.Equal(0, Take(log).Length, "nothing delivered inside a block");
        await session.ExecuteAsync("COMMIT");
        Same([$"main {v + 1} a,b,c schema"], Take(log), "a block reports once");
        await session.ExecuteAsync("BEGIN");
        await session.ExecuteAsync("INSERT INTO a VALUES (2)");
        await session.ExecuteAsync("ROLLBACK");
        await session.ExecuteAsync("WITH x AS (INSERT INTO a VALUES (3) RETURNING id) INSERT INTO b SELECT id FROM x");
        await session.ExecuteAsync("BEGIN");
        await session.ExecuteAsync("COMMIT");
        Same([$"main {v + 2} a,b"], Take(log), "a rollback and an empty block report nothing");
        Corpus.Equal(v + 2, await database.DataVersionAsync(), "data_version after a block");
    }

    private static async Task MainAndAttachment()
    {
        await using var database = await Database.CreateInMemoryAsync();
        await database.AttachInMemoryAsync("aux");
        await using var session = database.CreateSession();
        await session.ExecuteAsync("CREATE TABLE t (id i64 PRIMARY KEY)");
        await session.ExecuteAsync("CREATE TABLE aux.x (id i64 PRIMARY KEY)");
        var main = await database.DataVersionAsync(); var aux = await database.DataVersionAsync("aux");
        var log = await Record(database);
        await session.ExecuteAsync("BEGIN");
        await session.ExecuteAsync("INSERT INTO aux.x VALUES (1)");
        await session.ExecuteAsync("INSERT INTO t VALUES (1)");
        await session.ExecuteAsync("COMMIT");
        await session.ExecuteAsync("INSERT INTO aux.x VALUES (2)");
        Same([$"main {main + 1} t", $"aux {aux + 1} x", $"aux {aux + 2} x"], Take(log), "main and an attachment");
        Corpus.Equal(aux + 2, await database.DataVersionAsync("aux"), "attachment data_version");
        foreach (var name in new[] { "temp", "nope" })
            try { await database.DataVersionAsync(name); throw new InvalidDataException("data_version of " + name); }
            catch (SqlException error) when (error.SqlState == "42704") { }
    }

    private static async Task HookMayCommit()
    {
        await using var database = await Database.CreateInMemoryAsync();
        await using var session = database.CreateSession();
        await session.ExecuteAsync("CREATE TABLE t (id i64 PRIMARY KEY)");
        await session.ExecuteAsync("CREATE TABLE audit (n i64)");
        var b = await database.DataVersionAsync();
        var log = new List<string>();
        await database.SetCommitHookAsync(e =>
        {
            lock (log) log.Add(Render(e));
            if (e.Tables is ["t"])
            {
                var inner = database.CreateSession();
                try { inner.ExecuteAsync("INSERT INTO audit VALUES (1)").GetAwaiter().GetResult(); }
                finally { inner.DisposeAsync().AsTask().GetAwaiter().GetResult(); }
                lock (log) Corpus.Equal(1, log.Count, "a hook's own commit is delivered after it returns");
            }
        });
        await session.ExecuteAsync("INSERT INTO t VALUES (1)");
        Same([$"main {b + 1} t", $"main {b + 2} audit"], Take(log), "reentrant commit");
    }

    private static async Task ReplacingAndRemoving()
    {
        await using var database = await Database.CreateInMemoryAsync();
        await using var session = database.CreateSession();
        await session.ExecuteAsync("CREATE TABLE t (id i64 PRIMARY KEY)");
        var first = await Record(database);
        await session.ExecuteAsync("INSERT INTO t VALUES (1)");
        var second = await Record(database);
        await session.ExecuteAsync("INSERT INTO t VALUES (2)");
        await database.SetCommitHookAsync(null);
        await session.ExecuteAsync("INSERT INTO t VALUES (3)");
        Corpus.Equal(1, Take(first).Length, "first hook"); Corpus.Equal(1, Take(second).Length, "second hook");
    }
}
