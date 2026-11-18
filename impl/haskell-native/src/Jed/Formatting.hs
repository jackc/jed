-- | The data-type formatting functions (spec/design/formatting.md): to_char over datetimes and
-- intervals, to_timestamp / to_date. A transcription of PostgreSQL 18's formatting.c (parse_format,
-- DCH_to_char, DCH_from_char, do_to_timestamp); the template vocabulary is shared spec data
-- (Jed.Gen.Formatting). Templates and inputs are processed as UTF-8 BYTES — each Char of a "byte
-- string" here is one byte (0..255) — and C int arithmetic is reproduced with wrapping Int32.
module Jed.Formatting
  ( Node (..)
  , NodeType (..)
  , Key (..)
  , parseFormat
  , toBytes
  , fromBytes
  , toCharTimestamp
  , toCharTimestamptz
  , toCharInterval
  , toTimestampText
  , toDateText
  , toTimestampFloat
  , cPadInt
  , ordinalSuffix
  , sufFM
  , sufTH
  , sufth
  ) where

import Data.Bits ((.&.), (.|.))
import Data.Char (chr, ord)
import Data.Int (Int32, Int64)
import Data.List (isPrefixOf)
import qualified Data.ByteString as B
import qualified Data.Map.Strict as M
import Data.Word (Word32, Word8)
import Jed.Error
import Jed.Gen.Formatting
import Jed.Temporal (civilFromDays, dayMicros, daysFromCivil, tsInfinite, dateNegInf, datePosInf)
import Jed.Utf8 (decode, encode)
import Jed.Zone

-- Byte strings ------------------------------------------------------------------------------------

toBytes :: String -> String
toBytes = map (chr . fromIntegral) . B.unpack . encode

fromBytes :: String -> String
fromBytes = lossyUtf8 . map (fromIntegral . ord)

-- | Each maximal ill-formed subsequence → one U+FFFD (formatting.md §2).
lossyUtf8 :: [Word8'] -> String
lossyUtf8 ws = case ws of
  [] -> []
  (c : more)
    | c < 0x80 -> chr (fromIntegral c) : lossyUtf8 more
    | otherwise ->
        let n = maximalSubpart ws
         in if n == seqNeed c + 1 && seqNeed c > 0
              then decode (B.pack (take n ws)) ++ lossyUtf8 (drop n ws)
              else '\xFFFD' : lossyUtf8 (drop n ws)
  where
    seqNeed c
      | c >= 0xC2 && c <= 0xDF = 1
      | c >= 0xE0 && c <= 0xEF = 2
      | c >= 0xF0 && c <= 0xF4 = 3
      | otherwise = 0 :: Int

type Word8' = Word8

maximalSubpart :: [Word8'] -> Int
maximalSubpart s = case s of
  [] -> 1
  (c : rest) ->
    let (need, lo, hi)
          | c >= 0xC2 && c <= 0xDF = (1, 0x80, 0xBF)
          | c == 0xE0 = (2, 0xA0, 0xBF)
          | (c >= 0xE1 && c <= 0xEC) || c == 0xEE || c == 0xEF = (2, 0x80, 0xBF)
          | c == 0xED = (2, 0x80, 0x9F)
          | c == 0xF0 = (3, 0x90, 0xBF)
          | c >= 0xF1 && c <= 0xF3 = (3, 0x80, 0xBF)
          | c == 0xF4 = (3, 0x80, 0x8F)
          | otherwise = (0 :: Int, 0, 0)
        go k l h xs n
          | k >= need = n
          | otherwise = case xs of
              (x : more) | x >= l && x <= h -> go (k + 1) 0x80 0xBF more (n + 1)
              _ -> n
     in if need == 0 then 1 else go 0 lo hi rest (1 :: Int)

-- Template nodes ----------------------------------------------------------------------------------

data NodeType = NEnd | NAction | NChar | NSeparator | NSpace
  deriving (Eq, Show)

data Key = Key {kName :: String, kId :: String, kDigit :: Bool, kMode :: String}
  deriving (Show)

data Node = Node {nType :: NodeType, nChars :: String, nSuffix :: Int, nKey :: Maybe Key}
  deriving (Show)

sufFM, sufTM, sufTH, sufth, sufSP :: Int
sufFM = 1
sufTM = 2
sufTH = 4
sufth = 8
sufSP = 16

sufFlag :: String -> Int
sufFlag i = case i of
  "FM" -> sufFM
  "TM" -> sufTM
  "TH" -> sufTH
  "th" -> sufth
  _ -> sufSP

isSpaceC :: Char -> Bool
isSpaceC b = b `elem` (" \t\n\v\f\r" :: String)

isDigitC, isAlphaC :: Char -> Bool
isDigitC b = b >= '0' && b <= '9'
isAlphaC b = (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')

isSeparatorChar :: Char -> Bool
isSeparatorChar b = b > ' ' && b < '\x7f' && not (isAlphaC b) && not (isDigitC b)

-- | pg_utf_mblen of the character starting the byte string (clipped).
mblen :: String -> Int
mblen s = case s of
  [] -> 0
  (c : _) ->
    let o = ord c
        n
          | o < 0x80 = 1
          | o .&. 0xE0 == 0xC0 = 2
          | o .&. 0xF0 == 0xE0 = 3
          | o .&. 0xF8 == 0xF0 = 4
          | otherwise = 1
     in min n (length s)

dchKeys :: [Key]
dchKeys = [Key n i d m | (n, i, d, m) <- dchKeywords]

numKeys :: [Key]
numKeys = [Key n i False "none" | (n, i) <- numKeywords]

-- | index_seq_search: the first keyword (table order, from the first sharing the first byte) whose
-- name is a prefix of the remaining template.
indexSearch :: [Key] -> String -> Maybe Key
indexSearch kws s = case s of
  (c : _) | c > ' ' && c < '~' ->
    case dropWhile (\k -> head (kName k) /= c) kws of
      group -> firstMatch (takeWhile (\k -> head (kName k) == c) group)
  _ -> Nothing
  where
    firstMatch ks = case [k | k <- ks, kName k `isPrefixOf` s] of
      (k : _) -> Just k
      [] -> Nothing

suffixSearch :: Bool -> String -> Maybe (String, Int)
suffixSearch prefix s = case [(n, sufFlag i) | (n, i, p) <- fmtSuffixes, p == prefix, n `isPrefixOf` s] of
  (x : _) -> Just x
  [] -> Nothing

-- | parse_format over a byte string: datetime (True) or number templates. A number keyword is passed
-- to the prepare callback, which may reject the template (42601) and threads a description.
parseFormat :: Bool -> (st -> String -> Result st) -> st -> String -> Result ([Node], st)
parseFormat dch prepare st0 = go st0 []
  where
    kws = if dch then dchKeys else numKeys
    go st acc s = case s of
      [] -> Right (reverse (Node NEnd "" 0 Nothing : acc), st)
      _ -> do
        let (suf, s1) = case (if dch then suffixSearch True s else Nothing) of
              Just (n, f) -> (f, drop (length n) s)
              Nothing -> (0, s)
        case s1 of
          [] -> Right (reverse (Node NEnd "" 0 Nothing : acc), st)
          _ -> case indexSearch kws s1 of
            Just k -> do
              st' <- if dch then Right st else prepare st (kId k)
              let s2 = drop (length (kName k)) s1
                  (post, s3) = case (if dch && not (null s2) then suffixSearch False s2 else Nothing) of
                    Just (n, f) -> (f, drop (length n) s2)
                    Nothing -> (0, s2)
              go st' (Node NAction "" (suf .|. post) (Just k) : acc) s3
            Nothing -> case s1 of
              ('"' : rest) -> quoted st acc rest
              _ -> do
                let s2 = case s1 of
                      ('\\' : rest@('"' : _)) -> rest
                      _ -> s1
                    cl = mblen s2
                    c = head s2
                    typ
                      | dch && isSeparatorChar c = NSeparator
                      | isSpaceC c = NSpace
                      | otherwise = NChar
                go st (Node typ (take cl s2) 0 Nothing : acc) (drop cl s2)
    quoted st acc s = case s of
      [] -> go st acc []
      ('"' : rest) -> go st acc rest
      _ -> do
        let s' = case s of
              ('\\' : rest@(_ : _)) -> rest
              _ -> s
            cl = mblen s'
        quoted st (Node NChar (take cl s') 0 Nothing : acc) (drop cl s')

-- C helpers ----------------------------------------------------------------------------------------

-- | "%0*d": zero padding to width w, the sign counting toward it.
cPadInt :: Integer -> Int -> String
cPadInt v w =
  let s = show v
   in if length s >= w then s else if v < 0 then '-' : replicate (w - length s) '0' ++ drop 1 s else replicate (w - length s) '0' ++ s

cPadRight :: String -> Int -> String
cPadRight s w = s ++ replicate (w - length s) ' '

-- | get_th: the ordinal suffix of a rendered number (22P02 when its last byte is not a digit).
ordinalSuffix :: String -> Bool -> Result String
ordinalSuffix num upper = do
  let lastC = last num
  if not (isDigitC lastC)
    then Left (sqlError "22P02" (show (fromBytes num) ++ " is not a number"))
    else do
      let d = if length num > 1 && num !! (length num - 2) == '1' then '0' else lastC
          idx = case d of
            '1' -> 0
            '2' -> 1
            '3' -> 2
            _ -> 3
      Right ((if upper then wordOrdinalUpper else wordOrdinalLower) !! idx)

upperA, lowerA :: String -> String
upperA = map (\c -> if c >= 'a' && c <= 'z' then chr (ord c - 32) else c)
lowerA = map (\c -> if c >= 'A' && c <= 'Z' then chr (ord c + 32) else c)

-- PostgreSQL's calendar helpers (C int arithmetic) -------------------------------------------------

date2j :: Int32 -> Int32 -> Int32 -> Int32
date2j year0 month0 day =
  let (year, month) = if month0 > 2 then (year0 + 4800, month0 + 1) else (year0 + 4799, month0 + 13)
      century = year `quot` 100
      j1 = year * 365 - 32167
      j2 = j1 + (year `quot` 4 - century + century `quot` 4)
   in j2 + (7834 * month `quot` 256 + day)

j2date :: Int32 -> (Int32, Int32, Int32)
j2date jd =
  let julian0 = fromIntegral jd + 32044 :: Word32
      quad0 = julian0 `quot` 146097
      extra = (julian0 - quad0 * 146097) * 4 + 3
      julian1 = julian0 + 60 + quad0 * 3 + extra `quot` 146097
      quad1 = julian1 `quot` 1461
      julian2 = julian1 - quad1 * 1461
      y0 = fromIntegral (julian2 * 4 `quot` 1461) :: Int32
      julian3 = if y0 /= 0 then (julian2 + 305) `rem` 365 + 123 else (julian2 + 306) `rem` 366 + 123
      y = y0 + fromIntegral (quad1 * 4)
      quad2 = julian3 * 2141 `quot` 65536
      day = fromIntegral (julian3 - 7834 * quad2 `quot` 256) :: Int32
      month = fromIntegral ((quad2 + 10) `rem` 12 + 1) :: Int32
   in (y - 4800, month, day)

j2day :: Int32 -> Int32
j2day d = let x = (d + 1) `rem` 7 in if x < 0 then x + 7 else x

isoweek2j :: Int32 -> Int32 -> Int32
isoweek2j year week =
  let day4 = date2j year 1 4
      day0 = j2day (day4 - 1)
   in (week - 1) * 7 + (day4 - day0)

date2isoweek :: Int32 -> Int32 -> Int32 -> Int32
date2isoweek year mon mday =
  let dayn = date2j year mon mday
      d4a = date2j year 1 4
      d0a = j2day (d4a - 1)
      (day4, day0) = if dayn < d4a - d0a then let d4 = date2j (year - 1) 1 4 in (d4, j2day (d4 - 1)) else (d4a, d0a)
      result = (dayn - (day4 - day0)) `quot` 7 + 1
   in if result >= 52
        then
          let d4 = date2j (year + 1) 1 4
              d0 = j2day (d4 - 1)
           in if dayn >= d4 - d0 then (dayn - (d4 - d0)) `quot` 7 + 1 else result
        else result

date2isoyear :: Int32 -> Int32 -> Int32 -> Int32
date2isoyear year0 mon mday =
  let dayn = date2j year0 mon mday
      d4a = date2j year0 1 4
      d0a = j2day (d4a - 1)
      (day4, day0, year) = if dayn < d4a - d0a then let d4 = date2j (year0 - 1) 1 4 in (d4, j2day (d4 - 1), year0 - 1) else (d4a, d0a, year0)
      result = (dayn - (day4 - day0)) `quot` 7 + 1
   in if result >= 52
        then
          let d4 = date2j (year + 1) 1 4
              d0 = j2day (d4 - 1)
           in if dayn >= d4 - d0 then year + 1 else year
        else year

date2isoyearday :: Int32 -> Int32 -> Int32 -> Int32
date2isoyearday y m d = date2j y m d - isoweek2j (date2isoyear y m d) 1 + 1

isLeap :: Int32 -> Bool
isLeap y = y `rem` 4 == 0 && (y `rem` 100 /= 0 || y `rem` 400 == 0)

dayTab :: Bool -> [Int32]
dayTab leap = [31, if leap then 29 else 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31]

-- to_char over datetimes and intervals --------------------------------------------------------------

data FmtTm = FmtTm
  { tmSec, tmMin :: Int32
  , tmHour :: Int64
  , tmMday, tmMon, tmYear, tmWday, tmYday :: Int32
  , tmGmtoff :: Int64
  }

intervalErr :: SqlError
intervalErr = sqlError "22007" "invalid format specification for an interval value"

adjustYear :: Int32 -> Bool -> Int32
adjustYear year isInterval
  | isInterval = year
  | year <= 0 = negate (year - 1)
  | otherwise = year

dchToChar :: [Node] -> Bool -> FmtTm -> Int64 -> Maybe String -> Result String
dchToChar nodes isInterval tm fsec tzn = concat <$> mapM render (takeWhile ((/= NEnd) . nType) nodes)
  where
    pm = tmHour tm `rem` 24 >= 12
    hour = toInteger (tmHour tm)
    render n
      | nType n /= NAction = Right (nChars n)
      | otherwise = case nKey n of
          Nothing -> Right ""
          Just k -> action n k (kId k)
    fm n = nSuffix n .&. sufFM /= 0
    tmS n = nSuffix n .&. sufTM /= 0
    width n w neg = if fm n then 0 else if neg then w + 1 else w
    num n s =
      if nSuffix n .&. (sufTH .|. sufth) /= 0
        then (s ++) <$> ordinalSuffix s (nSuffix n .&. sufTH /= 0)
        else Right s
    word n name mode pad =
      let cased = case mode of
            1 -> upperA name
            2 -> lowerA name
            _ -> name
       in if pad && not (tmS n) && not (fm n) then cPadRight cased 9 else cased
    caseOf i up low = if i == up then 1 else if i == low then 2 else 0 :: Int
    noInterval act = if isInterval then Left intervalErr else act
    gmt = tmGmtoff tm
    sign = if gmt >= 0 then "+" else "-"
    absG = toInteger (abs gmt)
    i32 = toInteger
    action n k i = case i of
      _ | i `elem` ["A_M", "P_M"] -> Right (if pm then "P.M." else "A.M.")
      _ | i `elem` ["AM", "PM"] -> Right (if pm then "PM" else "AM")
      _ | i `elem` ["a_m", "p_m"] -> Right (if pm then "p.m." else "a.m.")
      _ | i `elem` ["am", "pm"] -> Right (if pm then "pm" else "am")
      _ | i `elem` ["HH", "HH12"] ->
          let v = hour `rem` 12 in num n (cPadInt (if v == 0 then 12 else v) (width n 2 (hour < 0)))
      "HH24" -> num n (cPadInt hour (width n 2 (hour < 0)))
      "MI" -> num n (cPadInt (i32 (tmMin tm)) (width n 2 (tmMin tm < 0)))
      "SS" -> num n (cPadInt (i32 (tmSec tm)) (width n 2 (tmSec tm < 0)))
      "FF1" -> num n (cPadInt (toInteger fsec `quot` 100000) 1)
      "FF2" -> num n (cPadInt (toInteger fsec `quot` 10000) 2)
      _ | i `elem` ["FF3", "MS"] -> num n (cPadInt (toInteger fsec `quot` 1000) 3)
      "FF4" -> num n (cPadInt (toInteger fsec `quot` 100) 4)
      "FF5" -> num n (cPadInt (toInteger fsec `quot` 10) 5)
      _ | i `elem` ["FF6", "US"] -> num n (cPadInt (toInteger fsec) 6)
      "SSSS" -> num n (show (hour * 3600 + i32 (tmMin tm) * 60 + i32 (tmSec tm)))
      _ | i `elem` ["tz", "TZ"] -> noInterval $ case tzn of
          Just p0 -> do
            let p = if i == "tz" then lowerA p0 else p0
            if length p > length (kName k) * 12 then Left (sqlError "22008" "time zone format value too long") else Right p
          Nothing -> Right ""
      "TZH" -> noInterval (Right (sign ++ cPadInt (absG `quot` 3600) 2))
      "TZM" -> noInterval (Right (cPadInt ((absG `rem` 3600) `quot` 60) 2))
      "OF" -> noInterval . Right $
        sign ++ cPadInt (absG `quot` 3600) (if fm n then 0 else 2) ++ (if absG `rem` 3600 /= 0 then ":" ++ cPadInt ((absG `rem` 3600) `quot` 60) 2 else "")
      _ | i `elem` ["A_D", "B_C", "AD", "BC", "a_d", "b_c", "ad", "bc"] -> noInterval . Right $
          let bc = tmYear tm <= 0
           in case () of
                _ | i `elem` ["A_D", "B_C"] -> if bc then "B.C." else "A.D."
                _ | i `elem` ["AD", "BC"] -> if bc then "BC" else "AD"
                _ | i `elem` ["a_d", "b_c"] -> if bc then "b.c." else "a.d."
                _ -> if bc then "bc" else "ad"
      _ | i `elem` ["MONTH", "Month", "month"] -> noInterval . Right $
          if tmMon tm == 0 then "" else word n (wordMonthsFull !! fromIntegral (tmMon tm - 1)) (caseOf i "MONTH" "month") True
      _ | i `elem` ["MON", "Mon", "mon"] -> noInterval . Right $
          if tmMon tm == 0 then "" else word n (wordMonthsAbbrev !! fromIntegral (tmMon tm - 1)) (caseOf i "MON" "mon") False
      "MM" -> num n (cPadInt (i32 (tmMon tm)) (width n 2 (tmMon tm < 0)))
      _ | i `elem` ["DAY", "Day", "day"] -> noInterval . Right $ word n (wordDaysFull !! fromIntegral (tmWday tm)) (caseOf i "DAY" "day") True
      _ | i `elem` ["DY", "Dy", "dy"] -> noInterval . Right $ word n (wordDaysAbbrev !! fromIntegral (tmWday tm)) (caseOf i "DY" "dy") False
      _ | i `elem` ["DDD", "IDDD"] ->
          let v = if i == "IDDD" then date2isoyearday (tmYear tm) (tmMon tm) (tmMday tm) else tmYday tm
           in num n (cPadInt (i32 v) (width n 3 False))
      "DD" -> num n (cPadInt (i32 (tmMday tm)) (width n 2 False))
      "D" -> noInterval (num n (show (i32 (tmWday tm) + 1)))
      "ID" -> noInterval (num n (show (i32 (if tmWday tm == 0 then 7 else tmWday tm))))
      "WW" -> num n (cPadInt (i32 ((tmYday tm - 1) `quot` 7 + 1)) (width n 2 False))
      "IW" -> num n (cPadInt (i32 (date2isoweek (tmYear tm) (tmMon tm) (tmMday tm))) (width n 2 False))
      "Q" -> if tmMon tm == 0 then Right "" else num n (show (i32 ((tmMon tm - 1) `quot` 3 + 1)))
      "CC" ->
        let y = tmYear tm
            c
              | isInterval = y `quot` 100
              | y > 0 = (y - 1) `quot` 100 + 1
              | otherwise = y `quot` 100 - 1
         in if c <= 99 && c >= -99 then num n (cPadInt (i32 c) (width n 2 (c < 0))) else num n (show (i32 c))
      "Y_YYY" ->
        let y = adjustYear (tmYear tm) isInterval
            kk = y `quot` 1000
         in num n (show (i32 kk) ++ "," ++ cPadInt (i32 (y - kk * 1000)) 3)
      _ | i `elem` ["YYYY", "IYYY", "YYY", "IYY", "YY", "IY", "Y", "I"] ->
          let adj = adjustYear (tmYear tm) isInterval
              y0 = if i `elem` ["IYYY", "IYY", "IY", "I"] then adjustYear (date2isoyear (tmYear tm) (tmMon tm) (tmMday tm)) isInterval else adj
              (y, w)
                | i `elem` ["YYYY", "IYYY"] = (y0, width n 4 (adj < 0))
                | i `elem` ["YYY", "IYY"] = (y0 `rem` 1000, width n 3 (adj < 0))
                | i `elem` ["YY", "IY"] = (y0 `rem` 100, width n 2 (adj < 0))
                | otherwise = (y0 `rem` 10, 1)
           in num n (cPadInt (i32 y) w)
      _ | i `elem` ["RM", "rm"] ->
          if tmMon tm == 0 && tmYear tm == 0
            then Right ""
            else do
              let months = if i == "rm" then wordRmMonthsLower else wordRmMonthsUpper
                  mon
                    | tmMon tm == 0 = if tmYear tm >= 0 then 0 else 11
                    | tmMon tm < 0 = negate (tmMon tm + 1)
                    | otherwise = 12 - tmMon tm
                  s = months !! fromIntegral mon
              Right (if fm n then s else cPadRight s 4)
      "W" -> num n (show (i32 ((tmMday tm - 1) `quot` 7 + 1)))
      "J" -> num n (show (i32 (date2j (tmYear tm) (tmMon tm) (tmMday tm))))
      _ -> Right ""

-- | A wall-clock microsecond reading broken down (timestamp2tm with wday / yday); fsec ≥ 0.
tmFromWall :: Int64 -> (FmtTm, Int64)
tmFromWall micros =
  let (days, rest) = micros `divMod` dayMicros
      (y, mo, d) = civilFromDays (toInteger days)
      (h, r1) = rest `divMod` 3600000000
      (mi, r2) = r1 `divMod` 60000000
      (s, us) = r2 `divMod` 1000000
      year = fromInteger y :: Int32
      thisdate = date2j year (fromIntegral mo) (fromIntegral d)
      tm =
        FmtTm
          { tmSec = fromIntegral s
          , tmMin = fromIntegral mi
          , tmHour = h
          , tmMday = fromIntegral d
          , tmMon = fromIntegral mo
          , tmYear = year
          , tmWday = fromIntegral ((toInteger thisdate + 1) `mod` 7)
          , tmYday = thisdate - date2j year 1 1 + 1
          , tmGmtoff = 0
          }
   in (tm, us)

datetimeToChar :: FmtTm -> Int64 -> Maybe String -> String -> Bool -> Result (Maybe String)
datetimeToChar tm fsec tzn tmpl isInterval
  | null tmpl = Right Nothing
  | otherwise = do
      (nodes, _) <- parseFormat True (\s _ -> Right s) () (toBytes tmpl)
      Just . fromBytes <$> dchToChar nodes isInterval tm fsec (fmap toBytes tzn)

-- | to_char(timestamp, text): ±infinity / an empty template → NULL (Nothing).
toCharTimestamp :: Int64 -> String -> Result (Maybe String)
toCharTimestamp micros tmpl
  | null tmpl || tsInfinite micros = Right Nothing
  | otherwise = let (tm, fsec) = tmFromWall micros in datetimeToChar tm fsec Nothing tmpl False

-- | to_char(timestamptz, text) in the session zone; a ±HH:MM fixed zone has no abbreviation.
toCharTimestamptz :: Zone -> Int64 -> String -> Result (Maybe String)
toCharTimestamptz zone instant tmpl
  | null tmpl || tsInfinite instant = Right Nothing
  | otherwise = do
      local <- toLocal zone instant
      let off = offsetAt zone instant
          (tm, fsec) = tmFromWall local
          fixed = case zName zone of
            (c : _) -> c == '+' || c == '-'
            [] -> False
          tzn
            | fixed = if offSeconds off == 0 then "UTC" else ""
            | otherwise = offAbbrev off
      datetimeToChar tm {tmGmtoff = fromIntegral (offSeconds off)} fsec (Just tzn) tmpl False

-- | to_char(interval, text): interval2itm, day of year approximated.
toCharInterval :: Int32 -> Int32 -> Int64 -> String -> Result (Maybe String)
toCharInterval months days micros tmpl
  | null tmpl = Right Nothing
  | otherwise =
      let hour = micros `quot` 3600000000
          t1 = micros - hour * 3600000000
          mi = t1 `quot` 60000000
          t2 = t1 - mi * 60000000
          sec = t2 `quot` 1000000
          usec = t2 - sec * 1000000
          mon = months `rem` 12
          year = months `quot` 12
          tm = FmtTm (fromIntegral sec) (fromIntegral mi) hour days mon year 0 ((year * 12 + mon) * 30 + days) 0
       in datetimeToChar tm usec Nothing tmpl True

-- to_timestamp / to_date ---------------------------------------------------------------------------

-- | The reader's state: input bytes, position, TmFromChar fields (absent = 0), and the date mode.
data RS = RS {rsIn :: String, rsPos :: !Int, rsF :: M.Map String Int32, rsMode :: String}

fld :: RS -> String -> Int32
fld r k = M.findWithDefault 0 k (rsF r)

setF :: String -> Int32 -> RS -> RS
setF k v r = r {rsF = M.insert k v (rsF r)}

rest :: RS -> String
rest r = drop (rsPos r) (rsIn r)

atC :: RS -> Int -> Maybe Char
atC r i = if i >= 0 && i < length (rsIn r) then Just (rsIn r !! i) else Nothing

-- | from_char_set_int: a field may be set twice only to the same value.
setInt :: Node -> String -> Int32 -> RS -> Result RS
setInt n k v r =
  let cur = fld r k
   in if cur /= 0 && cur /= v
        then Left (sqlError "22007" ("conflicting values for \"" ++ maybe "" kName (nKey n) ++ "\" field in formatting string"))
        else Right (setF k v r)

-- | C strtol on a byte string from start: (value, end, erange); no digits leaves end at start.
cStrtol :: String -> Int -> (Integer, Int, Bool)
cStrtol s start =
  let n = length s
      skipSp i = if i < n && isSpaceC (s !! i) then skipSp (i + 1) else i
      i0 = skipSp start
      (neg, i1) = if i0 < n && (s !! i0) `elem` ("+-" :: String) then (s !! i0 == '-', i0 + 1) else (False, i0)
      digits = takeWhile isDigitC (drop i1 s)
      e = i1 + length digits
      v = foldl (\a c -> a * 10 + toInteger (ord c - 48)) 0 digits
      limit = if neg then 9223372036854775808 else 9223372036854775807
   in if null digits
        then (0, start, False)
        else
          if v > limit
            then (if neg then -9223372036854775808 else 9223372036854775807, e, True)
            else (if neg then negate v else v, e, False)

isNextSeparator :: [Node] -> Int -> Bool
isNextSeparator nodes i =
  let n = nodes !! i
   in if nType n == NEnd
        then False
        else
          if nType n == NAction && nSuffix n .&. (sufTH .|. sufth) /= 0
            then True
            else
              let next = nodes !! (i + 1)
               in case nType next of
                    NEnd -> True
                    NAction -> maybe True (not . kDigit) (nKey next)
                    _ -> not (length (nChars next) == 1 && isDigitC (head (nChars next)))

-- | from_char_parse_int_len: (consumed length, new state); dest Nothing checks and drops the value.
parseIntLen :: [Node] -> Int -> Maybe String -> Int -> RS -> Result (Int, RS)
parseIntLen nodes i dest ln r0 = do
  let n = nodes !! i
      name = maybe "" kName (nKey n)
      inp = rsIn r0
      initP = rsPos r0
      p1 = initP + length (takeWhile isSpaceC (drop initP inp))
      cp = take ln (drop p1 inp)
      used = length inp - p1
      badValue = sqlError "22007" ("invalid value \"" ++ fromBytes cp ++ "\" for \"" ++ name ++ "\"")
  (result, erange, pos) <-
    if nSuffix n .&. sufFM /= 0 || isNextSeparator nodes i
      then let (v, e, er) = cStrtol inp initP in Right (v, er, e)
      else
        if used < ln
          then Left (sqlError "22007" ("source string too short for \"" ++ name ++ "\" formatting field"))
          else do
            let (v, lastI, er) = cStrtol cp 0
            if lastI > 0 && lastI < ln then Left badValue else Right (v, er, p1 + lastI)
  if pos == initP
    then Left badValue
    else
      if erange || result < -2147483648 || result > 2147483647
        then Left (sqlError "22008" ("value for \"" ++ name ++ "\" in source string is out of range"))
        else do
          let r1 = r0 {rsPos = pos}
          r2 <- maybe (Right r1) (\k -> setInt n k (fromInteger result) r1) dest
          Right (pos - initP, r2)

parseIntN :: [Node] -> Int -> Maybe String -> RS -> Result (Int, RS)
parseIntN nodes i dest = parseIntLen nodes i dest (maybe 0 (length . kName) (nKey (nodes !! i)))

-- | from_char_seq_search over an English word list (ASCII case folding).
seqSearch :: [Node] -> Int -> [String] -> RS -> Result (Int, RS)
seqSearch nodes i ws r =
  let s = rest r
      hits = [(wi, length w) | (wi, w) <- zip [0 ..] ws, length w <= length s, lowerA (take (length w) s) == lowerA w]
   in case (s, hits) of
        (_ : _, (wi, l) : _) -> Right (wi, r {rsPos = rsPos r + l})
        _ ->
          let cp = takeWhile (not . isSpaceC) s
           in Left (sqlError "22007" ("invalid value \"" ++ fromBytes cp ++ "\" for \"" ++ maybe "" kName (nKey (nodes !! i)) ++ "\""))

skipTH :: Int -> RS -> RS
skipTH suf r
  | suf .&. (sufTH .|. sufth) /= 0 = step (step r)
  | otherwise = r
  where
    step x = if rsPos x < length (rsIn x) then x {rsPos = rsPos x + mblen (rest x)} else x

setMode :: String -> RS -> Result RS
setMode mode r
  | mode == "none" = Right r
  | rsMode r == "none" = Right r {rsMode = mode}
  | rsMode r /= mode = Left (sqlError "22007" "invalid combination of date conventions")
  | otherwise = Right r

adjustPartialYear :: Int32 -> Int32
adjustPartialYear y
  | y < 70 = y + 2000
  | y < 100 = y + 1900
  | y < 520 = y + 2000
  | y < 1000 = y + 1000
  | otherwise = y

-- | sscanf(s, "%d,%03d%n").
scanYYYY :: String -> (Int, Integer, Integer, Int)
scanYYYY s =
  let (v, e, _) = cStrtol s 0
   in if e == 0
        then (0, 0, 0, 0)
        else
          if e >= length s || s !! e /= ','
            then (1, v, 0, 0)
            else
              let i = e + 1 + length (takeWhile isSpaceC (drop (e + 1) s))
                  (v2, e2, _) = cStrtol (take (i + 3) s) i
               in if e2 == i then (1, v, 0, 0) else (2, v, v2, e2)

-- | DCH_from_char (non-standard mode).
dchFromChar :: [Node] -> String -> Result RS
dchFromChar nodes inp = loop 0 False 0 (RS inp 0 M.empty "none")
  where
    len = length inp
    spaces r = length (takeWhile isSpaceC (rest r))
    loop i fx extra r
      | nType (nodes !! i) == NEnd || rsPos r >= len = Right r
      | otherwise = do
          let n = nodes !! i
              isFX = maybe False ((== "FX") . kId) (nKey n)
              (r1, extra1) =
                if not fx && not (nType n == NAction && isFX) && (nType n == NAction || i == 0)
                  then let k = spaces r in (r {rsPos = rsPos r + k}, extra + k)
                  else (r, extra)
          case nType n of
            t | t == NSpace || t == NSeparator ->
              if not fx
                then
                  let e1 = extra1 - 1
                   in case atC r1 (rsPos r1) of
                        Just c | isSpaceC c || isSeparatorChar c -> loop (i + 1) fx (e1 + 1) r1 {rsPos = rsPos r1 + 1}
                        _ -> loop (i + 1) fx e1 r1
                else loop (i + 1) fx extra1 (advance r1)
            NAction -> do
              let k = maybe (Key "" "" False "none") id (nKey n)
              r2 <- setMode (kMode k) r1
              (fx', r3) <- act i n k fx extra1 r2
              if not fx'
                then let sp = spaces r3 in loop (i + 1) fx' sp r3 {rsPos = rsPos r3 + sp}
                else loop (i + 1) fx' extra1 r3
            _ ->
              if not fx && extra1 > 0
                then loop (i + 1) fx (extra1 - 1) r1
                else loop (i + 1) fx extra1 (advance r1)
    advance r = if rsPos r < len then r {rsPos = rsPos r + mblen (rest r)} else r
    intP i dest r = snd <$> parseIntN nodes i (Just dest) r
    intL i dest l r = snd <$> parseIntLen nodes i (Just dest) l r
    th n = skipTH (nSuffix n)
    act i n k fx extra r = case kId k of
      "FX" -> Right (True, r)
      ki
        | ki `elem` ["A_M", "P_M", "a_m", "p_m", "AM", "PM", "am", "pm"] -> do
            let ws = if ki `elem` ["A_M", "P_M", "a_m", "p_m"] then wordAmpmLong else wordAmpm
            (v, r') <- seqSearch nodes i ws r
            r'' <- setInt n "pm" (fromIntegral (v `rem` 2)) r'
            Right (fx, setF "clock" 12 r'')
        | ki `elem` ["HH", "HH12"] -> (\x -> (fx, th n (setF "clock" 12 x))) <$> intL i "hh" 2 r
        | ki == "HH24" -> (\x -> (fx, th n x)) <$> intL i "hh" 2 r
        | ki == "MI" -> (\x -> (fx, th n x)) <$> intP i "mi" r
        | ki == "SS" -> (\x -> (fx, th n x)) <$> intP i "ss" r
        | ki == "MS" -> do
            (l, x) <- parseIntLen nodes i (Just "ms") 3 r
            let m = fld x "ms"
                x' = setF "ms" (case l of 1 -> m * 100; 2 -> m * 10; _ -> m) x
            Right (fx, th n x')
        | ki `elem` ["FF1", "FF2", "FF3", "FF4", "FF5", "FF6", "US"] -> do
            let ff = if ki == "US" then 0 else fromIntegral (ord (last ki) - 48) :: Int32
                w = if ki == "US" then 6 else fromIntegral ff
                r0 = if ki == "US" then r else setF "ff" ff r
            (l, x) <- parseIntLen nodes i (Just "us") w r0
            let u = fld x "us"
                mult = case l of 1 -> 100000; 2 -> 10000; 3 -> 1000; 4 -> 100; 5 -> 10; _ -> 1
            Right (fx, th n (setF "us" (u * mult) x))
        | ki == "SSSS" -> (\x -> (fx, th n x)) <$> intP i "ssss" r
        | ki `elem` ["tz", "TZ", "OF", "TZH"] -> do
            let p = rsPos r
            case atC r p of
              Just c | ki `elem` ["tz", "TZ"] && isAlphaC c -> Left (sqlError "0A000" "time zone abbreviations are not supported in to_timestamp input")
              _ -> pure ()
            let (sgn, r0) = case atC r p of
                  Just c | c `elem` ("+- " :: String) -> (if c == '-' then -1 else 1, r {rsPos = p + 1})
                  _ -> if extra > 0 && p > 0 && atC r (p - 1) == Just '-' then (-1, r) else (1, r)
            x <- intL i "tzh" 2 (setF "tzsign" sgn r0)
            if ki /= "TZH" && atC x (rsPos x) == Just ':'
              then (\y -> (fx, y)) <$> intL i "tzm" 2 x {rsPos = rsPos x + 1}
              else Right (fx, x)
        | ki == "TZM" -> do
            let r0 = if fld r "tzsign" == 0 then setF "tzsign" 1 r else r
            (\x -> (fx, x)) <$> intL i "tzm" 2 r0
        | ki `elem` ["A_D", "B_C", "a_d", "b_c", "AD", "BC", "ad", "bc"] -> do
            let ws = if ki `elem` ["A_D", "B_C", "a_d", "b_c"] then wordAdbcLong else wordAdbc
            (v, r') <- seqSearch nodes i ws r
            (\x -> (fx, x)) <$> setInt n "bc" (fromIntegral (v `rem` 2)) r'
        | ki `elem` ["MONTH", "Month", "month"] -> do
            (v, r') <- seqSearch nodes i wordMonthsFull r
            (\x -> (fx, x)) <$> setInt n "mm" (fromIntegral v + 1) r'
        | ki `elem` ["MON", "Mon", "mon"] -> do
            (v, r') <- seqSearch nodes i wordMonthsAbbrev r
            (\x -> (fx, x)) <$> setInt n "mm" (fromIntegral v + 1) r'
        | ki == "MM" -> (\x -> (fx, th n x)) <$> intP i "mm" r
        | ki `elem` ["DAY", "Day", "day", "DY", "Dy", "dy"] -> do
            let ws = if ki `elem` ["DY", "Dy", "dy"] then wordDaysAbbrev else wordDaysFull
            (v, r') <- seqSearch nodes i ws r
            x <- setInt n "d" (fromIntegral v) r'
            Right (fx, setF "d" (fld x "d" + 1) x)
        | ki == "DDD" -> (\x -> (fx, th n x)) <$> intP i "ddd" r
        | ki == "IDDD" -> (\x -> (fx, th n x)) <$> intL i "ddd" 3 r
        | ki == "DD" -> (\x -> (fx, th n x)) <$> intP i "dd" r
        | ki == "D" -> (\x -> (fx, th n x)) <$> intP i "d" r
        | ki == "ID" -> do
            x <- intL i "d" 1 r
            let d = fld x "d" + 1
            Right (fx, th n (setF "d" (if d > 7 then 1 else d) x))
        | ki `elem` ["WW", "IW"] -> (\x -> (fx, th n x)) <$> intP i "ww" r
        | ki == "Q" -> (\(_, x) -> (fx, th n x)) <$> parseIntN nodes i Nothing r
        | ki == "CC" -> (\x -> (fx, th n x)) <$> intP i "cc" r
        | ki == "Y_YYY" -> do
            let (matched, millennia, years, nch) = scanYYYY (rest r)
            if matched < 2
              then Left (sqlError "22007" ("invalid value \"" ++ fromBytes (rest r) ++ "\" for \"Y,YYY\""))
              else do
                let m64 = millennia * 1000
                    y64 = years + m64
                    fits v = v >= -2147483648 && v <= 2147483647
                if not (fits millennia && fits m64 && fits y64)
                  then Left (sqlError "22008" "value for \"Y,YYY\" in source string is out of range")
                  else do
                    x <- setInt n "year" (fromInteger y64) r
                    Right (fx, th n (setF "yysz" 4 x {rsPos = rsPos x + nch}))
        | ki `elem` ["YYYY", "IYYY"] -> (\x -> (fx, th n (setF "yysz" 4 x))) <$> intP i "year" r
        | ki `elem` ["YYY", "IYY", "YY", "IY", "Y", "I"] -> do
            (l, x) <- parseIntN nodes i (Just "year") r
            let x' = if l < 4 then setF "year" (adjustPartialYear (fld x "year")) x else x
            Right (fx, th n (setF "yysz" (fromIntegral (length (kName k))) x'))
        | ki `elem` ["RM", "rm"] -> do
            (v, r') <- seqSearch nodes i wordRmMonthsLower r
            (\x -> (fx, x)) <$> setInt n "mm" (12 - fromIntegral v) r'
        | ki == "W" -> (\x -> (fx, th n x)) <$> intP i "w" r
        | ki == "J" -> (\x -> (fx, th n x)) <$> intP i "j" r
        | otherwise -> Right (fx, r)

data PgTm = PgTm {pYear, pMon, pMday, pHour, pMin, pSec :: Int32}

fieldOverflow :: String -> SqlError
fieldOverflow input = sqlError "22008" ("date/time field value out of range: \"" ++ input ++ "\"")

checked :: String -> Integer -> Result Int32
checked input v = if v < -2147483648 || v > 2147483647 then Left (fieldOverflow input) else Right (fromInteger v)

-- | do_to_timestamp: the fields, microseconds, FFn precision, and an explicit offset east of UTC.
toTimestampParts :: String -> String -> Result (PgTm, Int32, Int32, Maybe Int64)
toTimestampParts input tmpl = do
  r <-
    if null tmpl
      then Right (RS "" 0 M.empty "none")
      else do
        (nodes, _) <- parseFormat True (\s _ -> Right s) () (toBytes tmpl)
        dchFromChar nodes (toBytes input)
  let f = fld r
      mode = rsMode r
      i = toInteger :: Int32 -> Integer
      ssss = f "ssss"
      tm0 = PgTm 0 1 1 0 0 0
      tm1 = if ssss /= 0 then tm0 {pHour = ssss `quot` 3600, pMin = (ssss `rem` 3600) `quot` 60, pSec = ssss `rem` 60} else tm0
      tm2 = tm1 {pSec = if f "ss" /= 0 then f "ss" else pSec tm1, pMin = if f "mi" /= 0 then f "mi" else pMin tm1, pHour = if f "hh" /= 0 then f "hh" else pHour tm1}
  tm3 <-
    if f "clock" == 12
      then
        if pHour tm2 < 1 || pHour tm2 > 12
          then Left (sqlError "22007" ("hour \"" ++ show (pHour tm2) ++ "\" is invalid for the 12-hour clock"))
          else
            Right $
              if f "pm" /= 0 && pHour tm2 < 12
                then tm2 {pHour = pHour tm2 + 12}
                else if f "pm" == 0 && pHour tm2 == 12 then tm2 {pHour = 0} else tm2
      else Right tm2
  let bc = f "bc" /= 0
      cc0 = f "cc"
  (tm4, yearSet) <-
    if f "year" /= 0
      then
        if cc0 /= 0 && f "yysz" <= 2
          then do
            let cc = if bc then negate cc0 else cc0
                y = f "year" `rem` 100
            if y /= 0
              then
                if cc >= 0
                  then (\v -> (tm3 {pYear = v}, True)) <$> checked input (i y + (i cc - 1) * 100)
                  else (\v -> (tm3 {pYear = v}, True)) <$> checked input ((i cc + 1) * 100 - i y + 1)
              else Right (tm3 {pYear = cc * 100 + (if cc < 0 then 1 else 0)}, True)
          else
            let y1 = if bc then negate (f "year") else f "year"
             in Right (tm3 {pYear = if y1 < 0 then y1 + 1 else y1}, True)
      else
        if cc0 /= 0
          then do
            let cc = if bc then negate cc0 else cc0
            v <- checked input ((if cc >= 0 then i cc - 1 else i cc) * 100 + 1)
            Right (tm3 {pYear = v}, True)
          else Right (tm3, False)
  let maskY = if yearSet then 1 else 0 :: Int
      jdate (y, m, d) t = t {pYear = y, pMon = m, pMday = d}
      (tm5, mask5) = if f "j" /= 0 then (jdate (j2date (f "j")) tm4, 7) else (tm4, maskY)
  (tm6, mask6, ddd6) <-
    if f "ww" /= 0
      then
        if mode == "isoweek"
          then
            let jday =
                  if f "d" /= 0
                    then isoweek2j (pYear tm5) (f "ww") + (if f "d" > 1 then f "d" - 2 else 6)
                    else isoweek2j (pYear tm5) (f "ww")
             in Right (jdate (j2date jday) tm5, mask5 .|. 7, f "ddd")
          else (\v -> (tm5, mask5, v)) <$> checked input ((i (f "ww") - 1) * 7 + 1)
      else Right (tm5, mask5, f "ddd")
  dd7 <- if f "w" /= 0 then checked input ((i (f "w") - 1) * 7 + 1) else Right (f "dd")
  let (tm7, mask7a) = if dd7 /= 0 then (tm6 {pMday = dd7}, mask6 .|. 4) else (tm6, mask6)
      (tm8, mask8) = if f "mm" /= 0 then (tm7 {pMon = f "mm"}, mask7a .|. 2) else (tm7, mask7a)
  (tm9, mask9) <-
    if ddd6 /= 0 && (pMon tm8 <= 1 || pMday tm8 <= 1)
      then
        if pYear tm8 == 0 && not bc
          then Left (sqlError "22007" "cannot calculate day of year without year information")
          else
            if mode == "isoweek"
              then Right (jdate (j2date (isoweek2j (pYear tm8) 1 - 1 + ddd6)) tm8, mask8 .|. 7)
              else do
                let ysum = scanl (+) 0 (dayTab (isLeap (pYear tm8)))
                    idx = case [k | k <- [1 .. 12], ddd6 <= ysum !! k] of
                      (k : _) -> k
                      [] -> 13
                    mon' = if pMon tm8 <= 1 then fromIntegral idx else pMon tm8
                    mday' = if pMday tm8 <= 1 then ddd6 - ysum !! (idx - 1) else pMday tm8
                Right (tm8 {pMon = mon', pMday = mday'}, mask8 .|. 6)
      else Right (tm8, mask8)
  fsec1 <- if f "ms" /= 0 then checked input (i (f "ms") * 1000) else Right 0
  let fsec = fsec1 + f "us"
  if mask9 /= 0
    then do
      let bad =
            (mask9 .&. 2 /= 0 && (pMon tm9 < 1 || pMon tm9 > 12))
              || (mask9 .&. 4 /= 0 && (pMday tm9 < 1 || pMday tm9 > 31))
          bad2 = not bad && mask9 == 7 && pMday tm9 > dayTab (isLeap (pYear tm9)) !! fromIntegral (pMon tm9 - 1)
      if bad || bad2 then Left (fieldOverflow input) else pure ()
    else pure ()
  if pHour tm9 < 0 || pHour tm9 >= 24 || pMin tm9 < 0 || pMin tm9 >= 60 || pSec tm9 < 0 || pSec tm9 >= 60 || fsec < 0 || fsec >= 1000000
    then Left (fieldOverflow input)
    else pure ()
  tz <-
    if f "tzsign" /= 0
      then
        if f "tzh" < 0 || f "tzh" > 15 || f "tzm" < 0 || f "tzm" >= 60
          then Left (sqlError "22009" ("time zone displacement out of range: \"" ++ input ++ "\""))
          else
            let e = (fromIntegral (f "tzh") * 60 + fromIntegral (f "tzm")) * 60 :: Int64
             in Right (Just (if f "tzsign" < 0 then negate e else e))
      else Right Nothing
  Right (tm9, fsec, f "ff", tz)

wallFromTm :: PgTm -> Int32 -> Maybe Int64
wallFromTm tm fsec =
  let days = daysFromCivil (toInteger (pYear tm)) (fromIntegral (pMon tm)) (fromIntegral (pMday tm))
      t = (days * 86400 + toInteger (pHour tm) * 3600 + toInteger (pMin tm) * 60 + toInteger (pSec tm)) * 1000000 + toInteger fsec
   in if t <= toInteger (minBound :: Int64) || t >= toInteger (maxBound :: Int64) then Nothing else Just (fromInteger t)

pgEpochShift :: Int64
pgEpochShift = 946684800 * 1000000

roundToPrecision :: Int64 -> Int32 -> Maybe Int64
roundToPrecision t prec
  | prec <= 0 || prec >= 6 = Just t
  | otherwise =
      let scale = 10 ^ (6 - fromIntegral prec :: Int) :: Integer
          off = scale `quot` 2
          pg = toInteger t - toInteger pgEpochShift
          pg' = if pg >= 0 then (pg + off) `quot` scale * scale else negate ((negate pg + off) `quot` scale * scale)
          r = pg' + toInteger pgEpochShift
       in if r <= toInteger (minBound :: Int64) || r >= toInteger (maxBound :: Int64) then Nothing else Just (fromInteger r)

-- | to_timestamp(text, text): an explicit offset fixes the instant, else the session zone reads it
-- (the caller charges the timezone unit when the second component is True).
toTimestampText :: Zone -> String -> String -> Result (Int64, Bool)
toTimestampText zone input tmpl = do
  (tm, fsec, fprec, tz) <- toTimestampParts input tmpl
  let outOfRange = sqlError "22008" "timestamp out of range"
  wall <- maybe (Left outOfRange) Right (wallFromTm tm fsec)
  inst <- case tz of
    Just east ->
      let v = toInteger wall - toInteger east * 1000000
       in if v <= toInteger (minBound :: Int64) || v >= toInteger (maxBound :: Int64) then Left outOfRange else Right (fromInteger v)
    Nothing -> either (const (Left outOfRange)) Right (toInstant zone wall)
  if tsInfinite inst then Left outOfRange else pure ()
  r <- if fprec /= 0 then maybe (Left outOfRange) Right (roundToPrecision inst fprec) else Right inst
  Right (r, tz == Nothing)

-- | to_date(text, text).
toDateText :: String -> String -> Result Int
toDateText input tmpl = do
  (tm, _, _, _) <- toTimestampParts input tmpl
  let days = daysFromCivil (toInteger (pYear tm)) (fromIntegral (pMon tm)) (fromIntegral (pMday tm))
  if days <= toInteger dateNegInf || days >= toInteger datePosInf
    then Left (sqlError "22008" ("date out of range: \"" ++ input ++ "\""))
    else Right (fromInteger days)

-- | to_timestamp(double precision): float8_timestamptz. The rendered input text for the range
-- error is supplied by the caller.
toTimestampFloat :: String -> Double -> Result Int64
toTimestampFloat rendered secs
  | isNaN secs = Left (sqlError "22008" "timestamp cannot be NaN")
  | isInfinite secs = Right (if secs > 0 then maxBound else minBound)
  | otherwise =
      let tooFar = sqlError "22008" ("timestamp out of range: \"" ++ rendered ++ "\"")
          x = (secs - 946684800) * 1000000
          us = roundHalfEven x
       in if us < -9.223372036854775808e18 || us >= 9.223372036854775808e18
            then Left tooFar
            else
              let r = toInteger (truncate us :: Integer) + toInteger pgEpochShift
               in if r <= toInteger (minBound :: Int64) || r >= toInteger (maxBound :: Int64) then Left tooFar else Right (fromInteger r)
  where
    roundHalfEven v =
      let fl = fromIntegral (floor v :: Integer) :: Double
          diff = v - fl
       in if diff > 0.5 then fl + 1 else if diff < 0.5 then fl else (if even (floor v :: Integer) then fl else fl + 1)
