/// Structural equality of parsed syntax with source positions ignored: the
/// Swift counterpart of the supported cores' AST equality (Go `astEqual`, Rust's
/// derived `PartialEq`). Spans and diagnostic positions compare equal, so
/// `(SELECT 1)` written twice is one tree. Used only for subquery key matching.
internal enum SyntaxIdentity {
    static func same(_ a: Any, _ b: Any) -> Bool {
        var pending: [(Any, Any)] = [(a, b)]
        while let (left, right) = pending.popLast() {
            if left is SQLSourceSpan && right is SQLSourceSpan { continue }
            guard type(of: left) == type(of: right) else { return false }
            let x = Mirror(reflecting: left), y = Mirror(reflecting: right)
            guard x.displayStyle == y.displayStyle else { return false }
            let xc = Array(x.children), yc = Array(y.children)
            if xc.isEmpty && yc.isEmpty {
                if x.displayStyle == .struct || x.displayStyle == .class || x.displayStyle == .tuple { continue }
                if String(describing: left) != String(describing: right) { return false }
                continue
            }
            guard xc.count == yc.count else { return false }
            for (l, r) in zip(xc, yc) {
                guard l.label == r.label else { return false }
                if l.label == "position" || l.label == "span" { continue }
                pending.append((l.value, r.value))
            }
        }
        return true
    }
}
