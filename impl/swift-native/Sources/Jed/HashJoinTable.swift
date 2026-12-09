/// Hash buckets are lookup-only; entries keep build order and probes compare
/// complete framed key bytes. Host dictionary iteration never emits rows.
internal final class HashJoinTable {
    private struct Entry { let key: [UInt8]; let position: Int }
    private var buckets: [UInt64: [Entry]] = [:]
    private let keys: [(column: Int, type: TypeDescriptor)]
    private let context: ExpressionContext
    private var reserved: Int64 = 0

    init(rows: [[SQLValue]], keys: [(column: Int, type: TypeDescriptor)], context: ExpressionContext) throws {
        self.keys = keys; self.context = context
        do {
            for (position, row) in rows.enumerated() {
                guard let key = try Self.encode(row, keys: keys, context: context) else { continue }
                let bytes = keys.reduce(GeneratedSpec.memoryEntry) { saturatingAdd($0, MemorySizes.value(row[$1.column])) }
                try context.meter.reserveQuery(bytes); reserved = saturatingAdd(reserved, bytes)
                buckets[Self.hash(key), default: []].append(Entry(key: key, position: position))
            }
        } catch { close(); throw error }
    }
    func probe(_ row: [SQLValue], keys: [(column: Int, type: TypeDescriptor)], visit: (Int) throws -> Void) throws {
        guard let key = try Self.encode(row, keys: keys, context: context) else { return }
        for entry in buckets[Self.hash(key)] ?? [] {
            try context.meter.step(); context.meter.charge(Int64(max(1, min(key.count, entry.key.count))))
            if entry.key == key { try visit(entry.position) }
        }
    }
    static func encode(_ row: [SQLValue], keys: [(column: Int, type: TypeDescriptor)], context: ExpressionContext) throws -> [UInt8]? {
        var writer = ByteWriter(), present = true
        for key in keys {
            try context.meter.step()
            let value = row[key.column]
            if value.isNull { context.meter.charge(1); present = false; continue }
            var type = key.type; type.collation = nil
            let bytes = try Self.wrappedHostKey(value, type: type) ?? KeyEncoding.encode(value, type: type)
            context.meter.charge(Int64(max(1, bytes.count)))
            guard bytes.count <= UInt32.max else { throw JedError("54000", "hash key is too large") }
            writer.u32(UInt32(bytes.count)); writer.append(bytes)
        }
        return present ? writer.bytes : nil
    }
    /// An integer host value keys at the width of the key's use class, keeping
    /// the low bytes of its sign-flipped form: a value the other side's class
    /// cannot hold only adds a candidate the ON check rejects.
    private static func wrappedHostKey(_ value: SQLValue, type: TypeDescriptor) -> [UInt8]? {
        guard case .host(let host) = value, case .integer(let integer) = host.payload,
              case .host(let reference) = type.type else { return nil }
        let width: Int
        switch reference.layoutClass {
        case .int16: width = 2
        case .int32: width = 4
        default: return nil
        }
        let flipped = UInt64(bitPattern: integer) &+ (1 << UInt64(width * 8 - 1))
        return (0..<width).map { UInt8(truncatingIfNeeded: flipped >> UInt64(8 * (width - 1 - $0))) }
    }
    static func hash(_ bytes: [UInt8]) -> UInt64 {
        var value: UInt64 = 14_695_981_039_346_656_037
        for byte in bytes { value = (value ^ UInt64(byte)) &* 1_099_511_628_211 }
        return value
    }
    func close() { buckets = [:]; context.meter.resources.query.release(reserved); reserved = 0 }
    deinit { close() }
}
