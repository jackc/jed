/// Stored expressions that name a user-defined type as a type (composite.md
/// §7): a cast target or a typed literal. Derived from the stored AST when a
/// DROP TYPE / DROP DOMAIN or a domain RENAME runs; nothing is persisted.
internal enum StoredTypeReferences {
    static func names(_ expression: CatalogExpression, _ targets: Set<SQLText>) -> Bool {
        guard let parsed = expression.parsed else {
            // Unparsable text: any identifier token spelled as a type counts.
            var tokens: [[UInt8]] = [], current: [UInt8] = []
            for byte in expression.text.utf8 {
                let identifier = (byte >= 97 && byte <= 122) || (byte >= 65 && byte <= 90) || (byte >= 48 && byte <= 57) || byte == 95 || byte >= 128
                if identifier { current.append(byte) } else if !current.isEmpty { tokens.append(current); current = [] }
            }
            if !current.isEmpty { tokens.append(current) }
            return tokens.contains { token in targets.contains { $0.utf8.elementsEqual(token) } }
        }
        var pending = [parsed]
        while let next = pending.popLast() {
            switch next.kind {
            case .cast(_, let type), .typedString(let type, _): if targets.contains(type.name) { return true }
            default: break
            }
            pending.append(contentsOf: CatalogExpressionPolicy.children(next))
        }
        return false
    }

    /// The first dependent in the fixed order of composite.md §7, or nil.
    static func firstDependent(on targets: Set<SQLText>, image: CatalogImage, temporary: CatalogImage?,
                               skippingDomains: Set<SQLText> = []) -> String? {
        for owner in [image, temporary].compactMap({ $0 }) {
            for table in owner.tables.sorted(by: { $0.name < $1.name }) {
                for column in table.columns {
                    if case .expression(let expression) = column.defaultValue, names(expression, targets) {
                        return "default value for column \(column.name) of table \(table.name)"
                    }
                    if let generated = column.generated, names(generated, targets) {
                        return "column \(column.name) of table \(table.name)"
                    }
                }
                for check in table.checks.sorted(by: { $0.name < $1.name }) where names(check.expression, targets) {
                    return "constraint \(check.name) on table \(table.name)"
                }
                for index in table.indexes.sorted(by: { $0.name < $1.name }) {
                    let keys = index.keys.contains { if case .expression(let expression) = $0 { names(expression, targets) } else { false } }
                    if keys || index.predicate.map({ names($0, targets) }) == true { return "index \(index.name)" }
                }
            }
        }
        for domain in image.domains.sorted(by: { $0.name < $1.name }) where !skippingDomains.contains(domain.name) {
            if let expression = domain.defaultExpression, names(expression, targets) { return "type \(domain.name)" }
            for check in domain.checks where names(check.expression, targets) { return "constraint \(check.name)" }
        }
        return nil
    }
}
