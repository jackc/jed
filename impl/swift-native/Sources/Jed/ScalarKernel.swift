/// Concrete, strict, immutable operator kernels from spec/functions/kernels.toml.
/// Signature checking happens at registration, before any SQL can refer to the
/// function. Unsupported binders are rejected even when present in the data.
internal struct ScalarKernel: Sendable {
    private enum Operation: Sendable {
        case integer(String, ScalarType), integerCast, integerCompare(String), text(String), floatAbsolute, arithmetic(String), negate, absolute, boolean
    }
    private let operation: Operation
    private let result: SQLType
    let fact: KernelSpecFact

    init(_ name: String, function: HostFunction) throws {
        let error = JedError("22023", "invalid engine kernel registration: \(name)")
        guard let fact = GeneratedSpec.kernels[name], fact.offered, fact.cost == "operator_eval",
              fact.strict, fact.volatility == "immutable",
              function.cost == GeneratedSpec.costs.first(where: { $0.id == "operator_eval" })?.weight,
              function.volatility == .immutable, function.crossCore,
              function.argumentTypes.count == fact.arguments.count,
              zip(function.argumentTypes, fact.arguments).allSatisfy({ $1.admits($0) }),
              fact.result.admits(function.resultType) else { throw error }
        self.fact = fact
        result = function.resultType
        switch name {
        case "text_upper", "text_lower", "text_btrim", "text_ltrim", "text_rtrim", "text_concat", "text_length":
            operation = .text(String(name.dropFirst(5)))
        case "float_abs":
            guard function.argumentTypes.first == result else { throw error }
            operation = .floatAbsolute
        case "time_sub", "decimal_sub", "float_sub", "interval_sub": operation = .arithmetic("-")
        case "decimal_add", "float_add", "interval_add": operation = .arithmetic("+")
        case "decimal_mul", "float_mul": operation = .arithmetic("*")
        case "decimal_div", "float_div": operation = .arithmetic("/")
        case "decimal_neg", "float_neg", "interval_neg": operation = .negate
        case "decimal_abs": operation = .absolute
        case "boolean_eq", "boolean_not": operation = .boolean
        case "integer_eq", "integer_ne", "integer_lt", "integer_le", "integer_gt", "integer_ge":
            operation = .integerCompare(name)
        default:
            let parts = name.split(separator: "_")
            if parts.count == 3, parts[1] == "to", parts[0].hasPrefix("int"), parts[2].hasPrefix("int") {
                operation = .integerCast
                return
            }
            guard let lane = fact.result.classes.first, let code = LayoutClass.code(lane),
                  let width = HostLayoutClass.decode(code: code, width: nil)?.carrier,
                  ["int16", "int32", "int64"].contains(lane),
                  let op = parts.last, ["add", "sub", "mul", "div", "mod", "neg", "abs"].contains(op)
            else { throw error }
            operation = .integer(String(op), width)
        }
    }

    func integerCast(_ value: SQLValue) throws -> SQLValue {
        if value.isNull { return .null }
        let number: Int64
        switch value {
        case .integer(let n): number = n
        case .host(let h):
            guard let n = h.integer else { throw JedError("42804", "integer argument required") }
            number = n
        default: throw JedError("42804", "integer argument required")
        }
        if case .host(let host) = result {
            return try host.admit(SQLHostValue(type: host, payload: .integer(number)))
        }
        return try HostFunction.check(.integer(number), type: result)
    }

    func evaluate(_ values: [SQLValue], context: ExpressionContext,
                  environment: ScalarFunctions.Environment, constant: Bool) throws -> SQLValue {
        guard values.count == fact.arguments.count else { throw JedError("42883", "incorrect engine kernel arity") }
        func operand(_ value: SQLValue) throws -> Int64 {
            if case .integer(let integer) = value { return integer }
            if case .host(let host) = value, let integer = host.integer { return integer }
            throw JedError("42804", "integer argument required")
        }
        switch operation {
        case .integerCompare(let name):
            let left = try operand(values[0]), right = try operand(values[1])
            switch name {
            case "integer_eq": return .boolean(left == right)
            case "integer_ne": return .boolean(left != right)
            case "integer_lt": return .boolean(left < right)
            case "integer_le": return .boolean(left <= right)
            case "integer_gt": return .boolean(left > right)
            default: return .boolean(left >= right)
            }
        case .integerCast: return try integerCast(values[0])
        case .arithmetic(let op):
            return try context.arithmetic(op, values[0], values[1], type: TypeDescriptor(result), constant: constant)
        case .negate:
            switch values[0] {
            case .decimal(let n): return .decimal(n.negated())
            case .f32, .f64: return try FloatFunctions.unary(op: "-", value: values[0])
            case .interval(let n): return .interval(try TemporalFunctions.negate(n))
            default: throw JedError("42804", "invalid negation operand")
            }
        case .absolute:
            guard case .decimal(let n) = values[0] else { throw JedError("42804", "decimal argument required") }
            return .decimal(n.absolute())
        case .boolean:
            guard case .boolean(let a) = values[0] else { throw JedError("42804", "boolean argument required") }
            if values.count == 1 { return .boolean(!a) }
            guard case .boolean(let b) = values[1] else { throw JedError("42804", "boolean argument required") }
            return .boolean(a == b)
        case .floatAbsolute:
            return try FloatFunctions.call(name: "abs", args: values, meter: context.meter)
        case .text(let name):
            guard case .text(let text) = values[0] else { throw JedError("42804", "text argument required") }
            switch name {
            case "upper": return .text(environment.unicode.upper(text))
            case "lower": return .text(environment.unicode.lower(text))
            case "length": return .integer(Int64(text.scalarCount))
            case "concat":
                return try context.arithmetic("||", values[0], values[1], type: TypeDescriptor(result), constant: constant)
            default:
                return try TextFunctions.call(name: name, args: values, types: [TypeDescriptor(result)],
                                              constant: constant, meter: context.meter, render: { value, _, _ in
                    guard case .text(let result) = value else { throw JedError("42804", "text argument required") }
                    return result
                })
            }
        case .integer(let name, let width):
            let x = try operand(values[0])
            let value: SQLValue
            do {
                if name == "neg" || name == "abs" {
                    value = name == "abs" && x >= 0 ? .integer(x) :
                        try ExpressionContext.integerArithmetic(10, 0, x, width: width)
                } else {
                    let code = ["add": 9, "sub": 10, "mul": 11, "div": 12, "mod": 13][name]!
                    value = try ExpressionContext.integerArithmetic(code, x, operand(values[1]), width: width)
                }
            } catch let error as JedError where error.code == "22003" {
                throw JedError("22003", "value out of range for type \(result.name)").withDataType(result.name)
            }
            if case .host(let type) = result { return try type.wrap(carrier: value) }
            return value
        }
    }
}

internal extension KernelSlot {
    func admits(_ type: SQLType) -> Bool {
        switch type {
        case .host(let host): return classes.contains(host.layoutClass.description)
        case .scalar(let scalar):
            if types.contains(scalar.name) { return true }
            // Temporal types narrow their carrier's range and cannot bind
            // integer class slots. Only full-width integer lanes qualify.
            guard scalar == .i16 || scalar == .i32 || scalar == .i64 else { return false }
            return classes.contains { LayoutClass.code($0) == LayoutClass.of(scalar).code }
        default: return false
        }
    }
}
