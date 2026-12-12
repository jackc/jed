namespace Jed.HostExtensions;

/// <summary>Component ordering test extension (host-types.md §11.2).</summary>
public static class Tiers
{
    public static DatabaseEnvironmentBuilder Register(DatabaseEnvironmentBuilder builder)
    {
        void Tag(string name, string tier, params SqlType[] arguments)
        {
            var tag = SqlValue.Text(tier + " " + string.Join(",", arguments.Select(type => type.Name())));
            builder.RegisterFunction(new HostFunction(name, arguments, SqlType.Text, _ => tag)
            { Volatility = FunctionVolatility.Immutable, Strict = false, CrossCoreDeterministic = true });
        }
        builder.Component("jed.example/tiers-early", scope =>
        {
            Tag("tier_pick", "early", SqlType.I64);
            Tag("tier_exact", "early", SqlType.I64);
            Tag("tier_amb", "early", SqlType.I32);
            Tag("tier_amb", "early", SqlType.I64);
            Tag("tier_tie", "early", SqlType.I32, SqlType.I64);
            Tag("tier_lr", "early", SqlType.I32, SqlType.I64);
            scope.RegisterOperator("<~>", "tier_lr", "i32", "i64");
        });
        return builder.Component("jed.example/tiers-late", scope =>
        {
            Tag("tier_pick", "late", SqlType.Text);
            Tag("tier_exact", "late", SqlType.I32);
            Tag("tier_amb", "late", SqlType.Text);
            Tag("tier_tie", "late", SqlType.I64, SqlType.I32);
            Tag("tier_rl", "late", SqlType.I64, SqlType.I32);
            scope.RegisterOperator("<~>", "tier_rl", "i64", "i32");
        });
    }
}
