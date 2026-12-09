-- | Exact base-10 decimal (spec/design/decimal.md). GHC's 'Integer' carries the coefficient; every
-- rule (scale, rounding half away from zero, limits, display scale) is jed's, written here.
module Jed.Decimal
  ( Decimal (..)
  , maxPrecision
  , maxScale
  , maxIntegerDigits
  , decZero
  , decFromInteger
  , decParse
  , decRender
  , decCanonical
  , decChecked
  , decAdd
  , decAddUncapped
  , decSub
  , decMul
  , decMulUncapped
  , decDiv
  , decDivScale
  , decDivInternal
  , decMod
  , decDivisionScale
  , decRescale
  , decTruncate
  , decRoundInternal
  , decRoundPlaces
  , decTruncatePlaces
  , decFloor
  , decCeil
  , decMinimumScale
  , decPrecision
  , decIntegerDigits
  , decConstrain
  , decToIntegerRounded
  , decToIntegerExact
  , decNegate
  , decAbs
  , decIsZero
  , decIsNegative
  , decGroupsAtScale
  , decCoefficientDigits
  , decBase10000Weight
  , decSqrtAtScale
  , decFromDoubleExact
  , decMultiplyInternal
  ) where

import Data.Bits (shiftR, (.&.))
import Data.Char (digitToInt, isDigit, isHexDigit)
import Data.Int (Int64)
import GHC.Float (castDoubleToWord64)
import Jed.Error

-- | value = coef * 10^(-scale). The sign lives in 'coef'; zero is never negative.
data Decimal = Decimal {dCoef :: !Integer, dScale :: !Int}
  deriving (Show)

instance Eq Decimal where
  a == b = compare a b == EQ

instance Ord Decimal where
  compare (Decimal a sa) (Decimal b sb) =
    let s = max sa sb in compare (a * 10 ^ (s - sa)) (b * 10 ^ (s - sb))

maxPrecision, maxScale, maxIntegerDigits :: Int
maxPrecision = 1000
maxScale = 16383
maxIntegerDigits = 131072

overflowErr :: SqlError
overflowErr = overflow "numeric value out of range"

invalidInput :: SqlError
invalidInput = invalidText "invalid input syntax for type numeric"

decZero :: Int -> Decimal
decZero s = Decimal 0 s

decFromInteger :: Integer -> Decimal
decFromInteger n = Decimal n 0

digitCount :: Integer -> Int
digitCount 0 = 0
digitCount n = length (show (abs n))

decPrecision :: Decimal -> Int
decPrecision (Decimal c _) = digitCount c

decIntegerDigits :: Decimal -> Int
decIntegerDigits d = max 0 (decPrecision d - dScale d)

decChecked :: Decimal -> Result Decimal
decChecked d
  | dScale d < 0 || dScale d > maxScale || decIntegerDigits d > maxIntegerDigits = Left overflowErr
  | otherwise = Right d

decIsZero :: Decimal -> Bool
decIsZero d = dCoef d == 0

decIsNegative :: Decimal -> Bool
decIsNegative d = dCoef d < 0

decNegate :: Decimal -> Decimal
decNegate (Decimal c s) = Decimal (negate c) s

decAbs :: Decimal -> Decimal
decAbs (Decimal c s) = Decimal (abs c) s

isSpaceAscii :: Char -> Bool
isSpaceAscii c = c `elem` (" \t\n\r\f\v" :: String)

-- | PostgreSQL numeric_in (no NaN/Infinity): optional sign, digits with single '_' separators,
-- one '.', an optional exponent, and the 0x/0o/0b radix forms.
decParse :: String -> Result Decimal
decParse input0 = do
  let input = reverse (dropWhile isSpaceAscii (reverse (dropWhile isSpaceAscii input0)))
      (neg, body) = case input of
        ('+' : r) -> (False, r)
        ('-' : r) -> (True, r)
        _ -> (False, input)
      sign x = if neg then negate x else x
  if null body then Left invalidInput else pure ()
  case body of
    ('0' : r : rest) | r `elem` ("xXoObB" :: String) -> do
      let radix = if r `elem` ("xX" :: String) then 16 else if r `elem` ("oO" :: String) then 8 else 2
      v <- parseRadix radix rest
      decChecked (Decimal (sign v) 0)
    _ -> do
      (digits, frac, rest) <- mantissa body
      if null digits then Left invalidInput else pure ()
      expo <- case rest of
        [] -> Right 0
        (e : r) | e == 'e' || e == 'E' -> do
          let (eneg, r1) = case r of
                ('+' : x) -> (False, x)
                ('-' : x) -> (True, x)
                _ -> (False, r)
          case r1 of
            (d : _) | isDigit d -> pure ()
            _ -> Left invalidInput
          ds <- underscoreDigits r1
          let v = min (toInteger (maxIntegerDigits + maxScale + 2)) (read ds :: Integer)
          pure (fromInteger (if eneg then negate v else v) :: Int)
        _ -> Left invalidInput
      let resultScale = frac - expo
      if resultScale > maxScale then Left overflowErr else pure ()
      let trimmed = dropWhile (== '0') digits
      if null trimmed
        then pure (Decimal 0 (max 0 resultScale))
        else do
          let integerDigits = length trimmed - resultScale
          if integerDigits > maxIntegerDigits then Left overflowErr else pure ()
          let c = read trimmed :: Integer
              c' = if resultScale < 0 then c * 10 ^ negate resultScale else c
          decChecked (Decimal (sign c') (max 0 resultScale))
  where
    -- digits (separators removed), fractional digit count, remainder
    mantissa s = go s [] 0 False False
      where
        go r acc frac point prevDigit = case r of
          (c : r')
            | isDigit c -> go r' (c : acc) (if point then frac + 1 else frac) point True
            | c == '_' && prevDigit, (n : _) <- r', isDigit n -> go r' acc frac point False
            | c == '.' && not point -> go r' acc frac True False
          _ -> Right (reverse acc, frac, r)
    underscoreDigits s = go s [] False
      where
        go r acc prev = case r of
          [] -> Right (reverse acc)
          (c : r')
            | isDigit c -> go r' (c : acc) True
            | c == '_' && prev, (n : _) <- r', isDigit n -> go r' acc False
            | otherwise -> Left invalidInput
    parseRadix :: Int -> String -> Result Integer
    parseRadix radix s0 = do
      let s = case s0 of ('_' : r) -> r; _ -> s0
          ok c = isHexDigit c && fromEnum c < 128 && digitToInt c < radix
          go r acc prev = case r of
            [] -> if prev then Right (reverse acc) else Left invalidInput
            (c : r')
              | ok c -> go r' (c : acc) True
              | c == '_' && prev, (n : _) <- r', ok n -> go r' acc False
              | otherwise -> Left invalidInput
      ds <- go s [] False
      let sig = dropWhile (== '0') ds
          bitsPer = if radix == 16 then 4 else if radix == 8 then 3 else 1 :: Int
      if not (null sig) && (length sig - 1) * bitsPer >= 435412 then Left overflowErr else pure ()
      pure (foldl (\a c -> a * toInteger radix + toInteger (digitToInt c)) 0 ds)

decCoefficientDigits :: Decimal -> String
decCoefficientDigits (Decimal c _) = show (abs c)

decRender :: Decimal -> String
decRender d@(Decimal c s) =
  let digits = decCoefficientDigits d
      body
        | s > 0 =
            let padded = if length digits <= s then replicate (s + 1 - length digits) '0' ++ digits else digits
                point = length padded - s
             in take point padded ++ "." ++ drop point padded
        | otherwise = digits
   in if c < 0 then '-' : body else body

-- | Scale-independent canonical form (value identity: 1.5 and 1.50 agree).
decCanonical :: Decimal -> String
decCanonical d@(Decimal c s)
  | c == 0 = "+0e0"
  | otherwise =
      let digits = decCoefficientDigits d
          (ds, s') = strip (reverse digits) s
       in (if c < 0 then "-" else "+") ++ reverse ds ++ "e" ++ show s'
  where
    strip ('0' : r) k | k > 0 = strip r (k - 1)
    strip r k = (r, k)

align :: Decimal -> Decimal -> (Integer, Integer, Int)
align (Decimal a sa) (Decimal b sb) = let s = max sa sb in (a * 10 ^ (s - sa), b * 10 ^ (s - sb), s)

decAddUncapped :: Decimal -> Decimal -> Decimal
decAddUncapped x y = let (a, b, s) = align x y in Decimal (a + b) s

decAdd :: Decimal -> Decimal -> Result Decimal
decAdd x y = decChecked (decAddUncapped x y)

decSub :: Decimal -> Decimal -> Result Decimal
decSub x y = decAdd x (decNegate y)

decMulUncapped :: Decimal -> Decimal -> Decimal
decMulUncapped (Decimal a sa) (Decimal b sb) = Decimal (a * b) (sa + sb)

decMul :: Decimal -> Decimal -> Result Decimal
decMul x y =
  let p = decMulUncapped x y
   in if dScale p > maxScale then decRescale maxScale p else decChecked p

decDiv :: Decimal -> Decimal -> Result Decimal
decDiv x y = decDivScale x y (decDivisionScale x y)

decDivScale :: Decimal -> Decimal -> Int -> Result Decimal
decDivScale x y rs
  | rs < 0 || rs > maxScale = Left overflowErr
  | otherwise = decDivInternal x y rs >>= decChecked

-- | Quotient rounded half away from zero at the given scale.
decDivInternal :: Decimal -> Decimal -> Int -> Result Decimal
decDivInternal (Decimal a sa) (Decimal b sb) rs
  | b == 0 = Left divisionByZero
  | otherwise =
      let e = rs + sb - sa
          num = if e >= 0 then abs a * 10 ^ e else abs a
          den = if e < 0 then abs b * 10 ^ negate e else abs b
          (q, r) = num `quotRem` den
          q' = if 2 * r >= den then q + 1 else q
          neg = (a < 0) /= (b < 0)
       in Right (Decimal (if neg then negate q' else q') rs)

decMod :: Decimal -> Decimal -> Result Decimal
decMod x@(Decimal a _) y@(Decimal b _)
  | b == 0 = Left divisionByZero
  | otherwise =
      let (aa, bb, s) = align x y
          r = abs aa `rem` abs bb
       in decChecked (Decimal (if a < 0 then negate r else r) s)
  where
    _ = y

-- | PostgreSQL select_div_scale over base-10000 groups.
decDivisionScale :: Decimal -> Decimal -> Int
decDivisionScale x y =
  let (wa, la) = leadingGroup x
      (wb, lb) = leadingGroup y
      weight = wa - wb - (if la <= lb then 1 else 0)
   in min maxPrecision (max (max (16 - 4 * weight) 0) (max (dScale x) (dScale y)))

leadingGroup :: Decimal -> (Int, Int)
leadingGroup d
  | decIsZero d = (0, 0)
  | otherwise =
      let weight = (decPrecision d - 1 - dScale d) `div` 4
          expo = 4 * weight + dScale d
          digits = decCoefficientDigits d
          count = length digits - expo
          lead = foldl (\acc i -> acc * 10 + (if i < length digits then digitToInt (digits !! i) else 0)) 0 [0 .. count - 1]
       in (weight, lead)

decBase10000Weight :: Decimal -> Int
decBase10000Weight d
  | decIsZero d = 0
  | otherwise = (decPrecision d - 1 - dScale d) `div` 4

scaleInternal :: Bool -> Int -> Decimal -> Decimal
scaleInternal rnd ts (Decimal c s)
  | ts >= s = Decimal (c * 10 ^ (ts - s)) ts
  | otherwise =
      let discarded = s - ts
          m = abs c
          (q, r) = m `quotRem` (10 ^ discarded)
          nextDigit = r `div` (10 ^ (discarded - 1))
          q' = if rnd && nextDigit >= 5 then q + 1 else q
       in Decimal (if c < 0 then negate q' else q') ts

decRescale :: Int -> Decimal -> Result Decimal
decRescale ts d
  | ts < 0 || ts > maxScale = Left overflowErr
  | otherwise = decChecked (scaleInternal True ts d)

decTruncate :: Int -> Decimal -> Result Decimal
decTruncate ts d
  | ts < 0 || ts > maxScale = Left overflowErr
  | otherwise = decChecked (scaleInternal False ts d)

decRoundInternal :: Int -> Decimal -> Decimal
decRoundInternal ts d
  | ts >= 0 = scaleInternal True ts d
  | otherwise =
      let left = negate ts
          Decimal c _ = scaleInternal True 0 (Decimal (dCoef d) (dScale d + left))
       in Decimal (c * 10 ^ left) 0

decMultiplyInternal :: Decimal -> Decimal -> Int -> Decimal
decMultiplyInternal x y ts = decRoundInternal ts (decMulUncapped x y)

places :: Bool -> Integer -> Decimal -> Result Decimal
places rnd p d
  | p >= 0 = (if rnd then decRescale else decTruncate) (fromInteger (min p (toInteger maxScale))) d
  | p < toInteger (negate maxIntegerDigits) - 1 = Right (decZero 0)
  | otherwise =
      let left = fromInteger (negate p)
          Decimal c _ = scaleInternal rnd 0 (Decimal (dCoef d) (dScale d + left))
       in decChecked (Decimal (c * 10 ^ left) 0)

decRoundPlaces, decTruncatePlaces :: Integer -> Decimal -> Result Decimal
decRoundPlaces = places True
decTruncatePlaces = places False

decFloor :: Decimal -> Result Decimal
decFloor d = do
  i <- decTruncate 0 d
  if decIsNegative d && i /= d then decSub i (decFromInteger 1) else pure i

decCeil :: Decimal -> Result Decimal
decCeil d = do
  i <- decTruncate 0 d
  if not (decIsNegative d) && i /= d then decAdd i (decFromInteger 1) else pure i

decMinimumScale :: Decimal -> Int
decMinimumScale d@(Decimal c s)
  | c == 0 = 0
  | otherwise = go (reverse (decCoefficientDigits d)) s
  where
    go ('0' : r) k | k > 0 = go r (k - 1)
    go _ k = k

decConstrain :: Int -> Int -> Decimal -> Result Decimal
decConstrain p s d = do
  if p < 1 || p > maxPrecision || s < negate maxPrecision || s > maxPrecision then Left (sqlError "22023" "invalid numeric precision or scale") else pure ()
  -- round to scale s (a negative s rounds left of the point), then require |value × 10^s| < 10^p
  -- (decimal.md §2; PostgreSQL apply_typmod)
  r <- decChecked (decRoundInternal s d)
  let u = if s >= 0 then abs (dCoef r) else abs (dCoef r) `div` (10 ^ negate s)
  if u >= 10 ^ p then Left (overflow "numeric field overflow") else pure r

decToIntegerRounded :: Decimal -> Result Integer
decToIntegerRounded d = dCoef <$> decRescale 0 d

decToIntegerExact :: Decimal -> Result Integer
decToIntegerExact d = do
  i <- decTruncate 0 d
  if i /= d then Left overflowErr else pure (dCoef i)

-- | Logical base-10^4 groups for the shared decimal_work cost (cost.md §3 "decimal_work").
decGroupsAtScale :: Int -> Decimal -> Integer
decGroupsAtScale aligned d = max 1 ((toInteger (decPrecision d) + toInteger aligned - toInteger (dScale d) + 3) `div` 4)

decSqrtAtScale :: Int -> Decimal -> Result Decimal
decSqrtAtScale rs d
  | decIsNegative d = Left (sqlError "2201F" "cannot take square root of a negative number")
  | decIsZero d = Right (Decimal 0 (max rs 0))
  | otherwise =
      let guard0 = max rs 0 + 1
          guardScale = if 2 * guard0 < dScale d then (dScale d + 1) `div` 2 + 1 else guard0
          magnitude = dCoef d * 10 ^ (2 * guardScale - dScale d)
          root = isqrt magnitude
       in Right (decRoundInternal rs (Decimal root guardScale))

-- | Floor integer square root (Newton), matching the limb loop's fixpoint.
isqrt :: Integer -> Integer
isqrt n
  | n < 2 = n
  | otherwise = go (10 ^ ((digitCount n + 1) `div` 2))
  where
    go r = let r' = (r + n `div` r) `div` 2 in if r' >= r then r else go r'

decFromDoubleExact :: Double -> Result Decimal
decFromDoubleExact v
  | isNaN v || isInfinite v = Left overflowErr
  | otherwise =
      let bits = castDoubleToWord64 v
          expBits = fromIntegral ((bits `shiftR` 52) .&. 2047) :: Int
          sig0 = toInteger (bits .&. ((2 ^ (52 :: Int)) - 1))
          (sig, ex) = if expBits /= 0 then (sig0 + 2 ^ (52 :: Int), expBits - 1023 - 52) else (sig0, -1074)
          neg = bits >= 2 ^ (63 :: Int)
       in if sig == 0
            then Right (decZero 0)
            else
              let (s', e') = normalize sig ex
                  c = if e' < 0 then s' * 5 ^ negate e' else s' * 2 ^ e'
               in decChecked (Decimal (if neg then negate c else c) (max 0 (negate e')))
  where
    normalize s e
      | e < 0 && even s = normalize (s `div` 2) (e + 1)
      | otherwise = (s, e)

_unusedI64 :: Int64
_unusedI64 = 0
