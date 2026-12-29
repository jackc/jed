// Check the installed package, including entry points that are worker-only in production.
import assert from "node:assert/strict";
const values = `Decimal EngineError intValue nullValue boolValue textValue bpcharValue decimalValue
float64Value float32Value byteaValue uuidValue timestampValue timestamptzValue intervalValue
dateValue timeValue jsonValue jsonbValue jsonPathValue compositeValue arrayValue arrayValueWithShape
emptyArray emptyRangeValue rangeValue render hostBoolValue hostDecimal hostDecimalValue hostFloat
hostFloatValue hostIntValue hostInterval hostIntervalValue hostJsonb hostJsonbValue hostValue`;
const app = `${values} Database Session PreparedStatement Transaction Rows TransportError json splitStatements
DEFAULT_FLUSH_INTERVAL_MS IntegrityKind IntegritySkipReason createMemoryDatabase createDatabase
openDatabase deserializeDatabase`;
const entries = {
  "jed-ts": app + " openRemoteDatabase",
  "jed-ts/browser": app,
  "jed-ts/browser/worker": "startDatabaseWorker",
  "jed-ts/extension": `${values} SessionKey TypeInfo HostLaneError engineKernels engineCodecs
  kernelClass kernelComposite kernelDomain kernelEnum kernelType`,
  "jed-ts/hostext/inet": "INET_COMPONENT_ID registerInet",
  "jed-ts/hostext/layouts": "LAYOUTS_COMPONENT_ID LAYOUTS_KERNEL_PREFIX registerLayouts",
  "jed-ts/hostext/tiers": "TIERS_EARLY TIERS_LATE registerTiers",
};
for (const [name, expected] of Object.entries(entries)) {
  assert.deepEqual(Object.keys(await import(name)).sort(), expected.split(/\s+/).sort(), name);
}
await assert.rejects(import("jed-ts/internal"), { code: "ERR_PACKAGE_PATH_NOT_EXPORTED" });
