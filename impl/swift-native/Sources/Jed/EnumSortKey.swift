/// The enum sort-key assignment pin (enum.md §3, spec/encoding/enum.toml).
/// A key is 1...255 bytes in 0x01...0xFF whose last byte is not 0x01; keys
/// compare by unsigned bytes, a proper prefix first.
enum EnumSortKey {
    static let maximumLength = 255

    static func isValid(_ key: [UInt8]) -> Bool {
        guard !key.isEmpty, key.count <= maximumLength, key.last != 0x01 else { return false }
        return !key.contains(0)
    }

    static func between(_ lo: [UInt8]?, _ hi: [UInt8]?) -> [UInt8] {
        switch (lo, hi) {
        case (nil, nil): [0x80]
        case (let lo?, nil): after(lo[...])
        case (nil, let hi?): before(hi[...])
        case (let lo?, let hi?): midpoint(lo, hi)
        }
    }

    static func after(_ key: ArraySlice<UInt8>) -> [UInt8] {
        let first = key[key.startIndex]
        if first < 0xFF { return [first + 1] }
        return [0xFF] + (key.count > 1 ? after(key.dropFirst()) : [0x80])
    }

    static func before(_ key: ArraySlice<UInt8>) -> [UInt8] {
        let first = key[key.startIndex]
        if first >= 0x03 { return [first - 1] }
        if first == 0x02 { return [0x01, 0x80] }
        return [0x01] + before(key.dropFirst())
    }

    static func midpoint(_ lo: [UInt8], _ hi: [UInt8]) -> [UInt8] {
        func pad(_ index: Int) -> UInt8 { index < lo.count ? lo[index] : 0x01 }
        var n = 0
        while pad(n) == hi[n] { n += 1 }
        let a = pad(n), b = hi[n]
        if Int(b) - Int(a) >= 2 { return Array(hi[0..<n]) + [UInt8((Int(a) + Int(b)) / 2)] }
        if hi.count > n + 1 { return Array(hi[0...n]) }
        return Array(hi[0..<n]) + [a] + (n + 1 < lo.count ? after(lo[(n + 1)...]) : [0x80])
    }

    static func less(_ lhs: [UInt8], _ rhs: [UInt8]) -> Bool {
        lhs.lexicographicallyPrecedes(rhs)
    }
}
