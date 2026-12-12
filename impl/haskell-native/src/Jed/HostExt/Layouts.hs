-- | The `layouts` test extension (spec/design/host-types.md §11.1): one host type of each layout
-- class, so the corpus exercises every class's bytes, keys and plans. Written only against the host
-- registry, as a host would write it. Component `jed.example/layouts`.
module Jed.HostExt.Layouts
  ( layoutsRegistry
  ) where

import qualified Data.ByteString as B
import Data.Bits (xor)
import Data.Word (Word8)
import Data.Char (isDigit, isHexDigit, digitToInt, intToDigit)
import Jed.Decimal (decFromInteger)
import Jed.Host
import Jed.Error (SqlError (..))
import Jed.Temporal (dayMicros, parseTime, renderTime)
import Jed.JsonTypes (Json (..))
import Jed.JsonPath (renderPath)
import qualified Jed.Utf8 as U
import Jed.Types
import Jed.Value

component :: String
component = "jed.example/layouts"

info :: HostClass -> (String -> Either (String, String) HostLane) -> (HostLane -> String) -> HostInfo
info cls input output = HostInfo cls 'U' False 0 component 0 input output Nothing [] Nothing (const True) Nothing

-- Text forms ---------------------------------------------------------------------------------------

bad :: String -> String -> Either (String, String) a
bad name text = Left ("22P02", "invalid input syntax for type " ++ name ++ ": \"" ++ text ++ "\"")

-- | `#` then an optional `-` and one or more ASCII digits, read as an i64.
ordIn :: String -> String -> Either (String, String) HostLane
ordIn name text = case text of
  ('#' : rest) ->
    let (neg, ds) = case rest of
          ('-' : xs) -> (True, xs)
          xs -> (False, xs)
     in if null ds || not (all isDigit ds)
          then bad name text
          else
            let n = (if neg then negate else id) (foldl (\a c -> a * 10 + toInteger (digitToInt c)) 0 ds)
             in if n < -9223372036854775808 || n > 9223372036854775807 then bad name text else Right (LInt n)
  _ -> bad name text

ordOut :: HostLane -> String
ordOut l = case l of
  LInt n -> '#' : show n
  _ -> ""

-- | Exactly 2n hex digits, either case.
hexIn :: String -> Int -> String -> Either (String, String) HostLane
hexIn name n text
  | length text /= 2 * n || not (all isHexDigit text) = bad name text
  | otherwise = Right (LBytes (B.pack (pairs text)))
  where
    pairs (a : b : r) = fromIntegral (digitToInt a * 16 + digitToInt b) : pairs r
    pairs _ = []

hexOut :: HostLane -> String
hexOut l = case l of
  LBytes b -> concat [[intToDigit (fromIntegral w `div` 16), intToDigit (fromIntegral w `mod` 16)] | w <- B.unpack b]
  _ -> ""

flagIn :: String -> Either (String, String) HostLane
flagIn text = case text of
  "yes" -> Right (LBool True)
  "no" -> Right (LBool False)
  _ -> bad "flag" text

flagOut :: HostLane -> String
flagOut l = case l of
  LBool True -> "yes"
  LBool False -> "no"
  _ -> ""

-- | Any text, kept as written: the body is its UTF-8.
textIn :: String -> Either (String, String) HostLane
textIn = Right . LBytes . U.encode

textOut :: HostLane -> String
textOut l = case l of
  LBytes b -> U.decode b
  _ -> ""

-- | icase's key: the body with ASCII A-Z lowered (host-types.md §11.1).
icaseKey :: B.ByteString -> B.ByteString
icaseKey = B.map (\w -> if w >= 65 && w <= 90 then w + 32 else w)

-- Types --------------------------------------------------------------------------------------------

tTod :: SqlType
tTod = tHostType "tod" ((info HcInt64 input output) {hiStoredInteger = valid})
  where
    valid u = u >= 0 && u <= toInteger dayMicros
    input s = case parseTime s of
      Left e -> Left (errCode e, errMessage e)
      Right u -> Right (LInt (toInteger u))
    output (LInt u) = renderTime (fromInteger u)
    output _ = ""

tOrd16, tOrd32, tOrd64, tBand64, tHex3, tHex8, tHex16, tFlag, tLabel, tIcase, tOpaque :: SqlType
tOrd16 = tHostType "ord16" (info HcInt16 (ordIn "ord16") ordOut)
tOrd32 = tHostType "ord32" (info HcInt32 (ordIn "ord32") ordOut)
tOrd64 = tHostType "ord64" (info HcInt64 (ordIn "ord64") ordOut)
tBand64 = tHostType "band64" (info HcInt64 (ordIn "band64") ordOut)
tHex3 = tHostType "hex3" (info (HcBytes 3) (hexIn "hex3" 3) hexOut)
tHex8 = tHostType "hex8" (info (HcBytes 8) (hexIn "hex8" 8) hexOut)
tHex16 = tHostType "hex16" (info (HcBytes 16) (hexIn "hex16" 16) hexOut)
tFlag = tHostType "flag" (info HcBool flagIn flagOut)
tLabel = tHostType "label" ((info HcVarbytes textIn textOut) {hiCategory = 'S', hiImplicitTo = [("text", id)]})
tIcase = tHostType "icase" ((info HcVarbytes textIn textOut) {hiComparable = 1, hiKey = Just icaseKey})
tOpaque = tHostType "opaque" ((info HcVarbytes textIn textOut) {hiComparable = 2})

-- The typmod types (host-types.md §11.1) --------------------------------------------------------

tBounded, tStep64, tTag, tScaled :: SqlType
tBounded = tHostType "bounded" ((info HcVarbytes textIn textOut) {hiTypmod = Just (HostTypmod (oneMod "bounded" "length" 1 1000) parens boundedApply Nothing)})
tStep64 = tHostType "step64" ((info HcInt64 (ordIn "step64") ordOut) {hiTypmod = Just (HostTypmod (oneMod "step64" "step" 1 1000000) parens stepApply Nothing)})
tTag = tHostType "tag" ((info HcVarbytes tagIn textOut) {hiTypmod = Just (HostTypmod (oneMod "tag" "length" 1 255) parens tagApply (Just HcBytes))})
tScaled = tHostType "scaled" ((info HcInt64 (ordIn "scaled") ordOut) {hiTypmod = Just (HostTypmod (oneMod "scaled" "precision" 1 18) parens scaledApply (Just scaledClass))})

-- | One modifier in lo … hi, else the type's own 22023.
oneMod :: String -> String -> Integer -> Integer -> [Integer] -> Either (String, String) Int
oneMod name what lo hi mods = case mods of
  [n] | n >= lo && n <= hi -> Right (fromInteger n)
  _ -> Left ("22023", what ++ " for type " ++ name ++ " must be between " ++ show lo ++ " and " ++ show hi)

parens :: Int -> String
parens n = "(" ++ show n ++ ")"

-- | bounded(n): longer than n characters is cut when explicit, else 22001.
boundedApply :: HostLane -> Int -> Bool -> Either (String, String) HostLane
boundedApply l n explicit = case l of
  LBytes b
    | length cs <= n -> Right l
    | explicit -> Right (LBytes (U.encode (take n cs)))
    | otherwise -> Left ("22001", "value too long for type bounded(" ++ show n ++ ")")
    where
      cs = U.decode b
  _ -> Right l

-- | step64(n): rounded toward zero to a multiple of n, in every context.
stepApply :: HostLane -> Int -> Bool -> Either (String, String) HostLane
stepApply l n _ = case l of
  LInt v -> Right (LInt (v - v `rem` toInteger n))
  _ -> Right l

-- | tag: printable ASCII, kept as written.
tagIn :: String -> Either (String, String) HostLane
tagIn text
  | all (\c -> c >= ' ' && c <= '~') text = Right (LBytes (U.encode text))
  | otherwise = bad "tag" text

-- | tag(n): padded with spaces to n bytes; a longer value is cut when explicit or when the extra
-- bytes are spaces, else 22001 (as char(n)).
tagApply :: HostLane -> Int -> Bool -> Either (String, String) HostLane
tagApply l n explicit = case l of
  LBytes b
    | B.length b <= n -> Right (LBytes (b <> B.replicate (n - B.length b) 32))
    | explicit || B.all (== 32) (B.drop n b) -> Right (LBytes (B.take n b))
    | otherwise -> Left ("22001", "value too long for type tag(" ++ show n ++ ")")
  _ -> Right l

-- | scaled(p): 22003 when |v| ≥ 10^p, unchanged otherwise.
scaledApply :: HostLane -> Int -> Bool -> Either (String, String) HostLane
scaledApply l p _ = case l of
  LInt v
    | abs v >= 10 ^ p -> Left ("22003", "value out of range for type scaled(" ++ show p ++ ")")
  _ -> Right l

scaledClass :: Int -> HostClass
scaledClass p
  | p <= 4 = HcInt16
  | p <= 9 = HcInt32
  | otherwise = HcInt64

-- Functions ----------------------------------------------------------------------------------------

fn :: String -> [SqlType] -> SqlType -> ([Value] -> Either (String, String) Value) -> HostFunc
fn n as r k = HostFunc n as r 1 True k

intOfV :: Value -> Integer
intOfV v = case vDatum v of
  DInt n -> toInteger n
  _ -> 0

bytesOfV :: Value -> B.ByteString
bytesOfV v = case vDatum v of
  DBytes b -> b
  _ -> B.empty

boolOfV :: Value -> Bool
boolOfV v = case vDatum v of
  DBool b -> b
  _ -> False

-- | A kernel result built unchecked: the engine applies the class checks (host-types.md §2.1).
floatOfV :: Value -> Double
floatOfV v = case vDatum v of
  DFloat d -> d
  _ -> 0

up, down :: Word8 -> Word8
up w = if w >= 97 && w <= 122 then w - 32 else w
down w = if w >= 65 && w <= 90 then w + 32 else w

asInt :: SqlType -> Integer -> Value
asInt t n = Value t (DInt (fromInteger n))

one :: (Value -> Either (String, String) Value) -> [Value] -> Either (String, String) Value
one f [a] = f a
one _ _ = Left ("XX000", "arity")

two :: (Value -> Value -> Either (String, String) Value) -> [Value] -> Either (String, String) Value
two f [a, b] = f a b
two _ _ = Left ("XX000", "arity")

-- | An integer the kernel builds for a narrow class: out of the class range, the engine's 22003.
-- An i64 beyond the Int64 range cannot be a DInt, so it is checked here with the same answer.
intResult :: SqlType -> String -> Integer -> Either (String, String) Value
intResult t name n
  | n < -9223372036854775808 || n > 9223372036854775807 = Left ("22003", name ++ " out of range")
  | otherwise = Right (asInt t n)

functions :: [HostFunc]
functions =
  [ fn "ord16" [tI64] tOrd16 (one (\v -> narrow tOrd16 (intOfV v)))
  , fn "ord32" [tI64] tOrd32 (one (\v -> narrow tOrd32 (intOfV v)))
  , fn "ord64" [tI64] tOrd64 (one (\v -> Right (asInt tOrd64 (intOfV v))))
  , fn "ord_value" [tOrd16] tI64 (one (\v -> Right (Value tI64 (DInt (fromInteger (intOfV v))))))
  , fn "ord_value" [tOrd32] tI64 (one (\v -> Right (Value tI64 (DInt (fromInteger (intOfV v))))))
  , fn "ord_value" [tOrd64] tI64 (one (\v -> Right (Value tI64 (DInt (fromInteger (intOfV v))))))
  , fn "band64" [tI64] tBand64 (one (\v -> Right (asInt tBand64 (intOfV v))))
  , fn "band_has" [tBand64, tI64] tBool (two (\v q -> Right (Value tBool (DBool (intOfV v `div` 10 == intOfV q)))))
  , fn "ord_distance" [tOrd64, tOrd64] tI64 (two (\a b -> intResult tI64 "ord_distance" (abs (intOfV a - intOfV b))))
  , fn "ord_plus" [tOrd64, tOrd64] tOrd64 (two (\a b -> intResult tOrd64 "ord64" (intOfV a + intOfV b)))
  , fn "ord_minus" [tOrd64, tOrd64] tOrd64 (two (\a b -> intResult tOrd64 "ord64" (intOfV a - intOfV b)))
  , fn "ord_quot" [tOrd64, tOrd64] tOrd64 (two (\a b -> if intOfV b == 0 then Left ("22012", "division by zero")
        else intResult tOrd64 "ord64" (intOfV a `quot` intOfV b)))
  , fn "ord16_plus" [tOrd16, tOrd16] tOrd16 (two (\a b -> narrow tOrd16 (intOfV a + intOfV b)))
  , fn "ord_negate" [tOrd64] tOrd64 (one (\a -> intResult tOrd64 "ord64" (negate (intOfV a))))
  , fn "ord_magnitude" [tOrd64] tOrd64 (one (\a -> intResult tOrd64 "ord64" (abs (intOfV a))))
  , fn "ord_from_sum" [tI64, tI64] tOrd64 (two (\a b -> intResult tOrd64 "ord64" (intOfV a + intOfV b)))
  , fn "i64_plus" [tI64, tI64] tI64 (two (\a b -> intResult tI64 "i64" (intOfV a + intOfV b)))
  , fn "ord_plus_restated" [tOrd64, tOrd64] tOrd64 (two (\a b -> intResult tOrd64 "ord64" (intOfV a + intOfV b)))
  , fn "ord_neg" [tOrd64] tOrd64 (one (\a -> intResult tOrd64 "ord64" (negate (intOfV a))))
  , fn "hex_not" [tHex8] tHex8 (one (\v -> Right (Value tHex8 (DBytes (B.map (xor 255) (bytesOfV v))))))
  , fn "flag_is" [tFlag] tBool (one (\v -> Right (Value tBool (DBool (boolOfV v)))))
  , fn "flag_isnt" [tFlag] tBool (one (\v -> Right (Value tBool (DBool (not (boolOfV v))))))
  , fn "ord_add" [tOrd64, tI64] tOrd64 (two (\a b -> intResult tOrd64 "ord64" (intOfV a + intOfV b)))
  , fn "hex3" [tBytea] tHex3 (one (\v -> Right (Value tHex3 (DBytes (bytesOfV v)))))
  , fn "hex8" [tBytea] tHex8 (one (\v -> Right (Value tHex8 (DBytes (bytesOfV v)))))
  , fn "hex16" [tBytea] tHex16 (one (\v -> Right (Value tHex16 (DBytes (bytesOfV v)))))
  , fn "hex_bytes" [tHex3] tBytea (one (\v -> Right (Value tBytea (DBytes (bytesOfV v)))))
  , fn "hex_bytes" [tHex8] tBytea (one (\v -> Right (Value tBytea (DBytes (bytesOfV v)))))
  , fn "hex_bytes" [tHex16] tBytea (one (\v -> Right (Value tBytea (DBytes (bytesOfV v)))))
  , fn "flag" [tBool] tFlag (one (\v -> Right (Value tFlag (DBool (boolOfV v)))))
  , fn "flag_value" [tFlag] tBool (one (\v -> Right (Value tBool (DBool (boolOfV v)))))
  , -- an integer-class value of flag: the engine's 22000 (host-types.md §2.1)
    fn "flag_from_int" [tI64] tFlag (one (\v -> Right (Value tFlag (DInt (fromInteger (intOfV v))))))
  , fn "ord_from_bool" [tBool] tOrd64 (one (\v -> Right (Value tOrd64 (DBool (boolOfV v)))))
  , fn "json_size" [tJson] tI64 (one (\v -> Right (vI64 (case vDatum v of DJson t -> U.utf8Length t; _ -> 0))))
  , fn "jsonb_count" [tJsonb] tI64 (one (\v -> Right (vI64 (case vDatum v of DJsonb (JObject ms) -> length ms; DJsonb (JArray xs) -> length xs; _ -> 0))))
  , fn "path_size" [tJsonpath] tI64 (one (\v -> Right (vI64 (case vDatum v of DJsonpath p -> U.utf8Length (renderPath p); _ -> 0))))
  -- the lane kernels (host-types.md §11.1): observably single-row kernels (extensibility.md §4.2.1)
  , fn "lane_scale" [tI64, tI32] tI64 (two (\a b -> intResult tI64 "lane_scale" (intOfV a * intOfV b)))
  , fn "lane_ord" [tOrd16] tI16 (one (\v -> let n = negate (intOfV v) in if n > 32767 || n < -32768 then Left ("22003", "lane_ord out of range") else Right (Value tI16 (DInt (fromInteger n)))))
  , fn "lane_flip" [tHex8] tHex8 (one (\v -> Right (Value tHex8 (DBytes (B.reverse (bytesOfV v))))))
  , fn "lane_tag" [tLabel, tBool] tLabel (two (\a b -> Right (Value tLabel (DBytes (B.map (if boolOfV b then up else down) (bytesOfV a))))))
  , fn "lane_flag_not" [tFlag] tFlag (one (\v -> Right (Value tFlag (DBool (not (boolOfV v))))))
  , fn "lane_ratio" [tF32, tF64] tF64 (two (\a b -> let y = floatOfV b in if y == 0 then Left ("22012", "division by zero") else Right (Value tF64 (DFloat (floatOfV a / y)))))
  , fn "label_text" [tLabel] tText (one (\v -> Right (vText (U.decode (bytesOfV v)))))
  , fn "step64" [tI64] tStep64 (one (\v -> Right (asInt tStep64 (intOfV v))))
  , fn "step_value" [tStep64] tI64 (one (\v -> Right (Value tI64 (DInt (fromInteger (intOfV v))))))
  ]
  where
    -- an i64 the kernel passes through unchecked; a value wider than Int64 cannot arise from an i64
    vI64 = Value tI64 . DInt . fromIntegral
    narrow t n = Right (Value t (DInt (fromInteger n)))
    decimalOfInt = decFromInteger

casts :: [HostCast]
casts =
  [ HostCast tI64 tOrd64 (pick "ord64" [tI64]) CcAssignment
  , HostCast tI64 tBand64 (pick "band64" [tI64]) CcAssignment
  , HostCast tOrd64 tI64 (pick "ord_value" [tOrd64]) CcExplicit
  , HostCast tBool tFlag (pick "flag" [tBool]) CcAssignment
  , HostCast tFlag tBool (pick "flag_value" [tFlag]) CcExplicit
  , HostCast tLabel tText (pick "label_text" [tLabel]) CcImplicit
  , HostCast tI64 tStep64 (pick "step64" [tI64]) CcAssignment
  , HostCast tStep64 tI64 (pick "step_value" [tStep64]) CcExplicit
  ]

operators :: [HostOp]
operators = [HostOp "+" tOrd64 tI64 (pick "ord_add" [tOrd64, tI64])]
  ++ [HostOp sym tOrd64 tOrd64 (pick name [tOrd64, tOrd64]) |
      (sym, name) <- [("+", "ord_plus"), ("-", "ord_minus"), ("/", "ord_quot")]]
  ++ [HostOp "+" tOrd16 tOrd16 (pick "ord16_plus" [tOrd16, tOrd16])]
  ++ [HostOp sym tOrd64 tOrd64 (pick "ord_distance" [tOrd64, tOrd64]) | sym <- ["<->", "^"]]
  ++ [HostOp sym tBand64 tI64 (pick "band_has" [tBand64, tI64]) | sym <- ["~=", "~", "~~"]]

pick :: String -> [SqlType] -> HostFunc
pick n as = head [f | f <- functions, hfName f == n, hfArgs f == as]

-- | The six aggregates (host-types.md §11.1), registered after everything else.
aggregates :: [HostAgg]
aggregates =
  [ HostAgg "ord_sum" [tOrd64] tOrd64 tOrd64 Nothing (sumStep tOrd64 "ord64") Nothing 1
  , HostAgg "sum" [tOrd32] tOrd64 tOrd64 (Just (asInt tOrd64 0)) (sumStep tOrd64 "ord64") Nothing 1
  , HostAgg "lane_sumsq" [tI64] tI64 tI64 (Just (Value tI64 (DInt 0))) (\s [v] -> intResult tI64 "lane_sumsq" (intOfV s + intOfV v * intOfV v)) Nothing 1
  , HostAgg "hex_xor" [tHex8] tHex8 tHex8 Nothing (\s [v] -> Right (Value tHex8 (DBytes (B.pack (B.zipWith xor (bytesOfV s) (bytesOfV v)))))) Nothing 1
  , HostAgg "label_join" [tLabel] tLabel tText (Just (Value tLabel (DBytes B.empty))) joinStep (Just (\s -> Right (vText ("[" ++ U.decode (bytesOfV s) ++ "]")))) 1
  , HostAgg "sum_until_neg" [tI64] tI64 tI64 (Just (Value tI64 (DInt 0))) (\s [v] -> if intOfV v < 0 then Right (nullOf tI64) else intResult tI64 "sum_until_neg" (intOfV s + intOfV v)) Nothing 1
  ]
  where
    sumStep t name s vs = case vs of
      [v] -> intResult t name (intOfV s + intOfV v)
      _ -> Left ("XX000", "arity")
    joinStep s vs = case vs of
      [v] ->
        let cur = bytesOfV s
         in Right (Value tLabel (DBytes (if B.null cur then bytesOfV v else cur <> B.singleton 44 <> bytesOfV v)))
      _ -> Left ("XX000", "arity")

layoutsRegistry :: HostRegistry
layoutsRegistry =
  HostRegistry
    { hrTypes = [tTod, tOrd16, tOrd32, tOrd64, tBand64, tHex3, tHex8, tHex16, tFlag, tIcase, tOpaque, tLabel, tBounded, tStep64, tTag, tScaled]
    , hrFuncs = functions
    , hrCasts = casts
    , hrOps = operators
    , hrPrefixes = [("-", pick "ord_neg" [tOrd64]), ("~", pick "hex_not" [tHex8]),
                    ("~", pick "flag_isnt" [tFlag]), ("!!", pick "flag_is" [tFlag])]
    , hrGist = []
    , hrAggs = aggregates
    }
