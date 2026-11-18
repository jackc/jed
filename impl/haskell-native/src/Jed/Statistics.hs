-- | Deterministic column statistics (spec/design/statistics.md): ANALYZE's collection over the
-- table in storage-key order — exact NULL / width counts, the KMV NDV estimate, the bounded hash
-- sample with its MCV list and equi-depth histogram, and lossy-counted GIN term frequencies — and
-- the facts scaled to the table's current row count for the estimator (§5).
module Jed.Statistics
  ( collectColumn
  , statsHash
  , distributionEligible
  , termEligible
  , CurrentStats (..)
  , currentStats
  , averageWidth
  , scaleCeil
  ) where

import Control.Monad (foldM)
import qualified Data.ByteString as B
import Data.Bits (shiftR, xor)
import Data.Int (Int64)
import Data.List (sortBy)
import qualified Data.Map.Strict as M
import Data.Ord (comparing)
import qualified Data.Set as S
import Data.Word (Word64)
import Jed.Catalog
import Jed.Casts (throwR)
import Jed.Encoding (encodeBody, encodeKey)
import Jed.Gen.Costs
import Jed.Gin (arrayTerms, elementTerm)
import Jed.Meter
import Jed.Storage.Leaf (Entry (..))
import Jed.Storage.Tree
import Jed.Types
import Jed.Value

sampleLimit, kmvLimit, mcvLimit, histogramLimit, maxValueBytes, termLimit :: Int
sampleLimit = 30000
kmvLimit = 4096
mcvLimit = 100
histogramLimit = 101
maxValueBytes = 128
termLimit = 100

termBucket :: Int64
termBucket = 10000

-- | stats_hash (§4.0): FNV-1a-64 finished by splitmix64's mixer.
statsHash :: B.ByteString -> Word64
statsHash bs =
  let h0 = B.foldl' (\h b -> (h `xor` fromIntegral b) * 0x100000001b3) 0xcbf29ce484222325 bs
      z1 = (h0 `xor` (h0 `shiftR` 30)) * 0xbf58476d1ce4e5b9
      z2 = (z1 `xor` (z1 `shiftR` 27)) * 0x94d049bb133111eb
   in z2 `xor` (z2 `shiftR` 31)

-- | NDV / MCV / histogram facts need the canonical order-preserving key (§4.1).
distributionEligible :: SqlType -> Bool
distributionEligible t = tKind t `notElem` [KComposite, KRecord, KArray, KJson, KJsonb, KJsonpath]

-- | A column with a GIN operator class (§4.5): an array of a GIN-admissible element type.
termEligible :: SqlType -> Bool
termEligible t = tKind t == KArray && maybe False (\et -> tKind et `elem` [KI16, KI32, KI64, KBool, KUuid, KDate, KTimestamp, KTimestamptz, KF32, KF64, KInterval, KText, KBytea, KDecimal]) (tElement t)

-- | One sampled row: (priority, ordinal) orders it; a retained non-NULL value carries its key.
data Sample = Sample {smNonNull :: Bool, smOversized :: Bool, smRetained :: Maybe (Value, B.ByteString)}

-- | Collect one column's facts over the table (§4): every row in storage-key order.
collectColumn :: Meter -> (Entry -> IO [Value]) -> Table -> Int -> IO ColumnStats
collectColumn m rowValues t col = do
  let tree = tblRows t
      ty = colType (tblColumns t !! col)
      eligible = distributionEligible ty
      termsOn = termEligible ty
  chargeN m (fromIntegral (scanPageCount tree) * costPageRead)
  let step (st@(analyzed, nulls, width, sample, kmv, overflow, tc)) e = do
        guard m
        chargeN m costStorageRowRead
        vals <- rowValues e
        let v = vals !! col
            prio = statsHash (eKey e)
            ordinal = fromIntegral analyzed :: Int64
            analyzed' = analyzed + 1
        if isNull v
          then do
            chargeN m costStatisticsValue
            pure (analyzed', nulls + 1, width, retain sample (prio, ordinal) (Sample False False Nothing), kmv, overflow, tc)
          else do
            body <- throwR (encodeBody v)
            key <- if eligible then throwR (encodeKey v) else pure B.empty
            let w = if eligible then B.length key else B.length body
                width' = satAdd width (fromIntegral w)
            chargeN m (costStatisticsValue * fromIntegral (max 1 w))
            let (kmv', ov) = if eligible then kmvAdd kmv (statsHash key) else (kmv, False)
            tc' <-
              if termsOn
                then foldM (\c term -> do chargeN m (costStatisticsValue * fromIntegral (max 1 (B.length term))); pure (termAdd c term)) tc (arrayTerms v)
                else pure tc
            let oversized = B.length body > maxValueBytes || (eligible && B.length key > maxValueBytes)
                ret = if eligible && not oversized then Just (v, key) else Nothing
            pure (analyzed', nulls, width', retain sample (prio, ordinal) (Sample True oversized ret), kmv', overflow || ov, tc')
        where
          _ = st
  (analyzed, nulls, width, sample, kmv, overflow, tc) <- foldM step (0, 0, 0, M.empty, S.empty, False, emptyTerms) (treeEntries tree)
  guard m
  let nonnull = analyzed - nulls
      samples = M.elems sample
      sampleRows = length samples
  (distinct, sampleNonNull, mcv, hist) <-
    if eligible
      then do
        let n = kmvCount kmv nonnull overflow
            (snn, mc, hi) = finishDistribution samples analyzed n
        pure (Just n, snn, mc, hi)
      else pure (Nothing, length [() | s <- samples, smNonNull s], [], [])
  pure
    ColumnStats
      { csAnalyzed = analyzed
      , csStale = False
      , csNulls = nulls
      , csWidth = width
      , csDistinct = distinct
      , csSampleRows = sampleRows
      , csSampleNonNull = sampleNonNull
      , csMcv = mcv
      , csHistogram = hist
      , csTerms = if termsOn then Just (termFinish tc) else Nothing
      }
  where
    satAdd a b = if a > maxBound - b then maxBound else a + b
    -- the lowest 30,000 (priority, ordinal) pairs
    retain sample k s
      | M.size sample < sampleLimit = M.insert k s sample
      | otherwise = case M.lookupMax sample of
          Just (mx, _) | k < mx -> M.insert k s (M.deleteMax sample)
          _ -> sample

-- | KMV: retain the 4,096 smallest distinct hashes; True once a distinct hash beyond capacity is seen.
kmvAdd :: S.Set Word64 -> Word64 -> (S.Set Word64, Bool)
kmvAdd s h
  | S.member h s = (s, False)
  | S.size s < kmvLimit = (S.insert h s, False)
  | h < S.findMax s = (S.insert h (S.deleteMax s), True)
  | otherwise = (s, True)

kmvCount :: S.Set Word64 -> Int64 -> Bool -> Int64
kmvCount s nonnull overflow
  | not overflow = fromIntegral (S.size s)
  | otherwise =
      let r = toInteger (S.findMax s)
          num = toInteger (kmvLimit - 1) * 2 ^ (64 :: Int)
          q = (num + r) `div` (r + 1)
          lower = toInteger (kmvLimit + 1)
       in fromInteger (min (toInteger nonnull) (max lower q))

-- | The MCV list and histogram from the sample (§4.3, §4.4).
finishDistribution :: [Sample] -> Int64 -> Int64 -> (Int, [(Value, B.ByteString, Int)], [(Value, B.ByteString)])
finishDistribution samples analyzed distinct =
  let nonnullS = [s | s <- samples, smNonNull s]
      sampleNonNull = length nonnullS
      oversized = any smOversized nonnullS
      retained = sortBy (comparing snd) [r | s <- samples, Just r <- [smRetained s]]
      groups = groupKeys retained
      allGroups = analyzed <= fromIntegral sampleLimit && not oversized && length groups <= mcvLimit
      selected0 = [g | g@(_, _, f) <- groups, allGroups || (f >= 2 && fromIntegral f * distinct > fromIntegral sampleNonNull)]
      selected = take mcvLimit (sortBy (\(_, k1, f1) (_, k2, f2) -> compare f2 f1 <> compare k1 k2) selected0)
      selKeys = S.fromList [k | (_, k, _) <- selected]
      remaining = concat [replicate f (v, k) | (v, k, f) <- groups, not (S.member k selKeys)]
      h = length remaining
      b = min histogramLimit h
      hist = if oversized || h < 2 then [] else [remaining !! ((i * (h - 1)) `div` (b - 1)) | i <- [0 .. b - 1]]
   in if sampleNonNull == 0 then (0, [], []) else (sampleNonNull, selected, hist)
  where
    groupKeys xs = case xs of
      [] -> []
      ((v, k) : rest) ->
        let (same, other) = span ((== k) . snd) rest
         in (v, k, 1 + length same) : groupKeys other

-- Lossy term counting (§4.5) ---------------------------------------------------------------------

data TermCounter = TermCounter {tcOcc :: Int64, tcEntries :: M.Map B.ByteString (Int64, Int64), tcPruned :: Bool, tcOversized :: Bool}

emptyTerms :: TermCounter
emptyTerms = TermCounter 0 M.empty False False

termAdd :: TermCounter -> B.ByteString -> TermCounter
termAdd c term =
  let occ = if tcOcc c < maxBound then tcOcc c + 1 else tcOcc c
      bucket = occ `div` termBucket + (if occ `mod` termBucket /= 0 then 1 else 0)
      (entries, oversized) =
        if B.length term > maxValueBytes
          then (tcEntries c, True)
          else (M.insertWith (\_ (cnt, d) -> (cnt + 1, d)) term (1, bucket - 1) (tcEntries c), tcOversized c)
      (entries', pruned) =
        if occ `mod` termBucket == 0
          then let kept = M.filter (\(cnt, d) -> cnt + d > bucket) entries in (kept, tcPruned c || M.size kept /= M.size entries)
          else (entries, tcPruned c)
   in TermCounter occ entries' pruned oversized

termFinish :: TermCounter -> TermStats
termFinish c =
  let ranked = sortBy (\(t1, r1) (t2, r2) -> compare r2 r1 <> compare t1 t2) [(t, cnt) | (t, (cnt, _)) <- M.toList (tcEntries c)]
      occ = tcOcc c
      untracked =
        maximum
          ( 0
              : [snd (ranked !! termLimit) | length ranked > termLimit]
              ++ [occ `div` termBucket + (if occ `mod` termBucket /= 0 then 1 else 0) | tcPruned c]
              ++ [1 | tcOversized c]
          )
   in TermStats occ untracked (take termLimit ranked)

-- Current facts (§5) ------------------------------------------------------------------------------

-- | A fact scaled to the table's current exact row count.
data CurrentStats = CurrentStats
  { curRows :: Int64
  , curNulls :: Int64
  , curNonNull :: Int64
  , curNdv :: Maybe Int64
  , curWidth :: Maybe Int64
  , curMcv :: [(B.ByteString, Int64)]
  , curHistogram :: [B.ByteString]
  , curCompleteMcv :: Bool
  , curFact :: ColumnStats
  }

-- | ceil(n × num / den), 0 when any factor is non-positive.
scaleCeil :: Int64 -> Int64 -> Int64 -> Int64
scaleCeil n num den
  | n <= 0 || num <= 0 || den <= 0 = 0
  | otherwise = fromInteger (min (toInteger (maxBound :: Int64)) ((toInteger n * toInteger num + toInteger den - 1) `div` toInteger den))

averageWidth :: ColumnStats -> Maybe Int64
averageWidth f =
  let nn = csAnalyzed f - csNulls f
   in if nn > 0 then Just ((csWidth f + nn - 1) `div` nn) else Nothing

currentStats :: Int64 -> ColumnStats -> Maybe CurrentStats
currentStats rows f
  | csAnalyzed f == 0 && rows /= 0 = Nothing
  | otherwise =
      let nulls = if csAnalyzed f /= 0 then min rows (scaleCeil rows (csNulls f) (csAnalyzed f)) else 0
          nonnull = rows - nulls
          aNon = csAnalyzed f - csNulls f
          ndv = fmap (\d -> if aNon == 0 then 0 else min nonnull (if toInteger d * 10 > toInteger aNon then scaleCeil nonnull d aNon else d)) (csDistinct f)
          (mcvRev, _) =
            foldl
              (\(acc, remaining) (_, k, freq) -> let s = min remaining (scaleCeil rows (fromIntegral freq) (fromIntegral (csSampleRows f))) in ((k, s) : acc, remaining - s))
              ([], nonnull)
              (csMcv f)
          sampled = sum [fromIntegral fr | (_, _, fr) <- csMcv f] :: Int64
       in Just
            CurrentStats
              { curRows = rows
              , curNulls = nulls
              , curNonNull = nonnull
              , curNdv = ndv
              , curWidth = averageWidth f
              , curMcv = reverse mcvRev
              , curHistogram = map snd (csHistogram f)
              , curCompleteMcv = not (csStale f) && fromIntegral (csSampleRows f) == csAnalyzed f && sampled == fromIntegral (csSampleNonNull f)
              , curFact = f
              }

_unusedElem :: Value -> Maybe B.ByteString
_unusedElem = elementTerm
