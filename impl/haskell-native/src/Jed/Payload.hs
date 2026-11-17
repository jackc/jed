-- | The shared logical size of a value (spec/design/memory.md §3, spec/cost/memory_sizes.toml):
-- the query-memory account's measure and the sort_key / hash_key charge basis.
module Jed.Payload
  ( payload
  , valueBytes
  , rowBytes
  ) where

import qualified Data.ByteString as B
import Data.Int (Int64)
import Jed.Decimal
import Jed.Gen.Costs
import Jed.JsonTypes
import Jed.Types
import Jed.Utf8 (utf8Length)
import Jed.Value

payload :: Value -> Int64
payload v = case vDatum v of
  DNull -> 0
  DText s -> fromIntegral (utf8Length s)
  DJson s -> fromIntegral (utf8Length s)
  DJsonpath p -> fromIntegral (utf8Length (jpCanonical p))
  DBytes b -> fromIntegral (B.length b)
  DDec d -> if decIsZero d then 0 else memoryDecimalGroup * ((fromIntegral (decPrecision d) + 3) `div` 4)
  DJsonb j -> jsonMemory j - memoryValue
  DRange r -> maybe 0 valueBytes (rgLower r) + maybe 0 valueBytes (rgUpper r)
  DRow fs -> sum (map valueBytes fs)
  DArray a -> memoryArrayDim * fromIntegral (length (arrDims a)) + sum (map valueBytes (arrElems a))
  _ -> 0

valueBytes :: Value -> Int64
valueBytes v = memoryValue + payload v

rowBytes :: [Value] -> Int64
rowBytes vs = memoryRow + sum (map valueBytes vs)

jsonMemory :: Json -> Int64
jsonMemory j = memoryValue + case j of
  JNull -> 0
  JBool _ -> 0
  JNumber d -> payload (vDec d)
  JString s -> fromIntegral (utf8Length s)
  JArray xs -> sum (map jsonMemory xs)
  JObject ms -> sum [fromIntegral (utf8Length k) + jsonMemory x | (k, x) <- ms]

_unused :: SqlType
_unused = tText
