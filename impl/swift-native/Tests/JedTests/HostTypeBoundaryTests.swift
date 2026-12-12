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
