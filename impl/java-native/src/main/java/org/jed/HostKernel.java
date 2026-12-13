package org.jed;

import java.util.ArrayList;
import java.util.List;
import java.util.Objects;

/** A named callback whose declared contract is checked when binding LANGUAGE internal. */
public record HostKernel(String name, HostFunction.Volatility volatility, boolean strict, boolean traps, long cost,
                         Contract contract, Body body, boolean keepsInputs) {
    public HostKernel(String name, HostFunction.Volatility volatility, boolean strict, boolean traps, long cost, Contract contract, Body body) {
        this(name, volatility, strict, traps, cost, contract, body, false);
    }
    @FunctionalInterface public interface Contract { boolean accepts(List<SqlType> arguments, SqlType result); }
    @FunctionalInterface public interface Body { SqlValue call(List<SqlValue> arguments, SqlType result); }
    public HostKernel {
        Objects.requireNonNull(name); Objects.requireNonNull(volatility); Objects.requireNonNull(contract); Objects.requireNonNull(body);
        if (name.isEmpty() || cost < 0) throw new SqlException("22023", "invalid kernel registration");
    }
    KernelCatalog.Fact fact() {
        return new KernelCatalog.Fact(name, "", "scalar", true, volatility.name().toLowerCase(java.util.Locale.ROOT),
            strict, traps, keepsInputs, List.of(), new KernelCatalog.Slot(false, List.of()));
    }
    void validate(RoutineCatalog.Function fn, ScalarPlan.Resolver resolver) {
        var args = fn.parameters().stream().map(p -> SqlFunctions.type(p.type(), resolver)).toList();
        if (fn.returns() != 0 || !contract.accepts(args, SqlFunctions.type(fn.result(), resolver)))
            throw new SqlException("22023", "incompatible kernel signature: " + name);
    }
    ScalarPlan.Expression bind(List<ScalarPlan.Expression> args, SqlType result) {
        return new ScalarPlan.Expression(result, meter -> {
            meter.charge(cost); meter.guard();
            var values = new ArrayList<SqlValue>(args.size()); boolean anyNull = false;
            for (var input : args) {
                var value = input.run(meter); values.add(value); anyNull |= value.isNull();
            }
            if (strict && anyNull) return SqlValue.nullValue(result);
            try {
                SqlValue value = body.call(List.copyOf(values), result);
                if (value == null || !value.type().equals(result)) throw new SqlException("22000", "wrong kernel result type");
                return value;
            } catch (SqlException e) { throw e; }
            catch (RuntimeException failure) { throw new SqlException("38000", "host kernel " + name + " failed"); }
        }, volatility == HostFunction.Volatility.IMMUTABLE && args.stream().allMatch(ScalarPlan.Expression::constant));
    }
}
