-- | Typed SQL values. NULL is explicit and keeps its type (spec/design/types.md).
module Jed.Value
  ( Value (..)
  , Datum (..)
  , Interval (..)
  , SqlArr (..)
  , SqlRange (..)
  , nullOf
  , unboundParam
  , isUnboundParam
  , isNull
  , vBool
  , vInt
  , vInt64
  , vText
  , vDec
  , vFloat
  , vBytes
  , vDate
  , vTs
  , vInterval
  , vUuid
  , vJsonb
  , vJson
  , vArray
  , vRow
  , boolOf
  , intOf
  , textOf
  , stripPad
  , cmpText
  , decOf
  , floatOf
  , arrOf
  , rowOf
  , relabel
  , arrayEmpty
  , arrayVector
  , intervalSpan
  , hostLaneValue
  , hostValueLane
  , hostInput
  , hostOutput
  , hostCheck
  ) where

import qualified Data.ByteString as B
import Data.Int (Int64)
import Data.Word (Word64)
import Jed.Decimal
import Jed.JsonTypes
import Jed.Types

-- | Calendar months, calendar days and an independent microsecond duration.
data Interval = Interval {ivMonths :: !Int, ivDays :: !Int, ivMicros :: !Int64}
  deriving (Show)

-- | The canonical 128-bit span ((months*30 + days) * 86_400_000_000 + micros) — equality and order.
intervalSpan :: Interval -> Integer
intervalSpan (Interval m d u) = (toInteger m * 30 + toInteger d) * 86400000000 + toInteger u

instance Eq Interval where
  a == b = intervalSpan a == intervalSpan b

instance Ord Interval where
  compare a b = compare (intervalSpan a) (intervalSpan b)

-- | Rectangular row-major array; dimensions belong to the value, not the type.
data SqlArr = SqlArr {arrDims :: [Int], arrLower :: [Int], arrElems :: [Value]}
  deriving (Show)

-- | Canonical range; Nothing endpoints are unbounded.
data SqlRange = SqlRange
  { rgEmpty :: !Bool
  , rgLower :: Maybe Value
  , rgUpper :: Maybe Value
  , rgLowerInc :: !Bool
  , rgUpperInc :: !Bool
  }
  deriving (Show)

data Datum
  = DNull
  | DBool !Bool
  | DInt !Int64 -- ^ i16/i32/i64
  | DFloat !Double -- ^ f32 values are kept already narrowed
  | DText String
  | DDec !Decimal
  | DBytes !B.ByteString
  | DUuid !Word64 !Word64
  | DDate !Int -- ^ days since 1970-01-01 (i32 range incl. ±infinity sentinels)
  | DTs !Int64 -- ^ microseconds since 1970-01-01 (timestamp/timestamptz)
  | DInterval !Interval
  | DJson String -- ^ json keeps its text
  | DJsonb Json
  | DJsonpath JsonPath
  | DArray SqlArr
  | DRange SqlRange
  | DRow [Value]
  | DEnum String String -- ^ an enum value: (label, sort key) (enum.md §3)
  | DRawKey !B.ByteString -- ^ a key component already in key form (a collated text's sort key)
  deriving (Show)

data Value = Value {vType :: SqlType, vDatum :: Datum}
  deriving (Show)

nullOf :: SqlType -> Value
nullOf t = Value t DNull

-- | EXPLAIN's probe padding for a parameter given no value (estimator.md §6.1): planned unbound,
-- unlike a parameter bound to NULL.
unboundParam :: Value
unboundParam = nullOf tUnknown {tPrecision = -99}

isUnboundParam :: Value -> Bool
isUnboundParam v = isNull v && tKind (vType v) == KUnknown && tPrecision (vType v) == -99

isNull :: Value -> Bool
isNull v = case vDatum v of DNull -> True; _ -> False

vBool :: Bool -> Value
vBool b = Value tBool (DBool b)

vInt :: SqlType -> Int64 -> Value
vInt t n = Value t (DInt n)

vInt64 :: Int64 -> Value
vInt64 = vInt tI64

vText :: String -> Value
vText s = Value tText (DText s)

vDec :: Decimal -> Value
vDec d = Value tDecimal (DDec d)

vFloat :: SqlType -> Double -> Value
vFloat t d = Value t (DFloat d)

vBytes :: B.ByteString -> Value
vBytes b = Value tBytea (DBytes b)

vDate :: Int -> Value
vDate d = Value tDate (DDate d)

vTs :: SqlType -> Int64 -> Value
vTs t u = Value t (DTs u)

vInterval :: Interval -> Value
vInterval i = Value tInterval (DInterval i)

vUuid :: Word64 -> Word64 -> Value
vUuid h l = Value tUuid (DUuid h l)

vJsonb :: Json -> Value
vJsonb j = Value tJsonb (DJsonb j)

vJson :: String -> Value
vJson s = Value tJson (DJson s)

vArray :: SqlType -> SqlArr -> Value
vArray t a = Value t (DArray a)

vRow :: SqlType -> [Value] -> Value
vRow t fs = Value t (DRow fs)

boolOf :: Value -> Bool
boolOf v = case vDatum v of DBool b -> b; _ -> False

intOf :: Value -> Int64
intOf v = case vDatum v of DInt n -> n; _ -> 0

-- | A bpchar's comparison form: trailing U+0020 spaces removed (bpchar.md §2).
stripPad :: String -> String
stripPad = reverse . dropWhile (== ' ') . reverse

-- | A text-family value's comparison text (a bpchar stripped).
cmpText :: Value -> String
cmpText v = if tKind (vType v) == KBpchar then stripPad (textOf v) else textOf v

textOf :: Value -> String
textOf v = case vDatum v of DText s -> s; _ -> ""

decOf :: Value -> Decimal
decOf v = case vDatum v of
  DDec d -> d
  DInt n -> decFromInteger (toInteger n)
  _ -> decZero 0

floatOf :: Value -> Double
floatOf v = case vDatum v of DFloat d -> d; _ -> 0

arrOf :: Value -> SqlArr
arrOf v = case vDatum v of DArray a -> a; _ -> arrayEmpty

rowOf :: Value -> [Value]
rowOf v = case vDatum v of DRow fs -> fs; _ -> []

relabel :: SqlType -> Value -> Value
relabel t v = v {vType = t}

arrayEmpty :: SqlArr
arrayEmpty = SqlArr [] [] []

arrayVector :: [Value] -> SqlArr
arrayVector [] = arrayEmpty
arrayVector xs = SqlArr [length xs] [1] xs

-- Host lane values (host-types.md §2.1) ----------------------------------------------------------

-- | A lane value as a value of the host type, with the class checks: an integer outside the class
-- range is 22003, a bytes(n) value of another length or a value of another class's form 22000.
hostLaneValue :: SqlType -> HostLane -> Either (String, String) Value
hostLaneValue t lane = case (cls, lane) of
  (HcVarbytes, LBytes b) -> Right (Value t (DBytes b))
  (HcBytes n, LBytes b)
    | B.length b == n -> Right (Value t (DBytes b))
    | otherwise -> Left ("22000", "a value of host type " ++ name ++ " must be " ++ show n ++ " bytes, not " ++ show (B.length b))
  (HcBool, LBool b) -> Right (Value t (DBool b))
  (HcBool, _) -> Left ("22000", "a value of host type " ++ name ++ " must be built from a boolean")
  (HcVarbytes, _) -> Left ("22000", "a value of host type " ++ name ++ " must be built from bytes")
  (HcBytes _, _) -> Left ("22000", "a value of host type " ++ name ++ " must be built from bytes")
  (c, LInt n)
    | n < lo c || n > hi c -> Left ("22003", "value out of range for type " ++ name)
    | otherwise -> Right (Value t (DInt (fromInteger n)))
  (_, _) -> Left ("22000", "a value of host type " ++ name ++ " must be built from an integer")
  where
    cls = maybe HcVarbytes hiClass (tHost t)
    name = maybe "" id (tName t)
    lo c = case c of
      HcInt16 -> -32768
      HcInt32 -> -2147483648
      _ -> -9223372036854775808
    hi c = case c of
      HcInt16 -> 32767
      HcInt32 -> 2147483647
      _ -> 9223372036854775807

-- | A host value's lane value.
hostValueLane :: Value -> HostLane
hostValueLane v = case vDatum v of
  DInt n -> LInt (toInteger n)
  DBool b -> LBool b
  DBytes b -> LBytes b
  _ -> LBytes B.empty

-- | A host type's input (text → value, with the class checks).
hostInput :: SqlType -> String -> Either (String, String) Value
hostInput t text = case tHost t of
  Just h -> hiInput h text >>= hostLaneValue t
  Nothing -> Left ("42804", "not a host type")

-- | A host value's output text.
hostOutput :: Value -> String
hostOutput v = maybe "" (\h -> hiOutput h (hostValueLane v)) (tHost (vType v))

-- | A value entering the engine as the host type (a kernel's or cast function's result): the class
-- checks of 'hostLaneValue'.
hostCheck :: Value -> Either (String, String) Value
hostCheck v
  | isNull v || tKind (vType v) /= KHost = Right v
  | otherwise = hostLaneValue (vType v) (hostValueLane v)

