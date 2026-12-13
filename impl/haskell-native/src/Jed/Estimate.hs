{-# LANGUAGE PatternSynonyms #-}
-- | The plan-time estimator (spec/design/estimator.md): exact saturating integer arithmetic,
-- structural selectivity programs over resolved predicates (§7), operator-node counts (§8.2) and
-- the per-node unit vectors EXPLAIN renders (§8.3). Planning is pure: nothing here reads a leaf.
module Jed.Estimate
  ( Sel (..)
  , ArrOperand (..)
  , arrayOperand
  , ginOperandValue
  , selAnd
  , estSel
  , scaleCeil
  , maxEstimate
  , satAddE
  , satMulE
  , satPowE
  , fracEquality
  , fracInequality
  , fracPairedRange
  , fracNullTest
  , fracMatch
  , fracMatching
  , fracBoolean
  , fracOpaque
  , predSel
  , statBoundSourceSel
  , statBoundTermsSel
  , statSel
  , statGroupRows
  , conjunctsOf
  , opNodes
  , opNodesList
  , subqueryCost
  , subqueryCostList
  , estLiteral
  , estIsNull
  , literalValueOf
  , Units (..)
  , noUnits
  , unitsCost
  , addUnits
  , repeatUnits
  , Est (..)
  , emptyEst
  , estCost
  , ENode (ENodeP, ENode, enLabel, enDetail, enEst, enKids, enProbe, enVerbose, enExtra, enOutput, enPreloadedInner)
  , leafNode
  , requiredInput
  , orderStatistic
  , windowRows
  , clampPages
  , boundsContradict
  , unknownPoint
  , structEq
  , defaultDistinctValues
  , defaultSrfRows
  , defaultVariableKeyBytes
  , defaultArrayElements
  ) where

import qualified Data.ByteString as B
import Data.IORef (IORef)
import Data.Int (Int64)
import Data.Maybe (fromMaybe, isJust)
import Jed.Decimal (Decimal (..), decFromInteger)
import Jed.Encoding (collateKey, encodeKey)
import Jed.Compare (compareValues)
import Jed.Expr
import Jed.Gen.Costs (costIndexFetch)
import Jed.Gen.Estimator (estStatisticsInterpolationScale)
import Jed.Gin (ginQuery, ginTermEstimate)
import Jed.Types
import Jed.Value

maxEstimate :: Int64
maxEstimate = maxBound

satAddE :: Int64 -> Int64 -> Int64
satAddE a b
  | a < 0 || b < 0 || a > maxEstimate - b = maxEstimate
  | otherwise = a + b

satMulE :: Int64 -> Int64 -> Int64
satMulE a b
  | a < 0 || b < 0 = maxEstimate
  | a /= 0 && b > maxEstimate `div` a = maxEstimate
  | otherwise = a * b

satPowE :: Int64 -> Int -> Int64
satPowE b n = foldl (\acc _ -> satMulE acc b) 1 [1 .. n]

clampE :: Int64 -> Int64
clampE v = max 0 v

-- | ceil(n × p / q) by quotient and remainder (estimator.md §3).
scaleCeil :: Int64 -> (Int64, Int64) -> Int64
scaleCeil n (p, q)
  | n <= 0 || p <= 0 = 0
  | otherwise =
      let (whole0, r) = n `divMod` q
          whole = satMulE whole0 p
          tp = satMulE r p
          tl = tp `div` q + (if tp `mod` q /= 0 then 1 else 0)
       in satAddE whole tl

fracEquality, fracInequality, fracPairedRange, fracNullTest, fracMatch, fracMatching, fracBoolean, fracOpaque :: (Int64, Int64)
fracEquality = (1, 200)
fracInequality = (1, 3)
fracPairedRange = (1, 200)
fracNullTest = (1, 200)
fracMatch = (1, 200)
fracMatching = (1, 100)
fracBoolean = (1, 2)
fracOpaque = (1, 3)

defaultDistinctValues, defaultSrfRows, defaultVariableKeyBytes, defaultArrayElements :: Int64
defaultDistinctValues = 200
defaultSrfRows = 1000
defaultVariableKeyBytes = 1
defaultArrayElements = 10

-- | A selectivity program: applied to an input row count, left to right (§7.1).
data Sel = SAll | SZero | SUnique | SFrac (Int64, Int64) | SNot Sel | SAnd Sel Sel | SOr Sel Sel
  deriving (Show)

selAnd :: Sel -> Sel -> Sel
selAnd = SAnd

estSel :: Sel -> Int64 -> Int64
estSel s n0 =
  let n = clampE n0
   in case s of
        SAll -> n
        SZero -> 0
        SUnique -> if n > 0 then 1 else 0
        SFrac f -> scaleCeil n f
        SNot x -> n - estSel x n
        SAnd a b -> estSel b (estSel a n)
        SOr a b -> min n (satAddE (estSel a n) (estSel b n))

-- | OR over parts as a balanced tree (halves split at len/2); the capped sum makes it shape-free.
orSels :: [Sel] -> Sel
orSels [] = SZero
orSels [x] = x
orSels xs = let (a, b) = splitAt (length xs `div` 2) xs in SOr (orSels a) (orSels b)

-- | A top-level AND chain's conjuncts in evaluation order.
conjunctsOf :: Expression -> [Expression]
conjunctsOf e = case exNode e of
  NAnd l r -> conjunctsOf l ++ conjunctsOf r
  NChain cs -> concatMap conjunctsOf cs
  _ -> [e]

disjunctsOf :: Expression -> [Expression]
disjunctsOf e = case exNode e of
  NOr l r -> disjunctsOf l ++ disjunctsOf r
  NIn _ cs -> cs
  _ -> [e]

-- | A plan-time literal: a folded constant or a bound parameter (the custom plan, §6.1).
estLiteral :: Expression -> Bool
estLiteral e = case (exFolded e, exNode e) of
  (Just _, _) -> True
  (_, NParam _ _) -> True
  _ -> False

literalValueOf :: Expression -> Maybe Value
literalValueOf e = case (exFolded e, exNode e) of
  (Just v, _) -> Just v
  (_, NParam _ v) | tKind (vType v) /= KUnknown || (isNull v && not (isUnboundParam v)) -> Just v
  _ -> Nothing

-- | How an `= ANY` array operand reads at plan time (estimator.md §7, cost.md §3): a constant array
-- (a bound parameter, an array literal, NULL), a one-dimensional ARRAY[…] constructor, a value known
-- only at execution (a correlated outer column), or anything else (opaque).
data ArrOperand = ArrLiteral Value | ArrCtor [Expression] | ArrUnknown | ArrOther

arrayOperand :: Expression -> ArrOperand
arrayOperand e = case (exNode e, exFolded e) of
  (NParam _ v, _) | tKind (vType v) /= KUnknown -> ArrLiteral v
  (NParam _ _, _) -> ArrUnknown
  (NOuter _, _) -> ArrUnknown
  (NAdmitted "array" es, _) | not (any (\x -> tKind (exType x) == KArray) es) -> ArrCtor es
  (NConst, Just v) -> ArrLiteral v
  (NAdmitted "cast" [x], Just v) | isLit x -> ArrLiteral v
  _ -> ArrOther
  where
    isLit x = case exNode x of
      NConst -> True
      _ -> False

isOuter :: Expression -> Bool
isOuter x = case exNode x of
  NOuter _ -> True
  _ -> False

estIsNull :: Expression -> Bool
estIsNull e = maybe False isNull (literalValueOf e)

nonConstant :: Expression -> Bool
nonConstant e = not (estLiteral e) && not (exConstant e)

-- | (operand, op, literal) for a comparison with exactly one literal side, normalized key-first.
comparisonParts :: Expression -> Maybe (Expression, String, Expression)
comparisonParts e = case exNode e of
  NCompare op x y
    | op `elem` ["=", "<", "<=", ">", ">="] ->
        if estLiteral y && nonConstant x
          then Just (x, op, y)
          else if estLiteral x && nonConstant y then Just (y, flipOp op, x) else Nothing
  _ -> Nothing

flipOp :: String -> String
flipOp = \case
  "<" -> ">"
  "<=" -> ">="
  ">" -> "<"
  ">=" -> "<="
  o -> o

-- | Structural equality of resolved operands (sound if incomplete).
structEq :: Expression -> Expression -> Bool
structEq a b = case (exNode a, exNode b) of
  (NColumn i, NColumn j) -> i == j
  (NOuter x, NOuter y) -> structEq x y
  (NParam i _, NParam j _) -> i == j
  _ -> case (exFolded a, exFolded b) of
    (Just v, Just w) -> tKind (vType v) == tKind (vType w) && not (isNull v) && not (isNull w) && compareValues v w == EQ && sameInterval (vDatum v) (vDatum w) || (isNull v && isNull w)
    _ -> case (exNode a, exNode b) of
      (NCompare o1 x1 y1, NCompare o2 x2 y2) -> o1 == o2 && structEq x1 x2 && structEq y1 y2
      (NAdmitted k1 xs, NAdmitted k2 ys) -> k1 == k2 && length xs == length ys && and (zipWith structEq xs ys)
      (NCall n1 xs, NCall n2 ys) -> n1 == n2 && length xs == length ys && and (zipWith structEq xs ys)
      _ -> False

-- | Interval literals are canonically equal only as the same value: '3 days' and '72:00:00' compare
-- equal but stay two IN-list elements (estimator.md §7).
sameInterval :: Datum -> Datum -> Bool
sameInterval a b = case (a, b) of
  (DInterval x, DInterval y) -> (ivMonths x, ivDays x, ivMicros x) == (ivMonths y, ivDays y, ivMicros y)
  _ -> True

literalCmp :: Expression -> Expression -> Maybe Ordering
literalCmp a b = do
  x <- literalValueOf a
  y <- literalValueOf b
  if isNull x || isNull y || tKind (vType x) /= tKind (vType y) && not (isInteger (vType x) && isInteger (vType y)) || not (ordered (vType x))
    then Nothing
    else Just (compareValues x y)
  where
    -- only scalar literals order here: a container's order may rest on a collation (a text[]
    -- literal against a collated column), which a literal pair does not carry (planner.md §3.1)
    ordered t = tKind t `elem` [KI16, KI32, KI64, KBool, KText, KUuid, KBytea, KDecimal, KInterval, KF32, KF64, KDate, KTimestamp, KTimestamptz, KTime]

satisfied :: Ordering -> String -> Bool
satisfied o = \case
  "=" -> o == EQ
  "<" -> o == LT
  "<=" -> o /= GT
  ">" -> o == GT
  ">=" -> o /= LT
  _ -> True

-- | Two literal bounds on one operand that admit no value (Go estimatorBoundsContradict).
boundsContradict :: String -> Expression -> String -> Expression -> Bool
boundsContradict aOp aLit bOp bLit
  | not (estLiteral aLit) || not (estLiteral bLit) = False
  | isText aLit || isText bLit, aOp /= "=" || bOp /= "=" = False
  | aOp == "=" = maybe False (\o -> not (satisfied o bOp)) (literalCmp aLit bLit)
  | bOp == "=" = maybe False (\o -> not (satisfied o aOp)) (literalCmp bLit aLit)
  | otherwise =
      let aLower = aOp `elem` [">", ">="]
          bLower = bOp `elem` [">", ">="]
       in if aLower == bLower
            then False
            else
              let (lo, loOp, hi, hiOp) = if aLower then (aLit, aOp, bLit, bOp) else (bLit, bOp, aLit, aOp)
               in case literalCmp lo hi of
                    Just o -> o == GT || (o == EQ && (loOp == ">" || hiOp == "<"))
                    Nothing -> False
  where
    isText e = maybe False ((== KText) . tKind . vType) (literalValueOf e)

conjunctionContradictory :: [Expression] -> Bool
conjunctionContradictory = go []
  where
    go _ [] = False
    go seen (c : cs) = case comparisonParts c of
      Just cmp@(_, _, lit)
        | estIsNull lit -> True
        | any (contradicts cmp) seen -> True
        | otherwise -> go (cmp : seen) cs
      Nothing -> go seen cs
    contradicts (x1, o1, l1) (x2, o2, l2) = structEq x1 x2 && boundsContradict o2 l2 o1 l1

pairedRange :: Expression -> Expression -> Bool
pairedRange a b = case (rangeOperand a, rangeOperand b) of
  (Just (x, lx), Just (y, ly)) -> lx /= ly && structEq x y
  _ -> False
  where
    rangeOperand e = case comparisonParts e of
      Just (x, op, _) | op /= "=" -> Just (x, op `elem` [">", ">="])
      _ -> Nothing

-- | The structural selectivity of a resolved predicate (estimator.md §7).
predSel :: Expression -> Sel
predSel e = case exFolded e of
  Just v
    | isNull v -> SZero
    | tKind (vType v) == KBool -> if boolOf v then SAll else SZero
  _ | Just st <- statLeafSel e -> st
  _ -> case exNode e of
    NAnd _ _ -> andSel
    NChain _ -> andSel
    NOr _ _ -> orSel
    NIn _ _ -> orSel
    NAdmitted "not" [x] -> maybe (SNot (predSel x)) id (statNegatedSel x)
    NCompare op x y
      | estIsNull x || estIsNull y -> SZero
      | op == "=" -> SFrac fracEquality
      | op == "<>" -> SNot (SFrac fracEquality)
      | otherwise -> SFrac fracInequality
    NAdmitted "distinct" _ -> SNot (SFrac fracEquality)
    NAdmitted "notdistinct" _ -> SFrac fracEquality
    NAdmitted "isnull" _ -> SFrac fracNullTest
    NAdmitted "isnotnull" _ -> SNot (SFrac fracNullTest)
    NAdmitted "like" _ -> SFrac fracMatch
    NAdmitted "notlike" _ -> SNot (SFrac fracMatch)
    -- LIKE / ILIKE / regex / SIMILAR resolve as pattern calls: the `match` fact (§7)
    NCall op [x, y]
      | op `elem` ["like", "ilike", "~", "~*", "similar"] -> if estIsNull x || estIsNull y then SZero else SFrac fracMatch
      | op `elem` ["not like", "not ilike", "!~", "!~*", "not similar"] -> if estIsNull x || estIsNull y then SZero else SNot (SFrac fracMatch)
    NColumn _ -> SFrac fracBoolean
    NCall "=any" [x0, arr] -> case arrayOperand arr of
      ArrLiteral v | isNull v -> SZero
      -- an element no key of an integer column can equal (2.5) contributes nothing
      ArrLiteral v -> eqDisjunction [isNull x || unmatchable (exType x0) x | x <- arrElems (arrOf v)]
      ArrCtor es | all (\x -> estLiteral x || isOuter x) es -> eqDisjunction (map estIsNull es)
      ArrUnknown -> eqDisjunction (replicate (fromIntegral defaultArrayElements) False)
      _ -> SFrac fracOpaque
    -- an uncorrelated membership subquery before it runs: default_array_elements unknown values
    -- (estimator.md §7)
    NInSub _ _ arr -> case exFolded arr of
      Just v | isNull v -> SZero
      Just v -> eqDisjunction [isNull x | x <- arrElems (arrOf v)]
      Nothing -> eqDisjunction (replicate (fromIntegral defaultArrayElements) False)
    NNotInSub {} -> SNot (eqDisjunction (replicate (fromIntegral defaultArrayElements) False))
    -- x <> ALL(array): a NULL array proves no row, an empty one keeps every row
    NCall "<>all" [_, arr] -> case arrayOperand arr of
      ArrLiteral v | isNull v -> SZero
      ArrLiteral v | null (arrElems (arrOf v)) -> SAll
      ArrLiteral v | any isNull (arrElems (arrOf v)) -> SZero
      _ -> SFrac fracOpaque
    _ -> SFrac fracOpaque
  where
    unmatchable t v = isInteger t && case vDatum v of
      DDec (Decimal c sc) -> sc > 0 && c `mod` (10 ^ sc) /= 0
      _ -> False
    eqDisjunction nulls = case [if n then SZero else SFrac fracEquality | n <- nulls] of
      [] -> SZero
      parts -> orSels parts
    andSel =
      let cs = conjunctsOf e
       in if conjunctionContradictory cs then SZero else foldAnd cs (replicate (length cs) False) 0 SAll
    foldAnd cs used i acc
      | i >= length cs = acc
      | used !! i = foldAnd cs used (i + 1) acc
      | otherwise =
          let c = cs !! i
              partner = [j | j <- [i + 1 .. length cs - 1], not (used !! j), pairedRange c (cs !! j)]
           in case partner of
                (j : _) -> foldAnd cs (setAt j used) (i + 1) (SAnd acc (fromMaybe (SFrac fracPairedRange) (statPairedRange c (cs !! j))))
                [] -> foldAnd cs used (i + 1) (SAnd acc (predSel c))
    setAt j xs = take j xs ++ [True] ++ drop (j + 1) xs
    orSel = fromMaybe orSel0 (statEqDisjunction e)
    orSel0 =
      let ds = disjunctsOf e
          keep = [d | (i, d) <- zip [0 :: Int ..] ds, not (duplicate d (take i ds))]
       in if null keep then SZero else foldl1 SOr (map predSel keep)
    duplicate d prior = case eqParts d of
      Just (x, l) -> any (\p -> maybe False (\(px, pl) -> structEq x px && structEq l pl) (eqParts p)) prior
      Nothing -> False
    eqParts d = case comparisonParts d of
      Just (x, "=", l) -> Just (x, l)
      _ -> Nothing

-- Statistics-aware leaves (statistics.md §6) -----------------------------------------------------------

-- | GROUP BY / DISTINCT over bare analyzed columns: the product of each NDV (+1 with NULLs), capped.
statGroupRows :: Int64 -> [Expression] -> Maybe Int64
statGroupRows input es
  | null es = Nothing
  | otherwise = do
      buckets <- mapM (\x -> statColumn x >>= \cs -> (\d -> d + (if stNulls cs > 0 then 1 else 0)) <$> stNdv cs) es
      let prod = foldl (\acc b -> if b > 0 && acc > maxBound `div` b then maxBound else acc * b) 1 buckets
      Just (min input prod)

-- | rows of population as a selectivity.
statSel :: Int64 -> Int64 -> Sel
statSel rows pop
  | rows <= 0 || pop <= 0 = SZero
  | rows >= pop = SAll
  | otherwise = SFrac (rows, pop)

satAddS :: Int64 -> Int64 -> Int64
satAddS a b = if a > maxBound - b then maxBound else a + b

scaleS :: Int64 -> Int64 -> Int64 -> Int64
scaleS n num den
  | n <= 0 || num <= 0 || den <= 0 = 0
  | otherwise = fromInteger (min (toInteger (maxBound :: Int64)) ((toInteger n * toInteger num + toInteger den - 1) `div` toInteger den))

-- | A bare column carrying facts.
statColumn :: Expression -> Maybe ColStat
statColumn x = case (exNode x, exFolded x) of
  (NColumn _, Nothing) -> exStats x
  _ -> Nothing

isParamE :: Expression -> Bool
isParamE x = case exNode x of
  NParam _ _ -> True
  _ -> False

-- | `column op literal` (or a parameter), normalized column-first.
statComparison :: Expression -> Maybe (ColStat, String, Expression)
statComparison e = case exNode e of
  NCompare op x y
    | op `elem` ["=", "<>", "<", "<=", ">", ">="] -> case (statColumn x, statColumn y) of
        (Just cs, _) | constLike y -> Just (cs, op, y)
        (_, Just cs) | constLike x -> Just (cs, rev op, x)
        _ -> Nothing
  _ -> Nothing
  where
    constLike z = isJust (literalValueOf z) || isParamE z
    rev o = case o of
      "<" -> ">"
      "<=" -> ">="
      ">" -> "<"
      ">=" -> "<="
      _ -> o

-- | A value adapted to the column's key family, or Nothing (the fallback applies).
statKeyValue :: ColStat -> Value -> Maybe Value
statKeyValue cs v
  | isNull v = Nothing
  | tKind t == KRange = if tKind (vType v) == KRange then Just v else Nothing
  | tKind t `elem` [KComposite, KArray, KRecord] = Nothing
  | tKind t == KDecimal && isInteger (vType v) = Just (Value t (DDec (decFromInt (toInteger (intOf v)))))
  | isInteger t && isInteger (vType v) =
      let n = toInteger (intOf v)
          (lo, hi) = case tKind t of
            KI16 -> (-32768, 32767)
            KI32 -> (-2147483648, 2147483647)
            _ -> (toInteger (minBound :: Int64), toInteger (maxBound :: Int64))
       in if n < lo || n > hi then Nothing else Just (Value t (DInt (fromInteger n)))
  -- a decimal element converts to an integer key when it is integral; otherwise no key equals it
  | isInteger t, tKind (vType v) == KDecimal, DDec (Decimal c sc) <- vDatum v =
      if sc <= 0
        then statKeyValue cs (Value tI64 (DInt (fromInteger (c * 10 ^ negate sc))))
        else if c `mod` (10 ^ sc) == 0 then statKeyValue cs (Value tI64 (DInt (fromInteger (c `div` (10 ^ sc))))) else Nothing
  | tKind t == tKind (vType v) = Just v {vType = t}
  | otherwise = Nothing
  where
    t = stType cs
    decFromInt = decFromInteger

statLiteralKey :: ColStat -> Expression -> Maybe B.ByteString
statLiteralKey cs lit = fst <$> statLiteralProbe cs lit

-- | A plan-time comparison operand converted to the column's type: its statistics key and the typed
-- value statistics.md §6.2's within-bucket interpolation measures.
type Probe = (B.ByteString, Value)

statLiteralProbe :: ColStat -> Expression -> Maybe Probe
statLiteralProbe cs lit = do
  v <- literalValueOf lit
  kv <- statKeyValue cs v
  -- a collated column's facts are keyed by its sort keys (statistics.md §4.1)
  key <- either (const Nothing) Just (collateKey (stCollation cs) kv >>= encodeKey)
  Just (key, kv)

statEqualityRows :: ColStat -> B.ByteString -> Int64
statEqualityRows cs key = case lookup key (stMcv cs) of
  Just r -> r
  Nothing
    | stComplete cs -> 0
    | otherwise ->
        let mcvRows = min (stNonNull cs) (foldl satAddS 0 (map snd (stMcv cs)))
            remaining = max 1 (maybe 1 (\d -> d - fromIntegral (length (stMcv cs))) (stNdv cs))
         in scaleS (stNonNull cs - mcvRows) 1 remaining

satisfies :: Ordering -> String -> Bool
satisfies o op = case op of
  "=" -> o == EQ
  "<>" -> o /= EQ
  "<" -> o == LT
  "<=" -> o /= GT
  ">" -> o == GT
  ">=" -> o /= LT
  _ -> False

-- | The interpolation scale S of statistics.md §3: one bucket is S units of histogram position.
interpScale :: Int64
interpScale = fromInteger estStatisticsInterpolationScale

-- | Whether a column type has the numeric distance statistics.md §6.2 interpolates over.
interpolates :: SqlType -> Bool
interpolates t = layoutKind t `elem` [KI16, KI32, KI64, KDate, KTimestamp, KTimestamptz, KTime, KDecimal]

-- | floor(S × (v - lo) / (hi - lo)) for lo < v < hi (statistics.md §6.2), exact; Nothing when the
-- three are not one interpolating family.
bucketOffset :: Value -> Value -> Value -> Maybe Int64
bucketOffset lo v hi = do
  (l, x, h) <- case (vDatum lo, vDatum v, vDatum hi) of
    (DInt a, DInt b, DInt c) -> Just (toRational a, toRational b, toRational c)
    (DDate a, DDate b, DDate c) -> Just (toRational a, toRational b, toRational c)
    (DTs a, DTs b, DTs c) -> Just (toRational a, toRational b, toRational c)
    (DDec a, DDec b, DDec c) -> Just (decRational a, decRational b, decRational c)
    _ -> Nothing
  if h <= l || x < l || x >= h
    then Nothing
    else Just (max 0 (min interpScale (fromInteger (floor (toRational interpScale * (x - l) / (h - l))))))
  where
    decRational (Decimal c s) = if s >= 0 then fromInteger c / fromInteger (10 ^ s) else fromInteger (c * 10 ^ negate s)

-- | The probe's histogram position in units of 1/((bound_count - 1) × S) (statistics.md §6.2): the
-- step ordinal for a type without a numeric distance, interpolated within the bucket otherwise.
histCdf :: ColStat -> Probe -> Bool -> Int64
histCdf cs (key, v) inclusive
  | not (interpolates (stType cs)) = (if inclusive then through else below) * interpScale
  | below < through = (if inclusive then through - 1 else below) * interpScale
  | below == 0 = 0
  | below == n = (n - 1) * interpScale
  | otherwise =
      let vals = stHistVals cs
          off = fromMaybe interpScale (bucketOffset (vals !! fromIntegral (below - 1)) v (vals !! fromIntegral below))
       in (below - 1) * interpScale + off
  where
    hs = stHist cs
    n = fromIntegral (length hs) :: Int64
    below = fromIntegral (length (takeWhile (< key) hs))
    through = fromIntegral (length (takeWhile (<= key) hs))

-- | The histogram's share of residual across span histogram-position units (statistics.md §6).
histRowsFor :: ColStat -> Int64 -> Int64 -> Int64
histRowsFor cs residual span = min residual (scaleS residual (max 0 span) ((fromIntegral (length (stHist cs)) - 1) * interpScale))

statLessRows :: ColStat -> Probe -> Bool -> Int64
statLessRows cs probe@(key, _) inclusive =
  let op = if inclusive then "<=" else "<"
      allMcv = min (stNonNull cs) (foldl satAddS 0 (map snd (stMcv cs)))
      mcvRows = foldl satAddS 0 [r | (k, r) <- stMcv cs, satisfies (compare k key) op]
      residual = stNonNull cs - allMcv
      hs = stHist cs
      histRows =
        if length hs >= 2
          then histRowsFor cs residual (histCdf cs probe inclusive)
          else scaleS residual (fst fracInequality) (snd fracInequality)
   in min (stNonNull cs) (satAddS mcvRows histRows)

statComparisonRows :: ColStat -> String -> Probe -> Int64
statComparisonRows cs op probe@(key, _) = case op of
  "=" -> statEqualityRows cs key
  "<>" -> stNonNull cs - statEqualityRows cs key
  "<" -> statLessRows cs probe False
  "<=" -> statLessRows cs probe True
  ">" -> stNonNull cs - statLessRows cs probe True
  ">=" -> stNonNull cs - statLessRows cs probe False
  _ -> 0

-- | An equality estimate no non-NULL value can change (estimator.md §6.1).
statValueBlind :: ColStat -> String -> Maybe Int64
statValueBlind cs op
  | op `notElem` ["=", "<>"] || not (null (stMcv cs)) || stComplete cs || stCollated cs = Nothing
  | otherwise = do
      d <- stNdv cs
      let eq = scaleS (stNonNull cs) 1 (max 1 d)
      Just (if op == "<>" then stNonNull cs - eq else eq)

statLiteralRows :: ColStat -> String -> Expression -> Maybe Int64
statLiteralRows cs op lit
  | isParamE lit, Just r <- statValueBlind cs op = Just r
  | Just probe <- statLiteralProbe cs lit = Just (statComparisonRows cs op probe)
  | not (isParamE lit) || op `notElem` ["=", "<>"] = Nothing
  | otherwise = do
      d <- stNdv cs
      let eq = scaleS (stNonNull cs) 1 (max 1 d)
      Just (if op == "<>" then stNonNull cs - eq else eq)

-- | A statistics-refined leaf estimate.
statLeafSel :: Expression -> Maybe Sel
statLeafSel e | Just s <- ginLeafSel e = Just s
statLeafSel e = case exNode e of
  -- an equality join between two relations' analyzed columns (statistics.md §6.1)
  NCompare "=" x y
    | Just l <- statColumn x, Just r <- statColumn y, stRel l /= stRel r, Just ln <- stNdv l, Just rn <- stNdv r ->
        let pop = if stRows l > 0 && stRows r > maxBound `div` stRows l then maxBound else stRows l * stRows r
            den = max 1 (max ln rn)
            rows = fromInteger (min (toInteger pop) ((toInteger (stNonNull l) * toInteger (stNonNull r) + toInteger den - 1) `div` toInteger den))
         in Just (statSel rows pop)
  NAdmitted "isnull" [x] | Just cs <- statColumn x -> Just (statSel (stNulls cs) (stRows cs))
  NAdmitted "isnotnull" [x] | Just cs <- statColumn x -> Just (statSel (stNonNull cs) (stRows cs))
  NColumn _ | Just cs <- statColumn e, tKind (stType cs) == KBool -> do
    key <- either (const Nothing) Just (encodeKey (vBool True))
    Just (statSel (statEqualityRows cs key) (stRows cs))
  NCall "=any" [x, arr] | Just cs <- statColumn x -> do
    (rows, _) <- statArrayRows cs arr
    Just (statSel rows (stRows cs))
  NCall "<>all" [x, arr] | Just cs <- statColumn x -> do
    (rows, hasNull) <- statArrayRows cs arr
    let nullArr = case arrayOperand arr of
          ArrLiteral v -> isNull v
          _ -> False
    Just (if hasNull || nullArr then statSel 0 (stRows cs) else statSel (stNonNull cs - rows) (stRows cs))
  _ -> do
    (cs, op, lit) <- statComparison e
    if estIsNull lit
      then Just SZero
      else do
        rows <- statLiteralRows cs op lit
        Just (statSel rows (stRows cs))

-- | `column = ANY(array)` rows over the array's estimator elements, and whether a NULL element appears.
statArrayRows :: ColStat -> Expression -> Maybe (Int64, Bool)
statArrayRows cs arr = do
  elems <- case arrayOperand arr of
    ArrLiteral v | isNull v -> Just []
    ArrLiteral v -> Just [Just x | x <- arrElems (arrOf v)]
    ArrCtor es -> Just [literalValueOf x | x <- es]
    ArrUnknown -> Just (replicate (fromIntegral defaultArrayElements) Nothing)
    ArrOther -> Nothing
  let go [] _ rows hasNull = Just (rows, hasNull)
      go (el : rest) seen rows hasNull = case el of
        Just v | isNull v -> go rest seen rows True
        Just v -> case statKeyValue cs v >>= either (const Nothing) Just . encodeKey of
          Just key
            | key `elem` seen -> go rest seen rows hasNull
            | otherwise -> go rest (key : seen) (min (stNonNull cs) (satAddS rows (statEqualityRows cs key))) hasNull
          Nothing -> go rest seen rows hasNull
        Nothing -> do
          d <- stNdv cs
          go rest seen (min (stNonNull cs) (satAddS rows (scaleS (stNonNull cs) 1 (max 1 d)))) hasNull
  go elems [] 0 False

-- | An OR of equalities (or an IN list) over one column with facts.
statEqDisjunction :: Expression -> Maybe Sel
statEqDisjunction e = do
  (cs, lits) <- collectEq e
  let go [] _ matched = Just matched
      go (l : rest) seen matched
        | estIsNull l = go rest seen matched
        | Just key <- statLiteralKey cs l =
            if key `elem` seen then go rest seen matched else go rest (key : seen) (min (stNonNull cs) (satAddS matched (statEqualityRows cs key)))
        | isParamE l = do
            d <- stNdv cs
            go rest seen (min (stNonNull cs) (satAddS matched (scaleS (stNonNull cs) 1 (max 1 d))))
        | otherwise = go rest seen matched
  matched <- go lits [] 0
  Just (statSel matched (stRows cs))

-- | The single column and literals of an OR-of-equalities / IN tree.
collectEq :: Expression -> Maybe (ColStat, [Expression])
collectEq e = do
  parts <- leaves e
  case parts of
    [] -> Nothing
    ((c0, _) : _) -> if all ((== c0) . fst) parts then (\cs -> (cs, map snd parts)) <$> (statOf e >>= eligible) else Nothing
  where
    leaves x = case exNode x of
      NOr l r -> (++) <$> leaves l <*> leaves r
      NIn _ cs -> concat <$> mapM leaves cs
      _ -> case exNode x of
        NCompare "=" a b -> case (exNode a, exNode b) of
          (NColumn i, _) | isJust (statColumn a) && constish b -> Just [(i, b)]
          (_, NColumn i) | isJust (statColumn b) && constish a -> Just [(i, a)]
          _ -> Nothing
        _ -> Nothing
    constish z = isJust (literalValueOf z) || isParamE z
    -- MCV / NDV facts exist only for distribution-eligible types (statistics.md §4.1)
    eligible cs = if tKind (stType cs) `elem` [KComposite, KRecord, KArray, KJson, KJsonb, KJsonpath] then Nothing else Just cs
    statOf x = case exNode x of
      NOr l _ -> statOf l
      NIn _ (c : _) -> statOf c
      NCompare _ a b -> case statColumn a of
        Just cs -> Just cs
        Nothing -> statColumn b
      _ -> Nothing

-- | NOT over a leaf with facts (complements inside the non-NULL population).
statNegatedSel :: Expression -> Maybe Sel
statNegatedSel e
  | Just (cs, lits) <- collectEq e = do
      let hasNull = any estIsNull lits
          go [] _ matched = Just matched
          go (l : rest) seen matched
            | estIsNull l = go rest seen matched
            | Just key <- statLiteralKey cs l = if key `elem` seen then go rest seen matched else go rest (key : seen) (min (stNonNull cs) (satAddS matched (statEqualityRows cs key)))
            | isParamE l = do
                d <- stNdv cs
                go rest seen (min (stNonNull cs) (satAddS matched (scaleS (stNonNull cs) 1 (max 1 d))))
            | otherwise = go rest seen matched
      matched <- go lits [] 0
      Just (statSel (if hasNull then 0 else stNonNull cs - matched) (stRows cs))
  | NAnd l r <- exNode e, Just s <- statNegatedPaired l r = Just s
  | NChain [l, r] <- exNode e, Just s <- statNegatedPaired l r = Just s
  | Just (cs, op, lit) <- statComparison e =
      if estIsNull lit
        then Just SZero
        else do
          rows <- statLiteralRows cs op lit
          Just (statSel (stNonNull cs - rows) (stRows cs))
  | NColumn _ <- exNode e, Just cs <- statColumn e, tKind (stType cs) == KBool = do
      key <- either (const Nothing) Just (encodeKey (vBool True))
      Just (statSel (stNonNull cs - statEqualityRows cs key) (stRows cs))
  | otherwise = Nothing

-- | A lower and an upper comparison on one column with facts: (column facts, lower, upper).
rangePair :: Expression -> Expression -> Maybe (ColStat, (String, Expression), (String, Expression))
rangePair a b = do
  (ca, oa, la) <- statComparison a
  (_, ob, lb) <- statComparison b
  ia <- colIdx a
  ib <- colIdx b
  if ia /= ib
    then Nothing
    else do
      let (lo, hi) = if oa `elem` [">", ">="] then ((oa, la), (ob, lb)) else ((ob, lb), (oa, la))
      if fst lo `elem` [">", ">="] && fst hi `elem` ["<", "<="] then Just (ca, lo, hi) else Nothing
  where
    colIdx x = case exNode x of
      NCompare _ p q -> case (exNode p, exNode q) of
        (NColumn i, _) -> Just i
        (_, NColumn i) -> Just i
        _ -> Nothing
      _ -> Nothing

statPairedRows :: ColStat -> (String, Probe) -> (String, Probe) -> Int64
statPairedRows cs (lop, lp@(lk, _)) (uop, up@(uk, _)) =
  let allMcv = min (stNonNull cs) (foldl satAddS 0 (map snd (stMcv cs)))
      mcvRows = foldl satAddS 0 [r | (k, r) <- stMcv cs, satisfies (compare k lk) lop, satisfies (compare k uk) uop]
      residual = stNonNull cs - allMcv
      hs = stHist cs
      histRows =
        if length hs >= 2
          then histRowsFor cs residual (histCdf cs up (uop == "<=") - histCdf cs lp (lop == ">"))
          else scaleS residual (fst fracPairedRange) (snd fracPairedRange)
   in min (stNonNull cs) (satAddS mcvRows histRows)

statPairedRange :: Expression -> Expression -> Maybe Sel
statPairedRange a b = do
  (cs, (lop, ll), (uop, ul)) <- rangePair a b
  lk <- statLiteralProbe cs ll
  uk <- statLiteralProbe cs ul
  Just (statSel (statPairedRows cs (lop, lk) (uop, uk)) (stRows cs))

statNegatedPaired :: Expression -> Expression -> Maybe Sel
statNegatedPaired a b = do
  (cs, (lop, ll), (uop, ul)) <- rangePair a b
  case (estIsNull ll, estIsNull ul) of
    (True, True) -> Just SZero
    (True, False) -> statBoundSourceSel cs (if uop == "<=" then ">" else ">=") ul
    (False, True) -> statBoundSourceSel cs (if lop == ">=" then "<" else "<=") ll
    _ -> do
      lk <- statLiteralProbe cs ll
      uk <- statLiteralProbe cs ul
      let positive = statPairedRows cs (lop, lk) (uop, uk)
      Just (statSel (stNonNull cs - positive) (stRows cs))

-- | An access bound's source refined by facts (statistics.md §6; Go statisticsBoundSourceSelectivity).
statBoundSourceSel :: ColStat -> String -> Expression -> Maybe Sel
statBoundSourceSel cs op src
  | estIsNull src = Just SZero
  | isParamE src, Just r <- statValueBlind cs op = Just (statSel r (stRows cs))
  -- an estimator element of unknown value adds the unbound-parameter equality rows
  -- (statistics.md §6 `col = ANY(array)`)
  | isUnknownPoint src && op == "=" = do
      d <- stNdv cs
      Just (statSel (scaleS (stNonNull cs) 1 (max 1 d)) (stRows cs))
  | Just probe <- statLiteralProbe cs src = Just (statSel (statComparisonRows cs op probe) (stRows cs))
  | (isParamE src || isColOrOuter src) && op == "=" = do
      d <- stNdv cs
      Just (statSel (scaleS (stNonNull cs) 1 (max 1 d)) (stRows cs))
  | otherwise = Nothing
  where
    isColOrOuter x = case exNode x of
      NColumn _ -> True
      NOuter _ -> True
      _ -> False

-- | An array estimator element of unknown value (estimator.md §7: an unknown array stands for
-- default_array_elements non-NULL points).
unknownPoint :: Expression
unknownPoint = (constExpr (vBool True)) {exSpell = Just "$unknown-point"}

isUnknownPoint :: Expression -> Bool
isUnknownPoint e = exSpell e == Just "$unknown-point"

-- | Bound terms (op, source) on one column refined by facts (Go statisticsBoundTermsSelectivity).
statBoundTermsSel :: ColStat -> [(String, Expression)] -> Maybe Sel
statBoundTermsSel cs terms
  | null terms = Just SAll
  | ((_, src) : _) <- [t | t@(o, _) <- terms, o == "="] = statBoundSourceSel cs "=" src
  | otherwise =
      let lower = lastMay [t | t@(o, _) <- terms, o `elem` [">", ">="]]
          upper = lastMay [t | t@(o, _) <- terms, o `elem` ["<", "<="]]
       in case (lower, upper) of
            (Just (lo, ls), Just (uo, us)) -> do
              lk <- statLiteralProbe cs ls
              uk <- statLiteralProbe cs us
              Just (statSel (statPairedRows cs (lo, lk) (uo, uk)) (stRows cs))
            (Just (o, s1), Nothing) -> statBoundSourceSel cs o s1
            (Nothing, Just (o, s1)) -> statBoundSourceSel cs o s1
            _ -> Nothing
  where
    lastMay xs = if null xs then Nothing else Just (last xs)

-- | Interior resolved nodes (cost.md §3 pre-order rule); leaves and folded subtrees count zero.
opNodes :: Expression -> Int64
opNodes e = case exFolded e of
  Just _ -> 0
  Nothing -> case exNode e of
    NConst -> 0
    NColumn _ -> 0
    NParam _ _ -> 0
    NOuter _ -> 0
    NCompare _ x y -> 1 + opNodes x + opNodes y
    NAnd l r -> 1 + opNodes l + opNodes r
    NOr l r -> 1 + opNodes l + opNodes r
    NIn _ cs -> fromIntegral (max 0 (length cs - 1)) + sum (map opNodes cs)
    NChain cs -> fromIntegral (max 0 (length cs - 1)) + sum (map opNodes cs)
    NAdmitted _ os -> 1 + sum (map opNodes os)
    NCall op os@[_, arr]
      | op `elem` [o ++ q | o <- ["=", "<", ">", "<=", ">=", "<>"], q <- ["any", "all"]] ->
          -- an unfolded constant array operand (an identity cast over ARRAY[…]) is one node
          let arrNodes = case (exFolded arr, exNode arr) of
                (Nothing, NLeaf) | exConstant arr -> 1
                _ -> opNodes arr
              known = case (exFolded arr, exNode arr) of
                (Nothing, NAdmitted "array" es) | not (any (\x -> tKind (exType x) == KArray) es) -> fromIntegral (length es)
                _ -> maybe 0 (\v -> if isNull v then 0 else fromIntegral (length (arrElems (arrOf v)))) (literalValueOf arr)
           in 1 + opNodes (head os) + arrNodes + known
    NCall _ os -> 1 + sum (map opNodes os)
    NSub _ _ os -> 1 + sum (map opNodes os)
    NInSub _ s _ -> 1 + opNodes s
    NNotInSub _ s mk -> 1 + opNodes s + opNodes mk
    NLeaf -> if exConstant e then 0 else 1

-- | Hidden expression subplans attributed at the invoking node: once when uncorrelated, once per
-- invocation when correlated (estimator.md §8.2).
subqueryCost :: Int64 -> Expression -> Int64
subqueryCost inv e = case exNode e of
  NSub corr c os -> foldl satAddE (satMulE c (if corr then inv else 1)) (map (subqueryCost inv) os)
  NInSub c s _ -> satAddE c (subqueryCost inv s)
  NNotInSub c s _ -> satAddE c (subqueryCost inv s)
  NCompare _ x y -> satAddE (subqueryCost inv x) (subqueryCost inv y)
  NAnd l r -> satAddE (subqueryCost inv l) (subqueryCost inv r)
  NOr l r -> satAddE (subqueryCost inv l) (subqueryCost inv r)
  NAdmitted _ os -> foldl satAddE 0 (map (subqueryCost inv) os)
  NCall _ os -> foldl satAddE 0 (map (subqueryCost inv) os)
  NIn _ cs -> foldl satAddE 0 (map (subqueryCost inv) cs)
  NChain cs -> foldl satAddE 0 (map (subqueryCost inv) cs)
  _ -> 0

subqueryCostList :: Int64 -> [Expression] -> Int64
subqueryCostList inv = foldl (\acc e -> satAddE acc (subqueryCost inv e)) 0

opNodesList :: [Expression] -> Int64
opNodesList = foldr (satAddE . opNodes) 0

-- Unit vectors ---------------------------------------------------------------------------------

-- | Estimated unit counts; every schedule weight is 1, so cost is their saturated sum.
-- | Estimated units. Every field is already in cost units except 'uFetch', the count of table rows
-- point-fetched after a secondary-index hit, weighted by index_fetch (cost.md §3 "index_fetch") so a
-- streaming cap can clamp the count (estimator.md §7).
data Units = Units {uPage :: !Int64, uRow :: !Int64, uOps :: !Int64, uProduced :: !Int64, uOther :: !Int64, uFetch :: !Int64}
  deriving (Show)

noUnits :: Units
noUnits = Units 0 0 0 0 0 0

unitsCost :: Units -> Int64
unitsCost (Units a b c d o f) = foldl satAddE 0 [a, b, c, d, o, satMulE f costIndexFetch]

addUnits :: Units -> Units -> Units
addUnits (Units a b c d o f) (Units a' b' c' d' o' f') = Units (satAddE a a') (satAddE b b') (satAddE c c') (satAddE d d') (satAddE o o') (satAddE f f')

repeatUnits :: Int64 -> Units -> Units
repeatUnits n (Units a b c d o f) = Units (satMulE a n) (satMulE b n) (satMulE c n) (satMulE d n) (satMulE o n) (satMulE f n)

-- | One node's estimate: rows delivered, logical rows, cumulative units (§8.3).
data Est = Est {eRows :: !Int64, eLogical :: !Int64, eUnits :: !Units}
  deriving (Show)

emptyEst :: Est
emptyEst = Est 0 0 noUnits

estCost :: Est -> Int64
estCost = unitsCost . eUnits

-- | A rendered EXPLAIN node with its estimate.
data ENode = ENodeP
  { enLabel :: String
  , enDetail :: String
  , enEst :: Est
  , enKids :: [ENode]
  , enProbe :: Maybe (IORef Int64) -- ^ EXPLAIN ANALYZE: the node's exclusive actual cost (explain.md §3)
  , enVerbose :: Maybe String -- ^ the VERBOSE detail, when it differs (explain.md §5)
  , enExtra :: [IORef Int64] -- ^ further probes whose work this node owns (a top node's stage)
  , enPreloadedInner :: Maybe Bool -- ^ join checkpoint: was the inner materialized before the first step?
  , enOutput :: Maybe String -- ^ a SELECT root's VERBOSE `output=[…]` (rendered for the outermost only)
  }

pattern ENode :: String -> String -> Est -> [ENode] -> ENode
pattern ENode l d e k <- ENodeP l d e k _ _ _ _ _
  where
    ENode l d e k = ENodeP l d e k Nothing Nothing [] Nothing Nothing
{-# COMPLETE ENode #-}

leafNode :: String -> String -> Est -> ENode
leafNode l d e = ENode l d e []

-- | The smallest input count whose selectivity reaches the target (Go requiredEstimateInput).
-- | Rows a filtered stream pulls to reach its T-th survivor (estimator.md §8.3): the T-th of S
-- survivors placed at random among N rows, min(N, ceil(T(N+1)/(S+1))); S < T pulls all N.
orderStatistic :: Int64 -> Int64 -> Int64 -> Int64
orderStatistic n0 s0 t0
  | t <= 0 || n <= 0 = 0
  | s < t = n
  | otherwise = fromInteger (min (toInteger n) (ceilDiv (toInteger t * (toInteger n + 1)) (toInteger s + 1)))
  where
    n = clampE n0
    s = clampE s0
    t = clampE t0
    ceilDiv a b = (a + b - 1) `div` b

requiredInput :: Sel -> Int64 -> Int64 -> Int64
requiredInput s target0 maximum0
  | target == 0 || maximum' == 0 = 0
  | estSel s maximum' < target = maximum'
  | otherwise = go 0 maximum'
  where
    target = clampE target0
    maximum' = clampE maximum0
    go lo hi
      | lo >= hi = lo
      | otherwise =
          let mid = lo + (hi - lo) `div` 2
           in if estSel s mid >= target then go lo mid else go (mid + 1) hi

windowRows :: Int64 -> Maybe Int64 -> Maybe Int64 -> Int64
windowRows rows0 lim off =
  let rows = clampE rows0
      afterOff = case off of
        Just o -> if o >= rows then 0 else rows - o
        Nothing -> rows
   in case lim of
        Just l | l < afterOff -> l
        _ -> afterOff

-- | A bounded access's page estimate, clamped to [height, nodes] (§8.1).
clampPages :: Int64 -> Int64 -> Int64 -> Int64
clampPages rows nodes height
  | rows == 0 || nodes == 0 = 0
  | otherwise = min nodes (max height rows)

_unusedE :: Sel -> Sel
_unusedE = orSels . pure

-- | A GIN-served leaf over a column with term facts and a plan-time operand (statistics.md §6.1);
-- array `=` keeps its structural equality estimate.
ginLeafSel :: Expression -> Maybe Sel
ginLeafSel e = do
  (op, x, q) <- case exNode e of
    NCall "<@" [q, x] -> Just ("@>", x, q)
    NCall "&&" [x, q] | isCol x -> Just ("&&", x, q)
    NCall "&&" [q, x] -> Just ("&&", x, q)
    NCall "=any" [c, x] -> Just ("=any", x, c)
    NCall o [x, q] | o `elem` ["@>", "?", "?|", "?&", "@?", "@@"] -> Just (o, x, q)
    _ -> Nothing
  cs <- statColumn x
  _ <- stTerms cs
  let ct = stType cs
      jsonb = tKind ct == KJsonb
  if not jsonb && (op `elem` ["?", "?|", "?&", "@?", "@@"] || tKind ct /= KArray) then Nothing else Just ()
  if jsonb && op `elem` ["&&", "=any"] then Nothing else Just ()
  v <- ginOperandValue q
  (rows, _) <- ginTermEstimate cs (ginQuery op ct v)
  pure (statSel rows (stRows cs))
  where
    isCol x = case exNode x of
      NColumn _ -> isJust (exStats x)
      _ -> False

-- | A GIN query operand's plan-time value: a literal, a bound parameter, or a one-dimensional
-- ARRAY[…] of them.
ginOperandValue :: Expression -> Maybe Value
ginOperandValue q = case arrayOperand q of
  ArrLiteral v -> Just v
  ArrCtor es -> do
    vals <- mapM literalValueOf es
    Just (vArray (exType q) (SqlArr [length vals] [1] vals))
  _ -> literalValueOf q
