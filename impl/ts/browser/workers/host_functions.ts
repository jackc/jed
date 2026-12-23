// Application-owned registration code, using only the public worker entry point.
import {
  intValue,
  type EnvironmentBuilder,
  type HostFunctionSpec,
  SessionKey,
} from "jed-ts/browser/worker";

export async function configure(builder: EnvironmentBuilder): Promise<void> {
  // Registration genuinely suspends. Opening must await this before building the environment.
  await new Promise<void>((resolve) => setTimeout(resolve, 10));
  let calls = 0n;
  const add: HostFunctionSpec = {
    name: "app_add",
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx, [value]) => {
      if (value.kind !== "int") throw new Error("expected an integer argument");
      return intValue(value.int + 41n);
    },
  };
  builder.registerFunction(add);
  const tenant = new SessionKey<bigint>();
  builder.registerSessionBinding("app/tenant", tenant, (data) => {
    if (typeof data !== "bigint") throw new Error("expected a tenant ID");
    return data;
  });
  builder.registerFunction({
    name: "app_tenant",
    argTypes: [],
    result: "i64",
    volatility: "stable",
    kernel: (ctx) => intValue(tenant.get(ctx) ?? -1n),
  });
  const state = new SessionKey(() => ({ requests: 0n }));
  builder.registerFunction({
    name: "app_requests",
    argTypes: [],
    result: "i64",
    volatility: "volatile",
    kernel: (ctx) => intValue(++state.get(ctx)!.requests),
  });
  builder.registerFunction({
    name: "app_next",
    argTypes: [],
    result: "i64",
    kernel: () => intValue(++calls),
  });
}
