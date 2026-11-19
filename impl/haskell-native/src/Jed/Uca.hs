-- | The Unicode Collation Algorithm over a jed collation table (spec/design/collation.md §6,
-- spec/collation/README.md §1–§4): the compiler (a DUCET `allkeys` root plus LDML tailoring lines
-- into a table) and the executor (a string into its sort key).
module Jed.Uca
  ( UcaTable
  , compileCollation
  , ucaSortKey
  , ucaCollation
  ) where

import Data.Bits (shiftR, (.&.))
import qualified Data.ByteString as B
import Data.Char (chr, isHexDigit, isSpace, ord)
import qualified Data.IntMap.Strict as IM
import Data.List (foldl')
import qualified Data.Map.Strict as M
import Data.Word (Word16, Word8)
import Jed.Collation
import Jed.Error
import Jed.Utf8 (encode)
import Numeric (readHex, showHex)

-- | One collation element: primary, secondary, tertiary weights (0 = ignorable at that level).
data CE = CE !Word16 !Word16 !Word16
  deriving (Eq, Show)

data UcaTable = UcaTable
  { utSingles :: IM.IntMap [CE]
  , utContractions :: M.Map [Int] [CE]
  , utMaxContraction :: Int
  }

-- The dev tailoring allocator's constants (FINDINGS: pinned only in the cores).
baseL2, baseL3, primaryGap, secondaryGap, tertiaryGap :: Word16
baseL2 = 0x0020
baseL3 = 0x0002
primaryGap = 0x0200
secondaryGap = 0x0020
tertiaryGap = 0x0006

-- | Compile a definition: allkeys lines, then `&`-led LDML rule lines, in one stream.
compileCollation :: String -> Result UcaTable
compileCollation def = do
  (singles, contractions) <- foldl' step (Right (IM.empty, M.empty)) (lines def)
  Right (UcaTable singles contractions (maximum (0 : map length (M.keys contractions))))
  where
    step acc raw = do
      (ss, cs) <- acc
      let line = trim (takeWhile (/= '#') raw)
      case line of
        "" -> Right (ss, cs)
        ('@' : _) -> Right (ss, cs)
        ('&' : rest) -> tailor ss cs rest
        _ -> do
          (seqCps, ces) <- mapping line
          case seqCps of
            [cp]
              | IM.member cp ss -> Left (syntaxError "collation: duplicate mapping")
              | otherwise -> Right (IM.insert cp ces ss, cs)
            _
              | M.member seqCps cs -> Left (syntaxError "collation: duplicate mapping")
              | otherwise -> Right (ss, M.insert seqCps ces cs)
    mapping line = case break (== ';') line of
      (cpsText, ';' : rest) -> do
        cps <- mapM hex (words cpsText)
        ces <- elements (trim rest)
        if null cps || null ces then Left (syntaxError "collation: empty mapping") else Right (cps, ces)
      _ -> Left (syntaxError "collation: mapping line has no ';'")
    hex t = case readHex t of
      [(v, "")] | all isHexDigit t -> Right v
      _ -> Left (syntaxError ("collation: bad code point hex: " ++ t))
    elements s = case dropWhile isSpace s of
      "" -> Right []
      ('[' : rest) -> case break (== ']') rest of
        (inner, ']' : more) -> do
          c <- element inner
          (c :) <$> elements more
        _ -> Left (syntaxError "collation: unterminated element")
      _ -> Left (syntaxError "collation: expected '['")
    element inner = case inner of
      (m : body) | m == '.' || m == '*' -> case splitOn '.' body of
        (a : b : c : _) -> CE <$> w16 a <*> w16 b <*> w16 c
        _ -> Left (syntaxError "collation: bad element")
      _ -> Left (syntaxError "collation: bad element marker")
    w16 t = fromInteger <$> hex t
    -- `&anchor REL target (REL target)*` over single characters
    tailor ss cs body = do
      toks <- tokens (trim body)
      case toks of
        (Left anchor : rest) -> case IM.lookup (ord anchor) ss of
          Just [ce] -> go ss cs ce rest
          _ -> Left (syntaxError "collation: rule anchor is not a single element")
        _ -> Left (syntaxError "collation: rule must start with an anchor")
      where
        go s c _ [] = Right (s, c)
        go s c cur (Right op : Left target : rest) = do
          new <- allocAfter s c cur op
          go (IM.insert (ord target) [new] s) c new rest
        go _ _ _ _ = Left (syntaxError "collation: malformed rule")
    tokens s = case s of
      "" -> Right []
      (c : rest)
        | isSpace c -> tokens rest
        | c == '<' ->
            let n = length (takeWhile (== '<') s)
             in if n > 3 then Left (featureNotSupported "collation: '<<<<' (quaternary) not supported") else (Right n :) <$> tokens (drop n s)
        | c == '=' -> (Right 0 :) <$> tokens rest
        | otherwise -> (Left c :) <$> tokens rest
    allCes s c = concat (IM.elems s) ++ concat (M.elems c)
    minAbove s c f = case [w | ce <- allCes s c, Just w <- [f ce]] of
      [] -> Nothing
      ws -> Just (minimum ws)
    allocAfter s c cur@(CE l1 l2 l3) op = case op of
      0 -> Right cur
      1 -> (\w -> CE w baseL2 baseL3) <$> fresh l1 (minAbove s c (\(CE a _ _) -> if a > l1 then Just a else Nothing)) primaryGap
      2 -> (\w -> CE l1 w baseL3) <$> fresh l2 (minAbove s c (\(CE a b _) -> if a == l1 && b > l2 then Just b else Nothing)) secondaryGap
      _ -> CE l1 l2 <$> fresh l3 (minAbove s c (\(CE a b t) -> if a == l1 && b == l2 && t > l3 then Just t else Nothing)) tertiaryGap
    fresh lo succ gap = case succ of
      Just sw
        | sw - lo < 2 -> Left (featureNotSupported "collation: tailoring weight space exhausted")
        | otherwise -> Right (lo + (sw - lo) `div` 2)
      Nothing
        | toInteger lo + toInteger gap > 0xFFFF -> Left (featureNotSupported "collation: tailoring weight overflow")
        | otherwise -> Right (lo + gap)

-- | The sort key (README §4): L1 ‖ 0000 ‖ L2 ‖ 0000 ‖ L3 ‖ 0000 ‖ C-key(original).
ucaSortKey :: UcaTable -> String -> Result B.ByteString
ucaSortKey t s = do
  ces <- elementsOf (map ord s)
  let level f = concat [u16 w | ce <- ces, let w = f ce, w /= 0] ++ [0, 0]
      ckey = B.foldr (\b acc -> if b == 0 then 0 : 255 : acc else b : acc) [0, 1] (encode s)
  Right (B.pack (level (\(CE a _ _) -> a) ++ level (\(CE _ b _) -> b) ++ level (\(CE _ _ c) -> c) ++ ckey))
  where
    u16 :: Word16 -> [Word8]
    u16 w = [fromIntegral (w `shiftR` 8), fromIntegral (w .&. 0xff)]
    elementsOf [] = Right []
    elementsOf cps@(c : rest) = case contraction (min (utMaxContraction t) (length cps)) cps of
      Just (ces, n) -> (ces ++) <$> elementsOf (drop n cps)
      Nothing -> case IM.lookup c (utSingles t) of
        Just ces -> (ces ++) <$> elementsOf rest
        Nothing -> Left (featureNotSupported ("collation: code point U+" ++ pad (showHex c "") ++ " has no mapping (implicit weights deferred)"))
    contraction n cps
      | n < 2 = Nothing
      | otherwise = case M.lookup (take n cps) (utContractions t) of
          Just ces -> Just (ces, n)
          Nothing -> contraction (n - 1) cps
    pad h = replicate (4 - length h) '0' ++ map toUpperHex h
    toUpperHex ch = if ch >= 'a' && ch <= 'f' then chr (ord ch - 32) else ch

-- | A loaded collation over a compiled table.
ucaCollation :: String -> UcaTable -> Collation
ucaCollation name t = Collation name (Just (ucaSortKey t)) True True

trim :: String -> String
trim = f . f where f = reverse . dropWhile isSpace

splitOn :: Char -> String -> [String]
splitOn d s = case break (== d) s of
  (a, _ : rest) -> a : splitOn d rest
  (a, []) -> [a]
