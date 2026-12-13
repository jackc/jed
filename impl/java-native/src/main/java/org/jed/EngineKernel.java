package org.jed;

import java.util.List;

/** The same physical kernel serves SQL definitions and host registrations (D2). */
record EngineKernel(KernelCatalog.Fact fact, SqlType result) implements HostFunction.BatchKernel {
    private static SqlType physical(SqlType type) {
        if (!type.isHost()) return type;
        return switch (HostTypes.layoutKind(type)) {
            case I16 -> SqlType.I16;
            case I32 -> SqlType.I32;
            case I64 -> SqlType.I64;
            case BOOLEAN -> SqlType.BOOLEAN;
            default -> throw new SqlException("0A000", "unsupported kernel layout " + type.hostStorageClass());
        };
    }

    static ScalarPlan.Expression input(ScalarPlan.Expression arg) {
        if (!arg.type().isHost()) return arg;
        SqlType type = physical(arg.type());
        return new ScalarPlan.Expression(type, meter -> {
            SqlValue value = arg.run(meter);
            if (value.isNull()) return SqlValue.nullValue(type);
            return type == SqlType.BOOLEAN ? SqlValue.ofBoolean(value.hostBool()) : SqlValue.ofInteger(type, value.hostInt());
        }, arg.constant(), arg.collation());
    }

    static ScalarPlan.Expression bind(KernelCatalog.Fact fact, List<ScalarPlan.Expression> args, SqlType result) {
        var inputs = args.stream().map(EngineKernel::input).toList();
        var body = new ScalarPlan.Resolver(new SqlValue[0]).kernel(fact, inputs, physical(result));
        if (!result.isHost() && result.equals(body.type())) return body;
        return new ScalarPlan.Expression(result, meter -> {
            try {
                SqlValue value = body.run(meter);
                if (value.isNull()) return SqlValue.nullValue(result);
                if (!result.isHost()) return SqlCasts.cast(value, result, meter);
                return result.hostStorageClass().isBool() ? result.hostType().boolValue(value.asBoolean())
                    : result.hostType().intValue(value.asInteger());
            } catch (SqlException failure) {
                if (result.isHost() && failure.sqlState().equals("22003"))
                    throw new SqlException("22003", "value out of range for type " + result);
                throw failure;
            }
        }, body.constant(), body.collation());
    }

    @Override public void apply(List<List<SqlValue>> columns, List<SqlValue> output) {
        throw new SqlException("38004", "engine kernel requires a bound call");
    }
}
