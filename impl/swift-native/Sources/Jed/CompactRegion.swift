/// Byte-only region selection. The same calculation measures writer leaves
/// and emits them, so split decisions cannot drift from the file bytes.
internal enum CompactRegion {
    static func unsigned(_ bytes: ArraySlice<UInt8>) -> UInt64 {
        bytes.reduce(0) { ($0 << 8) | UInt64($1) }
    }
    static func bytes(_ value: UInt64, width: Int) -> [UInt8] {
        (0..<width).map { UInt8(truncatingIfNeeded: value >> ((width - $0 - 1) * 8)) }
    }
    static func arrayWidth(_ type: SQLType) -> Int? {
        // An integer-class host element packs as the integer of its width.
        if case .array(.host(let host)) = type {
            switch host.layoutClass {
            case .int16: return 2
            case .int32: return 4
            case .int64: return 8
            default: return nil
            }
        }
        guard case .array(.scalar(let element)) = type else { return nil }
        // Kind 4 serves every int-be-signflip element body (format v68).
        switch element {
        case .date: return 4
        case .timestamp, .timestamptz, .time: return 8
        default: return element.integerWidth
        }
    }
    /// Layout class `bool` (format v72 kind 7).
    static func isBoolClass(_ type: TypeDescriptor) -> Bool {
        if case .host(let host) = type.type { return host.layoutClass == .bool }
        return type.type == .scalar(.boolean)
    }
    static func arrayBodies(_ cell: StoredCell, width: Int) -> [UInt64]? {
        guard let bytes = cell.bytes else { return [] }
        var reader = ByteReader(bytes)
        guard (try? reader.u8()) == 0, let dimensions = try? reader.u8(), (try? reader.u8()) == 0 else { return nil }
        if dimensions == 0 { return reader.remaining == 0 ? [] : nil }
        guard dimensions == 1, let count = try? reader.u32(), count > 0, count < 255,
              (try? reader.u32()) == 1, reader.remaining == Int(count) * width else { return nil }
        return (0..<Int(count)).map { _ in unsigned(try! reader.take(width)) }
    }
    /// Region kind 6 (format v54): the admissible layout of least size
    /// `(E + 1)·(w + 2) + N·bw` with an offset width narrower than kind 1's,
    /// a base among the present values and 1…16 exceptions; the narrower
    /// width, then the lower base, wins a tie.
    static func exceptionLayout(_ present: [UInt64], rows n: Int, width: Int,
                                narrowerThan limit: Int) -> (base: UInt64, width: Int, saving: Int)? {
        guard !present.isEmpty else { return nil }
        let sorted = present.sorted()
        var best: (base: UInt64, width: Int, size: Int)?
        for bw in [0, 1, 2, 4] where bw < limit && bw < width {
            let span: UInt64 = bw == 0 ? 0 : (UInt64(1) << (8 * bw)) - 1
            var chosen: (base: UInt64, exceptions: Int)?
            var index = 0
            // Every value below the base is an exception, so the base is one
            // of the 17 smallest present values (a multiset).
            while index < sorted.count && index <= 16 {
                let base = sorted[index]
                let top = base > UInt64.max - span ? UInt64.max : base + span
                var low = index, high = sorted.count
                while low < high {
                    let mid = (low + high) / 2
                    if sorted[mid] > top { high = mid } else { low = mid + 1 }
                }
                let exceptions = index + (sorted.count - low)
                if exceptions >= 1 && exceptions <= 16 && (chosen == nil || exceptions < chosen!.exceptions) {
                    chosen = (base, exceptions)
                }
                var next = index + 1
                while next < sorted.count && sorted[next] == base { next += 1 }
                index = next
            }
            guard let chosen else { continue }
            let size = (chosen.exceptions + 1) * (width + 2) + n * bw
            if best == nil || size < best!.size { best = (chosen.base, bw, size) }
        }
        guard let best else { return nil }
        let saving = n * width - best.size
        return saving > 0 ? (best.base, best.width, saving) : nil
    }

    static func encode(_ cells: [StoredCell], type: TypeDescriptor) -> [UInt8] {
        let n = cells.count
        var plain = ByteWriter(); plain.u8(0)
        if let width = LeafValue.width(type) {
            var bitmap = [UInt8](repeating: 0, count: (n + 7) / 8)
            var values: [UInt8] = []
            for (row, cell) in cells.enumerated() {
                if let bytes = cell.bytes { values.append(contentsOf: bytes) }
                else { bitmap[row / 8] |= 0x80 >> (row % 8); values += repeatElement(UInt8(0), count: width) }
            }
            plain.append(bitmap); plain.append(values)
            if isBoolClass(type) && n >= 2 {
                var bits = [UInt8](repeating: 0, count: (n + 7) / 8)
                for (row, cell) in cells.enumerated() where cell.bytes?.first == 1 { bits[row / 8] |= 0x80 >> (row % 8) }
                var packed = ByteWriter(); packed.u8(7); packed.append(bitmap); packed.append(bits)
                return packed.bytes
            }
            if LeafValue.integer(type) {
                let present = cells.compactMap { $0.bytes.map(unsigned) }
                let base = present.min() ?? 0, delta = (present.max() ?? 0) - base
                let fitted = delta == 0 ? 0 : delta <= 255 ? 1 : delta <= 65535 ? 2 : delta <= UInt32.max ? 4 : 8
                let bw = min(fitted, width)
                let plainSaving = bw < width ? n * (width - bw) - (width + 1) : 0
                // Of kinds 1 and 6 the larger saving wins, kind 1 on a tie.
                if let patched = exceptionLayout(present, rows: n, width: width, narrowerThan: bw),
                   patched.saving > max(0, plainSaving) {
                    var packed = ByteWriter(); packed.u8(6); packed.append(bitmap)
                    packed.append(bytes(patched.base, width: width)); packed.u8(UInt8(patched.width))
                    let top = patched.width == 0 ? patched.base : patched.base &+ ((UInt64(1) << (8 * patched.width)) - 1)
                    var rows: [Int] = [], bodies: [UInt64] = []
                    for (row, cell) in cells.enumerated() {
                        guard let value = cell.bytes.map(unsigned) else { continue }
                        if value < patched.base || value > top { rows.append(row); bodies.append(value) }
                    }
                    packed.u8(UInt8(rows.count))
                    for row in rows { packed.u16(UInt16(row)) }
                    for body in bodies { packed.append(bytes(body, width: width)) }
                    for cell in cells {
                        let value = cell.bytes.map(unsigned)
                        let offset = value.map { $0 < patched.base || $0 > top ? 0 : $0 - patched.base } ?? 0
                        packed.append(bytes(offset, width: patched.width))
                    }
                    return packed.bytes
                }
                if plainSaving > 0 {
                    var packed = ByteWriter(); packed.u8(1); packed.append(bitmap)
                    packed.append(bytes(base, width: width)); packed.u8(UInt8(bw))
                    for cell in cells { packed.append(bytes(cell.bytes.map { unsigned($0) - base } ?? 0, width: bw)) }
                    return packed.bytes
                }
            }
        } else {
            var values: [UInt8] = []
            for cell in cells {
                if let bytes = cell.bytes { values.append(contentsOf: bytes) }
                plain.u16(UInt16(truncatingIfNeeded: values.count))
            }
            plain.append(values)
            if LeafValue.bare(type.type) {
                var entries: [[UInt8]] = [], shared: [[UInt8]: Int] = [:], codes: [UInt8] = []
                for cell in cells {
                    let value = cell.bytes.map(Array.init) ?? []
                    let share = value.isEmpty || value.first == 5
                    if share, let code = shared[value] { codes.append(UInt8(code)); continue }
                    if entries.count == 256 { return plain.bytes }
                    let code = entries.count; entries.append(value); codes.append(UInt8(code))
                    if share { shared[value] = code }
                }
                var packed = ByteWriter(); packed.u8(2); packed.u16(UInt16(entries.count))
                var end = 0
                for entry in entries { end += entry.count; packed.u16(UInt16(truncatingIfNeeded: end)) }
                for entry in entries { packed.append(entry) }; packed.append(codes)
                if packed.bytes.count < plain.bytes.count { return packed.bytes }
            } else if let width = arrayWidth(type.type) {
                var counts: [UInt8] = [], bodies: [UInt64] = []
                for cell in cells {
                    guard let elements = arrayBodies(cell, width: width) else { return plain.bytes }
                    counts.append(cell.isNull ? 255 : UInt8(elements.count)); bodies += elements
                }
                let base = bodies.min() ?? 0, delta = (bodies.max() ?? 0) - base
                let bits = delta == 0 ? 0 : 64 - delta.leadingZeroBitCount
                var packed = ByteWriter(); packed.u8(4); packed.append(counts)
                packed.append(bytes(base, width: width)); packed.u8(UInt8(bits))
                var payload = [UInt8](repeating: 0, count: (bodies.count * bits + 7) / 8), at = 0
                for body in bodies {
                    let offset = body - base
                    for bit in (0..<bits).reversed() {
                        if (offset >> bit) & 1 != 0 { payload[at / 8] |= 0x80 >> (at % 8) }
                        at += 1
                    }
                }
                packed.append(payload)
                if packed.bytes.count < plain.bytes.count { return packed.bytes }
            }
        }
        return plain.bytes
    }
}
