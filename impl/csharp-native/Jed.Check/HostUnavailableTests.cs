using Jed;

// host-types.md §9: a file whose type directory names a host type this handle has not registered, or
// registered differently, opens; the type is unavailable per object. Mirrors impl/rust
// tests/host_types.rs (inet_reopen_verdict, host_type_version_mismatch, host_type_layout_mismatch,
// host_type_on_attached_file) and impl/go TestHostTypeTypmodUnavailable. C# has no integrity-check
// API, so the integrity skips those tests assert are not mirrored.
internal static class HostUnavailableTests
{
    internal static async Task Run()
    {
        await InetReopenVerdict();
        await VersionMismatch();
        await LayoutMismatch();
        await TypmodOnTypeWithoutOne();
        await AttachedFile();
        await CustomKeyFacts();
    }

    private static string TempPath(string name) =>
        Path.Combine(Path.GetTempPath(), $"jed-csharp-unavailable-{Environment.ProcessId}-{name}");
    private static void Remove(string path) { foreach (var file in Directory.GetFiles(Path.GetDirectoryName(path)!, Path.GetFileName(path) + "*")) File.Delete(file); }

    private static DatabaseEnvironment Inet()
    {
        var builder = DatabaseEnvironment.Builder(); Jed.HostExtensions.Inet.Register(builder); return builder.Build();
    }
    private static DatabaseEnvironment Empty() => DatabaseEnvironment.Builder().Build();
    private static DatabaseEnvironment With(HostType type) => DatabaseEnvironment.Builder().RegisterType(type).Build();

    internal static async Task<string> Run(Session session, string sql)
    {
        try
        {
            await using var rows = await session.QueryAsync(sql);
            var output = new List<string>();
            while (await rows.ReadAsync() is { } row)
                output.Add(string.Join('|', Enumerable.Range(0, row.Count).Select(index => row[index].IsNull ? "NULL" : row[index].ToString())));
            return string.Join("; ", output);
        }
        catch (SqlException error) { return $"ERROR {error.SqlState}: {error.Message}"; }
    }
    private static async Task Expect(Session session, string sql, string want) => Corpus.Equal(want, await Run(session, sql), sql);
    private static async Task<Database> Open(string path, DatabaseEnvironment environment) =>
        await Database.OpenAsync(path, new DatabaseFileOptions { Environment = environment });

    private static async Task InetReopenVerdict()
    {
        var path = TempPath("inet.jed"); Remove(path);
        await using (var db = await Database.CreateAsync(new DatabaseCreateOptions { Path = path, Environment = Inet() }))
        {
            await using var session = db.CreateSession();
            foreach (var sql in new[]
            {
                "CREATE TABLE hosts (id i32 PRIMARY KEY, addr inet NOT NULL, net cidr, tags inet[], note text)",
                "INSERT INTO hosts VALUES (1, '192.168.1.5/24', '192.168.1.0/24', '{1.2.3.4}', 'a'), (2, '10.1.2.3', '10.0.0.0/8', NULL, 'b'), (3, '::1', NULL, NULL, 'c')",
                "CREATE INDEX hosts_addr ON hosts USING gist (addr inet_ops)",
                "CREATE TABLE many (id i32 PRIMARY KEY, a inet)",
                "INSERT INTO many SELECT g, ('10.' || (g % 7) || '.' || g || '.1')::inet FROM generate_series(1, 60) g",
                "CREATE INDEX many_a ON many USING gist (a inet_ops)",
                "CREATE TABLE other (id i32 PRIMARY KEY)",
                "INSERT INTO other VALUES (1), (2)",
            }) await Expect(session, sql, "");
        }
        await using (var db = await Open(path, Inet()))
        {
            await using var session = db.CreateSession();
            await Expect(session, "SELECT id, addr, net, tags FROM hosts ORDER BY addr", "2|10.1.2.3|10.0.0.0/8|NULL; 1|192.168.1.5/24|192.168.1.0/24|{1.2.3.4}; 3|::1|NULL|NULL");
            await Expect(session, "SELECT id FROM hosts WHERE addr << '10.0.0.0/8'", "2");
        }
        const string unavailable = "ERROR XX002: type \"inet\" is not available: it is not registered";
        await using (var db = await Open(path, Empty()))
        {
            await using var session = db.CreateSession();
            await Expect(session, "SELECT count(*) FROM hosts", "3");
            await Expect(session, "SELECT id, note FROM hosts ORDER BY id", "1|a; 2|b; 3|c");
            await Expect(session, "SELECT * FROM hosts", unavailable);
            await Expect(session, "SELECT addr FROM hosts", unavailable);
            await Expect(session, "INSERT INTO hosts (id, addr) VALUES (9, NULL)", unavailable);
            await Expect(session, "DELETE FROM hosts", unavailable);
            await Expect(session, "UPDATE hosts SET note = 'z'", unavailable);
            await Expect(session, "CREATE INDEX hosts_note ON hosts (note)", unavailable);
            await Expect(session, "ALTER TABLE hosts ADD COLUMN extra i32", unavailable);
            await Expect(session, "ALTER TABLE hosts RENAME TO h2", unavailable);
            await Expect(session, "REINDEX TABLE hosts", unavailable);
            await Expect(session, "SELECT * FROM (SELECT id FROM hosts) s ORDER BY id", "1; 2; 3");
            await Expect(session, "SELECT count(*) FROM other", "2");
            // A commit while the opclass is unknown rewrites the GiST tree from its unchanged leaves.
            await Expect(session, "INSERT INTO other VALUES (3)", "");
            await Expect(session, "SELECT count(*) FROM other", "3");
        }
        // The extension is back: the index serves queries again, and the next commit restores the
        // tree's real interior bounds.
        await using (var db = await Open(path, Inet()))
        {
            await using var session = db.CreateSession();
            await Expect(session, "SELECT id FROM hosts WHERE addr && '192.168.0.0/16'", "1");
            await Expect(session, "SELECT count(*) FROM many WHERE a << '10.3.0.0/16'", "9");
            await Expect(session, "INSERT INTO many VALUES (61, '10.3.200.1')", "");
            await Expect(session, "SELECT count(*) FROM many WHERE a << '10.3.0.0/16'", "10");
            await Expect(session, "INSERT INTO hosts VALUES (4, '192.168.7.7', NULL, NULL, 'd')", "");
            await Expect(session, "SELECT id FROM hosts WHERE addr && '192.168.0.0/16' ORDER BY id", "1; 4");
        }
        await using (var db = await Open(path, Inet()))
        {
            await using var session = db.CreateSession();
            await Expect(session, "SELECT id FROM hosts WHERE addr && '192.168.0.0/16' ORDER BY id", "1; 4");
        }
        await using (var db = await Open(path, Empty()))
        {
            await using var session = db.CreateSession();
            // Dropping the unavailable columns is the one ALTER TABLE allowed; with them gone the
            // table is ordinary again.
            await Expect(session, "ALTER TABLE hosts DROP COLUMN note, DROP COLUMN addr", unavailable);
            await Expect(session, "ALTER TABLE hosts DROP COLUMN addr, DROP COLUMN net, DROP COLUMN tags", "");
            await Expect(session, "INSERT INTO hosts VALUES (9, 'n')", "");
            await Expect(session, "SELECT * FROM hosts ORDER BY id", "1|a; 2|b; 3|c; 4|d; 9|n");
            await Expect(session, "DROP TABLE hosts", "");
            await Expect(session, "SELECT count(*) FROM other", "3");
        }
        await using (var db = await Open(path, Empty()))
        {
            await using var session = db.CreateSession();
            await Expect(session, "SELECT count(*) FROM other", "3");
        }
        Remove(path);
    }

    private static HostType Blob(uint version) =>
        HostType.Varbytes("blob", "test/blob", text => System.Text.Encoding.UTF8.GetBytes(text), body => System.Text.Encoding.UTF8.GetString(body)).WithVersion(version);

    private static async Task VersionMismatch()
    {
        var path = TempPath("version.jed"); Remove(path);
        await using (var db = await Database.CreateAsync(new DatabaseCreateOptions { Path = path, Environment = With(Blob(1)) }))
        {
            await using var session = db.CreateSession();
            await Expect(session, "CREATE TABLE t (id i32 PRIMARY KEY, v blob)", "");
            await Expect(session, "INSERT INTO t VALUES (1, 'a')", "");
        }
        await using (var db = await Open(path, With(Blob(2))))
        {
            await using var session = db.CreateSession();
            await Expect(session, "SELECT v FROM t",
                "ERROR XX002: type \"blob\" is not available: the database was written with component \"test/blob\" version 1, but component \"test/blob\" version 2 is registered");
            await Expect(session, "SELECT id FROM t", "1");
        }
        Remove(path);
    }

    private static HostType Num(HostClass integerClass) =>
        HostType.Integer("num", "test/num", integerClass, long.Parse, value => value.ToString(System.Globalization.CultureInfo.InvariantCulture));

    private static async Task LayoutMismatch()
    {
        var path = TempPath("layout.jed"); Remove(path);
        await using (var db = await Database.CreateAsync(new DatabaseCreateOptions { Path = path, Environment = With(Num(HostClass.Int32)) }))
        {
            await using var session = db.CreateSession();
            await Expect(session, "CREATE TABLE t (id i32 PRIMARY KEY, v num)", "");
            await Expect(session, "INSERT INTO t VALUES (1, '7')", "");
        }
        await using (var db = await Open(path, With(Num(HostClass.Int64))))
        {
            await using var session = db.CreateSession();
            await Expect(session, "SELECT v FROM t",
                "ERROR XX002: type \"num\" is not available: the database was written with layout int32, but layout int64 is registered");
            await Expect(session, "SELECT id FROM t", "1");
            // An unrelated commit writes the unavailable entry back as the file recorded it.
            await Expect(session, "CREATE TABLE u (id i32 PRIMARY KEY)", "");
        }
        await using (var db = await Open(path, With(Num(HostClass.Int32))))
        {
            await using var session = db.CreateSession();
            await Expect(session, "SELECT v FROM t", "7");
        }
        Remove(path);
    }

    private static HostType Lim(bool typmod)
    {
        var type = HostType.Varbytes("lim", "test/lim", text => System.Text.Encoding.UTF8.GetBytes(text), body => System.Text.Encoding.UTF8.GetString(body));
        return typmod ? type.WithTypmod(modifiers => checked((int)modifiers[0]), value => $"({value})", (body, value, _) => body.Length > value ? body[..value] : body) : type;
    }

    private static async Task TypmodOnTypeWithoutOne()
    {
        var path = TempPath("typmod.jed"); Remove(path);
        await using (var db = await Database.CreateAsync(new DatabaseCreateOptions { Path = path, Environment = With(Lim(true)) }))
        {
            await using var session = db.CreateSession();
            await Expect(session, "CREATE TABLE t (id i32 PRIMARY KEY, v lim(3), w lim)", "");
            await Expect(session, "INSERT INTO t VALUES (1, 'abcdef', 'xyz')", "");
        }
        await using (var db = await Open(path, With(Lim(false))))
        {
            await using var session = db.CreateSession();
            const string reason = "ERROR XX002: type \"lim\" is not available: the database was written with a type modifier, but the registered type takes none";
            await Expect(session, "SELECT v FROM t", reason);
            await Expect(session, "SELECT w FROM t", reason);
            await Expect(session, "SELECT id FROM t", "1");
        }
        await using (var db = await Open(path, With(Lim(true))))
        {
            await using var session = db.CreateSession();
            await Expect(session, "SELECT v, w FROM t", "abc|xyz");
        }
        Remove(path);
    }

    private static async Task AttachedFile()
    {
        var path = TempPath("attached.jed"); Remove(path);
        await (await Database.CreateAsync(new DatabaseCreateOptions { Path = path })).DisposeAsync();
        async Task<Database> Attached(DatabaseEnvironment environment)
        {
            var db = await Database.CreateAsync(new DatabaseCreateOptions { Environment = environment });
            await db.AttachFileAsync("aux", path);
            return db;
        }
        await using (var db = await Attached(With(Blob(1))))
        {
            await using var session = db.CreateSession();
            await Expect(session, "CREATE TABLE aux.t (id i32 PRIMARY KEY, v blob, vs blob[], n varchar(4))", "");
            await Expect(session, "INSERT INTO aux.t VALUES (1, 'one', '{a,b}', 'x'), (2, NULL, NULL, NULL)", "");
            await Expect(session, "SELECT id, v, vs, n FROM aux.t ORDER BY id", "1|one|{a,b}|x; 2|NULL|NULL|NULL");
            await db.DetachAsync("aux");
        }
        foreach (var environment in new[] { Empty(), With(Blob(2)) })
        {
            await using var db = await Attached(environment);
            await using var session = db.CreateSession();
            foreach (var sql in new[] { "SELECT v FROM aux.t", "SELECT vs FROM aux.t" })
                Corpus.Equal(true, (await Run(session, sql)).StartsWith("ERROR XX002: ", StringComparison.Ordinal), sql);
            await Expect(session, "SELECT id, n FROM aux.t ORDER BY id", "1|x; 2|NULL");
            await db.DetachAsync("aux");
        }
        Remove(path);
    }

    // ANALYZE facts on a custom-key column open without the layouts extension: they are read without
    // their keys (host-types.md §9), and a later handle with the type derives them again.
    private static async Task CustomKeyFacts()
    {
        var path = TempPath("facts.jed"); Remove(path);
        DatabaseEnvironment Layouts() { var builder = DatabaseEnvironment.Builder(); Jed.HostExtensions.Layouts.Register(builder); return builder.Build(); }
        await using (var db = await Database.CreateAsync(new DatabaseCreateOptions { Path = path, Environment = Layouts() }))
        {
            await using var session = db.CreateSession();
            await Expect(session, "CREATE TABLE t1 (id i64 PRIMARY KEY, c1 icase)", "");
            await Expect(session, "INSERT INTO t1 (id, c1) SELECT g, (CASE WHEN g % 2 = 0 THEN 'k' ELSE 'K' END || g::text)::icase FROM generate_series(1, 40) g", "");
            await Expect(session, "ANALYZE t1", "");
        }
        await using (var db = await Open(path, Empty()))
        {
            await using var session = db.CreateSession();
            await Expect(session, "SELECT count(*) FROM t1", "40");
            Corpus.Equal(true, (await Run(session, "SELECT c1 FROM t1")).StartsWith("ERROR XX002: type \"icase\" is not available", StringComparison.Ordinal), "unavailable icase");
            await Expect(session, "CREATE TABLE u (id i32 PRIMARY KEY)", "");
        }
        await using (var db = await Open(path, Layouts()))
        {
            await using var session = db.CreateSession();
            await Expect(session, "SELECT id FROM t1 WHERE c1 = 'K3'", "3");
        }
        Remove(path);
    }
}
