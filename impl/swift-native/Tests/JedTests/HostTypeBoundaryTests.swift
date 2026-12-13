import Foundation
import XCTest
@testable import Jed

/// Host-type API surface the corpus cannot express (host-types.md §2, §9):
/// registration errors and a file reopened without, or with a changed, type.
final class HostTypeBoundaryTests: XCTestCase {
    private func fails(_ code: String, _ body: () throws -> Void, file: StaticString = #filePath, line: UInt = #line) {
        XCTAssertThrowsError(try body(), file: file, line: line) { XCTAssertEqual(($0 as? JedError)?.code, code, file: file, line: line) }
    }
    private func path() throws -> String {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent("jed-swift-host-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: false)
        addTeardownBlock { try FileManager.default.removeItem(at: root) }
        return root.appendingPathComponent("host.jed").path
    }
    private func inet() throws -> Environment {
        var builder = Environment.builder()
        try JedInetExtension.register(&builder)
        return builder.build()
    }
    private func text(_ database: Database, _ sql: String) throws -> [String] {
        try database.query(sql).collect().map { row in
            guard case .text(let value) = row[0] else { return row[0].isNull ? "NULL" : "?" }
            return value.description
        }
    }

    func testRegistrationErrors() throws {
        let type = { (name: String) in HostType(name: name, componentID: "c", input: { Array($0.utf8) }, output: { String(decoding: $0, as: UTF8.self) }) }
        var builder = Environment.builder()
        fails("42602") { try builder.register(type("Bad Name")) }
        fails("42710") { try builder.register(type("text")) }
        fails("42710") { try builder.register(type("record")) }
        try builder.register(type("thing"))
        fails("42710") { try builder.register(type("thing")) }
        fails("22023") { try builder.register(HostType(name: "nocomp", componentID: "", input: { Array($0.utf8) }, output: { _ in "" })) }
        fails("22023") { try builder.register(HostType.bytes(name: "wide", componentID: "c", width: 256, input: { Array($0.utf8) }, output: { _ in "" })) }
        fails("42704") { try builder.registerCast(source: "nothing", target: "text", function: "f", context: .explicit) }
        fails("42P17") { try builder.registerCast(source: "thing", target: "thing", function: "f", context: .explicit) }
        fails("42883") { try builder.registerCast(source: "thing", target: "text", function: "missing", context: .explicit) }
    }

    func testEngineKernelChecksTheContractAtRegistration() throws {
        var builder = Environment.builder()
        try builder.register(HostFunction(name: "plus", argumentTypes: ["i16", "i64"], resultType: "i64",
                                          engineKernel: "int64_add"))
        for (arguments, result, kernel) in [
            (["i64"], "i64", "int64_add"), (["i32", "i64"], "i32", "int64_add"),
            (["timestamp", "i64"], "i64", "int64_add"), (["i32"], "text", "text_lower"),
            (["text"], "text", "unknown_kernel"),
        ] {
            fails("22023") {
                try builder.register(HostFunction(name: "invalid", argumentTypes: arguments, resultType: result,
                                                  engineKernel: kernel))
            }
        }
        var changed = HostFunction(name: "different", argumentTypes: ["text"], resultType: "text", engineKernel: "text_upper")
        changed.volatility = .volatile
        fails("22023") { try builder.register(changed) }
    }

    /// The type appears only in the GiST expression results. The shared
    /// matrix varies independently the projection, class, type and time zone.
    func testGistExpressionDependencies() throws {
        func fixture(_ name: String, _ ext: String) throws -> [UInt8] {
            let url = try XCTUnwrap(Bundle.module.url(forResource: name, withExtension: ext, subdirectory: "Fixtures"))
            return Array(try Data(contentsOf: url))
        }
        func environment(_ typeVersion: UInt32, _ functionVersion: UInt32, _ classVersion: UInt32, _ zone: Bool) throws -> Environment {
            var builder = Environment.builder()
            if zone { try builder.loadTimeZoneData(fixture("tzdata", "jtz")) }
            guard typeVersion != 0 else { return builder.build() }
            var label = HostType(name: "label", componentID: "test/label", input: { Array($0.utf8) },
                                 output: { String(decoding: $0, as: UTF8.self) }).notComparable()
            label.version = typeVersion
            try builder.register(label)
            if functionVersion != 0 {
                try builder.register(HostFunction(name: "as_label", argumentTypes: ["text"], resultType: "label",
                    volatility: .immutable, crossCore: true, componentID: "test/as_label", semanticVersion: functionVersion,
                    kernel: { arguments in
                        guard case .text(let text) = arguments[0] else { return .null }
                        return .host(typeName: "label", body: Array(text.utf8))
                    }))
            }
            if classVersion != 0 {
                var op = HostGistOpclass(name: "label_ops", operators: [], union: { _, _ in [] }, consistent: { _, _, _ in true })
                op.version = classVersion
                try builder.registerGistOpclass(type: "label", op)
            }
            return builder.build()
        }
        let file = try path()
        let original = try environment(1, 1, 1, true)
        let database = try Database.create(options: CreateOptions(environment: original, path: file))
        try database.execute("CREATE TABLE t (id i32 PRIMARY KEY, raw text, stamp timestamptz)")
        try database.execute("INSERT INTO t SELECT i, i::text, NULL FROM generate_series(1,30) i")
        try database.execute("""
            CREATE INDEX projected ON t USING gist (id, as_label(raw), as_label(raw) label_ops)
            WHERE raw IS NOT NULL AND (stamp AT TIME ZONE 'America/New_York') IS NULL
            """)
        try database.close()
        func check(_ environment: Environment, reason: String? = nil, state: String? = nil) throws {
            let reopened = try Database.open(file, options: OpenOptions(environment: environment))
            defer { try? reopened.close() }
            let result = try reopened.integrityCheck(options: .init(level: .full, maxFindings: 0))
            XCTAssertTrue(result.ok, "\(result.findings)")
            XCTAssertEqual(result.skipped, reason.map { [IntegritySkip(object: "projected", reason: $0)] } ?? [])
            if let state {
                fails(state) { try reopened.execute("INSERT INTO t VALUES (31, '31', NULL)") }
            }
        }
        try check(original)
        for line in String(decoding: try fixture("gist_dependencies", "tsv"), as: UTF8.self).split(separator: "\n") where !line.hasPrefix("#") {
            let fields = line.split(separator: "\t")
            let versions = fields.prefix(3).compactMap { UInt32($0) }
            guard fields.count == 6, versions.count == 3 else { return XCTFail("invalid GiST dependency fixture") }
            let env = try environment(versions[0], versions[1], versions[2], fields[3] == "1")
            try check(env, reason: String(fields[4]), state: String(fields[5]))
        }
        try check(original)
    }

    func testGinGoldenAndReopen() throws {
        let file = try path()
        var builder = Environment.builder()
        try JedLayoutsExtension.register(&builder)
        let environment = builder.build()
        let golden = try XCTUnwrap(Bundle.module.url(forResource: "host_gin_table", withExtension: "jed", subdirectory: "Fixtures"))
        try FileManager.default.copyItem(at: golden, to: URL(fileURLWithPath: file))
        let reopened = try Database.open(file, options: OpenOptions(environment: environment, locking: .exclusive))
        let report = try reopened.integrityCheck()
        XCTAssertTrue(report.ok); XCTAssertTrue(report.skipped.isEmpty)
        try reopened.close()

        // The same type with no class or a new class version can read the
        // table. Only a REINDEX under the new class permits writes.
        var replacement = Environment.builder()
        try replacement.register(HostType(name: "wordset", componentID: JedLayoutsExtension.componentID,
            input: { Array($0.utf8) }, output: { String(decoding: $0, as: UTF8.self) }))
        var op = HostGinOpclass(name: "wordset_ops", operators: [], extractValue: { [$0] }, extractQuery: { _, _ in ([], .everything) })
        op.version = 1
        for installed in [false, true] {
            if installed {
                try replacement.registerGinOpclass(type: "wordset", op)
                fails("42710") { try replacement.registerGinOpclass(type: "wordset", op) }
            }
            let changed = try Database.open(file, options: OpenOptions(environment: replacement.build(), locking: .exclusive))
            defer { try? changed.close() }
            XCTAssertEqual(try changed.integrityCheck().skipped, [.init(object: "t_s", reason: "missing_host_type")])
            XCTAssertEqual(try text(changed, "SELECT s::text FROM t WHERE id = 1"), ["red,green"])
            fails("XX002") { try changed.execute("INSERT INTO t VALUES (7, 'x')") }
            if installed {
                try changed.execute("REINDEX INDEX t_s")
                try changed.execute("INSERT INTO t VALUES (7, 'x')")
                let checked = try changed.integrityCheck()
                XCTAssertTrue(checked.ok); XCTAssertTrue(checked.skipped.isEmpty)
            }
        }
    }

    func testReopenWithoutTheTypeIsPerObject() throws {
        let file = try path()
        let created = try Database.create(options: CreateOptions(environment: try inet(), path: file))
        try created.execute("CREATE TABLE h (id i32 PRIMARY KEY, addr inet)")
        try created.execute("CREATE TABLE plain (id i32 PRIMARY KEY)")
        try created.execute("INSERT INTO h VALUES (1, '10.0.0.1'), (2, NULL)")
        try created.execute("INSERT INTO plain VALUES (7)")
        try created.close()

        // Without the extension: the file opens; only uses of the type fail.
        let bare = try Database.open(file)
        fails("XX002") { _ = try bare.query("SELECT addr FROM h").collect() }
        fails("XX002") { _ = try bare.query("SELECT * FROM h").collect() }
        fails("XX002") { try bare.execute("INSERT INTO h (id) VALUES (3)") }
        fails("XX002") { try bare.execute("DELETE FROM h") }
        fails("XX002") { try bare.execute("CREATE INDEX h_id ON h (id)") }
        guard case .integer(2) = try bare.query("SELECT count(*) FROM h").collect()[0][0] else { return XCTFail("count(*) works") }
        guard case .integer(1) = try bare.query("SELECT id FROM h WHERE id = 1").collect()[0][0] else { return XCTFail("other columns work") }
        guard case .integer(7) = try bare.query("SELECT id FROM plain").collect()[0][0] else { return XCTFail("other tables work") }
        try bare.close()

        // Registered again: the values read back.
        let again = try Database.open(file, options: OpenOptions(environment: try inet()))
        XCTAssertEqual(try text(again, "SELECT addr::text FROM h ORDER BY id"), ["10.0.0.1/32", "NULL"])
        try again.close()
    }

    func testReopenWithAChangedComponentIsUnavailable() throws {
        let file = try path()
        let created = try Database.create(options: CreateOptions(environment: try inet(), path: file))
        try created.execute("CREATE TABLE h (id i32 PRIMARY KEY, addr inet)")
        try created.execute("INSERT INTO h VALUES (1, '10.0.0.1')")
        try created.close()
        var builder = Environment.builder()
        try builder.register(HostType(name: "inet", componentID: "other/inet", input: { Array($0.utf8) }, output: { String(decoding: $0, as: UTF8.self) }))
        let changed = try Database.open(file, options: OpenOptions(environment: builder.build()))
        fails("XX002") { _ = try changed.query("SELECT addr FROM h").collect() }
        guard case .integer(1) = try changed.query("SELECT id FROM h").collect()[0][0] else { return XCTFail("other columns work") }
        try changed.close()
    }
}
