package org.jed;

import java.util.List;

/** Findings and uncovered objects, in the order defined by integrity-check.md §4. */
public record IntegrityReport(List<Finding> findings, boolean truncated, List<Skip> skipped, long pages, long rows) {
    public IntegrityReport { findings = List.copyOf(findings); skipped = List.copyOf(skipped); }
    public boolean ok() { return findings.isEmpty() && !truncated; }
    public record Finding(String kind, String database, String object, Long page, byte[] key, String detail) {
        public Finding { if (key != null) key = key.clone(); }
        @Override public byte[] key() { return key == null ? null : key.clone(); }
    }
    public record Skip(String object, String reason) {}
}
