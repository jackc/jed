-- | Host-loaded JTZ bundles and an independent RFC 8536 TZif reader (spec/design/timezones.md,
-- spec/tz/README.md). Built-in zones: UTC and fixed POSIX/ISO offsets.
module Jed.Zone
  ( Zone (..)
  , Offset (..)
  , TzData (..)
  , utcZone
  , fixedZone
  , loadTzData
  , zoneNamed
  , builtinZone
  , offsetAt
  , toLocal
  , toInstant
  , foldName
  ) where

import Control.Monad (forM, unless, when)
import Data.Array
import Data.Bits (shiftL, (.|.))
import qualified Data.ByteString as B
import Data.Char (isDigit, ord)
import Data.Int (Int64)
import Data.List (sort)
import qualified Data.Map.Strict as M
import Data.Maybe (isJust)
import Jed.Crc32
import Jed.Error
import Jed.Lz4
import Jed.Temporal
import Jed.Utf8 (decode)

data Offset = Offset {offSeconds :: !Int, offAbbrev :: String, offDaylight :: !Bool}
  deriving (Show)

data Rule = Rule {ruMonth :: Int, ruWeek :: Int, ruWeekday :: Int, ruSeconds :: Int}
  deriving (Show)

data Footer = Footer {ftStandard :: Offset, ftDaylight :: Maybe Offset, ftStart :: Maybe Rule, ftEnd :: Maybe Rule}
  deriving (Show)

data Zone = Zone
  { zName :: String
  , zTransitions :: Array Int Int64
  , zIndices :: Array Int Int
  , zTypes :: Array Int Offset
  , zInitial :: Offset
  , zFooter :: Maybe Footer
  , zOffsets :: [Int]
  }

instance Show Zone where
  show z = "Zone " ++ zName z

data TzData = TzData {tzVersion :: String, tzZones :: M.Map String Zone, tzHashes :: M.Map String Int, tzBytes :: B.ByteString}

invalidTz :: SqlError
invalidTz = sqlError "XX001" "invalid time zone data"

mkZone :: String -> [Int64] -> [Int] -> [Offset] -> Maybe Footer -> Zone
mkZone name ts ixs tys footer =
  let initial = case filter (not . offDaylight) tys of (t : _) -> t; [] -> head tys
      offs = sort (uniq (map offSeconds tys ++ maybe [] (\f -> offSeconds (ftStandard f) : maybe [] (pure . offSeconds) (ftDaylight f)) footer))
   in Zone name (listArray (0, length ts - 1) ts) (listArray (0, length ixs - 1) ixs) (listArray (0, length tys - 1) tys) initial footer offs
  where
    uniq = M.keys . M.fromList . map (\x -> (x, ()))

fixedZone :: String -> Int -> Zone
fixedZone name secs =
  let m = abs secs
      p2 x = let s = show x in replicate (2 - length s) '0' ++ s
      abbr
        | secs == 0 = "UTC"
        | otherwise = (if secs < 0 then "-" else "+") ++ p2 (m `div` 3600) ++ ":" ++ p2 (m `div` 60 `mod` 60) ++ (if m `mod` 60 == 0 then "" else ":" ++ p2 (m `mod` 60))
   in mkZone name [] [] [Offset secs abbr False] Nothing

utcZone :: Zone
utcZone = fixedZone "UTC" 0

foldName :: String -> String
foldName = map (\c -> if c >= 'A' && c <= 'Z' then toEnum (fromEnum c + 32) else c)

zoneNamed :: TzData -> String -> Maybe Zone
zoneNamed d name = case M.lookup name (tzZones d) of
  Just z -> Just z
  Nothing -> case [z | (k, z) <- M.toList (tzZones d), foldName k == foldName name] of
    (z : _) -> Just z
    [] -> Nothing

-- | UTC and the POSIX / ISO-8601 fixed-offset spellings (timezones.md §5).
builtinZone :: String -> Bool -> Result (Maybe Zone)
builtinZone name iso
  | foldName name == "utc" = Right (Just (fixedZone "UTC" 0))
  | null name || (head name /= '+' && head name /= '-') = Right Nothing
  | iso && ':' `notElem` name && (length name == 4 || length name == 5) =
      builtinZone (take (length name - 2) name ++ ":" ++ drop (length name - 2) name) True
  | otherwise = case posixOffset name (if iso then 15 else 167) (if iso then 59 else 60) of
      Just (secs, "") -> Right (Just (fixedZone name (if iso then secs else negate secs)))
      _ -> Left (sqlError "22023" ("time zone \"" ++ name ++ "\" not recognized"))

posixNumber :: String -> Int -> Maybe (Int, String)
posixNumber s maxV =
  let (ds, r) = span isDigit s
   in if null ds then Nothing else let v = read ds in if v > maxV then Nothing else Just (v, r)

posixOffset :: String -> Int -> Int -> Maybe (Int, String)
posixOffset s0 hours secondsMax = do
  let (neg, s1) = case s0 of ('-' : r) -> (True, r); ('+' : r) -> (False, r); _ -> (False, s0)
  (h, r1) <- posixNumber s1 hours
  (m, r2) <- case r1 of
    (':' : x) -> posixNumber x 59
    _ -> Just (0, r1)
  (s, r3) <- case (r1, r2) of
    ((':' : _), (':' : y)) -> posixNumber y secondsMax
    _ -> Just (0, r2)
  let v = h * 3600 + m * 60 + s
  pure (if neg then negate v else v, r3)

offsetAt :: Zone -> Int64 -> Offset
offsetAt z micros = secondsOffset z (micros `div` 1000000)

secondsOffset :: Zone -> Int64 -> Offset
secondsOffset z instant =
  let (_, hiT) = bounds (zTransitions z)
      n = hiT + 1
   in case zFooter z of
        Just f | n == 0 || instant >= zTransitions z ! hiT -> footerAt f instant
        _
          | n == 0 || instant < zTransitions z ! 0 -> zInitial z
          | otherwise ->
              let search lo hi = if lo < hi then let mid = (lo + hi) `div` 2 in if zTransitions z ! mid <= instant then search (mid + 1) hi else search lo mid else lo
                  lo = search 0 n
               in zTypes z ! (zIndices z ! (lo - 1))

ruleInstant :: Rule -> Integer -> Int -> Integer
ruleInstant r year before =
  let first = daysFromCivil year (ruMonth r) 1
      d0 = 1 + ((ruWeekday r - fromInteger ((first + 4) `mod` 7)) `mod` 7) + (ruWeek r - 1) * 7
      d = if d0 > monthDays year (ruMonth r) then d0 - 7 else d0
   in daysFromCivil year (ruMonth r) d * 86400 + toInteger (ruSeconds r) - toInteger before

footerAt :: Footer -> Int64 -> Offset
footerAt f instant = case (ftDaylight f, ftStart f, ftEnd f) of
  (Just dl, Just st, Just en) ->
    let (year, _, _) = civilFromDays (toInteger instant `div` 86400)
        a = ruleInstant st year (offSeconds (ftStandard f))
        b = ruleInstant en year (offSeconds dl)
        i = toInteger instant
        inDst = if a < b then i >= a && i < b else i >= a || i < b
     in if inDst then dl else ftStandard f
  _ -> ftStandard f

shiftSecs :: Int64 -> Int -> Result Int64
shiftSecs instant secs =
  let r = toInteger instant + toInteger secs * 1000000
   in if r <= toInteger minI64 || r >= toInteger maxI64 then Left dateOverflow else Right (fromInteger r)

toLocal :: Zone -> Int64 -> Result Int64
toLocal z instant
  | tsInfinite instant = Right instant
  | otherwise = shiftSecs instant (offSeconds (offsetAt z instant))

-- | Wall clock → instant: the later valid reading in an overlap; across a gap, PostgreSQL's
-- before-transition offset.
toInstant :: Zone -> Int64 -> Result Int64
toInstant z local
  | tsInfinite local = Right local
  | otherwise =
      let cands = [(o, c) | o <- zOffsets z, Right c <- [shiftSecs local (negate o)]]
          valid = [c | (o, c) <- cands, offSeconds (offsetAt z c) == o]
          gaps =
            [ (diff, c)
            | (o, c) <- cands
            , let actual = offSeconds (offsetAt z c)
            , let diff = actual - o
            , diff > 0
            , Right back <- [shiftSecs local (negate actual)]
            , offSeconds (offsetAt z back) == o
            ]
       in case valid of
            (_ : _) -> Right (maximum valid)
            [] -> case gaps of
              [] -> Left dateOverflow
              _ -> Right (snd (foldl1 (\best g -> if fst g < fst best then g else best) gaps))

-- Bundle loading ------------------------------------------------------------------------------

data Rd = Rd {rdBytes :: B.ByteString, rdPos :: Int}

type R a = Rd -> Result (a, Rd)

u8 :: R Int
u8 (Rd b p) = if p >= B.length b then Left invalidTz else Right (fromIntegral (B.index b p), Rd b (p + 1))

u16 :: R Int
u16 r = do
  (a, r1) <- u8 r
  (c, r2) <- u8 r1
  pure (a * 256 + c, r2)

i32 :: R Int
i32 (Rd b p) =
  if p + 4 > B.length b
    then Left invalidTz
    else
      let w = foldl (\acc i -> acc * 256 + fromIntegral (B.index b (p + i))) (0 :: Integer) [0 .. 3]
          v = if w >= 2 ^ (31 :: Int) then w - 2 ^ (32 :: Int) else w
       in Right (fromInteger v, Rd b (p + 4))

i64 :: R Int64
i64 (Rd b p) =
  if p + 8 > B.length b
    then Left invalidTz
    else
      let w = foldl (\acc i -> acc * 256 + fromIntegral (B.index b (p + i))) (0 :: Integer) [0 .. 7]
          v = if w >= 2 ^ (63 :: Int) then w - 2 ^ (64 :: Int) else w
       in Right (fromInteger v, Rd b (p + 8))

bytesN :: Int -> R B.ByteString
bytesN n (Rd b p) = if n < 0 || p + n > B.length b then Left invalidTz else Right (B.take n (B.drop p b), Rd b (p + n))

strR :: R String
strR r = do
  (n, r1) <- u16 r
  (bs, r2) <- bytesN n r1
  pure (decode bs, r2)

countR :: R Int
countR r = do
  (v, r1) <- i32 r
  if v < 0 || v > B.length (rdBytes r) then Left invalidTz else pure (v, r1)

be32 :: B.ByteString -> Int -> Integer
be32 b p = foldl (\acc i -> acc * 256 + fromIntegral (B.index b (p + i))) 0 [0 .. 3]

loadTzData :: B.ByteString -> Result TzData
loadTzData bytes = do
  when (B.length bytes < 16) (Left invalidTz)
  let n = B.length bytes
  unless (toInteger (crc32 (B.take (n - 4) bytes)) == be32 bytes (n - 4)) (Left invalidTz)
  let r0 = Rd bytes 0
  (magic, r1) <- bytesN 6 r0
  unless (magic == B.pack [74, 84, 90, 0, 0, 0]) (Left invalidTz)
  (ver, r2) <- u16 r1
  unless (ver == 1) (Left invalidTz)
  (version, r3) <- strR r2
  (_, r4) <- strR r3
  (count, r5) <- u16 r4
  (links, r6) <- u16 r5
  let entryLoop 0 r acc = Right (reverse acc, r)
      entryLoop k r acc = do
        (name, ra) <- strR r
        (hash, rb) <- i32 ra
        (raw, rc) <- i32 rb
        (len, rd) <- countR rc
        (pos, re) <- countR rd
        when (raw < 0) (Left invalidTz)
        entryLoop (k - 1 :: Int) re ((name, hash, raw, len, pos) : acc)
  (entries, r7) <- entryLoop count r6 []
  let linkLoop 0 r acc = Right (reverse acc, r)
      linkLoop k r acc = do
        (name, ra) <- strR r
        (target, rb) <- strR ra
        linkLoop (k - 1 :: Int) rb ((name, target) : acc)
  (aliases, r8) <- linkLoop links r7 []
  let body0 = rdPos r8
  (zones0, hashes0, bodyEnd) <-
    foldl
      ( \acc (name, hash, raw, len, pos) -> do
          (zs, hs, body) <- acc
          when (pos /= body || len > n - 4 - body || raw > 64 * 1024 * 1024) (Left invalidTz)
          rawBytes <- either (const (Left invalidTz)) Right (lz4Decompress (B.take len (B.drop body bytes)) raw)
          when (fromIntegral (crc32 rawBytes) /= (fromIntegral hash :: Integer) && fromIntegral (crc32 rawBytes) /= (fromIntegral hash + 2 ^ (32 :: Int) :: Integer)) (Left invalidTz)
          z <- parseZone name rawBytes
          pure (M.insert name z zs, M.insert name hash hs, body + len)
      )
      (Right (M.empty, M.empty, body0))
      entries
  when (bodyEnd /= n - 4) (Left invalidTz)
  (zones, hashes) <-
    foldl
      ( \acc (name, target) -> do
          (zs, hs) <- acc
          case M.lookup target zs of
            Nothing -> Left invalidTz
            Just z -> do
              when (M.member name zs) (Left invalidTz)
              pure (M.insert name z zs, M.insert name (hs M.! target) hs)
      )
      (Right (zones0, hashes0))
      aliases
  pure (TzData version zones hashes bytes)

data Header = Header {hVersion :: Int, hUtc :: Int, hStd :: Int, hLeaps :: Int, hTimes :: Int, hTypes :: Int, hChars :: Int}

headerSize :: Header -> Int -> Int
headerSize h w = hTimes h * (w + 1) + hTypes h * 6 + hChars h + hLeaps h * (w + 4) + hStd h + hUtc h

readHeader :: R Header
readHeader r = do
  (m, r1) <- bytesN 4 r
  unless (m == B.pack [84, 90, 105, 102]) (Left invalidTz)
  (v, r2) <- u8 r1
  unless (v == 0 || v == ord '2' || v == ord '3') (Left invalidTz)
  (_, r3) <- bytesN 15 r2
  (a, r4) <- countR r3
  (b, r5) <- countR r4
  (c, r6) <- countR r5
  (d, r7) <- countR r6
  (e, r8) <- countR r7
  (f, r9) <- countR r8
  let h = Header v a b c d e f
  when (headerSize h (if v == 0 then 4 else 8) > B.length (rdBytes r)) (Left invalidTz)
  pure (h, r9)

parseZone :: String -> B.ByteString -> Result Zone
parseZone name bytes = do
  (h0, r0) <- readHeader (Rd bytes 0)
  (h, r1, width) <-
    if hVersion h0 /= 0
      then do
        (_, ra) <- bytesN (headerSize h0 4) r0
        (h1, rb) <- readHeader ra
        pure (h1, rb, 8 :: Int)
      else pure (h0, r0, 4)
  when (hTypes h < 1 || hTypes h > 256) (Left invalidTz)
  (ts, r2) <- readMany (hTimes h) (\r -> if width == 4 then fmap (\(v, x) -> (fromIntegral v, x)) (i32 r) else i64 r) r1
  when (or (zipWith (>=) ts (drop 1 ts))) (Left invalidTz)
  (ixs, r3) <- readMany (hTimes h) u8 r2
  when (any (>= hTypes h) ixs) (Left invalidTz)
  (raws, r4) <- readMany (hTypes h) (\r -> do (o, a) <- i32 r; (d, b) <- u8 a; (ab, c) <- u8 b; pure ((o, d, ab), c)) r3
  (text, r5) <- bytesN (hChars h) r4
  tys <- forM raws $ \(o, d, ab) -> do
    when (d > 1) (Left invalidTz)
    when (ab >= B.length text) (Left invalidTz)
    let rest = B.drop ab text
        (abbr, after) = B.break (== 0) rest
    when (B.null after) (Left invalidTz)
    pure (Offset o (decode abbr) (d /= 0))
  (_, r6) <- bytesN (hLeaps h * (width + 4) + hStd h + hUtc h) r5
  (footer, r7) <-
    if width == 8 && rdPos r6 < B.length bytes
      then do
        (nl, ra) <- u8 r6
        when (nl /= 10 || B.last bytes /= 10) (Left invalidTz)
        (ruleBs, rb) <- bytesN (B.length bytes - rdPos ra - 1) ra
        (_, rc) <- u8 rb
        let rule = decode ruleBs
        if null rule
          then pure (Nothing, rc)
          else case posixFooter rule of
            Just f -> pure (Just f, rc)
            Nothing -> Left invalidTz
      else pure (Nothing, r6)
  when (rdPos r7 /= B.length bytes) (Left invalidTz)
  pure (mkZone name ts ixs tys footer)
  where
    readMany :: Int -> R a -> R [a]
    readMany k f r = go k r []
      where
        go 0 x acc = Right (reverse acc, x)
        go j x acc = do
          (v, x') <- f x
          go (j - 1) x' (v : acc)

posixFooter :: String -> Maybe Footer
posixFooter s0 = do
  (std, s1) <- abbreviation s0
  (so, s2) <- posixOffset s1 167 60
  let standard = negate so
      first = Offset standard std False
  if null s2
    then pure (Footer first Nothing Nothing Nothing)
    else do
      (dst, s3) <- abbreviation s2
      (daylight, s4) <-
        if null s3 || head s3 == ','
          then pure (standard + 3600, s3)
          else do
            (o, r) <- posixOffset s3 167 60
            pure (negate o, r)
      case s4 of
        (',' : s5) -> do
          (st, s6) <- rule s5
          s7 <- case s6 of (',' : x) -> Just x; _ -> Nothing
          (en, s8) <- rule s7
          if null s8 then pure (Footer first (Just (Offset daylight dst True)) (Just st) (Just en)) else Nothing
        [] -> pure (Footer first (Just (Offset daylight dst True)) Nothing Nothing)
        _ -> Nothing
  where
    abbreviation s = case s of
      ('<' : r) -> let (v, rest) = break (== '>') r in case rest of ('>' : x) | not (null v) -> Just (v, x); _ -> Nothing
      _ -> let (v, rest) = span (\c -> (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')) s in if length v < 3 then Nothing else Just (v, rest)
    rule s = case s of
      ('M' : r) -> do
        (m, r1) <- posixNumber r 12
        r2 <- dot r1
        (w, r3) <- posixNumber r2 5
        r4 <- dot r3
        (d, r5) <- posixNumber r4 6
        if m == 0 || w == 0 then Nothing else pure ()
        case r5 of
          ('/' : r6) -> do
            (secs, r7) <- posixOffset r6 167 60
            pure (Rule m w d secs, r7)
          _ -> pure (Rule m w d 7200, r5)
      _ -> Nothing
    dot ('.' : r) = Just r
    dot _ = Nothing

_unusedBits :: Int -> Int
_unusedBits x = x `shiftL` 1 .|. 0

_unusedJust :: Bool
_unusedJust = isJust (Nothing :: Maybe Int)
