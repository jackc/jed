-- | The shared logical size of a value (spec/design/memory.md §3, spec/cost/memory_sizes.toml):
-- the query-memory account's measure and the sort_key / hash_key charge basis.
module Jed.Payload
  ( payload
  , valueBytes
  , rowBytes
  , rowBytesMasked
  , keyBytes
  , entryBytes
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
  DEnum l _ -> fromIntegral (utf8Length l)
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

-- | A pre-projection row under the plan's touched mask (memory.md §3): an untouched slot is a bare
-- VALUE (and is never decoded to measure it).
rowBytesMasked :: [Bool] -> [Value] -> Int64
rowBytesMasked mask vs = memoryRow + sum [if t then valueBytes v else memoryValue | (t, v) <- zip (mask ++ repeat True) vs]

keyBytes :: [Value] -> Int64
keyBytes = sum . map valueBytes

-- | One hash / dedup / group entry (memory.md §6.1).
entryBytes :: [Value] -> Int64
entryBytes vs = memoryEntry + keyBytes vs
