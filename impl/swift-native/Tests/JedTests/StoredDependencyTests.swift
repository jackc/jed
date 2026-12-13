import Foundation
import XCTest
@testable import Jed

extension HostType {
    static var centsFixture: HostType {
        .integer(name: "cents", componentID: "jed.test/cents", layoutClass: .int64,
            input: {
                guard let value = Int64($0) else { throw JedError("22P02", "invalid cents") }
                return value
            }, output: { String($0) })
    }
}

final class StoredDependencyTests: XCTestCase {
    private func expression(_ sql: String, environment: Environment) throws -> ResolvedExpression {
        let resolver = ExpressionResolver()
        resolver.hostFunctions = environment.signatures; resolver.unicode = environment.unicode
        return try resolver.resolve(SQLParser(sql).parseExpressionOnly())
    }
    private func hostEnvironment(component: String? = "component", version: UInt32 = 1,
                                 volatility: HostFunction.Volatility = .immutable) throws -> Environment {
        var builder = Environment.builder()
        try builder.register(HostFunction(name: SQLText("host_value"), arguments: [.i64], result: .i64,
            volatility: volatility, componentID: component.map { SQLText(validatedUTF8: Array($0.utf8)) }, semanticVersion: version,
            kernel: { $0[0] }))
        return builder.build()
    }
    func testHostPinsDeduplicateAndValidateResolvedCalls() throws {
        let environment = try hostEnvironment()
        let value = try expression("coalesce(host_value(1), host_value(2))", environment: environment)
        let dependencies = try StoredExpressionDependencies.hosts([value], environment: environment, immutable: true)
        XCTAssertEqual(dependencies.count, 1)
        try StoredExpressionDependencies.validateHosts(dependencies, environment: environment)
        try StoredExpressionDependencies.validateHosts(dependencies, expressions: [value], environment: environment)
        for altered in [try hostEnvironment(version: 2), try hostEnvironment(component: "different"), Environment.builder().build()] {
            XCTAssertThrowsError(try StoredExpressionDependencies.validateHosts(dependencies, environment: altered)) {
                XCTAssertEqual(($0 as? JedError)?.code, "XX002")
            }
        }
        // v91 compares all roles before constant folding. Losing a named
        // call or replacing it with an operator use changes the binding.
        XCTAssertEqual(dependencies.first?.roles, [try SQLText("")])
        XCTAssertThrowsError(try StoredExpressionDependencies.validateHosts(dependencies, expressions: [], environment: environment)) {
            XCTAssertEqual(($0 as? JedError)?.code, "XX002")
        }
        var changed = dependencies
        changed[0].roles = [try SQLText("+")]
        XCTAssertThrowsError(try StoredExpressionDependencies.validateHosts(changed, expressions: [value], environment: environment)) {
            XCTAssertEqual(($0 as? JedError)?.code, "XX002")
        }
        XCTAssertThrowsError(try StoredExpressionDependencies.validateHosts([], expressions: [value], environment: environment)) {
            XCTAssertEqual(($0 as? JedError)?.code, "XX002")
        }
        XCTAssertThrowsError(try expression("host_value(1)", environment: Environment.builder().build())) {
            XCTAssertEqual(($0 as? JedError)?.code, "42883")
        }
        let stable = try hostEnvironment(volatility: .stable), stableValue = try expression("host_value(1)", environment: stable)
        XCTAssertEqual(try StoredExpressionDependencies.hosts([stableValue], environment: stable).count, 1)
        XCTAssertThrowsError(try StoredExpressionDependencies.hosts([stableValue], environment: stable, immutable: true)) {
            XCTAssertEqual(($0 as? JedError)?.code, "42P17")
        }
    }
    func testSQLDefinedBindingsRemainLocalToTheOpenCatalog() throws {
        let url = try XCTUnwrap(Bundle.module.url(forResource: "operator_table", withExtension: "jed", subdirectory: "Fixtures"))
        let bytes = Array(try Data(contentsOf: url))
        // cents is used only by spelling in the fixture's cast and aggregate.
        XCTAssertThrowsError(try Database.deserialize(bytes)) {
            XCTAssertEqual(($0 as? JedError)?.code, "XX001")
        }
        var builder = Environment.builder()
        try builder.register(HostType.centsFixture)
        let environment = builder.build()
        let database = try Database.deserialize(bytes, options: .init(environment: environment))
        defer { try? database.close() }
        let row = try database.query("SELECT add8(n, n), n ### n, !! n FROM t").collect()[0]
        guard case .integer(4) = row[0], case .integer(4) = row[1], case .integer(-2) = row[2] else {
            return XCTFail("reopened SQL functions and operators must call their stored kernels")
        }
        try database.execute("INSERT INTO t VALUES (2, 11)")
        XCTAssertThrowsError(try database.execute("INSERT INTO t VALUES (3, 9223372036854775807)")) {
            XCTAssertEqual(($0 as? JedError)?.code, "22003")
        }
        let report = try database.integrityCheck(options: .init(level: .full, constraints: true))
        XCTAssertTrue(report.ok)
        XCTAssertTrue(report.skipped.isEmpty)
        XCTAssertTrue(environment.functions.isEmpty)
    }

    func testFoldedContainerInputsRetainSessionDependency() throws {
        let environment = Environment.builder().build()
        let relative = try expression("'{\"2024-01-01 00:00:00\"}'::timestamptz[]", environment: environment)
        XCTAssertTrue(relative.nonimmutable)
        XCTAssertThrowsError(try IndexDependencies.resolve([relative], environment: environment)) {
            XCTAssertEqual(($0 as? JedError)?.code, "42P17")
        }
        let absolute = try expression("'{\"2024-01-01 00:00:00+00\",infinity}'::timestamptz[]", environment: environment)
        XCTAssertFalse(absolute.nonimmutable)
        XCTAssertTrue(try IndexDependencies.resolve([absolute], environment: environment).zones.isEmpty)
    }
    func testNamedTimezonePinsFailClosedInBareEnvironment() throws {
        let path = try XCTUnwrap(Bundle.module.url(forResource: "tzdata", withExtension: "jtz", subdirectory: "Fixtures"))
        var builder = Environment.builder(); try builder.loadTimeZoneData([UInt8](Data(contentsOf: path)))
        let environment = builder.build()
        let value = try expression("timezone('America/New_York', TIMESTAMP '2024-01-01')", environment: environment)
        let facts = try IndexDependencies.resolve([value], environment: environment)
        XCTAssertEqual(facts.zones.map { $0.name.description }, ["America/New_York"])
        let codec = try PlainPageCodec(pageSize: 8192)
        var index = CatalogIndex(name: try SQLText("i"), keys: [], root: PageSealer.nullReference(codec))
        index.zones = facts.zones
        try IndexDependencies.validateZones(index, environment: environment)
        XCTAssertThrowsError(try IndexDependencies.validateZones(index, environment: Environment.builder().build())) {
            XCTAssertEqual(($0 as? JedError)?.code, "XX002")
        }
    }
}

extension StoredDependencyTests {
    /// Neither column stores the signature type. Only the index expression
    /// records it, so an incompatible reopen must still allow base-row reads.
    func testChangedConcreteResultInIndexCanBeReindexed() throws {
        func environment(_ version: UInt32) throws -> Environment {
            var builder = Environment.builder()
            var type = HostType.integer(name: "stamp", componentID: "example/stamp", layoutClass: .int64,
                input: { Int64($0) ?? 0 }, output: { String($0) })
            type.version = version
            try builder.register(type)
            try builder.register(HostFunction(name: "stamp_of", argumentTypes: ["i64"], resultType: "stamp",
                volatility: .immutable, componentID: "example/function", kernel: { args in
                    guard case .integer(let value) = args[0] else { throw JedError("22000", "expected integer") }
                    return .host(typeName: "stamp", integer: value)
                }))
            return builder.build()
        }
        let original = try Database(environment: environment(1))
        try original.execute("CREATE TABLE t (n i64 PRIMARY KEY)")
        try original.execute("INSERT INTO t VALUES (5)")
        try original.execute("CREATE INDEX idx ON t (stamp_of(n))")
        let bytes = try original.serialize()
        try original.close()
        let updated = try environment(2)
        let stale = try Database.deserialize(bytes, options: .init(environment: updated))
        XCTAssertEqual(try stale.query("SELECT n FROM t").collect().count, 1)
        XCTAssertThrowsError(try stale.execute("INSERT INTO t VALUES (6)")) {
            XCTAssertEqual(($0 as? JedError)?.code, "XX002")
        }
        XCTAssertTrue(try stale.integrityCheck().skipped.contains { $0.reason == "missing_host_type" })
        try stale.execute("REINDEX INDEX idx")
        let rebuilt = try stale.serialize()
        try stale.close()
        let reopened = try Database.deserialize(rebuilt, options: .init(environment: updated))
        defer { try? reopened.close() }
        try reopened.execute("INSERT INTO t VALUES (6)")
        XCTAssertTrue(try reopened.integrityCheck().skipped.isEmpty)
    }

    func testChangedConcreteArgumentInCheckRejectedBeforeInput() throws {
        func environment(_ version: UInt32) throws -> Environment {
            var builder = Environment.builder()
            var type = HostType.integer(name: "stamp", componentID: "example/stamp", layoutClass: .int64,
                input: { value in
                    guard version == 1 else { throw JedError("22P02", "changed input") }
                    return Int64(value) ?? 0
                }, output: { String($0) })
            type.version = version
            try builder.register(type)
            try builder.register(HostFunction(name: "valid_stamp", argumentTypes: ["stamp"], resultType: "boolean",
                volatility: .immutable, componentID: "example/check", kernel: { _ in .boolean(true) }))
            return builder.build()
        }
        let original = try Database(environment: environment(1))
        try original.execute("CREATE TABLE t (n i64 PRIMARY KEY, CHECK(valid_stamp('2')))")
        try original.execute("INSERT INTO t VALUES (1)")
        let bytes = try original.serialize()
        try original.close()
        let reopened = try Database.deserialize(bytes, options: .init(environment: environment(2)))
        defer { try? reopened.close() }
        XCTAssertThrowsError(try reopened.execute("INSERT INTO t VALUES (2)")) {
            XCTAssertEqual(($0 as? JedError)?.code, "XX002")
        }
        XCTAssertTrue(try reopened.integrityCheck(options: .init(constraints: true)).skipped.contains { $0.reason == "missing_host_function" })
    }
}
