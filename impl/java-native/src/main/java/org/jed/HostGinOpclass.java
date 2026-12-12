package org.jed;

import java.util.List;
import java.util.Objects;

/** Term extraction for a scalar host GIN class (host-types.md §7.4). */
public record HostGinOpclass(String name, List<Operator> operators, ExtractValue extractValue, ExtractQuery extractQuery) {
    public record Operator(String symbol, String right) {}
    public enum Mode { ANY, ALL, EVERYTHING }
    public record Query(List<byte[]> terms, Mode mode) {
        public Query { terms = List.copyOf(terms); Objects.requireNonNull(mode); }
    }
    @FunctionalInterface public interface ExtractValue { List<byte[]> terms(byte[] body); }
    @FunctionalInterface public interface ExtractQuery { Query query(String symbol, SqlValue value); }
    public HostGinOpclass {
        if (name == null || name.isEmpty()) throw new SqlException("42602", "empty GIN operator class name");
        operators = List.copyOf(operators);
        if (extractValue == null || extractQuery == null) throw new SqlException("22023", "GIN requires value and query extraction");
    }
}
