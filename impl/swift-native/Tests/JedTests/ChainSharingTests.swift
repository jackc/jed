import Foundation
import XCTest
@testable import Jed

/// Chain sharing on rewrite (large-values.md §15.2): ON CONFLICT DO UPDATE, a
/// table rewrite (ALTER TABLE) and a later commit of a single root leaf keep an
/// unwritten large value's stored form and chain. The rule is physical, but
/// every core applies it so page numbers agree. Mirrors Go/Rust/TS
/// chain_sharing tests at 860af6b40.
final class ChainSharingTests: XCTestCase {
    #if os(Linux) || canImport(Darwin)
    private let pageSize = 256

    private func filler(_ count: Int) -> String {
        let alphabet = Array("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/".utf8)
        var state: UInt32 = 0x4A45_4442
        return String(decoding: (0..<count).map { _ -> UInt8 in
            state ^= state << 13; state ^= state >> 17; state ^= state << 5
            return alphabet[Int(state % 64)]
        }, as: UTF8.self)
    }

    private func directory() throws -> URL {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("jed-chain-sharing-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false)
        return directory
    }

    /// Every overflow page (`page_type` 4) in the file, by page index.
    private func overflowPages(_ path: String) throws -> [Int: [UInt8]] {
        let bytes = [UInt8](try Data(contentsOf: URL(fileURLWithPath: path)))
        var pages: [Int: [UInt8]] = [:]
        var index = 2
        while (index + 1) * pageSize <= bytes.count {
            if bytes[index * pageSize] == 4 { pages[index] = Array(bytes[(index * pageSize)..<((index + 1) * pageSize)]) }
            index += 1
        }
        return pages
    }

    private func sum(_ database: Database, _ sql: String) throws -> Int {
        let rows = try database.query(sql); defer { rows.close() }
        return try XCTUnwrap(rows.nextRow()).get(0, as: Int.self)
    }

    func testUpsertAndTableRewriteKeepUnwrittenChains() throws {
        let directory = try directory(); defer { try? FileManager.default.removeItem(at: directory) }
        let path = directory.appendingPathComponent("chain_share_upsert.jed").path
        do {
            let seed = try Database.create(options: CreateOptions(path: path, pageSize: pageSize, locking: .exclusive))
            defer { try? seed.close() }
            try seed.execute("CREATE TABLE t (id i32 PRIMARY KEY, body text, n i32)")
            let small = (4...12).map { "(\($0), 'small \($0)', \($0))" }.joined(separator: ", ")
            try seed.execute("INSERT INTO t VALUES (1, '\(filler(600))', 1), (2, '\(filler(200) + String(repeating: "y", count: 200))', 2), "
                + "(3, '\(String(repeating: "x", count: 600))', 3), \(small)")
        }
        let before = try overflowPages(path)
        XCTAssertGreaterThanOrEqual(before.count, 4)
        do {
            let database = try Database.open(path, options: OpenOptions(locking: .exclusive))
            defer { try? database.close() }
            try database.execute("INSERT INTO t VALUES (1, 'a', 0), (2, 'b', 0) ON CONFLICT (id) DO UPDATE SET n = t.n + 100")
            try database.execute("ALTER TABLE t ADD COLUMN extra i32 DEFAULT 7")
            try database.execute("ALTER TABLE t DROP COLUMN extra")
            XCTAssertEqual(try sum(database, "SELECT sum(n) FROM t"), 278)
        }
        XCTAssertEqual(try overflowPages(path), before, "a kept chain was rewritten")
        let reopened = try Database.open(path, options: OpenOptions(locking: .exclusive))
        defer { try? reopened.close() }
        XCTAssertEqual(try sum(reopened, "SELECT sum(length(body)) FROM t WHERE id <= 3"), 1600)
    }

    func testRootLeafKeepsInSessionChains() throws {
        let directory = try directory(); defer { try? FileManager.default.removeItem(at: directory) }
        let path = directory.appendingPathComponent("chain_share_root.jed").path
        let database = try Database.create(options: CreateOptions(path: path, pageSize: pageSize, locking: .exclusive))
        defer { try? database.close() }
        try database.execute("CREATE TABLE r (id i32 PRIMARY KEY, body text, n i32)")
        try database.execute("INSERT INTO r VALUES (1, '\(filler(600))', 1)")
        let before = try overflowPages(path)
        XCTAssertEqual(before.count, 3)
        try database.execute("INSERT INTO r VALUES (2, 'small', 2)")
        try database.execute("UPDATE r SET n = n + 10")
        XCTAssertEqual(try overflowPages(path), before, "a chain page was written")
        XCTAssertEqual(try sum(database, "SELECT sum(length(body) * 100 + n) FROM r"), 60_011 + 512)
    }
    #endif
}
