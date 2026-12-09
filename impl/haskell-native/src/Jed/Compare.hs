-- | The value total order (types.md §4) and the metered comparison kernel: decimal_work and
-- varlen_compare are charged per comparison (cost.md §3).
module Jed.Compare
  ( compareValues
  , compareValuesM
  , decimalWork
  , rangeCreate
  , rangeEmpty
  , rangeBoundCmp
  , rangeLowerCmp
  , rangeUpperCmp
  , rangeCompare
  , rangeContainsPoint
  , rangeContains
  , rangeBefore
  , rangeOverlaps
  , rangeAdjacent
  , rangeUnion
  , rangeIntersection
  , rangeSubtract
  , compositeSqlCompare
  , valuesEqual
  ) where

import qualified Data.ByteString as B
import Data.Int (Int64)
import Jed.Decimal
import Jed.Error
import Jed.Gen.Costs
import Jed.JsonCore
import Jed.Meter
import Jed.Types
import Jed.Utf8 (charLength)
import Jed.Value

ordInt :: Ordering -> Int
ordInt = \case LT -> -1; EQ -> 0; GT -> 1

-- | Unmetered total order over two non-NULL values of compatible types.
compareValues :: Value -> Value -> Ordering
compareValues a b = case (vDatum a, vDatum b) of
  (DJsonb x, DJsonb y) -> compareJson x y
  (DRange x, DRange y) -> rangeCompare x y
  (DRow xs, DRow ys) -> compositeOrder xs ys
  (DArray x, DArray y) -> arrayOrder x y
  (DInt x, DInt y) -> compare x y
  (DDec x, DDec y) -> compare x y
  (DInt x, DDec y) -> compare (decFromInteger (toInteger x)) y
  (DDec x, DInt y) -> compare x (decFromInteger (toInteger y))
  (DFloat x, DFloat y) -> floatOrder x y
  (DBool x, DBool y) -> compare x y
  (DUuid h1 l1, DUuid h2 l2) -> compare (h1, l1) (h2, l2)
  (DDate x, DDate y) -> compare x y
  (DInterval x, DInterval y) -> compare x y
  (DTs x, DTs y) -> compare x y
  (DText _, DText _) -> compare (cmpText a) (cmpText b)
  (DBytes x, DBytes y) -> compare (hostKeyBody (vType a) x) (hostKeyBody (vType b) y)
  (DEnum _ x, DEnum _ y) -> compare x y
  (DNull, DNull) -> EQ
  (DNull, _) -> GT
  (_, DNull) -> LT
  _ -> EQ

-- | PostgreSQL float order: NaN is the largest value and equal to itself; -0 = +0.
floatOrder :: Double -> Double -> Ordering
floatOrder x y
  | isNaN x && isNaN y = EQ
  | isNaN x = GT
  | isNaN y = LT
  | x == y = EQ
  | otherwise = compare x y

compositeOrder :: [Value] -> [Value] -> Ordering
compositeOrder xs ys = mconcat (zipWith one xs ys)
  where
    one x y
      | isNull x && isNull y = EQ
      | isNull x = GT
      | isNull y = LT
      | otherwise = compareValues x y

arrayOrder :: SqlArr -> SqlArr -> Ordering
arrayOrder (SqlArr d1 l1 e1) (SqlArr d2 l2 e2) =
  mconcat (zipWith one e1 e2)
    <> compare (length e1) (length e2)
    <> compare (length d1) (length d2)
    <> mconcat (zipWith3' d1 l1 d2 l2)
  where
    one x y
      | isNull x && isNull y = EQ
      | isNull x = GT
      | isNull y = LT
      | otherwise = compareValues x y
    zipWith3' a b c d = [compare w y <> compare x z | ((w, x), (y, z)) <- zip (zip a b) (zip c d)]

-- | The metered comparison: decimal_work over aligned base-10^4 groups, varlen_compare over the
-- shorter text/bytea length; containers recurse elementwise.
compareValuesM :: Meter -> Value -> Value -> IO Ordering
compareValuesM m a b = case (vDatum a, vDatum b) of
  (DText _, DText _) -> do
    let x = cmpText a
        y = cmpText b
    chargeN m (max 0 (fromIntegral (min (length x) (length y)) - 1) * costVarlenCompare)
    pure (compare x y)
  -- a fixed-width (bytes(n)) host body compares as a fixed slot does: no varlen_compare
  (DBytes x, DBytes y) | isFixedBytesHost (vType a) -> pure (compare x y)
  (DBytes x, DBytes y) -> do
    chargeN m (max 0 (fromIntegral (min (B.length x) (B.length y)) - 1) * costVarlenCompare)
    pure (compare (hostKeyBody (vType a) x) (hostKeyBody (vType b) y))
  (DDec _, _) -> decCmp
  (_, DDec _) -> decCmp
  (DRow xs, DRow ys) -> rowCmp xs ys
  (DArray _, DArray _) -> pure (compareValues a b) -- element comparisons inside an array are unmetered
  _ -> pure (compareValues a b)
  where
    decCmp = do
      let x = decOf a
          y = decOf b
      decimalWork m "compare" x y
      pure (compare x y)
    rowCmp [] _ = pure EQ
    rowCmp _ [] = pure EQ
    rowCmp (x : xs) (y : ys) = do
      o <-
        if
          | isNull x && isNull y -> pure EQ
          | isNull x -> pure GT
          | isNull y -> pure LT
          | otherwise -> compareValuesM m x y
      if o /= EQ then pure o else rowCmp xs ys
    arrCmp x y = do
      o <- rowCmp (arrElems x) (arrElems y)
      if o /= EQ
        then pure o
        else pure (compare (length (arrElems x)) (length (arrElems y)) <> compare (length (arrDims x)) (length (arrDims y)) <> mconcat [compare d1 d2 <> compare l1 l2 | ((d1, l1), (d2, l2)) <- zip (zip (arrDims x) (arrLower x)) (zip (arrDims y) (arrLower y))])

-- | Size-scaled decimal arithmetic/comparison work (cost.md §3 "decimal_work").
decimalWork :: Meter -> String -> Decimal -> Decimal -> IO ()
decimalWork m op a b = do
  let scale = max (dScale a) (dScale b)
      groups :: Integer
      groups = case op of
        "/" ->
          let shift = decDivisionScale a b + dScale b - dScale a
           in max 1 ((toInteger (decPrecision a) + toInteger (max 0 shift) + 3) `div` 4)
                * max 1 ((toInteger (decPrecision b) + toInteger (max 0 (negate shift)) + 3) `div` 4)
        "*" -> max 1 ((toInteger (decPrecision a) + 3) `div` 4) * max 1 ((toInteger (decPrecision b) + 3) `div` 4)
        "%" -> decGroupsAtScale scale a * decGroupsAtScale scale b
        _ -> max (decGroupsAtScale scale a) (decGroupsAtScale scale b)
      units = fromInteger (min (toInteger (maxBound :: Int64)) (max 0 (groups - 1))) :: Int64
  chargeN m (satMul units costDecimalWork)

valuesEqual :: Value -> Value -> Bool
valuesEqual a b = case (isNull a, isNull b) of
  (True, True) -> True
  (False, False) -> compareValues a b == EQ
  _ -> False

-- Ranges ---------------------------------------------------------------------------------------

rangeEmpty :: SqlRange
rangeEmpty = SqlRange True Nothing Nothing False False

discreteElement :: SqlType -> Bool
discreteElement t = tKind t `elem` [KI32, KI64, KDate]

-- | Canonical range construction (ranges.md): discrete elements normalize to [ , ).
rangeCreate :: SqlType -> Maybe Value -> Maybe Value -> Bool -> Bool -> Result SqlRange
rangeCreate element lo0 hi0 li0 ui0 = do
  let lo1 = case lo0 of Just v | isNull v -> Nothing; x -> x
      hi1 = case hi0 of Just v | isNull v -> Nothing; x -> x
  case (lo1, hi1) of
    (Just l, Just h) -> case compareValues l h of
      GT -> Left (sqlError "22000" "range lower bound must be less than or equal to range upper bound")
      EQ | not (li0 && ui0) -> Right rangeEmpty
      _ -> normalize lo1 hi1
    _ -> normalize lo1 hi1
  where
    normalize lo hi = do
      (lo', li') <-
        if discreteElement element
          then case lo of
            Just l | not li0 && finite l -> do s <- step l; pure (Just s, True)
            _ -> pure (lo, li0)
          else pure (lo, li0)
      (hi', ui') <-
        if discreteElement element
          then case hi of
            Just h | ui0 && finite h -> do s <- step h; pure (Just s, False)
            _ -> pure (hi, ui0)
          else pure (hi, ui0)
      case (lo', hi') of
        (Just l, Just h) -> case compareValues l h of
          GT -> Right rangeEmpty
          EQ | not (li' && ui') -> Right rangeEmpty
          _ -> Right (SqlRange False lo' hi' (li' && maybe False (const True) lo') (ui' && maybe False (const True) hi'))
        _ -> Right (SqlRange False lo' hi' (li' && maybe False (const True) lo') (ui' && maybe False (const True) hi'))
    finite v = case vDatum v of
      DDate d -> d /= -2147483648 && d /= 2147483647
      _ -> True
    step v = case vDatum v of
      DDate d -> if d >= 2147483646 then Left (overflow "date out of range") else Right (v {vDatum = DDate (d + 1)})
      DInt n ->
        let (_, hi) = integerBounds (tKind (vType v))
         in if n >= hi then Left (overflow "integer out of range") else Right (v {vDatum = DInt (n + 1)})
      _ -> Right v

-- | Compare two bounds; Nothing is infinite (lower side −∞, upper side +∞).
rangeBoundCmp :: Maybe Value -> Bool -> Bool -> Maybe Value -> Bool -> Bool -> Ordering
rangeBoundCmp a ai al b bi bl = case (a, b) of
  (Nothing, _) -> compare (inf a al) (inf b bl)
  (_, Nothing) -> compare (inf a al) (inf b bl)
  (Just x, Just y) ->
    compareValues x y <> compare (tag ai al) (tag bi bl)
  where
    inf v lowerSide = case v of Nothing -> if lowerSide then -1 else 1 :: Int; Just _ -> 0
    tag inc lowerSide = if inc then 0 else if lowerSide then 1 else -1 :: Int

rangeLowerCmp, rangeUpperCmp, rangeCompare :: SqlRange -> SqlRange -> Ordering
rangeLowerCmp a b = rangeBoundCmp (rgLower a) (rgLowerInc a) True (rgLower b) (rgLowerInc b) True
rangeUpperCmp a b = rangeBoundCmp (rgUpper a) (rgUpperInc a) False (rgUpper b) (rgUpperInc b) False
rangeCompare a b
  | rgEmpty a || rgEmpty b = if rgEmpty a == rgEmpty b then EQ else if rgEmpty a then LT else GT
  | otherwise = rangeLowerCmp a b <> rangeUpperCmp a b

rangeContainsPoint :: SqlRange -> Value -> Bool
rangeContainsPoint r p =
  not (rgEmpty r)
    && rangeBoundCmp (rgLower r) (rgLowerInc r) True (Just p) True True /= GT
    && rangeBoundCmp (rgUpper r) (rgUpperInc r) False (Just p) True False /= LT

rangeContains :: SqlRange -> SqlRange -> Bool
rangeContains r o = rgEmpty o || (not (rgEmpty r) && rangeLowerCmp r o /= GT && rangeUpperCmp r o /= LT)

rangeBefore :: SqlRange -> SqlRange -> Bool
rangeBefore r o = not (rgEmpty r) && not (rgEmpty o) && rangeBoundCmp (rgUpper r) (rgUpperInc r) False (rgLower o) (rgLowerInc o) True == LT

rangeOverlaps :: SqlRange -> SqlRange -> Bool
rangeOverlaps r o = not (rgEmpty r) && not (rgEmpty o) && not (rangeBefore r o) && not (rangeBefore o r)

rangeAdjacent :: SqlRange -> SqlRange -> Bool
rangeAdjacent r o = not (rgEmpty r) && not (rgEmpty o) && (touches (rgUpper r) (rgUpperInc r) (rgLower o) (rgLowerInc o) || touches (rgUpper o) (rgUpperInc o) (rgLower r) (rgLowerInc r))
  where
    touches (Just u) ui (Just l) li = ui /= li && compareValues u l == EQ
    touches _ _ _ _ = False

rangeUnion :: Bool -> SqlRange -> SqlRange -> Result SqlRange
rangeUnion strict r o
  | rgEmpty r = Right o
  | rgEmpty o = Right r
  | strict && not (rangeOverlaps r o) && not (rangeAdjacent r o) = Left (sqlError "22000" "result of range union would not be contiguous")
  | otherwise =
      let lo = if rangeLowerCmp r o /= GT then r else o
          hi = if rangeUpperCmp r o /= LT then r else o
       in Right (SqlRange False (rgLower lo) (rgUpper hi) (rgLowerInc lo) (rgUpperInc hi))

rangeIntersection :: SqlRange -> SqlRange -> SqlRange
rangeIntersection r o
  | not (rangeOverlaps r o) = rangeEmpty
  | otherwise =
      let lo = if rangeLowerCmp r o /= LT then r else o
          hi = if rangeUpperCmp r o /= GT then r else o
       in SqlRange False (rgLower lo) (rgUpper hi) (rgLowerInc lo) (rgUpperInc hi)

rangeSubtract :: SqlRange -> SqlRange -> Result SqlRange
rangeSubtract r o
  | not (rangeOverlaps r o) = Right r
  | otherwise =
      let lo = rangeLowerCmp r o
          hi = rangeUpperCmp r o
       in if lo /= LT && hi /= GT
            then Right rangeEmpty
            else
              if lo == LT && hi == GT
                then Left (sqlError "22000" "result of range difference would not be contiguous")
                else
                  if lo == LT
                    then Right (SqlRange False (rgLower r) (rgLower o) (rgLowerInc r) (not (rgLowerInc o)))
                    else Right (SqlRange False (rgUpper o) (rgUpper r) (not (rgUpperInc o)) (rgUpperInc r))

-- | Composite SQL comparison with 3VL (composite.md): equality treats a NULL field as unknown.
compositeSqlCompare :: Meter -> String -> [Value] -> [Value] -> IO Value
compositeSqlCompare m op xs0 ys0 = go xs0 ys0 False
  where
    equality = op `elem` ["=", "!=", "<>"]
    go [] _ unknown = finish EQ unknown
    go _ [] unknown = finish EQ unknown
    go (x : xs) (y : ys) unknown
      | isNull x || isNull y = if not equality then pure (nullOf tBool) else go xs ys True
      | isComposite (vType x) = do
          e <- compositeSqlCompare m "=" (rowOf x) (rowOf y)
          if equality
            then
              if isNull e
                then go xs ys True
                else if not (boolOf e) then finish GT unknown else go xs ys unknown
            else
              if not (isNull e) && boolOf e
                then go xs ys unknown
                else compositeSqlCompare m op (rowOf x) (rowOf y)
      | otherwise = do
          o <- compareValuesM m x y
          if o /= EQ then finish o unknown else go xs ys unknown
    finish o unknown
      | o == EQ && unknown = pure (nullOf tBool)
      | otherwise = pure . vBool $ case op of
          "=" -> o == EQ
          "<" -> o == LT
          ">" -> o == GT
          "<=" -> o /= GT
          ">=" -> o /= LT
          _ -> o /= EQ

_unusedOrd :: Int
_unusedOrd = ordInt EQ + charLength B.empty
