// Preserve the core's representation for each setting. Host numbers must be exact.
const wide = [
  "maxCost",
  "lifetimeMaxCost",
  "maxScalarBytes",
  "maxQueryMemoryBytes",
  "maxStorageBytes",
] as const;
const sized = [
  "workMem",
  "maxSqlLength",
  "tempBuffers",
  "maxTempStorageBytes",
  "cacheBytes",
  "maxConnections",
  "lockTimeoutMs",
  "fileLockTimeoutMs",
  "idleInTransactionTimeoutMs",
  "idleSessionTimeoutMs",
  "yieldGraceMs",
  "shutdownGraceMs",
  "flushIntervalMs",
] as const;
export type Limits<T> = {
  [K in keyof T]: K extends (typeof wide)[number] | (typeof sized)[number] ? number | bigint : T[K];
};

export function normalizeLimits(options: object): Record<string, unknown> {
  const settings: Record<string, unknown> = { ...options };
  for (const key of [...wide, ...sized]) {
    const n = settings[key];
    if (n === undefined) continue;
    const bigint = wide.some((k) => k === key);
    if (typeof n !== "bigint" && !Number.isSafeInteger(n))
      throw new RangeError(key + " must be an exact integer");
    if (!bigint && !Number.isSafeInteger(Number(n)))
      throw new RangeError(key + " exceeds the safe integer range");
    settings[key] = bigint ? BigInt(n as number | bigint) : Number(n);
  }
  return settings;
}
