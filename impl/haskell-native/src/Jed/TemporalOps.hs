-- | Datetime arithmetic and the datetime function surface (spec/design/date.md §6,
-- timestamp.md §2, interval.md §5, timezones.md §6/§9): date/timestamp/interval arithmetic with
-- PostgreSQL's calendar steps (timestamptz steps on the session zone's wall clock), the
-- interval × number cascade in exact rational arithmetic, justification, age, the make_*
-- constructors, date_trunc, EXTRACT / date_part, AT TIME ZONE and current_date. Every arithmetic
-- node and call charges one operator_eval; each zone consultation one timezone unit.
module Jed.TemporalOps
  ( temporalOp
  , temporalCall
  , negInterval
  , intervalScale
  ) where

import Control.Exception (throwIO)
import Control.Monad (forM, unless, when)
import Data.Char (toLower)
import Data.Int (Int64)
import Data.Maybe (fromMaybe, isNothing)
import Data.Ratio (denominator, numerator, (%))
import Jed.Ast
import Jed.AstUtil
import Jed.Casts (throwR)
import Jed.Decimal
import Jed.Error
import Jed.Expr
import Jed.Gen.Costs
import Jed.Gen.DatetimeUnits
import Jed.Meter
import Jed.Resolve (resolve)
import Jed.Temporal
import Jed.Types
import Jed.Value
import Jed.Verbose (spellBinary)
import Jed.Zone
import Jed.Env (envZone, Environment (..))
import qualified Data.ByteString as B
import Data.Bits (shiftL, shiftR, (.&.), (.|.))
import Data.IORef (atomicModifyIORef')
import Data.Word (Word8)
import qualified Data.Map.Strict as M

intervalRange :: SqlError
intervalRange = sqlError "22008" "interval out of range"

tsRange :: SqlError
tsRange = sqlError "22008" "timestamp out of range"

i32Fits :: Integer -> Bool
i32Fits n = n >= -2147483648 && n <= 2147483647

i64Fits :: Integer -> Bool
i64Fits n = n >= toInteger (minBound :: Int64) && n <= toInteger (maxBound :: Int64)

mkInterval :: Integer -> Integer -> Integer -> Either SqlError Interval
mkInterval mo d us
  | i32Fits mo && i32Fits d && i64Fits us = Right (Interval (fromInteger mo) (fromInteger d) (fromInteger us))
  | otherwise = Left intervalRange

finiteTs :: Integer -> Either SqlError Int64
finiteTs t
  | t <= toInteger minI64 || t >= toInteger maxI64 = Left tsRange
  | otherwise = Right (fromInteger t)

intervalOf :: Value -> Interval
intervalOf v = case vDatum v of
  DInterval i -> i
  _ -> Interval 0 0 0

tsOf :: Value -> Int64
tsOf v = case vDatum v of
  DTs u -> u
  _ -> 0

dateOf :: Value -> Int
dateOf v = case vDatum v of
  DDate d -> d
  _ -> 0

numOf :: Value -> Rational
numOf v = case vDatum v of
  DInt n -> toRational n
  DDec d -> toRational (dCoef d) / (10 ^ dScale d)
  DFloat f -> toRational f
  _ -> 0

isNumber :: SqlType -> Bool
isNumber t = isInteger t || tKind t == KDecimal

-- Calendar steps (timestamp.md §2, PostgreSQL timestamp_pl_interval) ---------------------------------

-- | Add months with day-of-month clamping to a wall-clock micros value.
addMonths :: Int64 -> Integer -> Either SqlError Int64
addMonths ts months
  | months == 0 = Right ts
  | otherwise = do
      let t = toInteger ts
          day = t `div` toInteger dayMicros
          time = t `mod` toInteger dayMicros
          (y, m, d) = civilFromDays day
          total = y * 12 + toInteger (m - 1) + months
          y' = total `div` 12
          m' = fromInteger (total `mod` 12) + 1
          d' = min d (monthDays y' m')
      finiteTs (daysFromCivil y' m' d' * toInteger dayMicros + time)

addDays :: Int64 -> Integer -> Either SqlError Int64
addDays ts days
  | days == 0 = Right ts
  | otherwise = finiteTs (toInteger ts + days * toInteger dayMicros)

-- | timestamp + interval: months, then days, then micros; each completed step must be finite.
tsPlus :: Int64 -> Interval -> Either SqlError Int64
tsPlus ts (Interval mo d us)
  | tsInfinite ts = Right ts
  | otherwise = do
      a <- addMonths ts (toInteger mo)
      b <- addDays a (toInteger d)
      finiteTs (toInteger b + toInteger us)

-- | timestamptz + interval: months and days on the session zone's wall clock, re-resolved through
-- the zone; one timezone unit per calendar step performed.
tstzPlus :: Meter -> Int64 -> Interval -> IO Int64
tstzPlus m ts (Interval mo d us)
  | tsInfinite ts = pure ts
  | otherwise = do
      let zone = mZone m
          step inst n f
            | n == 0 = pure inst
            | otherwise = do
                chargeN m costTimezone
                guard m
                local <- throwR (toLocal zone inst)
                local' <- throwR (f local n)
                inst' <- throwR (toInstant zone local')
                throwR (finiteTs (toInteger inst'))
      a <- step ts (toInteger mo) addMonths
      b <- step a (toInteger d) addDays
      throwR (finiteTs (toInteger b + toInteger us))

negIv :: Interval -> Either SqlError Interval
negIv (Interval mo d us) = mkInterval (negate (toInteger mo)) (negate (toInteger d)) (negate (toInteger us))

-- | PostgreSQL's justify_hours.
justifyHours :: Interval -> Either SqlError Interval
justifyHours (Interval mo d us) = do
  let dm = toInteger dayMicros
      wd = toInteger us `quot` dm
      rest = toInteger us `rem` dm
      days = toInteger d + wd
  unless (i32Fits days) (Left intervalRange)
  let (days', rest')
        | days > 0 && rest < 0 = (days - 1, rest + dm)
        | days < 0 && rest > 0 = (days + 1, rest - dm)
        | otherwise = (days, rest)
  mkInterval (toInteger mo) days' rest'

justifyDays :: Interval -> Either SqlError Interval
justifyDays (Interval mo d us) = do
  let wm = toInteger d `quot` 30
      days = toInteger d `rem` 30
      months = toInteger mo + wm
  unless (i32Fits months) (Left intervalRange)
  let (months', days')
        | months > 0 && days < 0 = (months - 1, days + 30)
        | months < 0 && days > 0 = (months + 1, days - 30)
        | otherwise = (months, days)
  mkInterval months' days' (toInteger us)

justifyInterval :: Interval -> Either SqlError Interval
justifyInterval (Interval mo d us) = do
  let dm = toInteger dayMicros
      m0 = toInteger mo
      d0 = toInteger d
      t0 = toInteger us
      -- (1) pre-justify days into months when days and time share a sign
      (m1, d1) =
        if (d0 > 0 && t0 > 0) || (d0 < 0 && t0 < 0)
          then (m0 + d0 `quot` 30, d0 `rem` 30)
          else (m0, d0)
  unless (i32Fits m1) (Left intervalRange)
  let wd = t0 `quot` dm
      t1 = t0 `rem` dm
      d2 = d1 + wd
      m2 = m1 + d2 `quot` 30
      d3 = d2 `rem` 30
  unless (i32Fits m2) (Left intervalRange)
  let restSign = if d3 /= 0 then signum d3 else signum t1
      (m3, d4)
        | m2 > 0 && restSign < 0 = (m2 - 1, d3 + 30)
        | m2 < 0 && restSign > 0 = (m2 + 1, d3 - 30)
        | otherwise = (m2, d3)
      (d5, t2)
        | d4 > 0 && t1 < 0 = (d4 - 1, t1 + dm)
        | d4 < 0 && t1 > 0 = (d4 + 1, t1 - dm)
        | otherwise = (d4, t1)
  mkInterval m3 d5 t2

-- | rint: round half to even.
rint :: Rational -> Integer
rint x =
  let f = floor x :: Integer
      frac = x - toRational f
   in if frac > 1 % 2 then f + 1 else if frac < 1 % 2 then f else if even f then f else f + 1

-- | TSROUND: round to 1e-6, ties to even.
tsround :: Rational -> Rational
tsround x = rint (x * 1000000) % 1000000

-- | PostgreSQL's interval_mul / interval_div cascade, exactly (interval.md §5).
intervalScale :: Interval -> Rational -> Either SqlError Interval
intervalScale (Interval mo d us) factor = do
  let monthsF = toRational mo * factor
      daysF = toRational d * factor
      rm = truncate monthsF :: Integer
      rd0 = truncate daysF :: Integer
  unless (i32Fits rm && i32Fits rd0) (Left intervalRange)
  let monthRemDays = tsround ((monthsF - toRational rm) * 30)
      secRem0 = tsround ((daysF - toRational rd0 + monthRemDays - toRational (truncate monthRemDays :: Integer)) * 86400)
      (rd1, secRem) =
        if abs secRem0 >= 86400
          then let whole = truncate (secRem0 / 86400) :: Integer in (rd0 + whole, secRem0 - toRational whole * 86400)
          else (rd0, secRem0)
      rd2 = rd1 + truncate monthRemDays
      time = rint (toRational us * factor + secRem * 1000000)
  unless (i32Fits rd1 && i32Fits rd2) (Left intervalRange)
  mkInterval rm rd2 time

negInterval :: Expression -> IO Expression
negInterval x = pure . (\e -> e {exNode = NAdmitted "neg" [x], exConstant = exConstant x}) . mkExpr tInterval $ \m -> do
  operation m
  v <- exRun x m
  if isNull v then pure v else vInterval <$> throwR (negIv (intervalOf v))

-- | Resolved-operand datetime arithmetic, or Nothing when the operands are not datetime.
temporalOp :: String -> Expression -> Expression -> IO (Maybe Expression)
temporalOp op x y
  | not (any isTemporal [xt, yt]) = pure Nothing
  | otherwise = case (tKind xt, op, tKind yt) of
      (KDate, "+", _) | isInteger yt -> node tDate $ \_ a b -> dateShift (dateOf a) (toInteger (intOf b))
      (_, "+", KDate) | isInteger xt -> node tDate $ \_ a b -> dateShift (dateOf b) (toInteger (intOf a))
      (KDate, "-", _) | isInteger yt -> node tDate $ \_ a b -> dateShift (dateOf a) (negate (toInteger (intOf b)))
      (KDate, "-", KDate) -> node tI32 $ \_ a b -> do
        let p = dateOf a
            q = dateOf b
        when (any (\z -> z == dateNegInf || z == datePosInf) [p, q]) $ throwIO (sqlError "22008" "cannot subtract infinite dates")
        let n = toInteger p - toInteger q
        unless (i32Fits n) $ throwIO (sqlError "22008" "date out of range")
        pure (vInt tI32 (fromInteger n))
      (KDate, "+", KInterval) -> node tTimestamp $ \_ a b -> tsValue tTimestamp <$> (widen a >>= \t -> throwR (tsPlus t (intervalOf b)))
      (KInterval, "+", KDate) -> node tTimestamp $ \_ a b -> tsValue tTimestamp <$> (widen b >>= \t -> throwR (tsPlus t (intervalOf a)))
      (KDate, "-", KInterval) -> node tTimestamp $ \_ a b -> do
        t <- widen a
        iv <- throwR (negIv (intervalOf b))
        tsValue tTimestamp <$> throwR (tsPlus t iv)
      (KInterval, "+", KInterval) -> node tInterval $ \_ a b -> vInterval <$> throwR (ivAdd (intervalOf a) (intervalOf b) 1)
      (KInterval, "-", KInterval) -> node tInterval $ \_ a b -> vInterval <$> throwR (ivAdd (intervalOf a) (intervalOf b) (-1))
      (KInterval, "*", _) | isNumber yt -> node tInterval $ \m a b -> scaleCharge m a (numOf b)
      (_, "*", KInterval) | isNumber xt -> node tInterval $ \m a b -> scaleCharge m b (numOf a)
      (KInterval, "/", _) | isNumber yt -> node tInterval $ \m a b -> do
        let f = numOf b
        when (f == 0) $ throwIO (sqlError "22012" "division by zero")
        scaleCharge m a (1 / f)
      (KTimestamp, "+", KInterval) -> node tTimestamp $ \_ a b -> tsValue tTimestamp <$> throwR (tsPlus (tsOf a) (intervalOf b))
      (KInterval, "+", KTimestamp) -> node tTimestamp $ \_ a b -> tsValue tTimestamp <$> throwR (tsPlus (tsOf b) (intervalOf a))
      (KTimestamp, "-", KInterval) -> node tTimestamp $ \_ a b -> do
        iv <- throwR (negIv (intervalOf b))
        tsValue tTimestamp <$> throwR (tsPlus (tsOf a) iv)
      (KTimestamptz, "+", KInterval) -> node tTimestamptz $ \m a b -> tsValue tTimestamptz <$> tstzPlus m (tsOf a) (intervalOf b)
      (KInterval, "+", KTimestamptz) -> node tTimestamptz $ \m a b -> tsValue tTimestamptz <$> tstzPlus m (tsOf b) (intervalOf a)
      (KTimestamptz, "-", KInterval) -> node tTimestamptz $ \m a b -> do
        iv <- throwR (negIv (intervalOf b))
        tsValue tTimestamptz <$> tstzPlus m (tsOf a) iv
      -- time (time.md §6): floor-modulo wraps, months and days of an interval ignored
      (KTime, "-", KTime) -> node tInterval $ \_ a b -> pure (vInterval (Interval 0 0 (tsOf a - tsOf b)))
      (KTime, "+", KInterval) -> node tTime $ \_ a b -> pure (timeShift (tsOf a) (ivMicros (intervalOf b)))
      (KInterval, "+", KTime) -> node tTime $ \_ a b -> pure (timeShift (tsOf b) (ivMicros (intervalOf a)))
      (KTime, "-", KInterval) -> node tTime $ \_ a b -> pure (timeShift (tsOf a) (negate (ivMicros (intervalOf b) `mod` dayMicros)))
      (KDate, "+", KTime) -> node tTimestamp $ \_ a b -> dateTime a b
      (KTime, "+", KDate) -> node tTimestamp $ \_ a b -> dateTime b a
      (KTimestamp, "-", KTimestamp) -> node tInterval $ \_ a b -> vInterval <$> tsDiff (tsOf a) (tsOf b)
      (KTimestamptz, "-", KTimestamptz) -> node tInterval $ \_ a b -> vInterval <$> tsDiff (tsOf a) (tsOf b)
      _ | op `elem` ["+", "-", "*", "/", "%"] -> throwIO (typeMismatch ("operator does not exist: " ++ typeName xt ++ " " ++ op ++ " " ++ typeName yt))
      _ -> pure Nothing
  where
    xt = exType x
    yt = exType y
    isTemporal t = tKind t `elem` [KDate, KTimestamp, KTimestamptz, KInterval, KTime]
    timeShift t m = Value tTime (DTs ((t + m `mod` dayMicros) `mod` dayMicros))
    dateTime d t = do
      w <- widen d
      if tsInfinite w then pure (tsValue tTimestamp w) else tsValue tTimestamp <$> throwR (finiteTs (toInteger w + toInteger (tsOf t)))
    node rt k = pure . Just . (\e -> e {exNode = NAdmitted "arith" [x, y], exConstant = exConstant x && exConstant y, exSpell = Just (spellBinary op x y)}) . mkExpr rt $ \m -> do
      operation m
      a <- exRun x m
      b <- exRun y m
      if isNull a || isNull b then pure (nullOf rt) else k m a b
    tsValue t u = Value t (DTs u)
    dateShift d n
      | d == dateNegInf || d == datePosInf = pure (Value tDate (DDate d))
      | otherwise = do
          let r = toInteger d + n
          when (r <= toInteger dateNegInf || r >= toInteger datePosInf) $ throwIO (sqlError "22008" "date out of range")
          pure (Value tDate (DDate (fromInteger r)))
    widen v = do
      let d = dateOf v
      if d == dateNegInf
        then pure minI64
        else
          if d == datePosInf
            then pure maxI64
            else throwR (finiteTs (toInteger d * toInteger dayMicros))
    ivAdd (Interval a b c) (Interval p q r) s = mkInterval (toInteger a + s * toInteger p) (toInteger b + s * toInteger q) (toInteger c + s * toInteger r)
    scaleCharge _ a f = vInterval <$> throwR (intervalScale (intervalOf a) f)
    tsDiff a b = do
      when (tsInfinite a || tsInfinite b) $ throwIO intervalRange
      throwR (mkInterval 0 0 (toInteger a - toInteger b) >>= justifyHours)

-- Functions ---------------------------------------------------------------------------------------------

-- | A unit name per timezones.md §9.6: fold, truncate to 10 bytes, search the delta table (and for
-- EXTRACT / date_part the datetime table when absent).
lookupUnit :: Bool -> String -> Maybe (String, String)
lookupUnit extractTables name0 =
  let name = map toLower name0
      key = take tokenMaxLen name
      found tbl = [(ty, v) | (t, tok, ty, v) <- datetimeFacts, t == tbl, tok == key]
   in case found "delta" of
        (x : _) -> Just x
        [] -> if extractTables then case found "date" of (x : _) -> Just x; [] -> Nothing else Nothing

-- | Resolve a datetime function call, or Nothing.
temporalCall :: Resolver -> FuncCall -> IO (Maybe Expression)
temporalCall r f = case fName f of
  n | n `elem` ["justify_hours", "justify_days", "justify_interval"] -> do
    args <- mapM (\a -> resolve r a (Just tInterval)) (fArgs f)
    unless (length args == 1 && tKind (exType (head args)) == KInterval) $ throwIO (undefinedFunction ("function " ++ n ++ " does not exist"))
    pure . Just $ call tInterval args $ \_ [v] ->
      vInterval <$> throwR ((case n of "justify_hours" -> justifyHours; "justify_days" -> justifyDays; _ -> justifyInterval) (intervalOf v))
  "age" -> do
    args <- mapM (\a -> resolve r a Nothing) (fArgs f)
    args' <- forM (zip (fArgs f) args) $ \(syn, e) -> if tKind (exType e) == KUnknown then resolve r syn (Just (if any ((== KTimestamptz) . tKind . exType) args then tTimestamptz else tTimestamp)) else pure e
    let kinds = map (tKind . exType) args'
    case kinds of
      [k] | k `elem` [KTimestamp, KTimestamptz] -> pure . Just $ call tInterval args' $ \m [a] -> do
        today <- currentDay m
        start <-
          if k == KTimestamp
            then pure (toInteger today * toInteger dayMicros)
            else do
              chargeN m costTimezone
              toInteger <$> throwR (toInstant (mZone m) (fromInteger (toInteger today * toInteger dayMicros)))
        vInterval <$> ageOf m (k == KTimestamptz) (fromInteger start) (tsOf a)
      [a, b] | a == b && a `elem` [KTimestamp, KTimestamptz] -> pure . Just $ call tInterval args' $ \m [x, y] -> vInterval <$> ageOf m (a == KTimestamptz) (tsOf x) (tsOf y)
      _ -> throwIO (undefinedFunction ("function age(" ++ joinC (map (typeName . exType) args') ++ ") does not exist"))
  n | n `elem` ["now", "clock_timestamp", "transaction_timestamp", "statement_timestamp"] -> do
    unless (null (fArgs f)) $ throwIO (undefinedFunction ("function " ++ n ++ " does not exist"))
    pure . Just $ (mkExpr tTimestamptz $ \m -> do
      operation m
      t <- if n == "clock_timestamp" then envClock (mEnv m) >>= \c -> noteClockRead m c >> pure c else statementTime m
      pure (Value tTimestamptz (DTs t))) {exNode = NCall n []}
  n | n `elem` ["num_nulls", "num_nonnulls"] -> do
    -- VARIADIC "any" (array-functions.md §12): the spread form counts its arguments, the
    -- VARIADIC-array form its flattened elements (NULL whole array -> NULL); one operator_eval
    let wantNull = n == "num_nulls"
        count vs = vInt tI32 (fromIntegral (length [() | v <- vs, isNull v == wantNull]))
    case fArgs f of
      [Unary "variadic" a] -> do
        x <- resolve r a Nothing
        unless (tKind (exType x) == KArray) $ throwIO (sqlError "42804" "VARIADIC argument must be an array")
        pure . Just $ (mkExpr tI32 $ \m -> do
          operation m
          v <- exRun x m
          pure (if isNull v then nullOf tI32 else count (arrElems (arrOf v)))) {exNode = NCall n [x]}
      [] -> throwIO (undefinedFunction ("function " ++ n ++ "() does not exist"))
      as | any isNamed as -> throwIO (undefinedFunction ("function " ++ n ++ " does not exist for named arguments"))
      as -> do
        when (any isVariadicArg as) $ throwIO (syntaxError "VARIADIC argument must be last")
        xs <- mapM (\a -> resolve r a Nothing) as
        pure . Just $ (mkExpr tI32 $ \m -> do
          operation m
          vs <- mapM (\e -> exRun e m) xs
          pure (count vs)) {exNode = NCall n xs}
  "current_setting" -> do
    -- session variables (session.md §6.1): a dotted, case-folded name; unset is 42704 unless
    -- missing_ok; STABLE and null-propagating
    args <- forM (zip [0 :: Int ..] (fArgs f)) $ \(i, a) -> resolve r a (Just (if i == 0 then tText else tBool))
    let okKinds = case map (tKind . exType) args of
          [k] -> k `elem` [KText, KUnknown]
          [k, b] -> k `elem` [KText, KUnknown] && b `elem` [KBool, KUnknown]
          _ -> False
    unless okKinds $ throwIO (undefinedFunction ("function current_setting(" ++ joinC (map (typeName . exType) args) ++ ") does not exist"))
    pure . Just $ (mkExpr tText $ \m -> do
      operation m
      vs <- mapM (\e -> exRun e m) args
      if any isNull vs
        then pure (nullOf tText)
        else do
          let name = map toLower (textOf (head vs))
              missingOk = case vs of
                [_, b] -> boolOf b
                _ -> False
          case M.lookup name (mVariables m) of
            Just v -> pure (vText v)
            Nothing
              | missingOk -> pure (nullOf tText)
              | otherwise -> throwIO (sqlError "42704" ("unrecognized configuration parameter \"" ++ textOf (head vs) ++ "\""))) {exNode = NCall "current_setting" args}
  n | n `elem` ["uuidv4", "gen_random_uuid"] -> do
    unless (null (fArgs f)) $ throwIO (undefinedFunction ("function " ++ n ++ " does not exist"))
    pure . Just $ (mkExpr tUuid $ \m -> do
      operation m
      bs <- envRandom (mEnv m) 16
      let b = B.unpack bs
          b' = [if i == 6 then (x .&. 0x0F) .|. 0x40 else if i == 8 then (x .&. 0x3F) .|. 0x80 else x | (i, x) <- zip [0 :: Int ..] b]
      pure (uuidFrom b')) {exNode = NCall n []}
  "uuidv7" -> do
    args <- mapM (\a -> resolve r a (Just tInterval)) (fArgs f)
    unless (length args <= 1 && all ((== KInterval) . tKind . exType) args) $ throwIO (undefinedFunction "function uuidv7 does not exist")
    pure . Just $ (mkExpr tUuid $ \m -> do
      operation m
      vs <- mapM (\e -> exRun e m) args
      if any isNull vs
        then pure (nullOf tUuid)
        else do
          now <- stmtClock m
          shifted <- case vs of
            (iv : _) -> tstzPlus m now (intervalOf iv)
            [] -> pure now
          let ms = toInteger shifted `div` 1000
          when (ms < 0 || ms >= 2 ^ (48 :: Int)) $ throwIO (sqlError "22008" "timestamp out of range for uuidv7")
          counter <- atomicModifyIORef' (mUuidCounter m) (\c -> (c + 1, c))
          rb <- envRandom (mEnv m) 8
          let ra = toInteger counter .&. 0x0FFF
              tsBytes = [fromInteger ((ms `shiftR` (8 * k)) .&. 0xFF) | k <- [5, 4, 3, 2, 1, 0]]
              r8 = B.unpack rb
              b = tsBytes ++ [fromInteger (0x70 .|. ((ra `shiftR` 8) .&. 0x0F)), fromInteger (ra .&. 0xFF)] ++ [(head r8 .&. 0x3F) .|. 0x80] ++ tail r8
          pure (uuidFrom b)) {exNode = NCall "uuidv7" args}
  n | n `elem` ["localtime", "localtimestamp"] -> do
    -- the transaction clock as a session-zone wall clock (time.md §8)
    unless (null (fArgs f)) $ throwIO (undefinedFunction ("function " ++ n ++ " does not exist"))
    let rt = if n == "localtime" then tTime else tTimestamp
    pure . Just $ (mkExpr rt $ \m -> do
      operation m
      t <- statementTime m
      chargeN m costTimezone
      local <- throwR (toLocal (mZone m) t)
      pure (Value rt (DTs (if n == "localtime" then timeOfDay local else local)))) {exNode = NCall n []}
  "make_time" -> do
    slots <- placeNamed "make_time" ["hour", "min", "sec"] (fArgs f)
    when (any isNothing slots) $ throwIO (undefinedFunction "function make_time does not exist")
    es <- forM (zip [0 :: Int ..] slots) $ \(i, s) -> resolve r (fromMaybe (Lit LWord "null") s) (Just (if i == 2 then tF64 else tI64))
    pure . Just $ call tTime es $ \_ vs -> do
      let [h, mi] = map (toInteger . intOf) (take 2 vs)
          micros = roundHalfAway (numOf (vs !! 2) * 1000000)
          total = (h * 3600 + mi * 60) * 1000000 + micros
          bad = throwIO (sqlError "22008" "time field value out of range")
      when (h < 0 || h > 24 || mi < 0 || mi > 59 || micros < 0 || micros > 60000000 || total > toInteger dayMicros) bad
      pure (Value tTime (DTs (fromInteger total)))
  "current_date" -> do
    unless (null (fArgs f)) $ throwIO (undefinedFunction "function current_date does not exist")
    pure . Just $ (mkExpr tDate $ \m -> do
      operation m
      Value tDate . DDate <$> currentDay m) {exNode = NCall "current_date" []}
  "make_interval" -> do
    let names = ["years", "months", "weeks", "days", "hours", "mins", "secs"]
    slots <- placeNamed "make_interval" names (fArgs f)
    es <- forM (zip [0 :: Int ..] slots) $ \(i, s) -> case s of
      Nothing -> pure (constExpr (if i == 6 then Value tF64 (DFloat 0) else vInt tI64 0))
      Just a -> resolve r a (Just (if i == 6 then tF64 else tI64))
    forM_' (zip [0 :: Int ..] es) $ \(i, e) -> unless (if i == 6 then isNumber (exType e) || isFloat (exType e) else isInteger (exType e)) $ throwIO (undefinedFunction "function make_interval does not exist")
    pure . Just $ call tInterval es $ \_ vs -> do
      let [y, mo, w, d, h, mi] = map (toInteger . intOf) (take 6 vs)
          secs = numOf (vs !! 6)
          micros = roundHalfAway (secs * 1000000)
          months = y * 12 + mo
          days = w * 7 + d
          time = (h * 3600 + mi * 60) * 1000000 + micros
      vInterval <$> throwR (mkInterval months days time)
  n | n `elem` ["make_timestamp", "make_timestamptz"] -> do
    let names = ["year", "month", "mday", "hour", "min", "sec"] ++ ["timezone" | n == "make_timestamptz"]
    slots <- placeNamed n names (fArgs f)
    when (any isNothing (take 6 slots)) $ throwIO (undefinedFunction ("function " ++ n ++ " does not exist"))
    es <- forM (zip [0 :: Int ..] slots) $ \(i, s) -> case s of
      Nothing -> pure (constExpr (nullOf tText))
      Just a -> resolve r a (Just (if i == 5 then tF64 else if i == 6 then tText else tI64))
    let rt = if n == "make_timestamp" then tTimestamp else tTimestamptz
    pure . Just $ call rt (take (if length slots > 6 && isJustS (slots !! 6) then 7 else 6) es) $ \m vs -> do
      let [y, mo, d, h, mi] = map (toInteger . intOf) (take 5 vs)
          secs = numOf (vs !! 5)
      when (secs < 0 || secs > 60) $ throwIO (sqlError "22008" "date field value out of range")
      day <- throwR (makeDate y mo d)
      when (h < 0 || h > 24 || mi < 0 || mi > 59) $ throwIO (sqlError "22008" "time field value out of range")
      let micros = roundHalfAway (secs * 1000000)
          wall = toInteger day * toInteger dayMicros + (h * 3600 + mi * 60) * 1000000 + micros
      local <- throwR (finiteTs wall)
      if n == "make_timestamp"
        then pure (Value tTimestamp (DTs local))
        else do
          zone <- case drop 6 vs of
            (z : _) -> throwR (envZone (mEnv m) (textOf z) True)
            [] -> pure (mZone m)
          chargeN m costTimezone
          inst <- throwR (toInstant zone local)
          Value tTimestamptz . DTs <$> throwR (finiteTs (toInteger inst))
  "timezone" -> do
    -- AT TIME ZONE: timezone(zone, source)
    case fArgs f of
      [z, s] -> do
        src <- resolve r s Nothing
        src' <- if tKind (exType src) == KUnknown then resolve r s (Just tTimestamptz) else pure src
        ze <- resolve r z (Just tText)
        let sk = tKind (exType src')
        unless (sk `elem` [KTimestamp, KTimestamptz] && tKind (exType ze) == KText) $ throwIO (undefinedFunction ("function timezone(" ++ typeName (exType ze) ++ ", " ++ typeName (exType src') ++ ") does not exist"))
        let rt = if sk == KTimestamp then tTimestamptz else tTimestamp
        pure . Just $ call rt [ze, src'] $ \m [zv, sv] -> do
          zone <- throwR (envZone' m (textOf zv))
          let u = tsOf sv
          if tsInfinite u
            then pure (Value rt (DTs u))
            else do
              chargeN m costTimezone
              out <- throwR (if sk == KTimestamp then toInstant zone u else toLocal zone u)
              Value rt . DTs <$> throwR (finiteTs (toInteger out))
      _ -> pure Nothing
  "date_trunc" -> do
    args <- mapM (\(i, a) -> resolve r a (if i == (0 :: Int) || i == 2 then Just tText else Nothing)) (zip [0 ..] (fArgs f))
    args' <- forM (zip3 [0 :: Int ..] (fArgs f) args) $ \(i, syn, e) -> if i == 1 && tKind (exType e) == KUnknown then resolve r syn (Just tTimestamptz) else pure e
    case map (tKind . exType) args' of
      [KText, k] | k `elem` [KTimestamp, KTimestamptz, KInterval] -> pure . Just $ call (exType (args' !! 1)) args' $ \m [u, s] -> truncV m Nothing (textOf u) s
      [KText, KTimestamptz, KText] -> pure . Just $ call tTimestamptz args' $ \m [u, s, z] -> do
        zone <- throwR (envZone' m (textOf z))
        truncV m (Just zone) (textOf u) s
      ks -> throwIO (undefinedFunction ("function date_trunc(" ++ joinC (map (typeName . exType) args') ++ ") does not exist" ++ (if null ks then "" else "")))
  n | n `elem` ["extract", "date_part"] -> do
    args <- mapM (\(i, a) -> resolve r a (if i == (0 :: Int) then Just tText else Nothing)) (zip [0 ..] (fArgs f))
    unless (length args == 2) $ throwIO (undefinedFunction ("function " ++ n ++ " does not exist"))
    -- date_part's value slot has several candidates (date, timestamp, timestamptz, interval) and
    -- none is text, so an untyped literal or NULL there is ambiguous (functions.md §9.1)
    let bareParam e = case e of
          Param _ -> True
          _ -> False
    when (n == "date_part" && (tKind (exType (args !! 1)) == KUnknown || strLit (fArgs f !! 1) || bareParam (fArgs f !! 1))) $
      throwIO (sqlError "42725" "function date_part(unknown, unknown) is not unique")
    src0 <- if tKind (exType (args !! 1)) == KUnknown then resolve r (fArgs f !! 1) (Just tTimestamptz) else pure (args !! 1)
    let sk = tKind (exType src0)
        srcType = if n == "date_part" && sk == KDate then tTimestamp else exType src0
    unless (tKind srcType `elem` [KTimestamp, KTimestamptz, KDate, KInterval, KTime]) $ throwIO (undefinedFunction ("function " ++ n ++ "(text, " ++ typeName (exType src0) ++ ") does not exist"))
    if n == "extract"
      then do
        field <- case unwrap (head (fArgs f)) of
          Lit LString t -> pure t
          _ -> throwIO (syntaxError "EXTRACT field")
        fld <- either throwIO pure (validateField srcType field)
        pure . Just $ call tDecimal [src0] $ \m [v] -> extractV m False srcType fld v
      else pure . Just $ call tF64 [head args, src0] $ \m [fv, v] -> do
        let infiniteTs = case vDatum v of
              DTs t -> tsInfinite t
              DDate d -> d == dateNegInf || d == datePosInf
              _ -> False
            tzName = case lookupUnit True (textOf fv) of
              Just ("units", u) -> take 8 u == "timezone"
              _ -> False
        fld <-
          if infiniteTs && tzName && tKind srcType == KTimestamp
            then pure "timezone"
            else throwR (validateField srcType (textOf fv))
        let v' = if sk == KDate then widenDate v else v
        extractV m True srcType fld v'
  _ -> pure Nothing
  where
    call rt args k = (mkExpr rt $ \m -> do
        operation m
        vs <- mapM (\e -> exRun e m) args
        if any isNull vs then pure (nullOf rt) else k m vs) {exNode = NCall (fName f) args}
    forM_' xs g = mapM_ g xs
    isJustS (Just _) = True
    isJustS Nothing = False
    widenDate v = case vDatum v of
      DDate d
        | d == dateNegInf -> Value tTimestamp (DTs minI64)
        | d == datePosInf -> Value tTimestamp (DTs maxI64)
        | otherwise -> Value tTimestamp (DTs (fromIntegral d * dayMicros))
      _ -> v

joinC :: [String] -> String
joinC [] = ""
joinC (x : xs) = x ++ concatMap (", " ++) xs

envZone' :: Meter -> String -> Either SqlError Zone
envZone' m name = envZone (mEnv m) name False

-- | The named / defaulted argument binding of make_interval / make_timestamp[tz].
placeNamed :: String -> [String] -> [Expr] -> IO [Maybe Expr]
placeNamed n names args = do
  let pos = [a | a <- args, not (isNamed a)]
      named = [(nm, e) | NamedArg nm e <- args]
  when (length pos > length names) $ throwIO (undefinedFunction ("function " ++ n ++ " does not exist"))
  let base = map Just pos ++ replicate (length names - length pos) Nothing
  foldlM' base named $ \acc (nm, e) -> case lookup nm (zip names [0 ..]) of
    Nothing -> throwIO (undefinedFunction ("function " ++ n ++ " does not exist"))
    Just i -> do
      unless (isNothing (acc !! i)) $ throwIO (syntaxError "argument supplied more than once")
      pure (take i acc ++ [Just e] ++ drop (i + 1) acc)
  where
    isNamed (NamedArg _ _) = True
    isNamed _ = False
    foldlM' z xs g = foldr (\x k acc -> g acc x >>= k) pure xs z

roundHalfAway :: Rational -> Integer
roundHalfAway x =
  let a = abs x
      fl = floor a :: Integer
      up = a - toRational fl >= 1 % 2
      n = if up then fl + 1 else fl
   in if x < 0 then negate n else n

currentDay :: Meter -> IO Int
currentDay m = do
  now <- statementTime m
  chargeN m costTimezone
  local <- throwR (toLocal (mZone m) now)
  pure (fromInteger (toInteger local `div` toInteger dayMicros))

-- | PostgreSQL's timestamp_age / timestamptz_age (interval.md §5.2).
ageOf :: Meter -> Bool -> Int64 -> Int64 -> IO Interval
ageOf m zoned a b = do
  when (tsInfinite a || tsInfinite b) $ throwIO intervalRange
  la <- if zoned then chargeN m costTimezone >> throwR (toLocal (mZone m) a) else pure a
  lb <- if zoned then chargeN m costTimezone >> throwR (toLocal (mZone m) b) else pure b
  let fields t =
        let tt = toInteger t
            (y, mo, d) = civilFromDays (tt `div` toInteger dayMicros)
            tod = tt `mod` toInteger dayMicros
         in [y, toInteger mo, toInteger d, tod `div` 3600000000, tod `div` 60000000 `mod` 60, tod `div` 1000000 `mod` 60, tod `mod` 1000000]
      fa = fields la
      fb = fields lb
      neg = a < b
      diff0 = zipWith (-) fa fb
      diff1 = if neg then map negate diff0 else diff0
      [dy, dmo, dd, dh, dmi, ds, dus] = diff1
      -- borrow upward
      (us1, s1) = if dus < 0 then (dus + 1000000, ds - 1) else (dus, ds)
      (s2, mi1) = if s1 < 0 then (s1 + 60, dmi - 1) else (s1, dmi)
      (mi2, h1) = if mi1 < 0 then (mi1 + 60, dh - 1) else (mi1, dh)
      (h2, d1) = if h1 < 0 then (h1 + 24, dd - 1) else (h1, dd)
      [by, bmo, _, _, _, _, _] = if neg then fa else fb
      (d2, mo1) = if d1 < 0 then (d1 + toInteger (monthDays by (fromInteger bmo)), dmo - 1) else (d1, dmo)
      (mo2, y1) = if mo1 < 0 then (mo1 + 12, dy - 1) else (mo1, dy)
      out = [y1, mo2, d2, h2, mi2, s2, us1]
      final = if neg then map negate out else out
      [fy, fmo, fd, fh, fmi, fs, fus] = final
  throwR (mkInterval (fy * 12 + fmo) fd (((fh * 60 + fmi) * 60 + fs) * 1000000 + fus))

-- date_trunc (timezones.md §9.1) ------------------------------------------------------------------------

truncV :: Meter -> Maybe Zone -> String -> Value -> IO Value
truncV m explicitZone unit v = do
  u <- case lookupUnit False unit of
    Just ("units", name) -> pure name
    _ -> throwIO (sqlError "22023" ("unit \"" ++ map toLower unit ++ "\" not recognized for type " ++ typeName (vType v)))
  when (take 8 u == "timezone") $ throwIO (featureNotSupported ("unit \"" ++ u ++ "\" not supported for type " ++ typeName (vType v)))
  case vDatum v of
    DInterval iv -> do
      when (u == "week") $ throwIO (featureNotSupported ("unit \"week\" not supported for type interval"))
      vInterval <$> throwR (truncInterval u iv)
    DTs t
      | tsInfinite t -> pure v
      | tKind (vType v) == KTimestamp -> Value tTimestamp . DTs <$> throwR (truncWall u t)
      | otherwise -> do
          let zone = fromMaybe (mZone m) explicitZone
          chargeN m costTimezone
          local <- throwR (toLocal zone t)
          wall <- throwR (truncWall u local)
          inst <- throwR (toInstant zone wall)
          Value tTimestamptz . DTs <$> throwR (finiteTs (toInteger inst))
    _ -> pure v

truncWall :: String -> Int64 -> Either SqlError Int64
truncWall u t =
  let tt = toInteger t
      day = tt `div` toInteger dayMicros
      tod = tt `mod` toInteger dayMicros
      (y, mo, d) = civilFromDays day
      at y' mo' d' time = finiteTs (daysFromCivil y' mo' d' * toInteger dayMicros + time)
   in case u of
        "microseconds" -> Right t
        "milliseconds" -> finiteTs (tt - tt `mod` 1000)
        "second" -> finiteTs (tt - tt `mod` 1000000)
        "minute" -> finiteTs (tt - tt `mod` 60000000)
        "hour" -> finiteTs (tt - tt `mod` 3600000000)
        "day" -> at y mo d 0
        "week" -> let dow = (day + 3) `mod` 7 in finiteTs ((day - dow) * toInteger dayMicros)
        "month" -> at y mo 1 0
        "quarter" -> at y (((mo - 1) `div` 3) * 3 + 1) 1 0
        "year" -> at y 1 1 0
        "decade" -> at (if y > 0 then (y `quot` 10) * 10 else negate (((8 - (y - 1)) `quot` 10) * 10)) 1 1 0
        "century" -> at (if y > 0 then ((y + 99) `quot` 100) * 100 - 99 else negate (((99 - (y - 1)) `quot` 100) * 100) + 1) 1 1 0
        "millennium" -> at (if y > 0 then ((y + 999) `quot` 1000) * 1000 - 999 else negate (((999 - (y - 1)) `quot` 1000) * 1000) + 1) 1 1 0
        _ -> Left (sqlError "22023" ("unit \"" ++ u ++ "\" not recognized for type timestamp"))

truncInterval :: String -> Interval -> Either SqlError Interval
truncInterval u (Interval mo d us) =
  let t = toInteger us
      mi = toInteger mo
      keepTime q = mkInterval mi (toInteger d) (t - t `rem` q)
   in case u of
        "microseconds" -> Right (Interval mo d us)
        "milliseconds" -> keepTime 1000
        "second" -> keepTime 1000000
        "minute" -> keepTime 60000000
        "hour" -> keepTime 3600000000
        "day" -> mkInterval mi (toInteger d) 0
        "month" -> mkInterval mi 0 0
        "quarter" -> mkInterval ((mi `quot` 12) * 12 + ((mi `rem` 12) `quot` 3) * 3) 0 0
        "year" -> mkInterval ((mi `quot` 12) * 12) 0 0
        "decade" -> mkInterval ((mi `quot` 120) * 120) 0 0
        "century" -> mkInterval ((mi `quot` 1200) * 1200) 0 0
        "millennium" -> mkInterval ((mi `quot` 12000) * 12000) 0 0
        _ -> Left (sqlError "22023" ("unit \"" ++ u ++ "\" not recognized for type interval"))

-- EXTRACT / date_part (timezones.md §9.2) ----------------------------------------------------------------

validateField :: SqlType -> String -> Either SqlError String
validateField t field = do
  let folded = map toLower field
      tyName = typeName (stripMods t)
      unsupported = Left (featureNotSupported ("unit \"" ++ folded ++ "\" not supported for type " ++ tyName))
      unknownU = Left (sqlError "22023" ("unit \"" ++ folded ++ "\" not recognized for type " ++ tyName))
  name <- case lookupUnit True field of
    Just ("units", n) -> Right n
    Just (_, "epoch") -> Right "epoch"
    Just ("reserv", _) -> if tKind t `elem` [KInterval, KTime] then unknownU else unsupported
    Just (_, n) | n `elem` ["dow", "doy", "isodow", "isoyear", "julian", "epoch"] -> Right n
    _ -> unknownU
  let timeFields = ["microseconds", "milliseconds", "second", "minute", "hour"]
      calFields = ["day", "month", "quarter", "year", "decade", "century", "millennium", "week"]
      dayFields = ["dow", "isodow", "doy", "isoyear"]
      tzFields = ["timezone", "timezone_hour", "timezone_minute"]
  case tKind t of
    KDate
      | name `elem` timeFields || name `elem` tzFields -> unsupported
      | otherwise -> Right name
    KInterval
      | name `elem` dayFields || name `elem` tzFields || name == "julian" -> unsupported
      | otherwise -> Right name
    KTimestamp
      | name `elem` tzFields -> unsupported
      | otherwise -> Right name
    KTime
      | name `elem` timeFields || name == "epoch" -> Right name
      | otherwise -> unsupported
    _ -> Right name
  where
    stripMods x = x {tPrecision = -1, tScale = -1}

-- | The extract kernel: an exact decimal (PostgreSQL's numeric result, with its scales), converted
-- to f64 for date_part.
extractV :: Meter -> Bool -> SqlType -> String -> Value -> IO Value
extractV m asFloat srcType fld v = case vDatum v of
  DInterval iv -> out (intervalField fld iv)
  DDate d
    | d == dateNegInf || d == datePosInf -> infinite (d == datePosInf)
    | otherwise -> out (wallField fld (toInteger d * toInteger dayMicros) True)
  DTs t
    | tKind (vType v) == KTime ->
        let u = toInteger t
            secMicros = u `mod` 60000000
         in out $ case fld of
              "microseconds" -> Right (decFromInteger secMicros)
              "milliseconds" -> Right (Decimal secMicros 3)
              "second" -> Right (Decimal secMicros 6)
              "minute" -> Right (decFromInteger (u `div` 60000000 `mod` 60))
              "hour" -> Right (decFromInteger (u `div` 3600000000))
              _ -> Right (Decimal u 6)
    | tsInfinite t -> infinite (t == maxI64)
    | tKind (vType v) == KTimestamptz -> do
        if fld == "epoch"
          then out (Right (Decimal (toInteger t) 6))
          else do
            chargeN m costTimezone
            local <- throwR (toLocal (mZone m) t)
            let off = (toInteger local - toInteger t) `div` 1000000
            if fld `elem` ["timezone", "timezone_hour", "timezone_minute"]
              then out (Right (decFromInteger (tzField fld off)))
              else out (wallField fld (toInteger local) False)
    | otherwise -> out (wallField fld (toInteger t) False)
  _ -> pure (nullOf rt)
  where
    rt = if asFloat then tF64 else tDecimal
    monotonic = fld `elem` ["year", "decade", "century", "millennium", "julian", "isoyear", "epoch"]
    infinite pos
      | not monotonic = pure (nullOf rt)
      | asFloat = pure (Value tF64 (DFloat (if pos then 1 / 0 else -1 / 0)))
      | otherwise = throwIO (sqlError "22003" ("cannot extract field from an infinite " ++ (if tKind srcType == KDate then "date" else "timestamp")))
    out r = do
      d <- throwR r
      if asFloat
        then pure (Value tF64 (DFloat (fromRational (toRational (dCoef d) / (10 ^ dScale d)))))
        else pure (vDec d)

tzField :: String -> Integer -> Integer
tzField fld secs = case fld of
  "timezone" -> secs
  "timezone_hour" -> secs `quot` 3600
  _ -> (secs `quot` 60) `rem` 60

-- | A wall-clock micros value's field (PostgreSQL's timestamp_part / date_part scales).
wallField :: String -> Integer -> Bool -> Either SqlError Decimal
wallField fld t isDate =
  let day = t `div` toInteger dayMicros
      tod = t `mod` toInteger dayMicros
      (y, mo, d) = civilFromDays day
      dow = (day + 4) `mod` 7
      doy = day - daysFromCivil y 1 1 + 1
      (isoY, isoW) = isoWeek y day
      int = Right . decFromInteger
      secMicros = tod `mod` 60000000
   in case fld of
        "microseconds" -> int secMicros
        "milliseconds" -> Right (Decimal secMicros 3)
        "second" -> Right (Decimal secMicros 6)
        "minute" -> int (tod `div` 60000000 `mod` 60)
        "hour" -> int (tod `div` 3600000000)
        "day" -> int (toInteger d)
        "month" -> int (toInteger mo)
        "quarter" -> int ((toInteger mo - 1) `div` 3 + 1)
        "year" -> int (if y > 0 then y else y - 1)
        "decade" -> int (if y >= 0 then y `quot` 10 else negate ((8 - (y - 1)) `quot` 10))
        "century" -> int (if y > 0 then (y + 99) `quot` 100 else negate ((99 - (y - 1)) `quot` 100))
        "millennium" -> int (if y > 0 then (y + 999) `quot` 1000 else negate ((999 - (y - 1)) `quot` 1000))
        "week" -> int isoW
        "dow" -> int dow
        "isodow" -> int (if dow == 0 then 7 else dow)
        "doy" -> int doy
        "isoyear" -> int (if isoY <= 0 then isoY - 1 else isoY)
        "epoch" -> if isDate then int (day * 86400) else Right (Decimal t 6)
        "julian"
          | isDate -> int (day + 2440588)
          | otherwise -> decDiv (decFromInteger tod) (decFromInteger (toInteger dayMicros)) >>= \frac -> decAdd (decFromInteger (day + 2440588)) frac
        _ -> int 0

-- | ISO 8601 (year, week) of a day.
isoWeek :: Integer -> Integer -> (Integer, Integer)
isoWeek y day =
  let isoDow d' = ((d' + 3) `mod` 7) + 1 -- Monday 1 .. Sunday 7
      weekOneStart yr = let jan4 = daysFromCivil yr 1 4 in jan4 - (isoDow jan4 - 1)
      start = weekOneStart y
      startNext = weekOneStart (y + 1)
   in if day >= startNext
        then (y + 1, (day - startNext) `div` 7 + 1)
        else
          if day < start
            then let s = weekOneStart (y - 1) in (y - 1, (day - s) `div` 7 + 1)
            else (y, (day - start) `div` 7 + 1)

intervalField :: String -> Interval -> Either SqlError Decimal
intervalField fld (Interval mo d us) =
  let mi = toInteger mo
      t = toInteger us
      years = mi `quot` 12
      int = Right . decFromInteger
   in case fld of
        "microseconds" -> int (t `rem` 60000000)
        "milliseconds" -> Right (Decimal (t `rem` 60000000) 3)
        "second" -> Right (Decimal (t `rem` 60000000) 6)
        "minute" -> int ((t `quot` 60000000) `rem` 60)
        "hour" -> int (t `quot` 3600000000)
        "day" -> int (toInteger d)
        "month" -> int (mi `rem` 12)
        "quarter" -> int (if mi >= 0 then (mi `rem` 12) `quot` 3 + 1 else negate (((negate mi) `rem` 12) `quot` 3 + 1))
        "year" -> int years
        "decade" -> int (years `quot` 10)
        "century" -> int (years `quot` 100)
        "millennium" -> int (years `quot` 1000)
        "week" -> int (toInteger d `quot` 7)
        "epoch" -> Right (Decimal ((years * 31557600 + (mi `rem` 12) * 2592000 + toInteger d * 86400) * 1000000 + t) 6)
        _ -> int 0

uuidFrom :: [Word8] -> Value
uuidFrom b =
  let w xs = foldl (\acc x -> acc `shiftL` 8 .|. fromIntegral x) 0 xs
   in Value tUuid (DUuid (w (take 8 b)) (w (drop 8 b)))

strLit :: Expr -> Bool
strLit e = case e of
  Lit LString _ -> True
  Stored _ x -> strLit x
  _ -> False


isVariadicArg :: Expr -> Bool
isVariadicArg e = case e of
  Unary "variadic" _ -> True
  _ -> False

isNamed :: Expr -> Bool
isNamed e = case e of
  NamedArg _ _ -> True
  _ -> False
