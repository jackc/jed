import Synchronization

/// Views bind against today's catalog (views.md §6.3). During a DROP, observe
/// resolution before lowering a routine to its engine kernel or folding it.
/// The observation is local to one view and never kept on the catalog entry.
internal final class ViewRoutineUsage: Sendable {
    @TaskLocal static var current: ViewRoutineUsage?
    private let target: CatalogDefinition
    private let used = Atomic<Bool>(false)

    init(_ target: CatalogDefinition) { self.target = target }

    func selected(_ group: UInt8, _ name: String, _ arguments: [String]) {
        if target.group == group, target.name.description == name,
           target.arguments.map(\.description) == arguments {
            used.store(true, ordering: .relaxed)
        }
    }

    func depends(_ view: CatalogView, snapshot: DomainSnapshot, settings: SessionSettings) throws -> Bool {
        var planning = settings
        planning.privileges = settings.privileges.withTableAccess()
        planning.domains = QueryDomains.statement(snapshot: snapshot, settings: settings)
        do {
            _ = try Self.$current.withValue(self) {
                try SelectPlan.resolve(ViewDefinition.query(view), snapshot: snapshot, settings: planning,
                                       scalar: ScalarCasts.Context(timezone: settings.timeZone))
            }
            return used.load(ordering: .relaxed)
        } catch {
            // Unplannable views retain the conservative function-name check.
            guard target.group == 11 else { return false }
            let tokens = try SQLLexer(utf8: view.definition.utf8).tokenize()
            for (index, token) in tokens.dropLast().enumerated() {
                if case .word(let name, _) = token.kind, name == target.name,
                   case .symbol("(") = tokens[index + 1].kind { return true }
            }
            return false
        }
    }
}
