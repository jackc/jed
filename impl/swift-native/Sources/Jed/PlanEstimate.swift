internal struct PlanEstimate {
    /// The access provably reads nothing (estimator.md §9.1): it wins an
    /// exact cost tie.
    var empty = false
    struct ScanPrefix {
        enum PagePolicy { case clamped, retained }
        let scanPages: Int64
        let minimumScanPages: Int64
        let pointFetchPagesPerRow: Int64
        let pagePolicy: PagePolicy
        /// A PK interval set's point descents; a prefix starts only the
        /// intervals it needs, so a LIMIT caps them by the rows pulled.
        var pointDescents: Int64 = 0
        init(scanPages: Int64, minimumScanPages: Int64, pointFetchPagesPerRow: Int64,
             pagePolicy: PagePolicy = .clamped, pointDescents: Int64 = 0) {
            self.pointDescents = pointDescents
            self.scanPages = scanPages; self.minimumScanPages = minimumScanPages
            self.pointFetchPagesPerRow = pointFetchPagesPerRow; self.pagePolicy = pagePolicy
        }
        func pages(pulling rows: Int64) -> Int64 {
            switch pagePolicy {
            case .clamped: return rows == 0 ? 0 : min(scanPages, max(minimumScanPages, rows))
            case .retained: return scanPages
            }
        }
    }
    let rows: Int64
    let logicalRows: Int64
    let cost: Int64
    let prefix: ScanPrefix?
    init(rows: Int64, cost: Int64, logicalRows: Int64? = nil, prefix: ScanPrefix? = nil) {
        self.rows = rows; self.logicalRows = logicalRows ?? rows; self.cost = cost; self.prefix = prefix
    }
}

/// A supplied physical scan candidate follows the same complete query pipeline
/// estimate as EXPLAIN. Its override belongs only to this frame; child queries
/// retain their own source estimates. Estimation never opens a storage cursor.
internal enum SelectEstimate {
    /// The rows a filtered streaming scan expects to read to deliver `target`
    /// survivors (estimator.md §8.3): with S survivors (the filter applied once
    /// to the logical population, capped by N), the target-th survivor's
    /// expected position min(N, ceil(T(N+1)/(S+1))); all N when S < T.
    static func requiredInput(model: PlanCardinality, predicate: ResolvedExpression?,
                              target: Int64, maximum: Int64, logical: Int64) throws -> Int64 {
        guard target > 0, maximum > 0 else { return 0 }
        guard let predicate else { return min(target, maximum) }
        var model = model
        model.statisticsPopulation = model.table?.rowCount
        let survivors = min(try model.rows(predicate, input: logical), maximum)
        if survivors < target { return maximum }
        let numerator = QueryEstimate.multiply(target, saturatingAdd(maximum, 1))
        let denominator = saturatingAdd(survivors, 1)
        let quotient = numerator / denominator, ceiling = numerator % denominator == 0 ? quotient : saturatingAdd(quotient, 1)
        return min(maximum, ceiling)
    }
    static func estimate(plan: SelectPlan, source: PlanEstimate? = nil,
                         parameters: [SQLValue]? = nil, context: ExpressionContext,
                         useUnregisteredCTEPlans: Bool = true) throws -> PlanEstimate {
        let tree = ExplainTree(options: SQLExplain(), parameters: parameters, context: context,
                               useUnregisteredCTEPlans: useUnregisteredCTEPlans)
        let root = try tree.query(plan, source: source)
        return PlanEstimate(rows: root.rows, cost: root.cost, logicalRows: root.logicalRows)
    }
}
