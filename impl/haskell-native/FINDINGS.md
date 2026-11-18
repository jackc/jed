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
| 5 | constraints.md §6.4 FK check order | §6.4 says each FK is checked "per candidate row … in name order", while §7 step 6 says "foreign keys in name order against the statement end state". Go loops FK-outer, row-inner, which decides which FK is reported when two FKs fail on different rows. | FK-outer, row-inner (Go's order). |
| 6 | constraints.md §6.11 / alter.md §2.6 | ALTER TABLE with several ADD constraints validates them over **one** shared scan in Go (the page block and row reads are charged once per statement, not once per added constraint); a rewriting action (ADD COLUMN) supplies the rows with no scan charge. alter.md says "a validating scan" without saying it is shared. | One shared validating scan per ALTER; a UNIQUE build after it is unmetered. |
| 7 | cost.md §3 `varlen_compare` | The unit is charged only when a comparison's own operands are text/bytea. Comparisons *inside* an array (array `=`, `@>`, `= ANY`) charge none in Go, but `= ANY` over a `decimal[]` does charge `decimal_work` per element compared. The spec does not say how either unit applies to element-wise comparisons. | No `varlen_compare` for elements; `decimal_work` for decimal elements of `= ANY`/`= ALL`. |
| 8 | json-sql-functions.md §2 cost | `json_object(text[])` / `jsonb_object` charge one `operator_eval` per key/value pair in Go, like a builder's per-argument charge. The cost paragraph lists only the builders as per-argument. | One `operator_eval` per pair. |
| 9 | gin.md §6 "constant" operand | "Built only from literals and `$N` parameters" — Go also treats a row-independent function call over constants (`('0.' \|\| repeat('1', 246))::decimal`) as a constant GIN operand. | Accepts any row-independent expression (the resolver's constant flag). |
