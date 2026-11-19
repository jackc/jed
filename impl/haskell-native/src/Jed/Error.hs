-- | Structured SQL errors. Matching is on the SQLSTATE code, never on the prose
-- (spec/design/conformance.md §2); message text is informational.
module Jed.Error
  ( SqlError (..)
  , sqlError
  , syntaxError
  , typeMismatch
  , overflow
  , divisionByZero
  , undefinedColumn
  , undefinedTable
  , undefinedFunction
  , undefinedObject
  , featureNotSupported
  , invalidText
  , unparsedError
  , Result
  ) where

import Control.Exception (Exception)

data SqlError = SqlError
  { errCode :: !String
  , errMessage :: String
  , errCost :: !Integer -- ^ cost accrued by the failed statement (cost.md §6.2)
  }

instance Show SqlError where
  show e = errCode e ++ ": " ++ errMessage e

instance Exception SqlError

type Result = Either SqlError

sqlError :: String -> String -> SqlError
sqlError c m = SqlError c m 0

syntaxError, typeMismatch, overflow, undefinedColumn, undefinedTable, undefinedFunction,
  undefinedObject, featureNotSupported, invalidText :: String -> SqlError
syntaxError = sqlError "42601"
typeMismatch = sqlError "42804"
overflow = sqlError "22003"
undefinedColumn = sqlError "42703"
undefinedTable = sqlError "42P01"
undefinedFunction = sqlError "42883"
undefinedObject = sqlError "42704"
featureNotSupported = sqlError "0A000"
invalidText = sqlError "22P02"

divisionByZero :: SqlError
divisionByZero = sqlError "22012" "division by zero"

-- | XX003 unparsable_stored_definition (unparsable-definitions.md §5): `detail` names the object.
unparsedError :: String -> SqlError
unparsedError detail = sqlError "XX003" ("stored definition does not parse in this version of jed: " ++ detail)
