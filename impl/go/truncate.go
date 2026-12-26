package jed

import (
	"fmt"
	"slices"
	"sort"
)

// TRUNCATE (spec/design/grammar.md §65): resolve every name, complete the list with CASCADE or check
// it against foreign keys, then empty the tables. Every check precedes the first change.

// truncateStmt is `TRUNCATE [TABLE] [ONLY] name [*] [, …] [RESTART IDENTITY | CONTINUE IDENTITY]
// [CASCADE | RESTRICT]`.
type truncateStmt struct {
	Targets         []truncateTarget
	RestartIdentity bool
	Cascade         bool
}

// truncateTarget is one written table name.
type truncateTarget struct {
	Name string
	// Pos is the name's character position — the database qualifier's for `db.t`.
	Pos srcPos
	// DB is the optional database qualifier. Nil = implicit scope.
	DB *string
}

// parseTruncate parses a TRUNCATE. None of its words is reserved: TABLE and ONLY are keywords only
// when a name follows.
func (p *parser) parseTruncate() (*truncateStmt, error) {
	p.advance() // TRUNCATE
	word := func(w string) bool { return p.peekKeyword() == w && isIdentKind(p.peekKindAt(1)) }
	if word("table") {
		p.advance()
	}
	t := &truncateStmt{}
	for {
		if word("only") {
			p.advance()
		}
		pos := p.here()
		db, name, err := p.parseQualifiedTableName()
		if err != nil {
			return nil, err
		}
		t.Targets = append(t.Targets, truncateTarget{Name: name, Pos: pos, DB: db})
		if p.peek().Kind == tokStar {
			p.advance()
		}
		if p.peek().Kind != tokComma {
			break
		}
		p.advance()
	}
	if k := p.peekKeyword(); k == "restart" || k == "continue" {
		p.advance()
		if err := p.expectKeyword("identity"); err != nil {
			return nil, err
		}
		t.RestartIdentity = k == "restart"
	}
	if k := p.peekKeyword(); k == "cascade" || k == "restrict" {
		p.advance()
		t.Cascade = k == "cascade"
	}
	return t, nil
}

// truncateSet is the tables a TRUNCATE empties in one database, in name byte order.
type truncateSet struct {
	scope  string
	tables []string
}

// blockingForeignKey is the first foreign key that keeps the statement from emptying sets, as the
// error naming its two tables: the targets in the order written, then the tables outside the list that
// reference one by name bytes (error-fields.md §9.2, §11.9). nil when there is none.
func (db *engine) blockingForeignKey(t *truncateStmt, sets []truncateSet) error {
	for i := range t.Targets {
		target := &t.Targets[i]
		scope := db.truncateDatabase(target)
		listed := map[string]bool{}
		for _, set := range sets {
			if set.scope == scope {
				for _, name := range set.tables {
					listed[name] = true
				}
			}
		}
		for _, d := range db.snapForScope(scope).foreignKeyDependentsExcluding(listed) {
			if d.droppedName == target.Name {
				return newError(FeatureNotSupported, "cannot truncate a table referenced in a foreign key constraint").
					withDetail(fmt.Sprintf("Table \"%s\" references \"%s\".", d.refTableName, d.droppedName)).
					withHint(fmt.Sprintf("Truncate table \"%s\" at the same time, or use TRUNCATE ... CASCADE.", d.refTableName))
			}
		}
	}
	return nil
}

// truncateDatabase is the database a target names: its qualifier, else `temp` when the session has a
// temporary relation of that name, else `main` (temp-tables.md §3).
func (db *engine) truncateDatabase(t *truncateTarget) string {
	if t.DB != nil {
		return *t.DB
	}
	temp := db.tempSnap()
	_, isTable := temp.table(t.Name)
	_, _, isIndex := temp.findIndex(t.Name)
	if isTable || isIndex || temp.view(t.Name) != nil || temp.sequence(t.Name) != nil {
		return "temp"
	}
	return "main"
}

// truncateSets resolves the targets and, under CASCADE, adds every table referencing one of them,
// transitively. A foreign key never crosses databases, so each database has its own closure. The sets
// are in order of first mention.
func (db *engine) truncateSets(t *truncateStmt) ([]truncateSet, error) {
	var scopes []string
	listed := map[string]map[string]bool{}
	for i := range t.Targets {
		target := &t.Targets[i]
		notTable := newError(WrongObjectType, fmt.Sprintf("\"%s\" is not a table", target.Name))
		if isCatalogRelName(target.Name) {
			return nil, notTable
		}
		if err := db.checkAttachmentWritable(target.DB); err != nil {
			return nil, err
		}
		scope := db.truncateDatabase(target)
		if snap := db.snapForScope(scope); snap != nil {
			_, _, isIndex := snap.findIndex(target.Name)
			// A materialized view's rows live in a table of its own name.
			if isIndex || snap.view(target.Name) != nil || snap.sequence(target.Name) != nil {
				return nil, notTable
			}
		}
		if err := db.checkTableQualifier(target.DB, target.Name); err != nil {
			return nil, atTarget(err, target.Pos)
		}
		if _, ok := db.snapForScope(scope).table(target.Name); !ok {
			return nil, newError(UndefinedTable, "table does not exist: "+target.Name).withPosition(int32(target.Pos))
		}
		if listed[scope] == nil {
			scopes = append(scopes, scope)
			listed[scope] = map[string]bool{}
		}
		listed[scope][target.Name] = true
	}
	sets := make([]truncateSet, len(scopes))
	for i, scope := range scopes {
		names := listed[scope]
		if t.Cascade {
			snap := db.snapForScope(scope)
			for deps := snap.foreignKeyDependentsExcluding(names); len(deps) > 0; deps = snap.foreignKeyDependentsExcluding(names) {
				for _, d := range deps {
					names[d.refTableKey] = true
				}
			}
		}
		set := truncateSet{scope: scope}
		for name := range names {
			set.tables = append(set.tables, name)
		}
		sort.Strings(set.tables)
		sets[i] = set
	}
	return sets, nil
}

func (db *engine) executeTruncate(t *truncateStmt) (outcome, error) {
	sets, err := db.truncateSets(t)
	if err != nil {
		return outcome{}, err
	}
	if err := db.blockingForeignKey(t, sets); err != nil {
		return outcome{}, err
	}
	for _, set := range sets {
		scope := set.scope
		for _, name := range set.tables {
			snap := db.writeRelationSnap(&scope, name)
			table, _ := snap.table(name)
			if snap.truncateTable(table) {
				db.markEstimatorMutation(&scope, name)
			}
			if !t.RestartIdentity {
				continue
			}
			for _, key := range snap.sequencesOwnedBy(name) {
				def := *snap.sequence(key)
				def.LastValue, def.IsCalled = def.Start, false
				snap.putSequence(&def)
			}
		}
	}
	return outcome{Kind: outcomeStatement, Cost: 0}, nil
}

// collectTruncatePrivs adds DELETE on every table a TRUNCATE empties, one CASCADE added included
// (session.md §5.3). A target that does not resolve to a table contributes its own name alone; its
// error is execution's.
func (db *engine) collectTruncatePrivs(t *truncateStmt, req *privReq) {
	var named []string
	for i := range t.Targets {
		named = append(named, t.Targets[i].Name)
		req.needTable(t.Targets[i].Name, PrivDelete)
	}
	if !t.Cascade {
		return
	}
	sets, err := db.truncateSets(t)
	if err != nil {
		return
	}
	for _, set := range sets {
		for _, name := range set.tables {
			if !slices.Contains(named, name) {
				req.needTable(name, PrivDelete)
			}
		}
	}
}
