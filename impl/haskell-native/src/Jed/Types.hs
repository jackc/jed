-- | Immutable type descriptors (spec/design/types.md). Container types keep their declared types.
module Jed.Types
  ( Kind (..)
  , SqlType (..)
  , DomainDef (..)
  , stripDomain
  , hasDomain
  , Field (..)
  , scalar
  , tUnknown
  , tBool
  , tI16
  , tI32
  , tI64
  , tF32
  , tF64
  , tText
  , tDecimal
  , tBytea
  , tUuid
  , tDate
  , tTimestamp
  , tTimestamptz
  , tInterval
  , tJson
  , tJsonb
  , tJsonpath
  , tArray
  , tRange
  , tRecord
  , tComposite
  , tEnum
  , tDecimalMod
  , tVarchar
  , tTimestampP
  , tTime
  , tBpchar
  , tBpcharN
  , declaredTypeName
  , tTimeP
  , tIntervalQ
  , isInteger
  , isFloat
  , isNumeric
  , isComposite
  , typeName
  , resultTypeName
  , withoutModifiers
  , integerBounds
  , intervalQualifierNames
  , intervalQualifierLeast
  , rangeElementOk
  , HostClass (..)
  , HostInfo (..)
  , HostTypmod (..)
  , hostTypmod
  , hostUseClass
  , useLayoutKind
  , isFixedBytesUse
  , GistRoutines (..)
  , HostLane (..)
  , hostClassWidth
  , layoutKind
  , isFixedBytesHost
  , hostKeyBody
  , incomparable
  , tHostType
  , isHost
  , hostInfo
  ) where

import qualified Data.ByteString as B
import Data.Int (Int64)
import Data.Maybe (isJust)

data Kind
  = KBool
  | KI16
  | KI32
  | KI64
  | KF32
  | KF64
  | KText
  | KDecimal
  | KBytea
  | KUuid
  | KDate
  | KTimestamp
  | KTimestamptz
  | KInterval
  | KJson
  | KJsonb
  | KJsonpath
  | KArray
  | KComposite
  | KRange
  | KUnknown
  | KRecord
  | KTime
  | KEnum
  | KDomain
  | KBpchar
  | KHost -- ^ a host-registered type (host-types.md): identified by its name
  deriving (Eq, Ord, Show, Enum, Bounded)

-- | A host type's layout class (host-types.md §2.1, layout-classes.md §3).
data HostClass = HcVarbytes | HcBytes Int | HcInt16 | HcInt32 | HcInt64 | HcBool
  deriving (Eq, Ord, Show)

-- | A host type's registration as the type system needs it: its class, category (host-types.md
-- §2.4), comparability (§2.3: 0 class, 1 custom key, 2 not comparable), component identity, and its
-- input and output (§2). The functions are host code; identity is the type's name.
data HostInfo = HostInfo
  { hiClass :: HostClass
  , hiCategory :: Char
  , hiPreferred :: Bool
  , hiComparable :: Int
  , hiComponent :: String
  , hiVersion :: Int
  , hiInput :: String -> Either (String, String) HostLane -- ^ text → lane value, or (SQLSTATE, message)
  , hiOutput :: HostLane -> String
  , hiKey :: Maybe (B.ByteString -> B.ByteString)
  , hiImplicitTo :: [(String, B.ByteString -> B.ByteString)] -- ^ host types a registered implicit cast reaches, with its body conversion (host-types.md §5.3)
  , hiGist :: Maybe GistRoutines -- ^ the type's GiST operator class (host-types.md §7)
  , hiStoredInteger :: Integer -> Bool -- ^ the registered I/O codec may restrict the lane
  , hiTypmod :: Maybe HostTypmod -- ^ the type's modifier functions (host-types.md §2.5)
  }

-- | A host type's typmod registration (host-types.md §2.5): typmod_in over the written modifiers,
-- typmod_out, typmod_apply over the lane value (with whether the context is explicit), and an
-- optional class rule from a typmod to the use's layout class.
data HostTypmod = HostTypmod
  { htIn :: [Integer] -> Either (String, String) Int
  , htOut :: Int -> String
  , htApply :: HostLane -> Int -> Bool -> Either (String, String) HostLane
  , htClassRule :: Maybe (Int -> HostClass)
  }

-- | A host value as host code sees it (host-types.md §2.1): bytes for varbytes and bytes(n), an
-- integer for the integer classes, a boolean for bool.
data HostLane = LBytes B.ByteString | LInt Integer | LBool Bool
  deriving (Eq, Show)

-- | A host class's fixed body width; 0 for varbytes.
hostClassWidth :: HostClass -> Int
hostClassWidth c = case c of
  HcVarbytes -> 0
  HcBytes n -> n
  HcInt16 -> 2
  HcInt32 -> 4
  HcInt64 -> 8
  HcBool -> 1

-- | A host GiST opclass's routines over bodies and bounds (host-types.md §7): the query is the
-- operator's right operand's body.
data GistRoutines = GistRoutines
  { grName :: String
  , grOperators :: [(String, String)] -- ^ (operator function name, symbol)
  , grLeafKey :: B.ByteString -> B.ByteString
  , grUnion :: B.ByteString -> B.ByteString -> B.ByteString
  , grCanonicalUnion :: Bool
  , grConsistent :: B.ByteString -> String -> B.ByteString -> Bool
  }

instance Show HostInfo where
  show h = "HostInfo " ++ show (hiClass h, hiCategory h, hiComponent h)

data Field = TField {fieldName :: String, fieldType :: SqlType, fieldNotNull :: Bool}
  deriving (Eq, Ord, Show)

data SqlType = SqlType
  { tKind :: !Kind
  , tPrecision :: !Int -- ^ decimal p / temporal precision; -1 = none
  , tScale :: !Int -- ^ decimal s / interval qualifier code; -1 = none
  , tMaxLength :: !Int -- ^ varchar(n); -1 = none
  , tElement :: Maybe SqlType
  , tName :: Maybe String -- ^ composite type name
  , tFields :: [Field]
  , tLabels :: [(String, String)] -- ^ an enum's (label, sort key) table in sort-key order (enum.md §3)
  , tDomain :: Maybe String -- ^ a declaration site's domain use (domain.md §2); not part of the type
  , tDomainDef :: Maybe DomainDef -- ^ a domain's catalog entry (KDomain only)
  , tHost :: Maybe HostInfo -- ^ a host type's registration (KHost only); not part of the identity
  }
  deriving (Show)

-- | A domain's definition (domain.md §1): its base (a domain base keeps its own tDomain), NOT NULL
-- constraint name, CHECKs (name, expression text, valid), default text and collation.
data DomainDef = DomainDef
  { ddBase :: SqlType
  , ddNotNull :: Maybe String
  , ddChecks :: [(String, String, Bool)]
  , ddDefault :: Maybe String
  , ddCollation :: Maybe String
  }
  deriving (Show)

-- | An enum type is identified by its name; its label table is the catalog's current one.
instance Eq SqlType where
  a == b = identity a == identity b

instance Ord SqlType where
  compare a b = compare (identity a) (identity b)

identity :: SqlType -> (Kind, Int, Int, Int, Maybe SqlType, Maybe String, [Field])
identity t = (tKind t, tPrecision t, tScale t, tMaxLength t, tElement t, tName t, tFields t)

scalar :: Kind -> SqlType
scalar k = SqlType k (-1) (-1) (-1) Nothing Nothing [] [] Nothing Nothing Nothing

-- | A host type of this name and registration.
tHostType :: String -> HostInfo -> SqlType
tHostType n h = (scalar KHost) {tName = Just n, tHost = Just h}

isHost :: SqlType -> Bool
isHost t = tKind t == KHost

hostInfo :: SqlType -> Maybe HostInfo
hostInfo t = if tKind t == KHost then tHost t else Nothing

-- | A type with every domain use removed (an expression's type, domain.md §2).
stripDomain :: SqlType -> SqlType
stripDomain t = t {tDomain = Nothing, tElement = fmap stripDomain (tElement t), tFields = [f {fieldType = stripDomain (fieldType f)} | f <- tFields t]}

-- | Whether a declaration-site type carries a domain use anywhere (domain.md §3).
hasDomain :: SqlType -> Bool
hasDomain t = isJust (tDomain t) || maybe False hasDomain (tElement t) || any (hasDomain . fieldType) (tFields t)

-- | An enum type (enum.md): its name and label table.
tEnum :: String -> [(String, String)] -> SqlType
tEnum n ls = (scalar KEnum) {tName = Just n, tLabels = ls}

tUnknown, tBool, tI16, tI32, tI64, tF32, tF64, tText, tDecimal, tBytea, tUuid, tDate, tTimestamp, tTimestamptz, tInterval, tJson, tJsonb, tJsonpath :: SqlType
tUnknown = scalar KUnknown
tBool = scalar KBool
tI16 = scalar KI16
tI32 = scalar KI32
tI64 = scalar KI64
tF32 = scalar KF32
tF64 = scalar KF64
tText = scalar KText
tDecimal = scalar KDecimal
tBytea = scalar KBytea
tUuid = scalar KUuid
tDate = scalar KDate
tTimestamp = scalar KTimestamp
tTimestamptz = scalar KTimestamptz
tInterval = scalar KInterval
tJson = scalar KJson
tJsonb = scalar KJsonb
tJsonpath = scalar KJsonpath

-- | An array of an array is the same array type (dimensions belong to values).
tArray :: SqlType -> SqlType
tArray e
  | tKind e == KArray = e
  | otherwise = (scalar KArray) {tElement = Just e}

tRange :: SqlType -> SqlType
tRange e = (scalar KRange) {tElement = Just e}

rangeElementOk :: SqlType -> Bool
rangeElementOk e = tKind e `elem` [KI32, KI64, KDecimal, KDate, KTimestamp, KTimestamptz]

tRecord :: [Field] -> SqlType
tRecord fs = (scalar KRecord) {tFields = fs}

tComposite :: String -> [Field] -> SqlType
tComposite n fs = (scalar KComposite) {tName = Just n, tFields = fs}

tDecimalMod :: Int -> Int -> SqlType
tDecimalMod p s = tDecimal {tPrecision = p, tScale = s}

tVarchar :: Int -> SqlType
tVarchar n = tText {tMaxLength = n}

tBpchar :: SqlType
tBpchar = scalar KBpchar

tBpcharN :: Int -> SqlType
tBpcharN n = tBpchar {tMaxLength = n}

tTime :: SqlType
tTime = scalar KTime

tTimeP :: Int -> SqlType
tTimeP p = tTime {tPrecision = min 6 p}

tTimestampP :: Bool -> Int -> SqlType
tTimestampP zoned p = (if zoned then tTimestamptz else tTimestamp) {tPrecision = min 6 p}

tIntervalQ :: Int -> Int -> SqlType
tIntervalQ q p
  | q == 0 && p == -1 = tInterval
  | otherwise = tInterval {tPrecision = if p < 0 then p else min 6 p, tScale = q}

-- | The built-in kind whose bytes a type's layout class shares (layout-classes.md §3): a host
-- type of an integer or bool class reads as that kind on the storage and key paths; any other type
-- (a varbytes or bytes(n) host type included) is its own kind.
layoutKind :: SqlType -> Kind
layoutKind t = case (tKind t, fmap hiClass (tHost t)) of
  (KHost, Just HcInt16) -> KI16
  (KHost, Just HcInt32) -> KI32
  (KHost, Just HcInt64) -> KI64
  (KHost, Just HcBool) -> KBool
  (k, _) -> k

-- | A type with no equality or order (host-types.md §2.3): json, jsonpath, or a host type registered
-- not comparable.
incomparable :: SqlType -> Bool
incomparable t = tKind t `elem` [KJson, KJsonpath] || (tKind t == KHost && maybe False ((== 2) . hiComparable) (tHost t))

-- | A host type's custom key over a body (host-types.md §2.3); the body itself otherwise.
hostKeyBody :: SqlType -> B.ByteString -> B.ByteString
hostKeyBody t b = case tHost t >>= hiKey of
  Just k | tKind t == KHost -> k b
  _ -> b

-- | A host type use's typmod (host-types.md §2.5), when it is written with one.
hostTypmod :: SqlType -> Maybe Int
hostTypmod t
  | tKind t == KHost && tMaxLength t >= 0 = Just (tMaxLength t)
  | otherwise = Nothing

-- | The layout class a host type's use stores, keys and indexes in (host-types.md §2.5, §8): the
-- class rule's at a use with a typmod, the registered class otherwise.
hostUseClass :: SqlType -> Maybe HostClass
hostUseClass t = case tHost t of
  Just h | tKind t == KHost -> Just $ case (hostTypmod t, hiTypmod h >>= htClassRule) of
    (Just m, Just rule) -> rule m
    _ -> hiClass h
  _ -> Nothing

-- | 'layoutKind' by the use's class: the storage and key paths.
useLayoutKind :: SqlType -> Kind
useLayoutKind t = case (tKind t, hostUseClass t) of
  (KHost, Just HcInt16) -> KI16
  (KHost, Just HcInt32) -> KI32
  (KHost, Just HcInt64) -> KI64
  (KHost, Just HcBool) -> KBool
  (k, _) -> k

-- | 'isFixedBytesHost' by the use's class.
isFixedBytesUse :: SqlType -> Bool
isFixedBytesUse t = case hostUseClass t of
  Just (HcBytes _) -> True
  _ -> False

-- | A bytes(n) host type (its key bytes are its body bytes).
isFixedBytesHost :: SqlType -> Bool
isFixedBytesHost t = case fmap hiClass (tHost t) of
  Just (HcBytes _) -> tKind t == KHost
  _ -> False

isInteger, isFloat, isNumeric, isComposite :: SqlType -> Bool
isInteger t = tKind t `elem` [KI16, KI32, KI64]
isFloat t = tKind t `elem` [KF32, KF64]
isNumeric t = isInteger t || isFloat t || tKind t == KDecimal
isComposite t = tKind t == KComposite || tKind t == KRecord

integerBounds :: Kind -> (Int64, Int64)
integerBounds = \case
  KI16 -> (-32768, 32767)
  KI32 -> (-2147483648, 2147483647)
  _ -> (minBound, maxBound)

-- | The thirteen SQL interval qualifiers (datetime_units.toml order) and their least field.
intervalQualifierNames :: [String]
intervalQualifierNames =
  [ "year", "month", "day", "hour", "minute", "second", "year to month", "day to hour", "day to minute"
  , "day to second", "hour to minute", "hour to second", "minute to second"
  ]

intervalQualifierLeast :: Int -> String
intervalQualifierLeast q = case q of
  1 -> "year"
  2 -> "month"
  3 -> "day"
  4 -> "hour"
  5 -> "minute"
  6 -> "second"
  7 -> "month"
  8 -> "hour"
  9 -> "minute"
  10 -> "second"
  11 -> "minute"
  12 -> "second"
  13 -> "second"
  _ -> "second"

kindName :: Kind -> String
kindName = \case
  KBool -> "boolean"
  KI16 -> "i16"
  KI32 -> "i32"
  KI64 -> "i64"
  KF32 -> "f32"
  KF64 -> "f64"
  KText -> "text"
  KDecimal -> "decimal"
  KBytea -> "bytea"
  KUuid -> "uuid"
  KDate -> "date"
  KTimestamp -> "timestamp"
  KTimestamptz -> "timestamptz"
  KInterval -> "interval"
  KJson -> "json"
  KJsonb -> "jsonb"
  KJsonpath -> "jsonpath"
  KArray -> "array"
  KComposite -> "composite"
  KRange -> "range"
  KUnknown -> "unknown"
  KRecord -> "record"
  KTime -> "time"
  KEnum -> "enum"
  KDomain -> "domain"
  KBpchar -> "bpchar"
  KHost -> "host"

-- | Display name with modifiers (error messages, catalog).
typeName :: SqlType -> String
typeName t = case tKind t of
  KDecimal -> if tPrecision t < 0 then "decimal" else "decimal(" ++ show (tPrecision t) ++ "," ++ show (tScale t) ++ ")"
  KTimestamp -> "timestamp" ++ prec
  KTimestamptz -> "timestamptz" ++ prec
  KTime -> "time" ++ prec
  KInterval ->
    "interval"
      ++ (if tScale t <= 0 then "" else " " ++ intervalQualifierNames !! (tScale t - 1))
      ++ prec
  KText -> if tMaxLength t < 0 then "text" else "varchar(" ++ show (tMaxLength t) ++ ")"
  KBpchar -> if tMaxLength t < 0 then "bpchar" else "bpchar(" ++ show (tMaxLength t) ++ ")"
  KArray -> maybe "unknown" typeName (tElement t) ++ "[]"
  KRange -> case fmap tKind (tElement t) of
    Just KI32 -> "i32range"
    Just KI64 -> "i64range"
    Just KDecimal -> "numrange"
    Just KDate -> "daterange"
    Just KTimestamp -> "tsrange"
    Just KTimestamptz -> "tstzrange"
    _ -> "range"
  KComposite -> maybe "record" id (tName t)
  KEnum -> maybe "enum" id (tName t)
  KHost -> maybe "host" id (tName t) ++ maybe "" (\m -> maybe "" (\ht -> htOut ht m) (tHost t >>= hiTypmod)) (hostTypmod t)
  k -> kindName k
  where
    prec = if tPrecision t < 0 then "" else "(" ++ show (tPrecision t) ++ ")"

-- | A declared type's catalog spelling: a domain use renders by its name (domain.md §8).
declaredTypeName :: SqlType -> String
declaredTypeName t = case tDomain t of
  Just d -> d
  Nothing
    | tKind t == KArray, Just e <- tElement t -> declaredTypeName e ++ "[]"
    | otherwise -> typeName t

-- | The `# types:` directive name: the resolved scalar type without display typmods.
resultTypeName :: SqlType -> String
resultTypeName t = case tKind t of
  KDecimal -> "decimal"
  KText -> "text"
  KBpchar -> "bpchar"
  KTimestamp -> "timestamp"
  KTimestamptz -> "timestamptz"
  KTime -> "time"
  KInterval -> "interval"
  KArray -> maybe "unknown" resultTypeName (tElement t) ++ "[]"
  _ -> typeName t

withoutModifiers :: SqlType -> SqlType
withoutModifiers t = case tKind t of
  KText -> tText
  KBpchar -> tBpchar
  KDecimal -> tDecimal
  KTimestamp -> tTimestamp
  KTimestamptz -> tTimestamptz
  KTime -> tTime
  KInterval -> tInterval
  KArray -> tArray (maybe tUnknown withoutModifiers (tElement t))
  KHost -> t {tMaxLength = -1}
  _ -> t
