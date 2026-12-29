export { Decimal } from "../decimal.ts";
export {
  intValue,
  nullValue,
  boolValue,
  textValue,
  bpcharValue,
  decimalValue,
  float64Value,
  float32Value,
  byteaValue,
  uuidValue,
  timestampValue,
  timestamptzValue,
  intervalValue,
  dateValue,
  timeValue,
  jsonValue,
  jsonbValue,
  jsonPathValue,
  compositeValue,
  arrayValue,
  arrayValueWithShape,
  emptyArray,
  emptyRangeValue,
  rangeValue,
  render,
  type Value,
  type ArrayShape,
} from "../value.ts";
import { EngineError as InternalError, type SqlState } from "../errors.ts";
export type { SqlState, SqlStateCode } from "../sqlstate.ts";
/** SQL errors expose the registered SQLSTATE and applicable diagnostic fields. */
export type EngineError = Error &
  Readonly<
    Pick<
      InternalError,
      | "code"
      | "state"
      | "constraintName"
      | "tableName"
      | "databaseName"
      | "columnName"
      | "dataTypeName"
      | "detail"
      | "position"
      | "hint"
    >
  >;
export const EngineError: { new (state: SqlState, message: string): EngineError } = InternalError;
