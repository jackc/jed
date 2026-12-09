import Foundation
import XCTest
@testable import Jed

/// Change notifications — Database.dataVersion and the commit hook
/// (spec/design/change-notifications.md §5). A host-API surface the corpus
/// cannot reach; other processes' commits are the process corpus's
/// change_notifications.process.toml. Mirrors the supported cores' tests.
final class ChangeNotificationTests: XCTestCase {
    private final class EventLog: @unchecked Sendable {
        private let lock = NSLock()
        private var events: [String] = []
        static func render(_ event: CommitEvent) -> String {
            let tables = event.tables.map { $0.isEmpty ? "-" : $0.joined(separator: ",") } ?? "?"
            return "\(event.database) \(event.txid) \(tables)\(event.schemaChanged ? " schema" : "")"
        }
        func push(_ event: CommitEvent) { lock.lock(); events.append(Self.render(event)); lock.unlock() }
        var count: Int { lock.lock(); defer { lock.unlock() }; return events.count }
        func take() -> [String] { lock.lock(); defer { lock.unlock() }; let taken = events; events = []; return taken }
    }
    private func record(_ database: Database) -> EventLog {
        let log = EventLog(); database.setCommitHook { log.push($0) }; return log
    }
    private func code(_ body: () throws -> Void) -> String? {
        do { try body(); return nil } catch { return (error as? JedError)?.code }
    }

    func testCommitsReportTheirTables() throws {
        let database = try Database(); defer { try? database.close() }
        try database.execute("CREATE TABLE t (id i64 PRIMARY KEY, v i64)")
        try database.execute("CREATE TABLE u (id i64 PRIMARY KEY, t_id i64 REFERENCES t ON DELETE CASCADE)")
        try database.execute("CREATE SEQUENCE s")
        let base = try database.dataVersion()
        let log = record(database)
        try database.execute("INSERT INTO t VALUES (1, 1), (2, 2)")
        try database.execute("INSERT INTO u VALUES (10, 1)")
        // A zero-row delete is an unchanged commit: no event, no new version.
        try database.execute("DELETE FROM t WHERE id = 99")
        // Assigning a row its own value still rewrites it.
        try database.execute("UPDATE t SET v = v WHERE id = 2")
        // A foreign-key cascade changes the referencing table too.
        try database.execute("DELETE FROM t WHERE id = 1")
        // A catalog-only change lists no table.
        try database.execute("CREATE INDEX t_v ON t (v)")
        // A sequence-only commit lists nothing.
        try database.execute("SELECT nextval('s')")
        try database.execute("ALTER TABLE u RENAME TO w")
        try database.execute("DROP TABLE w")
        try database.execute("DELETE FROM t")
        XCTAssertEqual(log.take(), ["main \(base + 1) t", "main \(base + 2) u", "main \(base + 3) t", "main \(base + 4) t,u",
                                    "main \(base + 5) - schema", "main \(base + 6) -", "main \(base + 7) u,w schema",
                                    "main \(base + 8) w schema", "main \(base + 9) t"])
        XCTAssertEqual(try database.dataVersion(), base + 9)
    }

    func testSequenceDDLChangesTheSchemaAndItsCounterDoesNot() throws {
        let database = try Database(); defer { try? database.close() }
        let base = try database.dataVersion()
        let log = record(database)
        for sql in ["CREATE SEQUENCE s", "SELECT nextval('s')", "SELECT setval('s', 10)", "ALTER SEQUENCE s RESTART",
                    "ALTER SEQUENCE s INCREMENT BY 2", "ALTER SEQUENCE s RENAME TO s2", "DROP SEQUENCE s2"] {
            try database.execute(sql)
        }
        XCTAssertEqual(log.take(), ["main \(base + 1) - schema", "main \(base + 2) -", "main \(base + 3) -", "main \(base + 4) -",
                                    "main \(base + 5) - schema", "main \(base + 6) - schema", "main \(base + 7) - schema"])
    }

    func testABlockReportsOnceAndARollbackNotAtAll() throws {
        let database = try Database(); defer { try? database.close() }
        try database.execute("CREATE TABLE b (id i64 PRIMARY KEY)")
        try database.execute("CREATE TABLE a (id i64 PRIMARY KEY)")
        let base = try database.dataVersion()
        let log = record(database)
        let session = try database.session(); defer { session.close() }
        try session.begin()
        try session.execute("INSERT INTO b VALUES (1)")
        try session.execute("INSERT INTO a VALUES (1)")
        try session.execute("CREATE TABLE c (id i64 PRIMARY KEY)")
        // Nothing is delivered while the block is open.
        XCTAssertEqual(log.take(), [])
        try session.commit()
        XCTAssertEqual(log.take(), ["main \(base + 1) a,b,c schema"])
        try session.begin()
        try session.execute("INSERT INTO a VALUES (2)")
        try session.rollback()
        // A writable CTE and an empty block.
        try session.execute("WITH x AS (INSERT INTO a VALUES (3) RETURNING id) INSERT INTO b SELECT id FROM x")
        try session.begin(); try session.commit()
        XCTAssertEqual(log.take(), ["main \(base + 2) a,b"])
        XCTAssertEqual(try database.dataVersion(), base + 2)
    }

    func testMainAndAnAttachmentCommitTogether() throws {
        let database = try Database(); defer { try? database.close() }
        try database.attach(SQLText("aux"), source: .memory, readOnly: false)
        try database.execute("CREATE TABLE t (id i64 PRIMARY KEY)")
        try database.execute("CREATE TABLE aux.x (id i64 PRIMARY KEY)")
        let main = try database.dataVersion(), aux = try database.dataVersion("aux")
        let log = record(database)
        try database.session().update { session in
            try session.execute("INSERT INTO aux.x VALUES (1)")
            try session.execute("INSERT INTO t VALUES (1)")
        }
        try database.execute("INSERT INTO aux.x VALUES (2)")
        XCTAssertEqual(log.take(), ["main \(main + 1) t", "aux \(aux + 1) x", "aux \(aux + 2) x"])
        XCTAssertEqual(try database.dataVersion("aux"), aux + 2)
        for name in ["temp", "nope"] { XCTAssertEqual(code { _ = try database.dataVersion(name) }, "42704", name) }
        try database.detach(SQLText("aux"))
        XCTAssertEqual(code { _ = try database.dataVersion("aux") }, "42704")
    }

    func testAHookMayCommitAndItsEventsFollow() throws {
        let database = try Database(); defer { try? database.close() }
        try database.execute("CREATE TABLE t (id i64 PRIMARY KEY)")
        try database.execute("CREATE TABLE audit (n i64)")
        let base = try database.dataVersion()
        let log = EventLog(), failure = EventLog()
        database.setCommitHook { [unowned database] event in
            log.push(event)
            guard event.tables == ["t"] else { return }
            try database.execute("INSERT INTO audit VALUES (1)")
            // Delivered after this hook returns, not inside it.
            if log.count != 1 { failure.push(event) }
        }
        try database.execute("INSERT INTO t VALUES (1)")
        XCTAssertEqual(failure.take(), [], "the hook's own commit was delivered inside it")
        XCTAssertEqual(log.take(), ["main \(base + 1) t", "main \(base + 2) audit"])
    }

    func testReplacingAndRemovingTheHook() throws {
        let database = try Database(); defer { try? database.close() }
        try database.execute("CREATE TABLE t (id i64 PRIMARY KEY)")
        let first = record(database)
        try database.execute("INSERT INTO t VALUES (1)")
        let second = record(database)
        try database.execute("INSERT INTO t VALUES (2)")
        database.setCommitHook(nil)
        try database.execute("INSERT INTO t VALUES (3)")
        // Each hook saw only the commits made while it was installed.
        XCTAssertEqual(first.take().count, 1)
        XCTAssertEqual(second.take().count, 1)
    }

    /// A throwing hook fails the call that was delivering, not the commit;
    /// the next delivery point delivers what follows.
    func testAThrowingHookLeavesLaterEventsQueued() throws {
        let database = try Database(); defer { try? database.close() }
        try database.execute("CREATE TABLE t (id i64 PRIMARY KEY)")
        let base = try database.dataVersion()
        let log = EventLog()
        database.setCommitHook { event in
            if event.txid == base + 1 { throw JedError("P0001", "hook failure") }
            log.push(event)
        }
        XCTAssertEqual(code { try database.execute("INSERT INTO t VALUES (1)") }, "P0001")
        try database.execute("INSERT INTO t VALUES (2)")
        XCTAssertEqual(log.take(), ["main \(base + 2) t"])
        XCTAssertEqual(try database.dataVersion(), base + 2)
    }

    func testCompactionIsNotReported() throws {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("jed-swift-notify-\(ProcessInfo.processInfo.processIdentifier)-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let database = try Database.create(options: CreateOptions(path: directory.appendingPathComponent("compact.jed").path))
        defer { try? database.close() }
        try database.execute("CREATE TABLE t (id i64 PRIMARY KEY)")
        let base = try database.dataVersion()
        let log = record(database)
        try database.execute("INSERT INTO t VALUES (1)")
        try database.compact()
        // The compaction advances the version but is no commit the hook hears of.
        XCTAssertEqual(try database.dataVersion(), base + 2)
        try database.execute("INSERT INTO t VALUES (2)")
        XCTAssertEqual(log.take(), ["main \(base + 1) t", "main \(base + 3) t"])
    }

    private func recordingNotifier() -> (CommitNotifier, EventLog) {
        let notifier = CommitNotifier(), log = EventLog()
        notifier.setHook({ log.push($0) }, current: [("main", 3)])
        return (notifier, log)
    }
    /// A stale connection closed after a reconnect does not end the new
    /// connection's watch (README §3.8): a begin still leaves main to notices.
    func testOnlyTheWatchingConnectionEndsTheWatch() throws {
        let (notifier, log) = recordingNotifier()
        notifier.watchStarted(txid: 5, reportGap: true, connection: 2)
        notifier.watchEnded(by: 1)
        notifier.observed([("main", 6)])
        notifier.foreign("main", txid: 6, set: CommitTableSet(flags: 0, tables: ["t"]))
        notifier.watchEnded(by: 2)
        notifier.observed([("main", 7)])
        try notifier.deliver()
        XCTAssertEqual(log.take(), ["main 5 ? schema", "main 6 t", "main 7 ? schema"])
    }
    /// A hook just installed starts from the watch's txid without reporting
    /// the commits before it.
    func testANewWatchReportsNoGap() throws {
        let (notifier, log) = recordingNotifier()
        notifier.watchStarted(txid: 9, reportGap: false, connection: 1)
        notifier.foreign("main", txid: 9, set: CommitTableSet(flags: 0, tables: []))
        notifier.foreign("main", txid: 10, set: CommitTableSet(flags: 1, tables: []))
        try notifier.deliver()
        XCTAssertEqual(log.take(), ["main 10 - schema"])
    }
    /// commit_end's table set is shape-checked (check C) and a notice backlog
    /// folds past 256 into one unknown-tables notice (README §3.5, §3.8).
    func testTableSetShapeAndNoticeBacklogFold() throws {
        XCTAssertNoThrow(try CommitTableSet(flags: 1, tables: ["a", "b"]).validate())
        for bad in [CommitTableSet(flags: 0, tables: ["b", "a"]), CommitTableSet(flags: 0, tables: ["a", "a"]),
                    CommitTableSet(flags: 0, tables: [""]), CommitTableSet(flags: 3, tables: ["a"]), CommitTableSet(flags: 4, tables: [])] {
            XCTAssertThrowsError(try bad.validate()) { XCTAssertEqual(($0 as? JedError)?.code, "08P01") }
        }
        let queue = ServiceNoticeQueue(connection: 1, inline: true) { _ in true }
        for txid in 1...257 { queue.push(txid: UInt64(txid), set: CommitTableSet(flags: 0, tables: ["t"])) }
        let taken = queue.take()
        XCTAssertEqual(taken.count, 1)
        XCTAssertEqual(taken.first?.txid, 257); XCTAssertEqual(taken.first?.set, .unknown)
    }
}
