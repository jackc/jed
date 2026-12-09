import Foundation
import XCTest
@testable import Jed

final class CatalogTests: XCTestCase {
    private func fixture(_ name: String) throws -> [UInt8] {
        let url = try XCTUnwrap(Bundle.module.url(forResource: name, withExtension: "jed", subdirectory: "Fixtures"))
        return [UInt8](try Data(contentsOf: url))
    }
    private func pager(_ bytes: [UInt8], encrypted: Bool = false) throws -> Pager {
        let store = MemoryBlockStore(); try store.write(at: 0, bytes: bytes)
        return try Pager.open(store: store, credential: encrypted ? Credential.hostKey([UInt8](repeating: 0x4a, count: 32)) : nil)
    }

    func testFrozenOrdinaryCatalogsRebuildEveryPageByteExactly() throws {
        // Recovery/damaged-image acceptance is a separate adapter contract.
        // This test covers ordinary catalog bytes, including all six encrypted
        // fixtures and the version-skew catalogs whose trees need later checks.
        let paths = GeneratedSpec.sourceHashes.keys.filter {
            $0.hasPrefix("spec/fileformat/fixtures/") && !$0.contains("/cow_") && !$0.contains("/malformed_")
        }.sorted()
        XCTAssertEqual(paths.count, 109)
        for path in paths {
            let name = String(path.split(separator: "/").last!.dropLast(4))
            do {
                let bytes = try fixture(name), encrypted = name.hasPrefix("encrypted_")
                let pager = try pager(bytes, encrypted: encrypted), codec = pager.codec
                let catalog = try CatalogTree.read(pager: pager)
                let image = try CatalogImage.collect(catalog.entries, catalogID: 1)
                // Re-encoding the loaded catalog reproduces the stored entries.
                XCTAssertEqual(try CatalogTree.entries(image, encrypted: encrypted), catalog.stored, name)
                // A from-scratch image's catalog tree is its last pages, built by
                // putting every entry in key order into an empty tree.
                guard !encrypted else { continue }
                let first = pager.selected.meta.pageCount - UInt32(catalog.pages.count)
                XCTAssertEqual(catalog.pages, Array(first..<pager.selected.meta.pageCount), name)
                var allocator = try PageAllocator(highWater: first, free: [], firstBody: codec.firstBodyPage)
                let originalRoot = try pager.readBody(pager.selected.meta.root)
                let stamp = UInt64(originalRoot[2]) << 8 | UInt64(originalRoot[3])
                let tree = try CatalogTree.build(catalog.stored, codec: codec, pool: nil)
                var rebuilt: [StoredPage] = []
                let root = try tree.writeImage(allocator: &allocator, codec: StampedPageCodec(base: codec, txid: stamp), entropy: nil) { rebuilt.append($0) }
                XCTAssertEqual(root, pager.selected.meta.root, name)
                for page in rebuilt {
                    XCTAssertEqual(page.bytes, Array(bytes[(Int(page.index) * codec.pageSize)..<((Int(page.index) + 1) * codec.pageSize)]), name)
                }
            } catch { XCTFail("\(name): \(error)") }
        }
    }

    func testCatalogTreeKeysAndLargeBodies() throws {
        // name_key escapes NUL and terminates with 00 01 (format.md *Keys*).
        XCTAssertEqual(CatalogTree.key(CatalogTree.groupView, SQLText(validatedUTF8: [0x61, 0, 0x62])), [7, 0x61, 0, 0xFF, 0x62, 0, 1])
        XCTAssertEqual(try CatalogTree.split([7, 0x61, 0x62, 0, 1]).name, try SQLText("ab"))
        XCTAssertEqual(try CatalogTree.split([6, 0x61, 0, 1, 0, 2, 1, 0, 3]).suffix, [0, 2, 1, 0, 3])
        for bad: [UInt8] in [[11, 0, 1], [7, 0x61], [7, 0x61, 0, 2], [7, 0x61, 0, 1, 9], [6, 0x61, 0, 1, 0], [0, 0]] {
            XCTAssertThrowsError(try CatalogTree.split(bad)) { XCTAssertEqual(($0 as? JedError)?.code, "XX001") }
        }
        // A view body longer than a page goes to an overflow chain.
        let codec = try PlainPageCodec(pageSize: 256)
        // Incompressible text: compression is rejected and the body is external.
        var state: UInt64 = 0x4a45_4442, letters = ""
        for _ in 0..<900 { state = state &* 6364136223846793005 &+ 1442695040888963407; letters.append(Character(UnicodeScalar(UInt8(97 + (state >> 59) % 26)))) }
        let text = try SQLText("select '" + letters + "'")
        let view = CatalogView(name: try SQLText("v"), columns: [.init(name: try SQLText("x"))], definition: text, dependencies: [])
        var image = CatalogImage(); image.views = [view]
        let entries = try CatalogTree.entries(image, encrypted: false)
        XCTAssertEqual(entries.map { $0.key.first! }, [0, 7])
        let tree = try CatalogTree.build(entries, codec: codec, pool: nil)
        var allocator = try PageAllocator(highWater: 2, free: [], firstBody: 2)
        var pages: [StoredPage] = []
        _ = try tree.writeImage(allocator: &allocator, codec: codec, entropy: nil) { pages.append($0) }
        XCTAssertTrue(pages.contains { $0.bytes[0] == 4 })
        XCTAssertEqual(try CatalogTree.decode(entries, encrypted: false, pageCount: 100, capacity: codec.capacity).count, 1)
        // A table definition without its state entry is XX001.
        var tables = CatalogImage()
        tables.tables = [CatalogTable(name: try SQLText("t"), columns: [CatalogColumn(name: try SQLText("a"), type: CatalogTypeUse(.scalar(.i32)))],
            root: PageReference(0))]
        let paired = try CatalogTree.entries(tables, encrypted: false)
        XCTAssertEqual(paired.map { $0.key.first! }, [0, 4, 5, 10])
        XCTAssertThrowsError(try CatalogTree.decode(paired.filter { $0.key.first != 5 }, encrypted: false, pageCount: 100, capacity: codec.capacity)) {
            XCTAssertEqual(($0 as? JedError)?.code, "XX001")
        }
        XCTAssertThrowsError(try CatalogTree.decode(Array(paired.dropFirst()), encrypted: false, pageCount: 100, capacity: codec.capacity)) {
            XCTAssertEqual(($0 as? JedError)?.code, "XX001")
        }
    }

    func testMalformedCatalogReferencesAndCardinality() throws {
        for name in ["malformed_missing_type", "malformed_fk_type"] {
            XCTAssertThrowsError(try {
                let pager = try pager(fixture(name))
                let raw = try CatalogTree.read(pager: pager)
                _ = try CatalogImage.collect(raw.entries, catalogID: 1)
            }(), name) { XCTAssertEqual(($0 as? JedError)?.code, "XX001", name) }
        }
        // The catalog trusts a nonzero cardinality without recounting leaves.
        // malformed_row_count's 25-over-20 mismatch is a write/integrity error,
        // not an open-time catalog error (shared malformed_row_count.test).
        let countPager = try pager(fixture("malformed_row_count"))
        let countCatalog = try CatalogTree.read(pager: countPager)
        var counts = try CatalogImage.collect(countCatalog.entries, catalogID: 1)
        XCTAssertEqual(counts.tables[0].rowCount, 25)
        counts.tables[0].root = PageReference(0)
        let countDirectory = try TypeDirectory.build(counts)
        var countReader = ByteReader(try CatalogCodec.encode(.table(counts.tables[0]), encrypted: false, directory: countDirectory))
        XCTAssertThrowsError(try CatalogCodec.decode(&countReader, encrypted: false, directory: countDirectory)) {
            XCTAssertEqual(($0 as? JedError)?.code, "XX001")
        }
        let a = try SQLText("a"), b = try SQLText("b"), field = try SQLText("x")
        var image = CatalogImage()
        image.composites = [CatalogComposite(name: a, fields: [CatalogColumn(name: field, type: CatalogTypeUse(.array(.composite(b))))]),
            CatalogComposite(name: b, fields: [CatalogColumn(name: field, type: CatalogTypeUse(.composite(a)))])]
        XCTAssertThrowsError(try image.resolvedTypes(catalogID: 1)) { XCTAssertEqual(($0 as? JedError)?.code, "XX001") }
    }
}
