package jed

import (
	"bytes"
	"iter"
)

// split.go — the library-level multi-statement splitter (spec/design/session.md §4.1) plus the
// session-level ExecuteScript convenience (§4.2). The splitter depends on NEITHER Session nor
// Engine — a top-level core export, conceptually part of the lexer surface (CLAUDE.md §5).

// StatementSpan is one statement of a multi-statement string, as yielded by [SplitStatements].
type StatementSpan struct {
	// Text is the statement's SQL, without the terminating semicolon and with leading and trailing
	// whitespace and comments removed. Pass it to Query, Exec or Prepare.
	Text string
	// Offset is the byte offset of Text in the original string, for error reporting.
	Offset int
}

// SplitStatements returns an iterator over the statements in sql, split at each semicolon that is
// not inside a string literal, quoted identifier, dollar-quoted string or comment. It does not
// parse the statements and never fails; a malformed statement is yielded as is and fails when it
// is run. Empty statements, those with only whitespace or comments, are skipped. Each statement's
// text has leading and trailing whitespace and comments removed; comments inside it are kept.
//
// Use SplitStatements to run a script statement by statement, for example to manage transactions
// yourself; [Session.ExecuteScript] runs a whole script in one call.
func SplitStatements(sql string) iter.Seq[StatementSpan] {
	return func(yield func(StatementSpan) bool) {
		b := []byte(sql)
		n := len(b)
		i := 0
		// start = the first significant byte of the current statement (-1 until one is seen);
		// lastEnd = one past the last significant byte (so trailing whitespace/comments trim off).
		start := -1
		lastEnd := 0
		for i < n {
			c := b[i]
			switch {
			case c == ' ' || c == '\t' || c == '\r' || c == '\n':
				i++
			case c == ';':
				i++
				if start >= 0 {
					if !yield(StatementSpan{Text: sql[start:lastEnd], Offset: start}) {
						return
					}
					start = -1
				}
				// An empty span (leading or standalone `;`) — keep scanning.
			case c == '-' && i+1 < n && b[i+1] == '-':
				// `--` line comment to end of line (non-significant — never sets start).
				i += 2
				for i < n && b[i] != '\n' && b[i] != '\r' {
					i++
				}
			case c == '/' && i+1 < n && b[i+1] == '*':
				// `/* … */` block comment; blocks NEST (PG / the lexer). An unterminated comment
				// runs to EOF and stays non-significant (a comment-only tail is an empty span).
				i += 2
				depth := 1
				for depth > 0 && i < n {
					if b[i] == '/' && i+1 < n && b[i+1] == '*' {
						depth++
						i += 2
					} else if b[i] == '*' && i+1 < n && b[i+1] == '/' {
						depth--
						i += 2
					} else {
						i++
					}
				}
			case (c == 'e' || c == 'E') && i+1 < n && b[i+1] == '\'' &&
				(i == 0 || !(isTagAlpha(b[i-1]) || isTagDigit(b[i-1]) || b[i-1] == '_')):
				// An escape string `E'…'` (grammar.md §3): a backslash takes the next byte with it, so
				// `\'` does not end the literal. An `e` ending a longer word (`date'…'`) opens no
				// escape string.
				if start < 0 {
					start = i
				}
				i = min(skipEscapeString(b, i+2), n)
				lastEnd = i
			case c == '\'' || c == '"':
				// Single-quoted string literal (`''` an embedded quote) or double-quoted identifier
				// (`""` an embedded quote — grammar.md §3); a `U&` prefix is ordinary bytes before
				// the quote, so `U&'…'` / `U&"…"` take this case too. An unterminated literal or
				// identifier runs to EOF (the parse error is the host's).
				quote := c
				if start < 0 {
					start = i
				}
				i++
				for i < n {
					if b[i] == quote {
						if i+1 < n && b[i+1] == quote {
							i += 2
						} else {
							i++
							break
						}
					} else {
						i++
					}
				}
				lastEnd = i
			case c == '$':
				// A `$tag$ … $tag$` dollar-quoted string (PG): `$` + an optional identifier tag +
				// `$`, closed by the same delimiter. `$1` (a digit follows) is a bind parameter, not
				// a dollar-quote — one ordinary significant byte.
				if start < 0 {
					start = i
				}
				if tagLen := dollarTagLen(b, i); tagLen > 0 {
					open := b[i : i+tagLen]
					j := i + tagLen
					for {
						if j >= n {
							j = n // unterminated — consume to EOF
							break
						}
						if b[j] == '$' && j+tagLen <= n && bytes.Equal(b[j:j+tagLen], open) {
							j += tagLen // matched closing delimiter
							break
						}
						j++
					}
					i = j
				} else {
					i++
				}
				lastEnd = i
			default:
				if start < 0 {
					start = i
				}
				i++
				lastEnd = i
			}
		}
		// End of input: emit the trailing statement if it had significant content.
		if start >= 0 {
			yield(StatementSpan{Text: sql[start:lastEnd], Offset: start})
		}
	}
}

// skipEscapeString returns the index just past the closing quote of an `E'…'` body starting at b[i]
// (past the end of b when it is unterminated).
func skipEscapeString(b []byte, i int) int {
	for i < len(b) {
		switch {
		case b[i] == '\\':
			i += 2
		case b[i] == '\'' && i+1 < len(b) && b[i+1] == '\'':
			i += 2
		case b[i] == '\'':
			return i + 1
		default:
			i++
		}
	}
	return i
}

// dollarTagLen returns the total length of a dollar-quote opening delimiter `$tag$` at b[i] (where
// b[i] == '$'), including both `$`; 0 if b[i] does not open one. A tag is empty (`$$`) or
// [A-Za-z_][A-Za-z0-9_]* (PG); a `$` followed by a digit (`$1`) or with no terminating `$` is not a
// dollar-quote opener.
func dollarTagLen(b []byte, i int) int {
	j := i + 1
	if j < len(b) && b[j] == '$' {
		return 2 // empty tag: `$$`
	}
	if j >= len(b) || !(isTagAlpha(b[j]) || b[j] == '_') {
		return 0
	}
	j++
	for j < len(b) && (isTagAlpha(b[j]) || isTagDigit(b[j]) || b[j] == '_') {
		j++
	}
	if j < len(b) && b[j] == '$' {
		return j + 1 - i
	}
	return 0
}

func isTagAlpha(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
func isTagDigit(c byte) bool { return c >= '0' && c <= '9' }

// ScriptSummary is the result of [Database.ExecuteScript] and [Session.ExecuteScript]. It holds
// only totals; the rows the script's queries return are discarded.
type ScriptSummary struct {
	// StatementsRun is the number of statements that ran.
	StatementsRun int64
	// RowsAffectedTotal is the total number of rows affected by the script's INSERT, UPDATE,
	// DELETE and MERGE statements. Queries and DDL add nothing.
	RowsAffectedTotal int64
	// Cost is the total execution cost of the script's statements.
	Cost int64
}

// ExecuteScript runs a multi-statement sql SCRIPT on the default session (spec/design/session.md
// §4.2): split it, run each statement in order, DISCARD the result rows (keeping only counts), and
// return the O(1) ScriptSummary. The dominant migration/import path — "run this script; I only
// care that it succeeded."
//
//   - Idle at entry  ⇒ the whole run is one implicit transaction, all-or-nothing: a statement error
//     rolls the wrapper back (nothing is committed) and returns that error.
//   - Open at entry  ⇒ the run joins that transaction (no wrapper, no auto-commit); a mid-run error
//     leaves the block Failed for the caller to roll back.
//   - In-script transaction control (BEGIN/COMMIT/ROLLBACK) is 0A000 — the implicit wrapper owns the
//     boundary (partitioning is deferred, session.md §11). A host that needs self-managed
//     transactions writes its own SplitStatements loop instead.
func (db *engine) ExecuteScript(sql string) (ScriptSummary, error) {
	ownsWrapper := !db.InTransaction()
	if ownsWrapper {
		// The implicit wrapper honors the handle's read-only mode (modeSet=false ⇒ READ ONLY on a
		// read-only handle — a write inside is 25006, exactly like autocommit).
		if _, err := db.beginTx(false, false); err != nil {
			return ScriptSummary{}, err
		}
	}
	summary, err := db.runScriptBody(sql)
	if err != nil {
		if ownsWrapper {
			_ = db.Rollback() // discard everything; surface the original error
		}
		return ScriptSummary{}, err
	}
	if ownsWrapper {
		if cerr := db.Commit(); cerr != nil { // publish the all-or-nothing run
			return ScriptSummary{}, cerr
		}
	}
	return summary, nil
}

// runScriptBody splits sql and runs each statement on the current transaction, accumulating the
// ScriptSummary. Separated so ExecuteScript's wrapper commit/rollback runs once on either path.
func (db *engine) runScriptBody(sql string) (ScriptSummary, error) {
	var summary ScriptSummary
	// The characters before the current statement, counted incrementally: a statement's error
	// position is shifted into the script's coordinates (spec/design/error-fields.md §10.1).
	counted, before := 0, int32(0)
	for span := range SplitStatements(sql) {
		if err := doneErr(db.session.cancel); err != nil {
			return ScriptSummary{}, err
		}
		before += charCount(sql[counted:span.Offset])
		counted = span.Offset
		ast, err := db.parse(span.Text)
		if err != nil {
			return ScriptSummary{}, shiftPosition(err, before)
		}
		// Transaction control inside a script is the v1 narrowing (session.md §4.2): the implicit
		// wrapper owns the boundary, so BEGIN/COMMIT/ROLLBACK is 0A000 (partitioning deferred).
		if ast.Begin != nil || ast.Commit != nil || ast.Rollback != nil || ast.Savepoint != nil {
			return ScriptSummary{}, newError(FeatureNotSupported,
				"transaction control (BEGIN/COMMIT/ROLLBACK) is not supported inside execute_script; "+
					"use SplitStatements to run a self-managed multi-statement transaction")
		}
		out, err := db.ExecuteStmtParams(ast, nil)
		if err != nil {
			return ScriptSummary{}, shiftPosition(err, before)
		}
		summary.StatementsRun++
		if out.HasRowsAffected {
			summary.RowsAffectedTotal += out.RowsAffected
		}
		summary.Cost += out.Cost
	}
	return summary, nil
}
