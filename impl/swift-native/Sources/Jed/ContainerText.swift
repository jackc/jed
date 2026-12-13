/// Recursive PostgreSQL container text I/O. Tokenizers remove exactly one
/// quoting layer; scalar diagnostics therefore name the decoded field text.
internal enum ContainerText {
    static func input(_ text: SQLText, to descriptor: TypeDescriptor, explicit: Bool = false,
                      context: ScalarCasts.Context = .init()) throws -> SQLValue {
        try input(text, to: descriptor, explicit: explicit, context: context, depth: 0)
    }

    private static func input(_ text: SQLText, to descriptor: TypeDescriptor, explicit: Bool,
                              context: ScalarCasts.Context, depth: Int) throws -> SQLValue {
        guard depth <= 64 else { throw JedError("54001", "container type nesting limit exceeded") }
        var fieldContext = context
        // Clock-relative date words are explicit SQL syntax, never row data.
        fieldContext.statementMicros = nil
        fieldContext.statementClock = nil
        switch descriptor.type {
        case .scalar:
            return try ScalarCasts.input(text, to: descriptor, explicit: explicit, context: context)
        case .enumType(let type):
            return try type.input(text)
        case .host(let type):
            let parsed = try type.parse(text, typmod: descriptor.hostTypmod, context: context)
            if explicit, let typmod = descriptor.hostTypmod, case .host(let host) = parsed {
                return try type.applyTypmod(host, typmod: typmod, explicit: true)
            }
            return parsed
        case .array(let element):
            _ = try ValueCodec.arrayElement(element)
            let field = elementDescriptor(descriptor, element: element)
            var parser = ArrayInput(bytes: text.utf8) { token in
                try token.map { try input($0, to: field, explicit: explicit, context: fieldContext, depth: depth + 1) } ?? .null
            }
            let (dimensions, lowerBounds) = try parser.parse()
            return .array(try SQLArray(dimensions: dimensions, lowerBounds: lowerBounds, elements: parser.values))
        case .composite, .record:
            guard let fields = TypeRules.fields(descriptor.type) else { throw JedError("42804", "expected composite type") }
            let tokens = try recordTokens(text, emptyRecord: fields.isEmpty)
            guard tokens.count == fields.count else { throw JedError("22P02", "malformed record literal: \"\(text)\"") }
            var values: [SQLValue] = []
            for (token, field) in zip(tokens, fields) {
                values.append(try token.map { try input($0, to: field.descriptor, explicit: false, context: fieldContext, depth: depth + 1) } ?? .null)
            }
            return .composite(values)
        case .range(let element):
            let parsed = try rangeParse(text)
            guard let parsed else { return .range(SQLRange(empty: true)) }
            // Every structural error precedes the conversions: lower, then upper.
            let bounds = try [parsed.lower, parsed.upper].map { token in
                try token.map { try input($0, to: TypeDescriptor(element), explicit: false, context: fieldContext, depth: depth + 1) }
            }
            return .range(try RangeFunctions.canonicalize(SQLRange(lower: bounds[0], upper: bounds[1],
                                                                   lowerInclusive: parsed.lowerInclusive, upperInclusive: parsed.upperInclusive), element: element))
        }
    }

    static func elementDescriptor(_ array: TypeDescriptor, element: SQLType) -> TypeDescriptor {
        var result = TypeDescriptor(element)
        result.decimal = array.decimal; result.textLimit = array.textLimit
        result.temporal = array.temporal; result.collation = array.collation; result.hostTypmod = array.hostTypmod
        return result
    }

    static func render(_ value: SQLValue, type: TypeDescriptor,
                       context: ScalarCasts.Context = .init(), growth: Bool = false) throws -> SQLText {
        if case .scalar = type.type { return try ScalarCasts.render(value, context: context, growth: growth) }
        if case .enumType = type.type { return try ScalarCasts.render(value, context: context) }
        if case .host = type.type { return try ScalarCasts.render(value, context: context) }
        let result = try renderContainer(value, type: type, context: context, depth: 0)
        if growth && !value.isNull { context.meter?.charge(Int64(result.utf8.count)); try context.meter?.guardCost() }
        return result
    }

    private enum QuoteStyle { case array, record, range }
    private static func quoted(_ text: SQLText, style: QuoteStyle) -> [UInt8] {
        let bytes = text.utf8
        let special: [UInt8] = style == .array ? [44, 123, 125, 34, 92]
            : style == .record ? [44, 40, 41, 34, 92] : [44, 91, 93, 40, 41, 34, 92]
        let needsQuotes = bytes.isEmpty || bytes.contains { special.contains($0) || Temporal.space($0) }
            || style == .array && bytes.map(Temporal.asciiLower) == [110, 117, 108, 108]
        if !needsQuotes { return bytes }
        var output: [UInt8] = [34]
        for byte in bytes {
            if byte == 34 || byte == 92 { output.append(style == .array ? 92 : byte) }
            output.append(byte)
        }
        output.append(34); return output
    }

    private static func renderContainer(_ value: SQLValue, type: TypeDescriptor,
                                        context: ScalarCasts.Context, depth: Int) throws -> SQLText {
        guard depth <= 64 else { throw JedError("54001", "container type nesting limit exceeded") }
        if value.isNull { return SQLText(validatedUTF8: Array("NULL".utf8)) }
        func child(_ value: SQLValue, _ type: TypeDescriptor) throws -> SQLText {
            if case .scalar = type.type { return try ScalarCasts.render(value, context: context, containerBoolean: true) }
            return try renderContainer(value, type: type, context: context, depth: depth + 1)
        }
        switch (value, type.type) {
        case (.enumValue(let value), .enumType): return value.label
        case (.host(let value), .host): return try value.render(context: context)
        case (.array(let array), .array(let element)):
            if array.elements.isEmpty { return SQLText(validatedUTF8: [123, 125]) }
            let elementType = elementDescriptor(type, element: element)
            var output: [UInt8] = []
            if array.lowerBounds.contains(where: { $0 != 1 }) {
                for (length, lower) in zip(array.dimensions, array.lowerBounds) {
                    output += Array("[\(lower):\(Int64(lower) + Int64(length) - 1)]".utf8)
                }
                output.append(61)
            }
            var position = 0
            func dimension(_ level: Int) throws {
                output.append(123)
                for i in 0..<array.dimensions[level] {
                    if i != 0 { output.append(44) }
                    if level + 1 < array.dimensions.count { try dimension(level + 1) }
                    else {
                        let value = array.elements[position]; position += 1
                        if value.isNull { output += [78, 85, 76, 76] }
                        else { output += quoted(try child(value, elementType), style: .array) }
                    }
                }
                output.append(125)
            }
            try dimension(0)
            return SQLText(validatedUTF8: output)
        case (.composite(let values), .composite), (.composite(let values), .record):
            guard let fields = TypeRules.fields(type.type), fields.count == values.count else {
                throw JedError("42804", "composite value does not match its field types")
            }
            var output: [UInt8] = [40]
            for index in values.indices {
                if index != 0 { output.append(44) }
                if !values[index].isNull { output += quoted(try child(values[index], fields[index].descriptor), style: .record) }
            }
            output.append(41); return SQLText(validatedUTF8: output)
        case (.range(let range), .range(let element)):
            if range.isEmpty { return SQLText(validatedUTF8: Array("empty".utf8)) }
            let elementType = TypeDescriptor(element)
            var output: [UInt8] = [range.lowerInclusive ? 91 : 40]
            if let lower = range.lower { output += quoted(try child(lower, elementType), style: .range) }
            output.append(44)
            if let upper = range.upper { output += quoted(try child(upper, elementType), style: .range) }
            output.append(range.upperInclusive ? 93 : 41)
            return SQLText(validatedUTF8: output)
        default: throw JedError("42804", "value does not match container type \(type.type.name)")
        }
    }

    private static func recordTokens(_ source: SQLText, emptyRecord: Bool) throws -> [SQLText?] {
        let bytes = Temporal.trimmed(source.utf8)
        func invalid() -> JedError { JedError("22P02", "malformed record literal: \"\(source)\"") }
        guard bytes.first == 40, bytes.last == 41 else { throw invalid() }
        if bytes.count == 2 && emptyRecord { return [] }
        var tokens: [SQLText?] = [], token: [UInt8] = [], position = 1, quote = false, touched = false, nesting = 0
        while position < bytes.count - 1 {
            let byte = bytes[position]; position += 1
            if byte == 92 {
                guard position < bytes.count - 1 else { throw invalid() }
                token.append(bytes[position]); position += 1; touched = true
            } else if byte == 34 {
                if quote && position < bytes.count - 1 && bytes[position] == 34 { token.append(34); position += 1 }
                else { quote.toggle() }
                touched = true
            } else if !quote && byte == 44 && nesting == 0 {
                tokens.append(touched ? SQLText(validatedUTF8: token) : nil); token = []; touched = false
            } else {
                if !quote && byte == 40 { nesting += 1; guard nesting <= 32 else { throw invalid() } }
                if !quote && byte == 41 { guard nesting > 0 else { throw invalid() }; nesting -= 1 }
                token.append(byte); touched = true
            }
        }
        guard !quote && nesting == 0 else { throw invalid() }
        tokens.append(touched ? SQLText(validatedUTF8: token) : nil)
        return tokens
    }

    private static func malformedRange(_ source: SQLText, _ detail: String) -> JedError {
        JedError("22P02", "malformed range literal: \"\(source)\"").detailed(detail)
    }
    /// PostgreSQL's range_parse (error-fields.md §9.9.1): nil is `empty`.
    private static func rangeParse(_ source: SQLText) throws
        -> (lower: SQLText?, upper: SQLText?, lowerInclusive: Bool, upperInclusive: Bool)? {
        let bytes = source.utf8
        var position = 0
        func spaces() { while position < bytes.count, Temporal.space(bytes[position]) { position += 1 } }
        spaces()
        if bytes.count - position >= 5, bytes[position..<position + 5].map(Temporal.asciiLower) == Array("empty".utf8) {
            position += 5; spaces()
            guard position == bytes.count else { throw malformedRange(source, "Junk after \"empty\" key word.") }
            return nil
        }
        guard position < bytes.count, bytes[position] == 91 || bytes[position] == 40 else {
            throw malformedRange(source, "Missing left parenthesis or bracket.")
        }
        let lowerInclusive = bytes[position] == 91; position += 1
        func bound() throws -> SQLText? {
            if position < bytes.count, [44, 41, 93].contains(bytes[position]) { return nil }
            var output: [UInt8] = [], quote = false
            while true {
                guard position < bytes.count else { throw malformedRange(source, "Unexpected end of input.") }
                let byte = bytes[position]
                if !quote && (byte == 44 || byte == 41 || byte == 93) { break }
                position += 1
                if byte == 92 {
                    guard position < bytes.count else { throw malformedRange(source, "Unexpected end of input.") }
                    output.append(bytes[position]); position += 1
                } else if byte == 34 {
                    if !quote { quote = true }
                    else if position < bytes.count && bytes[position] == 34 { output.append(34); position += 1 }
                    else { quote = false }
                } else { output.append(byte) }
            }
            return SQLText(validatedUTF8: output)
        }
        let lower = try bound()
        guard position < bytes.count, bytes[position] == 44 else { throw malformedRange(source, "Missing comma after lower bound.") }
        position += 1
        let upper = try bound()
        guard bytes[position] == 93 || bytes[position] == 41 else { throw malformedRange(source, "Too many commas.") }
        let upperInclusive = bytes[position] == 93; position += 1; spaces()
        guard position == bytes.count else { throw malformedRange(source, "Junk after right parenthesis or bracket.") }
        return (lower, upper, lowerInclusive, upperInclusive)
    }

    /// PostgreSQL 18's array_in (error-fields.md §9.9.2): dimensions, then a
    /// token loop that converts each element as it is read, so an element's
    /// own error precedes a structural error later in the literal.
    private struct ArrayInput {
        let bytes: [UInt8]
        let convert: (SQLText?) throws -> SQLValue
        var position = 0
        var values: [SQLValue] = []
        var declared = false
        init(bytes: [UInt8], convert: @escaping (SQLText?) throws -> SQLValue) { self.bytes = bytes; self.convert = convert }
        var peek: UInt8? { position < bytes.count ? bytes[position] : nil }
        func malformed(_ detail: String?) -> JedError {
            let error = JedError("22P02", "malformed array literal: \"\(String(decoding: bytes, as: UTF8.self))\"")
            return detail.map { error.detailed($0) } ?? error
        }
        func dimensionError() -> JedError {
            malformed(declared ? "Specified array dimensions do not match array contents."
                : "Multidimensional arrays must have sub-arrays with matching dimensions.")
        }
        mutating func spaces() { while let byte = peek, Temporal.space(byte) { position += 1 } }
        mutating func parse() throws -> ([Int], [Int32]) {
            var lengths: [Int] = [], lowers: [Int32] = []
            while true {
                spaces()
                guard peek == 91 else { break }
                // A seventh dimension is jed's 22P02 with no Detail (§9.7).
                guard lengths.count < 6 else { throw malformed(nil) }; position += 1
                guard let first = try bound() else { throw malformed("\"[\" must introduce explicitly-specified array dimensions.") }
                let lower: Int32, upper: Int32
                if peek == 58 {
                    position += 1; lower = first
                    guard let second = try bound() else { throw malformed("Missing array dimension value.") }
                    upper = second
                } else { lower = 1; upper = first }
                guard peek == 93 else { throw malformed("Missing \"]\" after array dimensions.") }; position += 1
                guard upper >= lower else { throw JedError("2202E", "upper bound cannot be less than lower bound") }
                guard upper < Int32.max else { throw JedError("54000", "array upper bound is too large: \(upper)") }
                let length = Int64(upper) - Int64(lower) + 1
                guard length <= 134_217_727 else { throw JedError("54000", "array size exceeds the maximum allowed (134217727)") }
                lengths.append(Int(length)); lowers.append(lower)
            }
            declared = !lengths.isEmpty
            if declared {
                guard peek == 61 else { throw malformed("Missing \"=\" after array dimensions.") }
                position += 1; spaces()
                guard peek == 123 else { throw malformed("Array contents must start with \"{\".") }
            } else {
                guard peek == 123 else { throw malformed("Array value must start with \"{\" or dimension information.") }
            }
            let dimensions = try contents(lengths)
            spaces()
            guard peek == nil else { throw malformed("Junk after closing right brace.") }
            if values.isEmpty { return ([], []) }
            return (dimensions, declared ? lowers : Array(repeating: 1, count: dimensions.count))
        }
        /// An optional sign, then decimal digits; nil when there is no integer.
        mutating func bound() throws -> Int32? {
            guard let first = peek, (48...57).contains(first) || first == 43 || first == 45 else { return nil }
            var negative = false
            if first == 43 || first == 45 { negative = first == 45; position += 1 }
            var value: Int64 = 0, count = 0
            while let byte = peek, (48...57).contains(byte) {
                value = value * 10 + Int64(byte - 48); position += 1; count += 1
                guard value <= 2_147_483_648 else { throw JedError("54000", "array bound is out of integer range") }
            }
            guard count > 0 else { return nil }
            guard negative || value <= Int32.max else { throw JedError("54000", "array bound is out of integer range") }
            return Int32(negative ? -value : value)
        }
        enum Token { case open, close, delimiter, element(SQLText?) }
        mutating func token() throws -> Token {
            spaces()
            guard let byte = peek else { throw malformed("Unexpected end of input.") }
            switch byte {
            case 123: position += 1; return .open
            case 125: position += 1; return .close
            case 44: position += 1; return .delimiter
            case 34:
                position += 1
                var output: [UInt8] = []
                while true {
                    guard let next = peek else { throw malformed("Unexpected end of input.") }
                    position += 1
                    if next == 34 { break }
                    if next == 92 {
                        guard let escaped = peek else { throw malformed("Unexpected end of input.") }
                        output.append(escaped); position += 1
                    } else { output.append(next) }
                }
                spaces()
                guard let next = peek else { throw malformed("Unexpected end of input.") }
                guard next == 44 || next == 123 || next == 125 else { throw malformed("Incorrectly quoted array element.") }
                return .element(SQLText(validatedUTF8: output))
            default:
                var output: [UInt8] = [], significant = 0, escaped = false
                while true {
                    guard let next = peek else { throw malformed("Unexpected end of input.") }
                    if next == 44 || next == 125 { break }
                    position += 1
                    switch next {
                    case 123: throw malformed("Unexpected \"{\" character.")
                    case 34: throw malformed("Incorrectly quoted array element.")
                    case 92:
                        guard let escapedByte = peek else { throw malformed("Unexpected end of input.") }
                        output.append(escapedByte); position += 1; significant = output.count; escaped = true
                    default:
                        output.append(next)
                        if !Temporal.space(next) { significant = output.count }
                    }
                }
                output.removeSubrange(significant..<output.count)
                if !escaped && output.map(Temporal.asciiLower) == [110, 117, 108, 108] { return .element(nil) }
                return .element(SQLText(validatedUTF8: output))
            }
        }
        mutating func contents(_ declaredLengths: [Int]) throws -> [Int] {
            var level = 0, dimensions = declaredLengths.count, frozen = declared, expectDelimiter = false
            var lengths: [Int?] = declaredLengths.map { $0 } + Array(repeating: nil, count: 6 - declaredLengths.count)
            var counts = Array(repeating: 0, count: 6)
            repeat {
                switch try token() {
                case .open:
                    guard !expectDelimiter else { throw malformed("Unexpected \"{\" character.") }
                    guard level < 6 else { throw malformed(nil) }
                    counts[level] = 0; level += 1
                    if level > dimensions {
                        guard !frozen else { throw dimensionError() }
                        dimensions = level
                    }
                case .close:
                    guard counts[level - 1] == 0 || expectDelimiter else { throw malformed("Unexpected \"}\" character.") }
                    level -= 1
                    if level > 0 { counts[level - 1] += 1 }
                    if let length = lengths[level] { guard counts[level] == length else { throw dimensionError() } }
                    else { lengths[level] = counts[level] }
                    expectDelimiter = true
                case .delimiter:
                    guard expectDelimiter else { throw malformed("Unexpected \",\" character.") }
                    expectDelimiter = false
                case .element(let text):
                    guard !expectDelimiter else { throw malformed("Unexpected array element.") }
                    values.append(try convert(text))
                    frozen = true
                    guard level == dimensions else { throw dimensionError() }
                    counts[level - 1] += 1; expectDelimiter = true
                }
            } while level > 0
            return lengths[0..<dimensions].map { $0 ?? 0 }
        }
    }
}
