-- | Casts and type input functions (types.md §5, spec/types/casts.toml). A string literal coerces
-- through the target type's own parse; a runtime cast runs the same parse per row.
module Jed.Casts
  ( castValue
  , applyTypmods
  , hasHostTypmod
  , stripHostTypmods
  , castUnify
  , castPure
  , explicitBpchar
  , assignValue
  , characterLimit
  , assignBpchar
  , literalValue
  , castAllowed
  , parseInteger
  , parseBoolean
  , parseFloat
  , parseBytea
  , decodeBinary
  , encodeBinary
  , parseUuid
  , parseInterval
  , intervalConstrain
  , valueOfInteger
  , valueOfDecimal
  , valueOfFloat
  , valueOfTimestamp
  , namedType
  , kindId
  , floatNarrow
  , intervalNegate
  , throwR
  , runR
  ) where

import Control.Exception (throwIO)
import Control.Monad (unless)
import Data.Bits (shiftL, shiftR, (.&.), (.|.))
import qualified Data.ByteString as B
import Data.Char (chr, digitToInt, isAsciiLower, isAsciiUpper, isDigit, isHexDigit, ord, toLower)
import Data.Int (Int64)
import Data.List (elemIndex, isPrefixOf)
import Data.Maybe (fromMaybe, isJust)
import Data.Word (Word64, Word8)
import GHC.Float (double2Float, float2Double)
import Jed.Compare
import Jed.Decimal
import Jed.Error
import Jed.Gen.Costs
import Jed.Env (envHost)
import Jed.Host
import Jed.Gen.DatetimeUnits
import Jed.Gen.Scalars
import Jed.JsonCore
import Jed.JsonTypes
import Jed.JsonPath (compileJsonPath)
import Jed.Meter
import Jed.Render
import Jed.Temporal
import Jed.Types
import Jed.Utf8 (encode, utf8Length)
import Jed.Value
import Jed.Zone
import Numeric (readHex)

throwR :: Result a -> IO a
throwR = either throwIO pure

runR :: Result a -> IO a
runR = throwR

-- Named types -----------------------------------------------------------------------------------

-- | Catalog scalar or range name → type (42704 otherwise; composite types are looked up by callers).
namedType :: String -> Result SqlType
namedType name =
  case [t | (tid, _, aliases, _) <- scalarFacts, name `elem` aliases, Just t <- [kindOfId tid]] of
    (t : _) -> Right t
    [] -> case [e | (_, e, _, aliases) <- rangeFacts, name `elem` aliases] of
      (e : _) -> tRange <$> namedType e
      [] -> Left (undefinedObject ("type \"" ++ name ++ "\" does not exist"))
  where
    kindOfId tid = lookup tid table
    table =
      [ ("boolean", tBool), ("i16", tI16), ("i32", tI32), ("i64", tI64), ("f32", tF32), ("f64", tF64), ("text", tText)
      , ("decimal", tDecimal), ("bytea", tBytea), ("uuid", tUuid), ("date", tDate), ("timestamp", tTimestamp)
      , ("timestamptz", tTimestamptz), ("time", tTime), ("bpchar", tBpchar), ("interval", tInterval), ("json", tJson), ("jsonb", tJsonb), ("jsonpath", tJsonpath)
      ]

-- Value constructors with range checks -----------------------------------------------------------

valueOfInteger :: SqlType -> Integer -> Result Value
valueOfInteger t n =
  let (lo, hi) = integerBounds (tKind t)
   in if n < toInteger lo || n > toInteger hi then Left (overflow (typeName t ++ " out of range")) else Right (Value t (DInt (fromInteger n)))

valueOfDecimal :: SqlType -> Decimal -> Result Value
valueOfDecimal t d
  | tPrecision t < 0 = Value t . DDec <$> decChecked d
  | otherwise = Value t . DDec <$> decConstrain (tPrecision t) (tScale t) d

floatNarrow :: Double -> Double
floatNarrow = float2Double . double2Float

valueOfFloat :: SqlType -> Double -> Result Value
valueOfFloat t d
  | tKind t == KF32 =
      let n = floatNarrow d
       in if not (isInfinite d) && not (isNaN d) && (isInfinite n || (d /= 0 && n == 0))
            then Left (overflow "value out of range: overflow")
            else Right (Value t (DFloat n))
  | otherwise = Right (Value t (DFloat d))

valueOfTimestamp :: SqlType -> Int64 -> Result Value
valueOfTimestamp t u
  | tPrecision t < 0 = Right (Value t (DTs u))
  | otherwise = Value t . DTs <$> roundPrecision (tPrecision t) u

-- Cast matrix ------------------------------------------------------------------------------------

kindId :: Kind -> String
kindId = \case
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
  k -> map toLower (drop 1 (show k))

castAllowed :: SqlType -> SqlType -> Bool
castAllowed from to
  | tKind from == KUnknown = True
  -- a host type casts to itself, to and from text by I/O, and along registered casts (host-types.md §5)
  -- (a registered cast to or from a built-in type is checked where the registry is at hand)
  | isHost from || isHost to = True
  -- an enum casts to and from text (varchar) and to itself only (enum.md §2)
  | tKind from == KEnum || tKind to == KEnum = from == to || (tKind from == KText && tKind to == KEnum) || (tKind from == KEnum && tKind to == KText)
  | tKind to == KJsonpath = tKind from `elem` [KText, KBpchar, KJsonpath]
  | tKind to `elem` [KJson, KJsonb] = tKind from `elem` [KText, KJson, KJsonb] && (tKind from /= KText || tMaxLength from < 0 || True)
  | tKind to == KRange = from == to || tKind from == KText
  | tKind from == KRange = from == to
  | isComposite from || isComposite to =
      tKind to == KText
        || (tKind from == KText && tKind to == KComposite)
        || from == to
        || (tKind from == KRecord && isComposite to && length (tFields from) == length (tFields to) && and (zipWith (\a b -> castAllowed (fieldType a) (fieldType b)) (tFields from) (tFields to)))
  | tKind from == KArray && tKind to == KArray = castAllowed (elemOf from) (elemOf to)
  | (tKind from == KArray && tKind to == KText) || (tKind from == KText && tKind to == KArray) = True
  | tKind from == tKind to = True
  | otherwise = any (\(f, t, _, _, _) -> f == kindId (tKind from) && t == kindId (tKind to)) castFacts
  where
    elemOf t = fromMaybe tUnknown (tElement t)

-- | enum_in: exactly an existing label, else 22P02 (enum.md §2).
enumIn :: SqlType -> String -> IO Value
enumIn t text = case lookup text (tLabels t) of
  Just k -> pure (Value t (DEnum text k))
  Nothing -> throwIO (invalidText ("invalid input value for enum " ++ typeName t ++ ": \"" ++ text ++ "\""))

-- | A string literal coerced to a named type (folded at resolve).
literalValue :: Maybe Meter -> String -> SqlType -> IO Value
literalValue meter text target = case tKind target of
  KEnum -> enumIn target text
  -- a host type reads its text through the registered input function (host-types.md §5.1)
  KHost -> either (\(c, msg) -> throwIO (sqlError c msg)) pure (hostInput target text)
  KRange -> do
    r <- parseRange meter text (fromMaybe tUnknown (tElement target))
    pure (Value target (DRange r))
  KComposite -> parseComposite meter text target
  KArray -> do
    a <- parseArray meter text (fromMaybe tUnknown (tElement target))
    pure (Value target (DArray a))
  KInterval -> do
    i <- throwR (parseIntervalQ text (tScale target))
    v <- throwR (intervalConstrain target i)
    pure (Value target (DInterval v))
  KTimestamptz | Just m <- meter -> do
    -- a literal folds at resolve: its session-zone read is planning work, unmetered
    u <- unmetered m (parseTimestampM (Just m) text True)
    throwR (valueOfTimestamp target u)
  -- a jsonpath literal compiles at resolve, unmetered (jsonpath.md §7)
  KJsonpath -> castValue Nothing (vText text) target
  _ -> castValue meter (vText text) target

castPure :: Value -> SqlType -> IO Value
castPure v t = castValue Nothing v t

-- | The runtime cast. Charges a timezone unit where a zone conversion happens.
castValue :: Maybe Meter -> Value -> SqlType -> IO Value
castValue meter source target
  | isHost (vType source) || isHost target = hostCastValue meter source target
  | otherwise = castValuePlain meter source target

-- | A run-time cast touching a host type (host-types.md §5): identity, a registered cast through
-- the statement's registry, text input/output, else 42804.
hostCastValue :: Maybe Meter -> Value -> SqlType -> IO Value
hostCastValue meter source target
  | isNull source = pure (nullOf target)
  | from == target = pure source
  -- another typmod of the same type: the value is the same (host-types.md §2.5: the I/O casts and
  -- conversions ignore the typmod; 'applyTypmods' applies it)
  | withoutModifiers from == withoutModifiers target = pure source {vType = target}
  -- text takes the output function: concatenation and containers render by it (host-types.md §5.1)
  | Just m <- meter, Just c <- hostCastBetween (envHost (mEnv m)) from target, tKind target `notElem` [KText, KBpchar] || hcContext c == CcImplicit = do
      -- the cast function's declared cost, per converted non-NULL value (host-types.md §5.3)
      chargeN m (fromIntegral (hfCost (hcFunc c)))
      either (\(cd, msg) -> throwIO (sqlError cd msg)) pure (hfKernel (hcFunc c) [source] >>= hostCheck)
  -- a registered implicit cast between host types, through its body conversion (no registry needed)
  | isHost target, Just h <- hostInfo from, Just conv <- lookup (typeName target) (hiImplicitTo h), DBytes b <- vDatum source =
      pure (Value target (DBytes (conv b)))
  | isHost target, tKind from `elem` [KText, KBpchar, KUnknown] =
      either (\(c, msg) -> throwIO (sqlError c msg)) pure (hostInput target (textOf source))
  | isHost from, tKind target `elem` [KText, KBpchar] =
      castValuePlain meter (Value tText (DText (hostOutput source))) target
  | otherwise = throwIO (typeMismatch ("cannot cast type " ++ typeName from ++ " to " ++ typeName target))
  where
    from = vType source

-- | Does a type carry a host typmod anywhere a store applies one (host-types.md §2.5): the type, an
-- array's element, a composite's field.
hasHostTypmod :: SqlType -> Bool
hasHostTypmod t = case tKind t of
  KHost -> isJust (hostTypmod t) && isJust (tHost t >>= hiTypmod)
  KArray -> maybe False hasHostTypmod (tElement t)
  KComposite -> any (hasHostTypmod . fieldType) (tFields t)
  _ -> False

-- | A type without its host typmods (a cast's conversion step before the apply).
stripHostTypmods :: SqlType -> SqlType
stripHostTypmods t = case tKind t of
  KHost -> t {tMaxLength = -1}
  KArray -> t {tElement = stripHostTypmods <$> tElement t}
  _ -> t

-- | typmod_apply over every host typmod a type carries (host-types.md §2.5): the value, each non-NULL
-- array element, each composite field. Each call charges one operator_eval when metered; the result
-- is checked against the use's class (22003 / 22000) and takes the target type.
applyTypmods :: Maybe Meter -> Bool -> SqlType -> Value -> IO Value
applyTypmods meter explicit t v
  | isNull v = pure (nullOf t)
  | not (hasHostTypmod t) = pure v
  | otherwise = case (tKind t, vDatum v) of
      (KHost, _) | Just m <- hostTypmod t, Just ht <- tHost t >>= hiTypmod, Just h <- tHost t -> do
        mapM_ operation meter
        lane <- either (\(c, msg) -> throwIO (sqlError c msg)) pure (htApply ht (hostValueLane v) m explicit)
        let cls = fromMaybe (hiClass h) (hostUseClass t)
        r <- either (\(c, msg) -> throwIO (sqlError c msg)) pure (hostLaneValue t {tHost = Just h {hiClass = cls}} lane)
        pure r {vType = t}
      (KArray, DArray a) | Just et <- tElement t -> do
        es <- mapM (applyTypmods meter explicit et) (arrElems a)
        pure (Value t (DArray a {arrElems = es}))
      (KComposite, DRow fs) | length fs == length (tFields t) -> do
        fs' <- mapM (\(f, x) -> applyTypmods meter explicit (fieldType f) x) (zip (tFields t) fs)
        pure (Value t (DRow fs'))
      _ -> pure v

-- | A conversion to a unified type (host-types.md §5.3): a host conversion is metered, as its cast
-- function's declared cost per non-NULL element; every other one is the unmetered castValue.
castUnify :: Meter -> Value -> SqlType -> IO Value
castUnify m v t = castValue (if hostish (vType v) || hostish t then Just m else Nothing) v t
  where
    hostish x = isHost x || maybe False hostish (tElement x)

castValuePlain :: Maybe Meter -> Value -> SqlType -> IO Value
castValuePlain meter source target = do
  let from = vType source
  if tKind target == KRange && from /= target && tKind from `notElem` [KUnknown, KText]
    then throwIO (featureNotSupported "runtime range casts are not supported")
    else pure ()
  if not (castAllowed from target) then throwIO (typeMismatch ("cannot cast type " ++ typeName from ++ " to " ++ typeName target)) else pure ()
  if isNull source
    then pure (nullOf target)
    else
      if tKind target == KRange && tKind from == KText
        then literalValue meter (textOf source) target
        else castNonNull meter source target

castNonNull :: Maybe Meter -> Value -> SqlType -> IO Value
castNonNull meter source target = case tKind target of
  KBpchar -> do
    -- the explicit rule: pad a shorter value, cut a longer one (bpchar.md §3)
    t <- case vDatum source of
      DText t -> pure t
      _ -> textOf <$> castNonNull meter source tText
    pure (Value target (DText (explicitBpchar (tMaxLength target) t)))
  KTime -> do
    u <- case vDatum source of
      DText t -> Just <$> throwR (parseTime t)
      DTs u
        | tKind from == KTime -> pure (Just u)
        | tsInfinite u -> pure Nothing
        | tKind from == KTimestamptz -> case meter of
            Just m -> chargeN m costTimezone >> Just . timeOfDay <$> throwR (toLocal (mZone m) u)
            Nothing -> pure (Just (timeOfDay u))
        | otherwise -> pure (Just (timeOfDay u))
      DInterval i -> pure (Just (timeOfDay (ivMicros i)))
      _ -> bad
    pure (maybe (nullOf target) (vTs target . roundTime (tPrecision target)) u)
  KEnum -> case vDatum source of
    DEnum _ _ -> pure source {vType = target}
    DText t -> enumIn target t
    _ -> bad
  KJsonpath -> case vDatum source of
    DJsonpath _ -> pure source
    DText t -> do
      mapM_ (\m -> chargeN m (costJsonpathCompile * fromIntegral (utf8Length t))) meter
      p <- throwR (compileJsonPathHook t)
      pure (Value tJsonpath (DJsonpath p))
    _ -> bad
  KJson -> case vDatum source of
    DJson _ -> pure source
    DJsonb j -> pure (vJson (renderJson j))
    DText t -> do
      throwR (validateJson t)
      pure (vJson t)
    _ -> bad
  KJsonb -> case vDatum source of
    DJsonb _ -> pure source
    DJson t -> parseB t
    DText t -> parseB t
    _ -> bad
  _
    | from == target && (tKind from == KArray || isComposite from) -> pure source
  KComposite -> case vDatum source of
    DText t -> parseComposite meter t target
    DRow fs -> do
      vs <- sequence [castValue meter f (fieldType ft) | (f, ft) <- zip fs (tFields target)]
      pure (Value target (DRow vs))
    _ -> bad
  KRecord -> pure source
  KArray -> case vDatum source of
    DArray a -> do
      es <- mapM (\e -> castValue meter e (elemType target)) (arrElems a)
      pure (Value target (DArray a {arrElems = es}))
    DText t -> Value target . DArray <$> parseArray meter t (elemType target)
    _ -> bad
  KText -> do
    text <- case vDatum source of
      DText _ | tKind from == KBpchar -> pure (cmpText source)
      DText t -> pure t
      _ | tKind from == KArray || isComposite from -> do
        mapM_ (\m -> chargeZones m source) meter
        pure (renderValue (maybe utcZone mZone meter) source)
      DTs u | tKind from == KTimestamptz -> do
        case meter of
          Just m -> do
            if tsInfinite u then pure () else chargeN m costTimezone
            pure (renderValue (mZone m) source)
          Nothing -> pure (renderValue utcZone source)
      _ -> pure (renderValue utcZone source)
    let t' = if tMaxLength target >= 0 && length text > tMaxLength target then take (tMaxLength target) text else text
    pure (Value target (DText t'))
  _ | isInteger target -> do
    n <- case vDatum source of
      DInt n -> pure (toInteger n)
      DDec d -> throwR (decToIntegerRounded d)
      DFloat f -> do
        d <- throwR (decFromDoubleExact f)
        throwR (decToIntegerRounded d)
      DBool b -> pure (if b then 1 else 0)
      DText t -> throwR (parseInteger t target)
      _ -> bad
    throwR (valueOfInteger target n)
  KDecimal -> do
    d <- case vDatum source of
      DDec d -> pure d
      DInt n -> pure (decFromInteger (toInteger n))
      DFloat f -> throwR (decFromDoubleExact f)
      DText t -> throwR (decParse t)
      _ -> bad
    throwR (valueOfDecimal target d)
  _ | isFloat target -> case vDatum source of
    DFloat f -> throwR (valueOfFloat target f)
    DText t -> throwR (parseFloat t target)
    -- one correctly rounded conversion (i64 → f32 directly, not through f64)
    DInt n -> throwR (valueOfFloat target (if tKind target == KF32 then float2Double (fromRational (toRational n) :: Float) else fromRational (toRational n)))
    DDec d -> throwR (parseFloat (decRender d) target)
    _ -> bad
  KBool -> case vDatum source of
    DBool _ -> pure source
    DInt n -> pure (vBool (n /= 0))
    DText t -> vBool <$> throwR (parseBoolean t)
    _ -> bad
  KInterval -> case vDatum source of
    DTs u | tKind from == KTime -> Value target . DInterval <$> throwR (intervalConstrain target (Interval 0 0 u))
    DInterval i -> Value target . DInterval <$> throwR (intervalConstrain target i)
    DText t -> do
      i <- throwR (parseInterval t)
      Value target . DInterval <$> throwR (intervalConstrain target i)
    _ -> bad
  KDate -> case vDatum source of
    DDate _ -> pure source
    DText t -> case meter of
      Just m | isClockDate t -> vDate <$> clockDate m t
      _ -> vDate <$> throwR (parseDate t)
    DTs u -> do
      u' <-
        if tKind from == KTimestamptz && not (tsInfinite u)
          then case meter of
            Just m -> chargeN m costTimezone >> throwR (toLocal (mZone m) u)
            Nothing -> pure u
          else pure u
      pure . vDate $
        if u' == minI64 then dateNegInf else if u' == maxI64 then datePosInf else fromInteger (toInteger u' `div` toInteger dayMicros)
    _ -> bad
  _ | tKind target `elem` [KTimestamp, KTimestamptz] -> do
    u0 <- case vDatum source of
      DText t -> parseTimestampM meter t (tKind target == KTimestamptz)
      DDate d ->
        if d == dateNegInf
          then pure minI64
          else if d == datePosInf then pure maxI64 else throwR (assemble (toInteger d) 0)
      DTs u -> pure u
      _ -> bad
    u1 <- case (meter, vDatum source) of
      (Just m, d) | not (isText d) && not (tsInfinite u0) ->
        if tKind from == KTimestamptz && tKind target == KTimestamp
          then chargeN m costTimezone >> throwR (toLocal (mZone m) u0)
          else
            if tKind from /= KTimestamptz && tKind target == KTimestamptz
              then chargeN m costTimezone >> throwR (toInstant (mZone m) u0)
              else pure u0
      _ -> pure u0
    throwR (valueOfTimestamp target u1)
  KUuid -> case vDatum source of
    DUuid _ _ -> pure source
    DBytes b -> if B.length b /= 16 then throwIO (invalidText "invalid uuid length") else let (h, l) = uuidFromBytes b in pure (vUuid h l)
    DText t -> do
      (h, l) <- throwR (parseUuid t)
      pure (vUuid h l)
    _ -> bad
  KBytea -> case vDatum source of
    DUuid h l -> pure (vBytes (uuidBytes h l))
    DBytes _ -> pure source
    DText t -> vBytes <$> throwR (parseBytea t)
    _ -> bad
  _ | from == target -> pure source
  _ -> throwIO (featureNotSupported ("cast not yet implemented: " ++ typeName from ++ " to " ++ typeName target))
  where
    from = vType source
    bad = throwIO (typeMismatch ("cannot cast type " ++ typeName from ++ " to " ++ typeName target))
    elemType t = fromMaybe tUnknown (tElement t)
    isText (DText _) = True
    isText _ = False
    parseB t = do
      j <- throwR (parseJson True t)
      throwR (checkJsonDepth j)
      pure (vJsonb (canonicalJson j))

-- | Hook filled by the jsonpath compiler module (set at link time through Jed.JsonPathCompile).
compileJsonPathHook :: String -> Result JsonPath
compileJsonPathHook = jsonPathCompiler

jsonPathCompiler :: String -> Result JsonPath
jsonPathCompiler = compileJsonPath

chargeZones :: Meter -> Value -> IO ()
chargeZones m v
  | isNull v = pure ()
  | otherwise = case vDatum v of
      DTs u | tKind (vType v) == KTimestamptz && not (tsInfinite u) -> chargeN m costTimezone
      DRange r -> mapM_ (chargeZones m) (maybe [] pure (rgLower r) ++ maybe [] pure (rgUpper r))
      DRow fs -> mapM_ (chargeZones m) fs
      DArray a -> mapM_ (chargeZones m) (arrElems a)
      _ -> pure ()

clockDate :: Meter -> String -> IO Int
clockDate m input = do
  chargeN m costTimezone
  t <- statementTime m
  local <- throwR (toLocal (mZone m) t)
  if tsInfinite local then throwIO dateOverflow else pure ()
  let w = map toLower (trimS input)
      day = toInteger local `div` toInteger dayMicros + (if w == "tomorrow" then 1 else if w == "yesterday" then -1 else 0)
  if day <= toInteger dateNegInf || day >= toInteger datePosInf then throwIO dateOverflow else pure (fromInteger day)

trimS :: String -> String
trimS = f . f where f = reverse . dropWhile (\c -> c == ' ' || (c >= '\t' && c <= '\r'))

-- | Timestamp input; an offset-less timestamptz reads in the session zone (one timezone unit).
parseTimestampM :: Maybe Meter -> String -> Bool -> IO Int64
parseTimestampM meter input zoned = do
  let text = trimS input
  case infinityWord text of
    1 -> pure maxI64
    -1 -> pure minI64
    _ -> do
      f <- throwR (parseTimestampFields text)
      let time = ((toInteger (tfHour f) * 60 + toInteger (tfMinute f)) * 60 + toInteger (tfSecond f) - (if zoned then toInteger (tfOffset f) else 0)) * 1000000 + toInteger (tfMicros f)
      r <- throwR (assemble (daysFromCivil (tfYear f) (tfMonth f) (tfDay f)) time)
      if zoned && not (tfHasOffset f)
        then case meter of
          Just m -> chargeN m costTimezone >> throwR (toInstant (mZone m) r)
          Nothing -> pure r
        else pure r

-- Scalar input functions -------------------------------------------------------------------------

isSpaceC :: Char -> Bool
isSpaceC c = c == ' ' || (c >= '\t' && c <= '\r')

parseInteger :: String -> SqlType -> Result Integer
parseInteger input target = do
  let text = trimS input
      (neg, r0) = case text of
        ('+' : r) -> (False, r)
        ('-' : r) -> (True, r)
        _ -> (False, text)
      (radix, r1) = case r0 of
        ('0' : p : r) | p `elem` ("xX" :: String) -> (16, r)
        ('0' : p : r) | p `elem` ("oO" :: String) -> (8, r)
        ('0' : p : r) | p `elem` ("bB" :: String) -> (2, r)
        _ -> (10 :: Integer, r0)
      (lo, hi) = integerBounds (tKind target)
      go acc seen sep [] = if not seen || sep then Left invalidI else Right acc
      go acc seen sep (c : cs)
        | c == '_' = if sep || (not seen && radix == 10) then Left invalidI else go acc seen True cs
        | otherwise =
            let d = if isDigit c then toInteger (ord c - 48) else if isAsciiLower c && c <= 'f' then toInteger (ord c - 87) else if isAsciiUpper c && c <= 'F' then toInteger (ord c - 55) else -1
             in if d < 0 || d >= radix
                  then Left invalidI
                  else
                    let acc' = acc * radix + d
                     in if acc' > toInteger hi + 1 then Left (overflow ("value \"" ++ input ++ "\" is out of range for type " ++ typeName target)) else go acc' True False cs
  mag <- go 0 False False r1
  let v = if neg then negate mag else mag
  if v < toInteger lo || v > toInteger hi then Left (overflow ("value \"" ++ input ++ "\" is out of range for type " ++ typeName target)) else Right v
  where
    invalidI = invalidText ("invalid input syntax for type " ++ typeName target ++ ": \"" ++ input ++ "\"")

parseBoolean :: String -> Result Bool
parseBoolean input =
  let text = map toLower (trimS input)
   in if
        | text == "1" -> Right True
        | text == "0" -> Right False
        | not (null text) ->
            let yes = any (text `isPrefixOf`) ["true", "yes", "on"]
                no = any (text `isPrefixOf`) ["false", "no", "off"]
             in if yes /= no then Right yes else Left bad
        | otherwise -> Left bad
  where
    bad = invalidText ("invalid input syntax for type boolean: \"" ++ input ++ "\"")

-- | float8in / float4in: shortest-path decimal text, NaN/Infinity words, overflow traps.
parseFloat :: String -> SqlType -> Result Value
parseFloat input t = do
  let text = trimS input
      (neg, rest) = case text of
        ('-' : r) -> (True, r)
        ('+' : r) -> (False, r)
        _ -> (False, text)
      word = map toLower rest
  if
    | word == "nan" -> valueOfFloat t (0 / 0)
    | word == "inf" || word == "infinity" -> valueOfFloat t (if neg then -1 / 0 else 1 / 0)
    | otherwise -> do
        let (mant, after) = span (\c -> isDigit c || c == '.') rest
            digitsSeen = any isDigit mant
            points = length (filter (== '.') mant)
            nonzero = any (\c -> isDigit c && c /= '0') mant
        if not digitsSeen || points > 1 then Left bad else pure ()
        expo <- case after of
          [] -> Right 0
          (e : r) | e == 'e' || e == 'E' ->
            let (sg, r1) = case r of ('+' : x) -> (1, x); ('-' : x) -> (-1, x); _ -> (1 :: Integer, r)
             in if not (null r1) && all isDigit r1 then Right (sg * read r1) else Left bad
          _ -> Left bad
        let (ip, fp) = break (== '.') mant
            frac = drop 1 fp
            coef = read ('0' : ip ++ frac) :: Integer
            e10 = expo - toInteger (length frac)
            value = if coef == 0 then 0 else toDouble t coef e10
            signed = if neg then negate value else value
        if isInfinite value || (value == 0 && nonzero) then Left (overflow ("\"" ++ input ++ "\" is out of range for type " ++ typeName t)) else pure ()
        valueOfFloat t signed
  where
    bad = invalidText ("invalid input syntax for type " ++ (if tKind t == KF32 then "real" else "double precision") ++ ": \"" ++ input ++ "\"")
    -- exact rational → nearest double (or float) using Haskell's correctly-rounded fromRational
    toDouble ty c e
      | e > 400 = 1 / 0
      | e < -400 - toInteger (length (show c)) = 0
      | tKind ty == KF32 = float2Double (fromRational (if e >= 0 then fromInteger (c * 10 ^ e) else fromInteger c / fromInteger (10 ^ negate e)))
      | otherwise = fromRational (if e >= 0 then fromInteger (c * 10 ^ e) else fromInteger c / fromInteger (10 ^ negate e))

parseBytea :: String -> Result B.ByteString
parseBytea text
  | "\\x" `isPrefixOf` text = either (const (Left (invalidText "invalid input syntax for type bytea"))) Right (decodeBinary (drop 2 text) "hex") `orRaise` decodeBinary (drop 2 text) "hex"
  | otherwise = either (\e -> Left (invalidText (errMessage e))) Right (decodeBinary text "escape")
  where
    orRaise _ r = case r of
      Left e -> Left (invalidText (errMessage e))
      Right v -> Right v

base64Alphabet :: String
base64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

checkFormat :: String -> Result String
checkFormat orig =
  let f = map toLower orig
   in if f `elem` ["hex", "base64", "escape"] then Right f else Left (sqlError "22023" ("unrecognized encoding: \"" ++ orig ++ "\""))

encodeBinary :: B.ByteString -> String -> Result String
encodeBinary bytes fmt0 = do
  fmt <- checkFormat fmt0
  pure $ case fmt of
    "hex" -> concatMap (\w -> let s = hexW w in s) (B.unpack bytes)
    "escape" -> concatMap esc (B.unpack bytes)
    _ -> b64 (B.unpack bytes) 0
  where
    hexW w = [hd (fromIntegral w `shiftR` 4), hd (fromIntegral w .&. 15)]
    hd n = "0123456789abcdef" !! n
    esc b
      | b == 92 = "\\\\"
      | b == 0 || b >= 128 = ['\\', chr (48 + fromIntegral (b `shiftR` 6)), chr (48 + fromIntegral ((b `shiftR` 3) .&. 7)), chr (48 + fromIntegral (b .&. 7))]
      | otherwise = [chr (fromIntegral b)]
    b64 :: [Word8] -> Int -> String
    b64 [] _ = ""
    b64 ws col =
      let (grp, rest) = splitAt 3 ws
          n = length grp
          bits = foldl (\a (i, w) -> a .|. (fromIntegral w `shiftL` (16 - 8 * i))) (0 :: Int) (zip [0 ..] grp)
          c i = base64Alphabet !! ((bits `shiftR` (18 - 6 * i)) .&. 63)
          out = [c 0, c 1, if n >= 2 then c 2 else '=', if n >= 3 then c 3 else '=']
          col' = col + 4
          (nl, col'') = if n >= 3 && col' == 76 then ("\n", 0) else ("", col')
       in out ++ nl ++ b64 rest col''

decodeBinary :: String -> String -> Result B.ByteString
decodeBinary text fmt0 = do
  fmt <- checkFormat fmt0
  case fmt of
    "hex" -> B.pack <$> hexGo text Nothing
    "escape" -> B.pack <$> escGo (B.unpack (encode text))
    _ -> B.pack <$> b64Go text 0 0 3 []
  where
    ws c = c == ' ' || c == '\t' || c == '\n' || c == '\r'
    hexGo [] hi = case hi of Nothing -> Right []; Just _ -> Left (sqlError "22023" "invalid hexadecimal data: odd number of digits")
    hexGo (c : cs) hi
      | ws c, Nothing <- hi = hexGo cs hi
      | isHexDigit c && ord c < 128 = case hi of
          Nothing -> hexGo cs (Just (digitToInt c))
          Just h -> (fromIntegral (h * 16 + digitToInt c) :) <$> hexGo cs Nothing
      | otherwise = Left (sqlError "22023" ("invalid hexadecimal digit: \"" ++ [c] ++ "\""))
    escGo [] = Right []
    escGo (b : bs)
      | b /= 92 = (b :) <$> escGo bs
      | (92 : r) <- bs = (92 :) <$> escGo r
      | (x : y : z : r) <- bs, x >= 48 && x <= 51, y >= 48 && y <= 55, z >= 48 && z <= 55 =
          ((x - 48) * 64 + (y - 48) * 8 + (z - 48) :) <$> escGo r
      | otherwise = Left (invalidText "invalid input syntax for type bytea")
    b64Go :: String -> Int -> Int -> Int -> [Word8] -> Result [Word8]
    b64Go [] pos _ _ acc = if pos /= 0 then Left (sqlError "22023" "invalid base64 end sequence") else Right (reverse acc)
    b64Go (c : cs) pos bits outB acc
      | ws c = b64Go cs pos bits outB acc
      | c == '=' = do
          if pos < 2 then Left (sqlError "22023" "unexpected \"=\" while decoding base64 sequence") else pure ()
          let outB' = if outB == 3 then pos - 1 else outB
          step 0 outB'
      | otherwise = case elemIndex c base64Alphabet of
          Nothing -> Left (sqlError "22023" ("invalid symbol \"" ++ [c] ++ "\" found while decoding base64 sequence"))
          Just v -> step (if outB /= 3 then 0 else v) outB
      where
        step v ob =
          let bits' = (bits `shiftL` 6) .|. v
              pos' = pos + 1
           in if pos' == 4
                then
                  let out = [fromIntegral ((bits' `shiftR` 16) .&. 255)] ++ (if ob > 1 then [fromIntegral ((bits' `shiftR` 8) .&. 255)] else []) ++ (if ob > 2 then [fromIntegral (bits' .&. 255)] else [])
                   in b64Go cs 0 0 3 (reverse out ++ acc)
                else b64Go cs pos' bits' ob acc

parseUuid :: String -> Result (Word64, Word64)
parseUuid text = do
  let body0 = if take 1 text == "{" then (if length text >= 2 && last text == '}' then Just (init (drop 1 text)) else Nothing) else Just text
  body <- maybe (Left bad) Right body0
  bytes <- go body (0 :: Int) []
  pure (uuidFromBytes (B.pack bytes))
  where
    bad = invalidText ("invalid input syntax for type uuid: \"" ++ text ++ "\"")
    go s i acc
      | i == 16 = if null s then Right (reverse acc) else Left bad
      | otherwise = case s of
          (a : b : r) | isHexDigit a && isHexDigit b && ord a < 128 && ord b < 128 ->
            let byte = fromIntegral (digitToInt a * 16 + digitToInt b)
                r' = case r of ('-' : x) | odd i && i < 15 -> x; _ -> r
             in go r' (i + 1) (byte : acc)
          _ -> Left bad

uuidFromBytes :: B.ByteString -> (Word64, Word64)
uuidFromBytes b =
  let w8 = map fromIntegral (B.unpack b) :: [Word64]
      be = foldl (\a x -> a `shiftL` 8 .|. x) 0
   in (be (take 8 w8), be (drop 8 w8))

uuidBytes :: Word64 -> Word64 -> B.ByteString
uuidBytes h l = B.pack [fromIntegral (w `shiftR` (56 - 8 * i)) | w <- [h, l], i <- [0 .. 7]]

-- Intervals --------------------------------------------------------------------------------------

intervalInvalid :: SqlError
intervalInvalid = sqlError "22007" "invalid input syntax for type interval"

parseInterval :: String -> Result Interval
parseInterval t = parseIntervalQ t 0

intervalNegate :: Interval -> Result Interval
intervalNegate (Interval m d u) =
  if m == minBound32 || d == minBound32 || u == minBound then Left dateOverflow else Right (Interval (negate m) (negate d) (negate u))

minBound32 :: Int
minBound32 = -2147483648

-- | interval_in with an optional qualifier code (interval.md §3, §6.1).
parseIntervalQ :: String -> Int -> Result Interval
parseIntervalQ input qualifier = mapErr (if take 1 input == "P" then iso input else fields input qualifier)
  where
    mapErr r = case r of
      Left e
        | errCode e `elem` ["22003", "22008"] -> Left dateOverflow
        | errCode e == "22P02" -> Left intervalInvalid
        | otherwise -> Left e
      Right v -> Right v

unitsList :: [String]
unitsList = ["millennium", "century", "decade", "year", "month", "week", "day", "hour", "minute", "second", "milliseconds", "microseconds"]

unitBit :: String -> Int
unitBit u = maybe 0 (shiftL 1) (elemIndex u unitsList)

timeMask :: Int
timeMask = foldl (.|.) 0 (map unitBit ["hour", "minute", "second", "milliseconds", "microseconds"])

data Acc = Acc {accYears :: Integer, accMonths :: Integer, accDays :: Integer, accMicros :: Integer}

accApply :: String -> Decimal -> Acc -> Result Acc
accApply unit value acc = case unit of
  "millennium" -> mulBy 1000 >>= \v -> accApply "year" v acc
  "century" -> mulBy 100 >>= \v -> accApply "year" v acc
  "decade" -> mulBy 10 >>= \v -> accApply "year" v acc
  "year" -> do
    whole <- decTruncate 0 value
    w <- decToIntegerExact whole
    frac <- decSub value whole >>= \f -> decMul f (decFromInteger 12)
    r <- halfEven frac
    checkI (accYears acc + w) >> pure acc {accYears = accYears acc + w, accMonths = accMonths acc + r}
  "month" -> do
    whole <- decTruncate 0 value
    w <- decToIntegerExact whole
    frac <- decSub value whole >>= \f -> decMul f (decFromInteger 30)
    accApply "day" frac acc {accMonths = accMonths acc + w}
  "week" -> mulBy 7 >>= \v -> accApply "day" v acc
  "day" -> do
    whole <- decTruncate 0 value
    w <- decToIntegerExact whole
    frac <- decSub value whole >>= \f -> decMul f (decFromInteger (toInteger dayMicros))
    u <- decToIntegerRounded frac
    pure acc {accDays = accDays acc + w, accMicros = accMicros acc + u}
  "hour" -> micro 3600000000
  "minute" -> micro 60000000
  "second" -> micro 1000000
  "milliseconds" -> micro 1000
  "microseconds" -> micro 1
  _ -> Left intervalInvalid
  where
    mulBy n = decMul value (decFromInteger n)
    micro f = do
      v <- decMul value (decFromInteger f)
      u <- decToIntegerRounded v
      pure acc {accMicros = accMicros acc + u}
    checkI x = if x < -2147483648 || x > 2147483647 then Left dateOverflow else Right ()

halfEven :: Decimal -> Result Integer
halfEven v = do
  r <- decToIntegerRounded v
  t <- decTruncate 0 (decAbs v)
  frac <- decSub (decAbs v) t
  pure $ if frac == Decimal 5 1 && odd r then r + (if decIsNegative v then 1 else -1) else r

accFinish :: Acc -> Result Interval
accFinish (Acc y m d u) = do
  let months = y * 12 + m
  if months < -2147483648 || months > 2147483647 || d < -2147483648 || d > 2147483647 || u < toInteger (minBound :: Int64) || u > toInteger (maxBound :: Int64)
    then Left dateOverflow
    else Right (Interval (fromInteger months) (fromInteger d) (fromInteger u))

letterC :: Char -> Bool
letterC c = isAsciiLower c || isAsciiUpper c

fields :: String -> Int -> Result Interval
fields input qualifier = do
  toks0 <- tokenize input
  if null toks0 then Left intervalInvalid else pure ()
  let ago = last toks0 == "ago"
      toks = if ago then init toks0 else toks0
  if null toks then Left intervalInvalid else pure ()
  if ago && not (letterC (head (last toks))) && ':' `notElem` last toks then Left intervalInvalid else pure ()
  let startUnit = if qualifier == 0 then "second" else intervalQualifierLeast qualifier
  (acc, pending) <- go (reverse toks) startUnit False 0 (Acc 0 0 0 0)
  if pending then Left intervalInvalid else pure ()
  r <- accFinish acc
  if ago then intervalNegate r else Right r
  where
    go [] _ pending _ acc = Right (acc, pending)
    go (f : rest) unit pending mask acc
      | f == "at" || f == "on" = go rest "second" False mask acc
      | letterC (head f) =
          if pending then Left intervalInvalid else do
            u <- unitOf f
            go rest u True mask acc
      | ':' `elem` f = do
          u <- timeField f (qualifier == 13)
          let claims = timeMask
          if mask .&. claims /= 0 then Left intervalInvalid else go rest "day" False (mask .|. claims) acc {accMicros = u}
      | otherwise =
          let start = if take 1 f `elem` ["-", "+"] then 1 else 0
           in case elemIndex '-' (drop start f) of
                Just i -> do
                  let dash = i + start
                  years <- decParse (take dash f) >>= decToIntegerExact
                  months <- if dash + 1 == length f then Right 0 else decParse (drop (dash + 1) f) >>= decToIntegerExact
                  if months < 0 || months > 11 then Left dateOverflow else pure ()
                  let total = years * 12 + (if take 1 f == "-" then negate months else months)
                      claims = unitBit "month"
                  if mask .&. claims /= 0 then Left intervalInvalid else go rest "month" False (mask .|. claims) acc {accMonths = accMonths acc + total}
                Nothing -> do
                  n <- number f
                  acc' <- accApply unit n acc
                  -- PG reads right to left: a running total out of range at this field is 22008,
                  -- reported before a duplicate field's 22007
                  _ <- accFinish acc'
                  let claims0 = unitBit unit
                      claims = if unit == "second" && nonzeroFraction f then claims0 .|. unitBit "milliseconds" .|. unitBit "microseconds" else claims0
                      unit' = if unit == "hour" then "day" else unit
                  if mask .&. claims /= 0 then Left intervalInvalid else go rest unit' False (mask .|. claims) acc'
    nonzeroFraction s = case dropWhile (/= '.') s of
      ('.' : r) -> any (/= '0') r
      _ -> False
    unitOf w
      | w == "m" = Left intervalInvalid
      | otherwise =
          let tok = take tokenMaxLen w
           in case [v | (_, t, ty, v) <- datetimeFacts, t == tok, ty == "units", v `elem` unitsList] of
                (v : _) -> Right v
                [] -> Left intervalInvalid

number :: String -> Result Decimal
number t0 =
  let t = case elemIndex '.' t0 of
        Just p | length t0 > p + 26 -> take (p + 26) t0
        _ -> t0
   in decParse t

timeField :: String -> Bool -> Result Integer
timeField input minuteSecond = do
  let neg = take 1 input == "-"
      text = if take 1 input `elem` ["-", "+"] then drop 1 input else input
      parts = splitOn ':' text
  if length parts < 2 || length parts > 3 then Left intervalInvalid else pure ()
  first <- number (parts !! 0)
  second <- number (parts !! 1)
  if decIsNegative first || dScale first /= 0 || decIsNegative second then Left intervalInvalid else pure ()
  secs <-
    if length parts == 2 && ('.' `elem` (parts !! 1) || minuteSecond)
      then do
        if minuteSecond && first > decFromInteger 59 then Left dateOverflow else pure ()
        if second > decFromInteger 60 then Left dateOverflow else pure ()
        a <- decMul first (decFromInteger 60)
        decAdd a second
      else do
        if dScale second /= 0 || second > decFromInteger 59 then Left dateOverflow else pure ()
        lst <- if length parts == 3 then number (parts !! 2) else Right (decFromInteger 0)
        if decIsNegative lst || lst > decFromInteger 60 then Left dateOverflow else pure ()
        a <- decMul first (decFromInteger 3600)
        b <- decMul second (decFromInteger 60)
        ab <- decAdd a b
        decAdd ab lst
  u <- decMul secs (decFromInteger 1000000) >>= decToIntegerRounded
  pure (if neg then negate u else u)

splitOn :: Char -> String -> [String]
splitOn c s = case break (== c) s of
  (a, []) -> [a]
  (a, _ : r) -> a : splitOn c r

tokenize :: String -> Result [String]
tokenize = go [] 0
  where
    go acc bytes s = case s of
      [] -> Right (reverse acc)
      (c : r)
        | isSpaceC c -> go acc bytes r
        | ord c > 127 || ord c < 32 -> Left intervalInvalid
        | otherwise -> do
            let (sign, r1) = if c == '+' || c == '-' then ([c], dropWhile isSpaceC r) else ("", s)
            case r1 of
              [] -> Left intervalInvalid
              (d : _)
                | isDigit d || d == '.' -> do
                    let (body, r2) = span (\x -> isDigit x || x `elem` (".:-/" :: String)) r1
                    emit (sign ++ body) r2
                | letterC d -> do
                    let (body, r2) = span letterC r1
                    case r2 of
                      (x : _) | isDigit x || x `elem` ("-+./" :: String) -> Left intervalInvalid
                      _ -> emit (sign ++ map toLower body) r2
                | otherwise -> if not (null sign) then Left intervalInvalid else go acc bytes (drop 1 r1)
      where
        emit f rest =
          let bytes' = bytes + length f + 1
           in if bytes' > 256 || length acc == 25 then Left intervalInvalid else go (f : acc) bytes' rest

iso :: String -> Result Interval
iso text
  | text == "PT" = accFinish (Acc 0 0 0 0)
  | otherwise = go (drop 1 text) False False (Acc 0 0 0 0)
  where
    go [] _ anyF acc = if anyF then accFinish acc else Left intervalInvalid
    go ('T' : r) inTime anyF acc = if inTime then Left intervalInvalid else go r True anyF acc
    go s inTime _ acc = do
      (v, rest) <- isoNumber s
      case rest of
        [] -> isoAlternative text
        (c : _) | c `elem` ("-:T" :: String) -> isoAlternative text
        (d : r) -> do
          let unit = case d of
                'Y' -> if inTime then "" else "year"
                'M' -> if inTime then "minute" else "month"
                'W' -> if inTime then "" else "week"
                'D' -> if inTime then "" else "day"
                'H' -> if inTime then "hour" else ""
                'S' -> if inTime then "second" else ""
                _ -> ""
          if null unit then Left intervalInvalid else pure ()
          acc' <- accApply unit v acc
          go r inTime True acc'

isoAlternative :: String -> Result Interval
isoAlternative input = do
  let halves = splitOn 'T' (drop 1 input)
  if length halves > 2 then Left intervalInvalid else pure ()
  let date = head halves
  acc1 <-
    if null date
      then Right (Acc 0 0 0 0)
      else do
        let fs0 = splitOn '-' date
            fs = if length fs0 == 1 && length date == 8 && all isDigit date then [take 4 date, take 2 (drop 4 date), drop 6 date] else fs0
        if length fs > 3 then Left intervalInvalid else pure ()
        foldl (\a (u, f) -> a >>= \acc -> number f >>= \n -> accApply u n acc) (Right (Acc 0 0 0 0)) (zip ["year", "month", "day"] fs)
  acc2 <-
    if length halves == 2 && not (null (halves !! 1))
      then do
        let time = halves !! 1
            fs0 = splitOn ':' time
            integral = takeWhile (/= '.') time
            point = dropWhile (/= '.') time
        (fs, acc1') <-
          if length fs0 == 1 && length integral == 6 && all isDigit integral
            then do
              a <- if not (null point) then number ('0' : point) >>= \n -> accApply "microseconds" n acc1 else Right acc1
              pure ([take 2 integral, take 2 (drop 2 integral), drop 4 integral], a)
            else pure (fs0, acc1)
        if length fs > 3 then Left intervalInvalid else pure ()
        foldl (\a (u, f) -> a >>= \acc -> number f >>= \n -> accApply u n acc) (Right acc1') (zip ["hour", "minute", "second"] fs)
      else Right acc1
  accFinish acc2

isoNumber :: String -> Result (Decimal, String)
isoNumber s0 = do
  let (neg, s1) = case s0 of ('-' : r) -> (True, r); _ -> (False, s0)
  if null s1 then Left intervalInvalid else pure ()
  if take 3 s1 `elem` ["inf", "nan"] then Left dateOverflow else pure ()
  if take 2 s1 `elem` ["0x", "0X"]
    then hexNumber neg (drop 2 s1)
    else do
      let (mant, r1) = spanDigitsPoint s1
      if null mant || mant == "." then Left intervalInvalid else pure ()
      (ex, r2) <- case r1 of
        (e : r) | e == 'e' || e == 'E' ->
          let (sg, r') = case r of ('-' : x) -> ("-", x); ('+' : x) -> ("+", x); _ -> ("", r)
              (ds, r'') = span isDigit r'
           in if null ds then Left intervalInvalid else Right ("e" ++ sg ++ ds, r'')
        _ -> Right ("", r1)
      if all (\c -> c == '0' || c == '.') mant
        then Right (decZero 0, r2)
        else do
          v <- either (const (Left intervalInvalid)) Right (decParse ((if neg then "-" else "") ++ mant ++ ex))
          let mag = decAbs v
          maxD <- decParse "1.797693134862315708145274237317043567981e308"
          minD <- decParse "2.225073858507201383090232717332404064219e-308"
          if mag > maxD || mag < minD then Left intervalInvalid else pure ()
          if mag > decFromInteger 1000000000000000 then Left dateOverflow else pure ()
          Right (v, r2)
  where
    spanDigitsPoint s =
      let go acc pt r = case r of
            ('.' : x) | not pt -> go ('.' : acc) True x
            (c : x) | isDigit c -> go (c : acc) pt x
            _ -> (reverse acc, r)
       in go [] False s
    hexNumber neg s = do
      let go acc frac pt r = case r of
            ('.' : x) | not pt -> go acc frac True x
            (c : x) | isHexDigit c && ord c < 128 -> go (c : acc) (if pt then frac + 1 else frac) pt x
            _ -> (reverse acc, frac, r)
          (ds, frac, r1) = go [] (0 :: Int) False s
      if null ds then Left intervalInvalid else pure ()
      (ex, r2) <- case r1 of
        (p : r) | p == 'p' || p == 'P' ->
          let (sg, r') = case r of ('-' : x) -> (-1, x); ('+' : x) -> (1, x); _ -> (1 :: Integer, r)
              (dd, r'') = span isDigit r'
           in if null dd then Left intervalInvalid else Right (sg * read dd, r'')
        _ -> Right (0, r1)
      let mant = fst (head (readHex ds)) :: Integer
      if mant == 0
        then Right (decZero 0, r2)
        else do
          let shift = ex - 4 * toInteger frac
              bits = toInteger (length (takeWhile (> 0) (iterate (`div` 2) mant)))
              weight = bits - 1 + shift
              trailing = toInteger (length (takeWhile (== 0) (map (`mod` 2) (iterate (`div` 2) mant))))
          if weight > 1023 || weight < -1074 || (weight < -1022 && shift + trailing < -1074) then Left intervalInvalid else pure ()
          if weight > 50 then Left dateOverflow else pure ()
          if weight < -100
            then Right (decZero 0, r2)
            else do
              v <-
                if shift >= 0
                  then decMul (decFromInteger mant) (decFromInteger (2 ^ shift))
                  else decDivInternal (decFromInteger mant) (decFromInteger (2 ^ negate shift)) 25
              Right (if neg then decNegate v else v, r2)

-- | Apply an interval column's qualifier and precision (interval.md §6.1).
intervalConstrain :: SqlType -> Interval -> Result Interval
intervalConstrain t (Interval m d u) = do
  let least = if tScale t <= 0 then "second" else intervalQualifierLeast (tScale t)
      (m1, d1, u1) = case least of
        "year" -> ((m `quot` 12) * 12, 0, 0)
        "month" -> (m, 0, 0)
        "day" -> (m, d, 0)
        "hour" -> (m, d, (u `quot` 3600000000) * 3600000000)
        "minute" -> (m, d, (u `quot` 60000000) * 60000000)
        _ -> (m, d, u)
  u2 <-
    if tPrecision t >= 0 && tPrecision t < 6
      then do
        let factor = 10 ^ (6 - tPrecision t) :: Integer
            ui = toInteger u1
            remd = ui `rem` factor
            delta = if abs remd * 2 >= factor then (if ui < 0 then negate factor else factor) - remd else negate remd
            r = ui + delta
        if r < toInteger (minBound :: Int64) || r > toInteger (maxBound :: Int64) then Left dateOverflow else Right (fromInteger r)
      else Right u1
  pure (Interval m1 d1 u2)

-- Arrays / ranges / composites -------------------------------------------------------------------

arrayInvalid :: SqlError
arrayInvalid = invalidText "malformed array literal"

-- | array_in: bounded recursive grammar; elements convert through the element type's input.
parseArray :: Maybe Meter -> String -> SqlType -> IO SqlArr
parseArray meter text element = do
  (dims, lowers, toks) <- throwR (arrayShape (const (Right ())) text)
  vals <- mapM elementValue toks
  if product' dims /= length vals then throwIO arrayInvalid else pure ()
  pure (SqlArr dims lowers vals)
  where
    product' [] = 0
    product' ds = product ds
    elementValue (Nothing) = pure (nullOf element)
    elementValue (Just tok) = literalValue meter tok element

-- | Returns dims, lower bounds and element tokens (Nothing = NULL).
arrayShape :: (String -> Result ()) -> String -> Result ([Int], [Int], [Maybe String])
arrayShape check text = do
  (bounds, r0) <- boundsPrefix (skipWs text) []
  (dims, toks, r1) <- level 0 r0
  if not (null (skipWs r1)) then Left arrayInvalid else pure ()
  lowers <-
    if null bounds
      then Right (replicate (length dims) 1)
      else
        if length bounds /= length dims || or (zipWith (\(_, len) d -> len /= d) bounds dims)
          then Left arrayInvalid
          else Right (map fst bounds)
  pure (dims, lowers, toks)
  where
    skipWs = dropWhile wsA
    wsA c = c `elem` (" \t\n\r\f\v" :: String)
    boundsPrefix s acc = case s of
      ('[' : r) -> do
        if length acc >= 6 then Left arrayInvalid else pure ()
        -- [u] or [l:u], no whitespace inside the brackets (array.md §7)
        (first, r1) <- num r
        (start, end, r3) <- case r1 of
          (':' : r2) -> do
            (e, r3') <- num r2
            Right (first, e, r3')
          _ -> Right (1, first, r1)
        r4 <- case r3 of
          (']' : x) -> Right x
          _ -> Left arrayInvalid
        let len = toInteger end - toInteger start + 1
        if len <= 0 then Left (sqlError "2202E" "upper bound cannot be less than lower bound") else pure ()
        if len > 2147483647 || end == 2147483647 then Left (sqlError "54000" "array bound out of range") else pure ()
        boundsPrefix (skipWs r4) (acc ++ [(start, fromInteger len)])
      _ -> if null acc then Right ([], s) else do
        r <- expectC '=' s
        Right (acc, r)
    num s = do
      let s1 = s
          (sg, s2) = case s1 of (c : x) | c == '-' || c == '+' -> ([c], x); _ -> ("", s1)
          (ds, s3) = span isDigit s2
      if null ds then Left arrayInvalid else pure ()
      let v = read (if sg == "-" then '-' : ds else ds) :: Integer
      if v < -2147483648 || v > 2147483647 then Left (sqlError "54000" "array bound out of range") else pure ()
      Right (fromInteger v, s3)
    expectC c s = case skipWs s of
      (x : r) | x == c -> Right r
      _ -> Left arrayInvalid
    level :: Int -> String -> Result ([Int], [Maybe String], String)
    level depth s = do
      if depth >= 6 then Left arrayInvalid else pure ()
      r0 <- expectC '{' s
      case skipWs r0 of
        ('}' : r1) -> Right ([], [], r1)
        r1 -> do
          let nestedL = take 1 r1 == "{"
          (count, child, toks, r2) <- items depth nestedL r1 0 Nothing []
          r3 <- expectC '}' r2
          case (nestedL, child) of
            (True, Just []) -> Right ([], [], r3)
            (True, Just ch) -> Right (count : ch, toks, r3)
            _ -> Right ([count], toks, r3)
    items depth nestedL s count child acc = do
      let s1 = skipWs s
      (child', toks, rest) <-
        if nestedL
          then do
            if take 1 s1 /= "{" then Left arrayInvalid else pure ()
            (shape, ts, r) <- level (depth + 1) s1
            case child of
              Nothing -> Right (Just shape, ts, r)
              Just c -> if c /= shape then Left arrayInvalid else Right (child, ts, r)
          else do
            if take 1 s1 == "{" then Left arrayInvalid else pure ()
            (t, r) <- token s1
            maybe (pure ()) check t
            Right (child, [t], r)
      let acc' = acc ++ toks
          r' = skipWs rest
      case r' of
        (',' : more) -> items depth nestedL more (count + 1) child' acc'
        _ -> Right (count + 1, child', acc', r')
    token s = case s of
      ('"' : r) -> do
        let go acc x = case x of
              [] -> Left arrayInvalid
              ('"' : y) -> Right (reverse acc, y)
              ('\\' : c : y) -> go (c : acc) y
              ['\\'] -> Left arrayInvalid
              (c : y) -> go (c : acc) y
        (v, r1) <- go [] r
        case skipWs r1 of
          rest@(c : _) | c == ',' || c == '}' -> Right (Just v, rest)
          _ -> Left arrayInvalid
      _ -> do
        let go acc keep escaped x = case x of
              (c : _) | c == ',' || c == '}' -> Right (acc, keep, escaped, x)
              [] -> Right (acc, keep, escaped, x)
              ('\\' : c : y) -> go (acc ++ [c]) (length acc + 1) True y
              ['\\'] -> Left arrayInvalid
              (c : y)
                | c == '"' || c == '{' -> Left arrayInvalid
                | otherwise -> go (acc ++ [c]) (if wsA c then keep else length acc + 1) escaped y
        (acc, keep, escaped, rest) <- go [] 0 False s
        let v = take keep acc
        if null v then Left arrayInvalid else pure ()
        Right (if not escaped && map toLower v == "null" then Nothing else Just v, rest)

parseRange :: Maybe Meter -> String -> SqlType -> IO SqlRange
parseRange meter source element = do
  let text = trimS source
  if map toLower text == "empty"
    then pure rangeEmpty
    else do
      if length text < 3 || head text `notElem` ("[(" :: String) || last text `notElem` (")]" :: String) then throwIO rangeInvalid else pure ()
      let inner = init (drop 1 text)
      (t0, p0, rest0) <- throwR (field inner False)
      rest1 <- case rest0 of
        (',' : r) -> pure r
        _ -> throwIO rangeInvalid
      (t1, p1, rest2) <- throwR (field rest1 True)
      if not (null rest2) then throwIO rangeInvalid else pure ()
      lo <- if p0 then Just <$> literalValue meter t0 element else pure Nothing
      hi <- if p1 then Just <$> literalValue meter t1 element else pure Nothing
      throwR (rangeCreate element lo hi (head text == '[') (last text == ']'))
  where
    rangeInvalid = invalidText "malformed range literal"
    field s second = go [] False False s
      where
        go acc quoted was x = case x of
          [] -> if quoted then Left rangeInvalid else Right (reverse acc, was || not (null acc), [])
          ('\\' : c : y) -> go (c : acc) quoted was y
          ['\\'] -> Left rangeInvalid
          ('"' : '"' : y) | quoted -> go ('"' : acc) quoted True y
          ('"' : y) -> go acc (not quoted) True y
          (',' : y) | not quoted -> if second then Left rangeInvalid else Right (reverse acc, was || not (null acc), ',' : y)
          (c : y) | not quoted && c `elem` ("[]()" :: String) -> Left rangeInvalid
          (c : y) -> go (c : acc) quoted was y

-- | The assignment coercion of one value: a length-limited text type raises 22001 unless the
-- excess is spaces (a bpchar pads), and an array's element typmod applies to each element
-- (array.md §13).
assignValue :: SqlType -> Value -> IO Value
assignValue target v0 = do
  -- bpchar → text strips its padding (bpchar.md §6)
  let v = if tKind (vType v0) == KBpchar && tKind target == KText && not (isNull v0) then vText (cmpText v0) else v0
  case vDatum v of
    DText s | tKind target == KBpchar -> Value target . DText <$> throwR (assignBpchar (tMaxLength target) s)
    DText s | tKind target == KText && tMaxLength target >= 0 && length s > tMaxLength target -> do
      let (keep, rest) = splitAt (tMaxLength target) s
      unless (all (== ' ') rest) $ throwIO (sqlError "22001" ("value too long for type character varying(" ++ show (tMaxLength target) ++ ")"))
      pure (Value target (DText keep))
    DArray a
      | tKind target == KArray
      , Just et <- tElement target
      , tKind et `elem` [KText, KBpchar]
      , tMaxLength et >= 0 -> do
          es <- mapM (\e -> if isNull e then pure (nullOf et) else assignValue et e) (arrElems a)
          pure (Value target (DArray a {arrElems = es}))
    _ -> castValue Nothing v target

-- record_in and ALTER without USING apply the declared length after
-- conversion to the unmodified base type (including array elements).
characterLimit :: SqlType -> Bool
characterLimit ty = case tElement ty of
  Just el | tKind ty == KArray -> characterLimit el
  _ -> tKind ty `elem` [KText, KBpchar] && tMaxLength ty >= 0

fieldInput :: Maybe Meter -> String -> SqlType -> IO Value
fieldInput meter tok ty
  | tKind ty == KArray, Just el <- tElement ty, characterLimit el = do
      -- Check each token before reading its delimiter or a later token.
      let check s = () <$ assignBpchar (tMaxLength el) s
      (dims, lowers, tokens) <- throwR (arrayShape check tok)
      vals <- mapM (maybe (pure (nullOf el)) (\s -> assignValue el (vText s))) tokens
      pure (Value ty (DArray (SqlArr dims lowers vals)))
  | characterLimit ty = literalValue meter tok (withoutModifiers ty) >>= assignValue ty
  | otherwise = literalValue meter tok ty

parseComposite :: Maybe Meter -> String -> SqlType -> IO Value
parseComposite meter source t = do
  let text = trimS source
  if length text < 2 || head text /= '(' || last text /= ')' then throwIO malformed else pure ()
  if text == "()" && null (tFields t)
    then pure (Value t (DRow []))
    else do
      toks <- throwR (fieldsOf (init (drop 1 text)))
      if length toks /= length (tFields t) then throwIO malformed else pure ()
      vals <- sequence [maybe (pure (nullOf (fieldType f))) (\tok -> fieldInput meter tok (fieldType f)) tk | (tk, f) <- zip toks (tFields t)]
      sequence_ [throwIO (sqlError "23502" "NULL composite field") | (v, f) <- zip vals (tFields t), isNull v, fieldNotNull f]
      pure (Value t (DRow vals))
  where
    malformed = invalidText "malformed record literal"
    fieldsOf s = go [] [] False False s
      where
        go out acc quoted any' x = case x of
          [] -> if quoted then Left malformed else Right (reverse (tok acc any' : out))
          ('\\' : c : y) -> go out (c : acc) quoted any' y
          ['\\'] -> Left malformed
          ('"' : '"' : y) | quoted -> go out ('"' : acc) quoted True y
          ('"' : y) -> go out acc (not quoted) True y
          (',' : y) | not quoted -> go (tok acc any' : out) [] False False y
          (c : y) | not quoted && (c == '(' || c == ')') -> Left malformed
          (c : y) -> go out (c : acc) quoted any' y
        tok acc any' = if null acc && not any' then Nothing else Just (reverse acc)

_unused :: Int
_unused = digitToInt '0' + length (show (0 :: Word8))

-- | bpchar's explicit length rule (bpchar.md §3): pad to n code points, or cut to n.
explicitBpchar :: Int -> String -> String
explicitBpchar n t
  | n < 0 = t
  | otherwise = let k = length t in if k >= n then take n t else t ++ replicate (n - k) ' '

-- | bpchar's assignment length rule: pad, or 22001 unless every cut code point is a space.
assignBpchar :: Int -> String -> Either SqlError String
assignBpchar n t
  | n < 0 = Right t
  | otherwise =
      let (keep, rest) = splitAt n t
       in if all (== ' ') rest then Right (explicitBpchar n keep) else Left (sqlError "22001" ("value too long for type character(" ++ show n ++ ")"))
