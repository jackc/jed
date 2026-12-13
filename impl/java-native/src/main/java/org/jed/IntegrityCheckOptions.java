package org.jed;

/** Host-only storage checks. A zero maximum permits all findings. */
public record IntegrityCheckOptions(Level level, boolean constraints, int maxFindings) {
    public enum Level { QUICK, FULL }
    public IntegrityCheckOptions { java.util.Objects.requireNonNull(level); if (maxFindings < 0) throw new IllegalArgumentException("negative maximum"); }
    public IntegrityCheckOptions() { this(Level.FULL, false, 100); }
}
