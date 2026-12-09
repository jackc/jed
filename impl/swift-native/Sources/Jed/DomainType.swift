/// A domain (domain.md): a named base type plus constraints, erased from every
/// expression type. `erased` is the innermost non-domain base with its typmod.
internal struct DomainType: Sendable {
    struct Check: Sendable {
        var name: SQLText
        var expression: CatalogExpression
        var notValid = false
    }
    let name: SQLText
    var erased: TypeDescriptor
    /// The directly named base domain, when the base is a domain.
    var baseDomain: SQLText?
    /// An erased array base `e[]` whose element is a domain (`Element(e)`).
    var elementDomain: SQLText?
    var notNull: SQLText?
    var defaultExpression: CatalogExpression?
    var checks: [Check] = []
}
