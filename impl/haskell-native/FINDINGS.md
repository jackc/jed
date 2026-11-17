# Haskell experiment — spec findings

Cases where building a second independent core surfaced a spec gap, an ambiguity, or a place the
existing cores agree on behavior the spec does not pin. Per the charter
(`spec/design/haskell-native-experiment.md`), the Haskell core copies what the other cores do so the
corpus stays green; each entry here waits for a maintainer decision.

| # | area | finding | Haskell core does |
|---|---|---|---|
| 1 | cost.md §3 operand order | Operands are pinned as eager (both sides of a binary operator evaluate before the operator), so a lazy evaluator cannot skip work the meter would have charged. Confirmed, no gap. | Evaluates eagerly in the metered path. |
| 2 | `\|\|` with a NULL left operand | The Java experiment skips the right operand when the left is NULL — an unsanctioned short-circuit (cost.md lists only AND/OR/CASE/COALESCE). No corpus entry pins the cost of `NULL \|\| expensive()`. | Follows the sanctioned list (evaluates the right operand). Needs a corpus pin. |
| 3 | Initplans | Uncorrelated subqueries run once at statement start in registration order, even when no row reaches them. The behavior is consistent across cores but is only implied by cost.md's subquery section. | Runs registered initplans before the first row. |
| 4 | Correlation detection | Not a spec gap: an early Haskell bug (the inner scope reported correlation to itself rather than the outer scope) ran correlated subqueries as initplans. The corpus caught it only through `XX000` errors, since no entry pins a correlated EXISTS against a later-scanned outer row's cost. | Fixed. |
