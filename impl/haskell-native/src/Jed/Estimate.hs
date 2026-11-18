-- | The plan-time estimator (spec/design/estimator.md): exact saturating integer arithmetic,
-- structural selectivity programs over resolved predicates (§7), operator-node counts (§8.2) and
-- the per-node unit vectors EXPLAIN renders (§8.3). Planning is pure: nothing here reads a leaf.
module Jed.Estimate
  ( Sel (..)
  , ArrOperand (..)
  , arrayOperand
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
  , ENode (..)
  , leafNode
  , requiredInput
  , windowRows
  , clampPages
  , boundsContradict
  , structEq
  , defaultDistinctValues
  , defaultSrfRows
  , defaultVariableKeyBytes
  , defaultArrayElements
  ) where

import Data.Int (Int64)
import Jed.Compare (compareValues)
import Jed.Expr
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
  (_, NParam _ v) | tKind (vType v) /= KUnknown -> Just v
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
    (Just v, Just w) -> tKind (vType v) == tKind (vType w) && not (isNull v) && not (isNull w) && compareValues v w == EQ || (isNull v && isNull w)
    _ -> case (exNode a, exNode b) of
      (NCompare o1 x1 y1, NCompare o2 x2 y2) -> o1 == o2 && structEq x1 x2 && structEq y1 y2
      (NAdmitted k1 xs, NAdmitted k2 ys) -> k1 == k2 && length xs == length ys && and (zipWith structEq xs ys)
      (NCall n1 xs, NCall n2 ys) -> n1 == n2 && length xs == length ys && and (zipWith structEq xs ys)
      _ -> False

literalCmp :: Expression -> Expression -> Maybe Ordering
literalCmp a b = do
  x <- literalValueOf a
  y <- literalValueOf b
  if isNull x || isNull y || tKind (vType x) /= tKind (vType y) && not (isInteger (vType x) && isInteger (vType y))
    then Nothing
    else Just (compareValues x y)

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
  _ -> case exNode e of
    NAnd _ _ -> andSel
    NChain _ -> andSel
    NOr _ _ -> orSel
    NIn _ _ -> orSel
    NAdmitted "not" [x] -> SNot (predSel x)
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
    NColumn _ -> SFrac fracBoolean
    NCall "=any" [_, arr] -> case arrayOperand arr of
      ArrLiteral v | isNull v -> SZero
      ArrLiteral v -> eqDisjunction [isNull x | x <- arrElems (arrOf v)]
      ArrCtor es | all (\x -> estLiteral x || isOuter x) es -> eqDisjunction (map estIsNull es)
      ArrUnknown -> eqDisjunction (replicate (fromIntegral defaultArrayElements) False)
      _ -> SFrac fracOpaque
    _ -> SFrac fracOpaque
  where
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
                (j : _) -> foldAnd cs (setAt j used) (i + 1) (SAnd acc (SFrac fracPairedRange))
                [] -> foldAnd cs used (i + 1) (SAnd acc (predSel c))
    setAt j xs = take j xs ++ [True] ++ drop (j + 1) xs
    orSel =
      let ds = disjunctsOf e
          keep = [d | (i, d) <- zip [0 :: Int ..] ds, not (duplicate d (take i ds))]
       in if null keep then SZero else foldl1 SOr (map predSel keep)
    duplicate d prior = case eqParts d of
      Just (x, l) -> any (\p -> maybe False (\(px, pl) -> structEq x px && structEq l pl) (eqParts p)) prior
      Nothing -> False
    eqParts d = case comparisonParts d of
      Just (x, "=", l) -> Just (x, l)
      _ -> Nothing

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
           in 1 + opNodes (head os) + arrNodes + maybe 0 (\v -> if isNull v then 0 else fromIntegral (length (arrElems (arrOf v)))) (literalValueOf arr)
    NCall _ os -> 1 + sum (map opNodes os)
    NSub _ _ os -> 1 + sum (map opNodes os)
    NInSub _ s _ -> 1 + opNodes s
    NLeaf -> if exConstant e then 0 else 1

-- | Hidden expression subplans attributed at the invoking node: once when uncorrelated, once per
-- invocation when correlated (estimator.md §8.2).
subqueryCost :: Int64 -> Expression -> Int64
subqueryCost inv e = case exNode e of
  NSub corr c os -> foldl satAddE (satMulE c (if corr then inv else 1)) (map (subqueryCost inv) os)
  NInSub c s _ -> satAddE c (subqueryCost inv s)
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
data Units = Units {uPage :: !Int64, uRow :: !Int64, uOps :: !Int64, uProduced :: !Int64, uOther :: !Int64}
  deriving (Show)

noUnits :: Units
noUnits = Units 0 0 0 0 0

unitsCost :: Units -> Int64
unitsCost (Units a b c d o) = foldl satAddE 0 [a, b, c, d, o]

addUnits :: Units -> Units -> Units
addUnits (Units a b c d o) (Units a' b' c' d' o') = Units (satAddE a a') (satAddE b b') (satAddE c c') (satAddE d d') (satAddE o o')

repeatUnits :: Int64 -> Units -> Units
repeatUnits n (Units a b c d o) = Units (satMulE a n) (satMulE b n) (satMulE c n) (satMulE d n) (satMulE o n)

-- | One node's estimate: rows delivered, logical rows, cumulative units (§8.3).
data Est = Est {eRows :: !Int64, eLogical :: !Int64, eUnits :: !Units}
  deriving (Show)

emptyEst :: Est
emptyEst = Est 0 0 noUnits

estCost :: Est -> Int64
estCost = unitsCost . eUnits

-- | A rendered EXPLAIN node with its estimate.
data ENode = ENode {enLabel :: String, enDetail :: String, enEst :: Est, enKids :: [ENode]}

leafNode :: String -> String -> Est -> ENode
leafNode l d e = ENode l d e []

-- | The smallest input count whose selectivity reaches the target (Go requiredEstimateInput).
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
