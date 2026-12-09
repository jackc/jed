-- | Proleptic Gregorian calendar and strict ISO datetime input (timestamp.md, date.md).
-- No host clock or calendar library.
module Jed.Temporal
  ( dayMicros
  , daysFromCivil
  , civilFromDays
  , monthDays
  , parseDate
  , parseTimestampFields
  , TsFields (..)
  , assemble
  , roundPrecision
  , makeDate
  , renderDate
  , renderTimestamp
  , parseTime
  , renderTime
  , roundTime
  , timeOfDay
  , dateOverflow
  , dateInvalid
  , infinityWord
  , isClockDate
  , tsInfinite
  , minI64
  , maxI64
  , dateNegInf
  , datePosInf
  , pad
  ) where

import Data.Char (isDigit, toLower, toUpper)
import Data.Int (Int64)
import Data.List (isPrefixOf, isSuffixOf)
import Jed.Error

dayMicros :: Int64
dayMicros = 86400000000

minI64, maxI64 :: Int64
minI64 = minBound
maxI64 = maxBound

dateNegInf, datePosInf :: Int
dateNegInf = -2147483648
datePosInf = 2147483647

tsInfinite :: Int64 -> Bool
tsInfinite u = u == minI64 || u == maxI64

dateOverflow :: SqlError
dateOverflow = sqlError "22008" "date/time field value out of range"

dateInvalid :: SqlError
dateInvalid = sqlError "22007" "invalid input syntax for type date/time"

daysFromCivil :: Integer -> Int -> Int -> Integer
daysFromCivil year month day =
  let adjusted = year - (if month <= 2 then 1 else 0)
      era = adjusted `div` 400
      yoe = adjusted - era * 400
      doy = (153 * toInteger (month + (if month > 2 then -3 else 9)) + 2) `div` 5 + toInteger day - 1
   in era * 146097 + yoe * 365 + yoe `div` 4 - yoe `div` 100 + doy - 719468

civilFromDays :: Integer -> (Integer, Int, Int)
civilFromDays days0 =
  let z = days0 + 719468
      era = z `div` 146097
      doe = z - era * 146097
      yoe = (doe - doe `div` 1460 + doe `div` 36524 - doe `div` 146096) `div` 365
      year = yoe + era * 400
      doy = doe - (365 * yoe + yoe `div` 4 - yoe `div` 100)
      mp = (5 * doy + 2) `div` 153
      day = fromInteger (doy - (153 * mp + 2) `div` 5 + 1)
      month = fromInteger (mp + (if mp < 10 then 3 else -9))
   in (year + (if month <= 2 then 1 else 0), month, day)

monthDays :: Integer -> Int -> Int
monthDays year month = case month of
  2 -> if year `mod` 4 == 0 && (year `mod` 100 /= 0 || year `mod` 400 == 0) then 29 else 28
  _ | month `elem` [4, 6, 9, 11] -> 30
  _ -> 31

validateDate :: Integer -> Int -> Int -> Result ()
validateDate y m d
  | m < 1 || m > 12 || d < 1 || d > monthDays y m = Left dateOverflow
  | otherwise = Right ()

trimSpace :: String -> String
trimSpace = f . f where f = reverse . dropWhile (`elem` (" \t\n\r\f\v" :: String))

lower :: String -> String
lower = map toLower

infinityWord :: String -> Int
infinityWord t = case lower t of
  "infinity" -> 1
  "+infinity" -> 1
  "-infinity" -> -1
  _ -> 0

isClockDate :: String -> Bool
isClockDate s = lower (trimSpace s) `elem` ["today", "now", "tomorrow", "yesterday"]

parseDate :: String -> Result Int
parseDate input = do
  let text = trimSpace input
  if lower text == "epoch"
    then pure 0
    else case infinityWord text of
      1 -> pure datePosInf
      -1 -> pure dateNegInf
      _ -> do
        f <- parseFields text 7
        let r = daysFromCivil (tfYear f) (tfMonth f) (tfDay f)
        if r <= toInteger dateNegInf || r >= toInteger datePosInf then Left dateOverflow else pure (fromInteger r)

data TsFields = TsFields
  { tfYear :: Integer
  , tfMonth :: Int
  , tfDay :: Int
  , tfHour :: Int
  , tfMinute :: Int
  , tfSecond :: Int
  , tfMicros :: Int
  , tfOffset :: Int
  , tfHasOffset :: Bool
  }

-- | Parse a timestamp literal into fields; Left codes 22007/22008. Infinity handled by callers.
parseTimestampFields :: String -> Result TsFields
parseTimestampFields input = parseFields (trimSpace input) 6

parseFields :: String -> Int -> Result TsFields
parseFields text0 yearDigits = do
  let up = map toUpper text0
      (bc1, t1)
        | " BC" `isSuffixOf` up = (True, take (length text0 - 3) text0)
        | " AD" `isSuffixOf` up = (False, take (length text0 - 3) text0)
        | otherwise = (False, text0)
      up1 = map toUpper t1
      (bc, t2)
        | "BC " `isPrefixOf` up1 = (True, drop 3 t1)
        | "AD " `isPrefixOf` up1 = (bc1, drop 3 t1)
        | otherwise = (bc1, t1)
  (year, r1) <- number yearDigits t2
  r2 <- expectC '-' r1
  (month, r3) <- number 2 r2
  r4 <- expectC '-' r3
  (day, r5) <- number 2 r4
  if year == 0 then Left dateOverflow else pure ()
  let astro = if bc then 1 - toInteger year else toInteger year
  validateDate astro month day
  (hour, minute, second, micros, fracNonzero, r6) <- case r5 of
    (c : rest) | c `elem` (" Tt" :: String) -> do
      (h, a) <- number 2 rest
      b <- expectC ':' a
      (mi, c') <- number 2 b
      case c' of
        (':' : d) -> do
          (s, e) <- number 2 d
          case e of
            ('.' : f) -> do
              let (ds, rest') = span isDigit f
                  vals = map (\x -> fromEnum x - 48) ds
                  first6 = take 6 vals
                  base = foldl (\acc v -> acc * 10 + v) 0 first6 * 10 ^ (6 - length first6)
                  roundUp = case drop 6 vals of (v : _) | v >= 5 -> 1; _ -> 0
                  nz = any (/= 0) vals
              pure (h, mi, s, base + roundUp, nz, rest')
            _ -> pure (h, mi, s, 0, False, e)
        _ -> pure (h, mi, 0, 0, False, c')
    _ -> pure (0, 0, 0, 0, False, r5)
  if hour > 24 || minute > 59 || second > 59 || (hour == 24 && (minute /= 0 || second /= 0 || fracNonzero)) then Left dateOverflow else pure ()
  let hasOffset = case r6 of (c : _) -> c `elem` ("Zz+-" :: String); _ -> False
  (offset, r7) <- case r6 of
    (c : rest) | c `elem` ("Zz" :: String) -> pure (0, rest)
    (c : rest) | c == '+' || c == '-' -> do
      (h, a) <- number 2 rest
      (m, s, b) <- case a of
        (':' : x) -> do
          (m, y) <- number 2 x
          case y of
            (':' : z) -> do
              (s, w) <- number 2 z
              pure (m, s, w)
            _ -> pure (m, 0, y)
        _ -> pure (0, 0, a)
      if h > 15 || m > 59 || s > 59 then Left dateOverflow else pure ()
      let o = (h * 60 + m) * 60 + s
      pure (if c == '-' then negate o else o, b)
    _ -> pure (0, r6)
  if not (null r7) then Left dateInvalid else pure ()
  pure (TsFields astro month day hour minute second micros offset hasOffset)
  where
    expectC c s = case s of
      (x : r) | x == c -> Right r
      _ -> Left dateInvalid
    number :: Int -> String -> Result (Int, String)
    number maxD s =
      let (ds, r) = span isDigit s
       in if null ds || length ds > maxD then Left dateInvalid else Right (read ds, r)

-- | day + micros → instant, trapping 22008 at the i64 sentinels.
assemble :: Integer -> Integer -> Result Int64
assemble day micros =
  let d = day + micros `div` toInteger dayMicros
      m = micros `mod` toInteger dayMicros
      r = d * toInteger dayMicros + m
   in if r <= toInteger minI64 || r >= toInteger maxI64 then Left dateOverflow else Right (fromInteger r)

roundPrecision :: Int -> Int64 -> Result Int64
roundPrecision precision micros
  | tsInfinite micros || precision >= 6 = Right micros
  | otherwise =
      let factor = 10 ^ (6 - precision) :: Integer
          m = toInteger micros
          rmd = m `mod` factor
          up = rmd * 2 > factor || (rmd * 2 == factor && m >= 946684800000000)
          r = m + (if up then factor else 0) - rmd
       in if r <= toInteger minI64 || r >= toInteger maxI64 then Left dateOverflow else Right (fromInteger r)

-- | A time literal (time.md §2): an optional date prefix (validated, dropped), the time of day, an
-- optional offset (validated, ignored) and era; `allballs` is midnight. µs since midnight.
parseTime :: String -> Result Int64
parseTime input
  | lower text == "allballs" = Right 0
  | null text = Left dateInvalid
  | otherwise = do
      let (lead, rest) = span isDigit text
          dated = not (null lead) && take 1 rest == "-"
      -- the date prefix is separated by one space; the ISO `T` form is rejected
      when' (dated && any (`elem` ("Tt" :: String)) (takeWhile (/= ' ') text)) (Left dateInvalid)
      f <- parseFields (if dated then text else "2000-01-01 " ++ text) 7
      when' (dated && not (any (== ' ') text)) (Left dateInvalid)
      let total = toInteger (((tfHour f * 60 + tfMinute f) * 60 + tfSecond f)) * 1000000 + toInteger (tfMicros f)
      when' (total > toInteger dayMicros) (Left dateOverflow)
      Right (fromInteger total)
  where
    text = trimSpace input
    when' c e = if c then e else Right ()

-- | A time value's canonical text (time.md §3).
renderTime :: Int64 -> String
renderTime micros =
  let m = toInteger micros
      fraction = m `mod` 1000000
      secs = m `div` 1000000
      frac = if fraction /= 0 then "." ++ reverse (dropWhile (== '0') (reverse (pad fraction 6))) else ""
   in pad (secs `div` 3600) 2 ++ ":" ++ pad (secs `div` 60 `mod` 60) 2 ++ ":" ++ pad (secs `mod` 60) 2 ++ frac

-- | time(p) rounding: half up from midnight (time.md §4).
roundTime :: Int -> Int64 -> Int64
roundTime p t
  | p < 0 || p >= 6 = t
  | otherwise = let s = 10 ^ (6 - p) in (t + s `div` 2) `div` s * s

-- | The time of day of a wall-clock µs count (floor modulo a day).
timeOfDay :: Int64 -> Int64
timeOfDay u = u `mod` dayMicros

makeDate :: Integer -> Integer -> Integer -> Result Int
makeDate year month day = do
  if year == 0 || year < -9999999 || year > 9999999 || month < 1 || month > 12 || day < 1 || day > 31 then Left dateOverflow else pure ()
  let astro = if year < 0 then year + 1 else year
  validateDate astro (fromInteger month) (fromInteger day)
  let r = daysFromCivil astro (fromInteger month) (fromInteger day)
  if r <= toInteger dateNegInf || r >= toInteger datePosInf then Left dateOverflow else pure (fromInteger r)

pad :: Integer -> Int -> String
pad n w = let s = show n in replicate (w - length s) '0' ++ s

dateText :: (Integer, Int, Int) -> String
dateText (y, m, d) = pad (if y <= 0 then 1 - y else y) 4 ++ "-" ++ pad (toInteger m) 2 ++ "-" ++ pad (toInteger d) 2

renderDate :: Int -> String
renderDate days
  | days == dateNegInf = "-infinity"
  | days == datePosInf = "infinity"
  | otherwise =
      let c@(y, _, _) = civilFromDays (toInteger days)
       in dateText c ++ (if y <= 0 then " BC" else "")

renderTimestamp :: Int64 -> Bool -> String
renderTimestamp micros zoned
  | micros == minI64 = "-infinity"
  | micros == maxI64 = "infinity"
  | otherwise =
      let m = toInteger micros
          c@(y, _, _) = civilFromDays (m `div` toInteger dayMicros)
          time = m `mod` toInteger dayMicros
          fraction = time `mod` 1000000
          secs = time `div` 1000000
          base = dateText c ++ " " ++ pad (secs `div` 3600) 2 ++ ":" ++ pad (secs `div` 60 `mod` 60) 2 ++ ":" ++ pad (secs `mod` 60) 2
          frac = if fraction /= 0 then "." ++ reverse (dropWhile (== '0') (reverse (pad fraction 6))) else ""
       in base ++ frac ++ (if zoned then "+00" else "") ++ (if y <= 0 then " BC" else "")
