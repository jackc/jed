import { type EnvironmentBuilder, intValue } from "jed-ts/extension";
export function configure(builder: EnvironmentBuilder) {
  builder.registerFunction({
    name: "demo",
    argTypes: [],
    result: "i64",
    volatility: "immutable",
    kernel: () => intValue(42n),
  });
}
