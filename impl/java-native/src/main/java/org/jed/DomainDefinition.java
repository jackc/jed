package org.jed;

import java.util.List;

/**
 * A domain's catalog definition (domain.md §1, §7). {@code base} is the declared base as a use: the
 * erased base type carrying the base domain's annotation (a domain over a domain) or an annotated
 * array element ({@code d AS e[]}). Checks are in ascending byte order of their names.
 */
record DomainDefinition(String name, SqlType base, String notNullName, SqlParser.StoredExpression defaultValue, String collation, List<Check> checks) {
    record Check(String name, boolean notValid, SqlParser.StoredExpression expression) { }
    DomainDefinition { checks = checks.stream().sorted((a, b) -> SqlText.compare(a.name(), b.name())).toList(); }
    /** The type of a Direct use of this domain. */
    SqlType use() { return base.withDomain(name); }
    /** The base domain's name when this domain's base is another domain, else null. */
    String baseDomain() { return base.domain(); }
}
