-- | Order-preserving key encoding (spec/design/encoding.md) and the single-value codec
-- (spec/fileformat/format.md "Value codec"). Both are byte contracts shared by every core.
module Jed.Encoding
  ( encodeKey
  , collateKey
  , encodeKeySlot
  , encodeOrderedSlot
  , encodeValue
  , encodeBody
  , decodeValue
  , decodeBody
  , decodeStoredPath
  , fixedWidth
  , valueWidth
  , terminated
  , Reader
  , runReader
  , rU8
  , rU16
  , rUnsigned
  , rSigned
  , rRaw
  , rRemaining
  , rEnd
  , beUnsigned
  , beSigned
  , putUnsigned
  , putSigned
  , corrupt
  , jsonbBody
  , decodeJsonbBody
  ) where

import Control.Monad (forM, replicateM, unless, when)
import Data.Bits (complement, shiftL, shiftR, testBit, xor, (.&.), (.|.))
import qualified Data.ByteString as B
import qualified Data.ByteString.Builder as BB
import qualified Data.ByteString.Lazy as BL
import Data.Char (digitToInt)
import Data.Int (Int64)
import Data.Word (Word32, Word64, Word8)
import GHC.Float (castDoubleToWord64, castFloatToWord32, castWord32ToFloat, castWord64ToDouble, double2Float, float2Double)
import Jed.Collation (collatorFor)
import Jed.Compare (rangeCreate)
import Jed.Decimal
import Jed.Error
import Jed.JsonTypes
import Jed.JsonPath (parseStoredPath)
import Jed.Types
import Jed.Utf8 (decode, encode, utf8Length, valid)
import Jed.Value

corrupt :: String -> SqlError
corrupt = sqlError "XX001"

build :: BB.Builder -> B.ByteString
build = BL.toStrict . BB.toLazyByteString

putUnsigned :: Integer -> Int -> BB.Builder
putUnsigned v w = mconcat [BB.word8 (fromInteger ((v `shiftR` (8 * i)) .&. 255)) | i <- [w - 1, w - 2 .. 0]]

-- | int-be-signflip at width w bytes.
putSigned :: Integer -> Int -> BB.Builder
putSigned v w = putUnsigned ((v + 2 ^ (8 * w - 1)) `mod` 2 ^ (8 * w)) w

beUnsigned :: B.ByteString -> Integer
beUnsigned bs
  | B.length bs <= 8 = toInteger (B.foldl' (\a b -> a `shiftL` 8 .|. fromIntegral b) (0 :: Word64) bs)
  | otherwise = B.foldl' (\a b -> a * 256 + fromIntegral b) 0 bs

beSigned :: B.ByteString -> Integer
beSigned b = beUnsigned b - 2 ^ (8 * B.length b - 1)

-- | A value's width by its type's registered class (host-types.md §2.5: a value keeps its registered
-- class's memory and compare charges whatever use it came from); 'fixedWidth' otherwise.
valueWidth :: SqlType -> Int
valueWidth t = case tHost t of
  Just h | tKind t == KHost -> hostClassWidth (hiClass h)
  _ -> fixedWidth t

fixedWidth :: SqlType -> Int
fixedWidth t = case tKind t of
  KHost -> maybe 0 hostClassWidth (hostUseClass t)
  KBool -> 1
  KI16 -> 2
  KI32 -> 4
  KF32 -> 4
  KDate -> 4
  KI64 -> 8
  KF64 -> 8
  KTimestamp -> 8
  KTimestamptz -> 8
  KTime -> 8
  KUuid -> 16
  KInterval -> 16
  KDecimal -> if tPrecision t < 0 || tPrecision t > 38 then 0 else if tPrecision t <= 4 then 2 else if tPrecision t <= 9 then 4 else if tPrecision t <= 18 then 8 else 16
  _ -> 0

-- | text/bytea-terminated-escape: each 0x00 becomes 0x00 0xFF, then 0x00 0x01.
terminated :: B.ByteString -> BB.Builder
terminated bs = B.foldr (\b acc -> if b == 0 then BB.word8 0 <> BB.word8 255 <> acc else BB.word8 b <> acc) mempty bs <> BB.word8 0 <> BB.word8 1

-- | A key value under its column's collation: a non-C collated text becomes its UCA sort key
-- (encoding.md §2.12); anything else is unchanged.
collateKey :: String -> Value -> Result Value
collateKey coll v = case (vDatum v, collatorFor coll) of
  (DText _, Just key) -> (\k -> v {vDatum = DRawKey k}) <$> key (cmpText v)
  (DArray a, Just _) -> (\es -> v {vDatum = DArray a {arrElems = es}}) <$> mapM (\e -> if isNull e then Right e else collateKey coll e) (arrElems a)
  _ -> Right v

-- | The bare order-preserving key of a non-NULL value (23502 for NULL).
encodeKey :: Value -> Result B.ByteString
encodeKey v = build <$> keyB v

keyB :: Value -> Result BB.Builder
keyB v = case vDatum v of
  DNull -> Left (sqlError "23502" "NULL storage key")
  DJsonb j -> Right (jsonKey j True)
  DRange r
    | rgEmpty r -> Right (BB.word8 0)
    | otherwise -> do
        lo <- case rgLower r of
          Nothing -> Right (BB.word8 0)
          Just l -> do
            k <- keyB l
            Right (BB.word8 1 <> k <> BB.word8 (if rgLowerInc r then 0 else 1))
        hi <- case rgUpper r of
          Nothing -> Right (BB.word8 2)
          Just u -> do
            k <- keyB u
            Right (BB.word8 1 <> k <> BB.word8 (if rgUpperInc r then 1 else 0))
        Right (BB.word8 1 <> lo <> hi)
  DRow fs -> mconcat <$> mapM (\f -> BB.byteString <$> encodeKeySlot f True False) fs
  DArray a -> do
    es <- forM (arrElems a) $ \e -> if isNull e then Right (BB.word8 2) else (BB.word8 1 <>) <$> keyB e
    Right (mconcat es <> BB.word8 0 <> BB.word8 (fromIntegral (length (arrDims a))) <> mconcat [putUnsigned (toInteger d) 4 <> putSigned (toInteger l) 4 | (d, l) <- zip (arrDims a) (arrLower a)])
  DInt n -> Right (putSigned (toInteger n) (fixedWidth (vType v)))
  DBool b -> Right (BB.word8 (if b then 1 else 0))
  DUuid h l -> Right (BB.word64BE h <> BB.word64BE l)
  -- enum-sortkey-terminated (encoding.md §2.17)
  DEnum _ k -> Right (BB.string8 k <> BB.word8 0)
  DDate d -> Right (putSigned (toInteger d) 4)
  DTs u -> Right (putSigned (toInteger u) 8)
  DInterval i -> Right (putSigned (intervalSpan i) 16)
  DText _ -> Right (terminated (encode (cmpText v)))
  DRawKey b -> Right (BB.byteString b)
  DBytes b | fixedWidth (vType v) > 0 -> Right (BB.byteString b)
  DBytes b -> Right (terminated (hostKeyBody (vType v) b))
  DFloat f
    | tKind (vType v) == KF32 ->
        let bits = if isNaN f then 0x7FC00000 else toInteger (castFloatToWord32 (double2Float (canonF f)))
         in Right (putUnsigned (if testBit bits 31 then complement32 bits else bits `xor` 0x80000000) 4)
    | otherwise ->
        let bits = toInteger (castDoubleToWord64 (canonF f))
         in Right (putUnsigned (if testBit bits 63 then complement64 bits else bits `xor` 0x8000000000000000) 8)
  DDec d -> Right (decimalKey d)
  _ -> Left (featureNotSupported ("key codec unavailable for " ++ typeName (vType v)))
  where
    complement32 x = x `xor` 0xffffffff
    complement64 x = x `xor` 0xffffffffffffffff
    canonF f
      | f == 0 = 0
      | isNaN f = castWord64ToDouble 0x7FF8000000000000 -- the positive quiet NaN (encoding.md §2.8)
      | otherwise = f

decimalKey :: Decimal -> BB.Builder
decimalKey d
  | decIsZero d = BB.word8 4
  | otherwise =
      let digits0 = decCoefficientDigits d
          point = length digits0 - dScale d
          digits1 = reverse (dropWhile (== '0') (reverse digits0))
          digits2 = if odd point then '0' : digits1 else digits1
          digits3 = if odd (length digits2) then digits2 ++ "0" else digits2
          body =
            build (putSigned (toInteger ((point + 1) `div` 2)) 4)
              <> B.pack [fromIntegral (digitToInt a * 10 + digitToInt b + 1) | (a, b) <- pairs digits3]
              <> B.singleton 0
          neg = decIsNegative d
          body' = if neg then B.map complement body else body
       in BB.word8 (if neg then 3 else 5) <> BB.byteString body'
  where
    pairs (a : b : r) = (a, b) : pairs r
    pairs _ = []

-- | A nullable key slot: presence tag 0x00 present / 0x01 NULL, whole slot inverted for DESC.
encodeKeySlot :: Value -> Bool -> Bool -> Result B.ByteString
encodeKeySlot v nullable descending = do
  raw <-
    if nullable
      then if isNull v then Right (B.singleton 1) else B.cons 0 <$> encodeKey v
      else encodeKey v
  pure (if descending then B.map complement raw else raw)

-- | The four ordered index slots (encoding.md §2.16).
encodeOrderedSlot :: Value -> Bool -> Bool -> Result B.ByteString
encodeOrderedSlot v desc nullsFirst
  | isNull v = Right (B.singleton (case (desc, nullsFirst) of (False, False) -> 1; (False, True) -> 0; (True, True) -> 0xFE; (True, False) -> 0xFF))
  | otherwise = do
      body <- encodeKey v
      let tag = case (desc, nullsFirst) of (False, False) -> 0; (False, True) -> 1; (True, True) -> 0xFF; (True, False) -> 0xFE
      pure (B.cons tag (if desc then B.map complement body else body))

jsonKey :: Json -> Bool -> BB.Builder
jsonKey j root
  | root, JArray [] <- j = BB.word8 0
  | otherwise =
      let rank = case j of
            JNull -> 1
            JString _ -> 2
            JNumber _ -> 3
            JBool b -> if b then 5 else 4
            JArray _ -> 6
            JObject _ -> 7
       in BB.word8 rank <> case j of
            JString s -> terminated (encode s)
            JNumber d -> decimalKey d
            JArray xs -> putUnsigned (toInteger (length xs)) 4 <> mconcat [jsonKey x False | x <- xs]
            JObject ms -> putUnsigned (toInteger (length ms)) 4 <> mconcat [terminated (encode k) <> jsonKey x False | (k, x) <- ms]
            _ -> mempty

-- Value codec -------------------------------------------------------------------------------------

encodeValue :: Value -> Result B.ByteString
encodeValue v
  | isNull v = Right (B.singleton 1)
  | otherwise = B.cons 0 <$> encodeBody v

sized :: B.ByteString -> Result BB.Builder
sized b
  | B.length b > 65535 = Left (featureNotSupported "encoded length exceeds u16")
  | otherwise = Right (BB.word16BE (fromIntegral (B.length b)) <> BB.byteString b)

encodeBody :: Value -> Result B.ByteString
encodeBody v = build <$> bodyB v

bodyB :: Value -> Result BB.Builder
bodyB v = case vDatum v of
  DJsonpath p -> sized (encode (jpCanonical p))
  DJson s -> sized (encode s)
  DJsonb j -> Right (jsonbBody j)
  DRange r -> do
    let flags
          | rgEmpty r = 1
          | otherwise = (if isNothingV (rgLower r) then 2 else 0) .|. (if isNothingV (rgUpper r) then 4 else 0) .|. (if rgLowerInc r then 8 else 0) .|. (if rgUpperInc r then 16 else 0) :: Word8
    lo <- if rgEmpty r then Right mempty else maybe (Right mempty) bodyB (rgLower r)
    hi <- if rgEmpty r then Right mempty else maybe (Right mempty) bodyB (rgUpper r)
    Right (BB.word8 flags <> lo <> hi)
  DRow fs -> do
    let bitmap = bitmapOf (map isNull fs)
    bs <- mapM bodyB [f | f <- fs, not (isNull f)]
    Right (BB.byteString bitmap <> mconcat bs)
  DArray a -> do
    let hasNull = any isNull (arrElems a)
        dimsB = mconcat [putUnsigned (toInteger d) 4 <> putUnsigned (toInteger l `mod` 2 ^ (32 :: Int)) 4 | (d, l) <- zip (arrDims a) (arrLower a)]
        bitmap = if hasNull then BB.byteString (bitmapOf (map isNull (arrElems a))) else mempty
    bs <- mapM bodyB [e | e <- arrElems a, not (isNull e)]
    Right (BB.word8 (fromIntegral (length (arrDims a))) <> BB.word8 (if hasNull then 1 else 0) <> dimsB <> bitmap <> mconcat bs)
  DInt n -> Right (putSigned (toInteger n) (fixedWidth (vType v)))
  DBool b -> Right (BB.word8 (if b then 1 else 0))
  DUuid h l -> Right (BB.word64BE h <> BB.word64BE l)
  DEnum _ k -> Right (BB.word8 (fromIntegral (length k)) <> BB.string8 k)
  DDate d -> Right (putSigned (toInteger d) 4)
  DTs u -> Right (putSigned (toInteger u) 8)
  DInterval (Interval m d u) -> Right (putUnsigned (toInteger m `mod` 2 ^ (32 :: Int)) 4 <> putUnsigned (toInteger d `mod` 2 ^ (32 :: Int)) 4 <> putUnsigned (toInteger u `mod` 2 ^ (64 :: Int)) 8)
  DText s -> sized (encode s)
  DBytes b | fixedWidth (vType v) > 0 -> Right (BB.byteString b) -- a bytes(n) host body (host-types.md §8)
  DBytes b -> sized b
  DFloat f
    | tKind (vType v) == KF32 -> Right (BB.word32BE (castFloatToWord32 (double2Float f)))
    | otherwise -> Right (BB.word64BE (castDoubleToWord64 f))
  DDec d -> Right (decimalBody d)
  DNull -> Left (featureNotSupported "NULL has no body")

isNothingV :: Maybe a -> Bool
isNothingV = maybe True (const False)

decimalBody :: Decimal -> BB.Builder
decimalBody d =
  let digits = decCoefficientDigits d
      count = if decIsZero d then 0 else (length digits + 3) `div` 4
      groupAt i =
        let end = length digits - (count - i - 1) * 4
            start = max 0 (end - 4)
         in read (take (end - start) (drop start digits)) :: Int
   in BB.word8 (if decIsNegative d then 1 else 0) <> BB.word16BE (fromIntegral (dScale d)) <> BB.word16BE (fromIntegral count) <> mconcat [BB.word16BE (fromIntegral (groupAt i)) | i <- [0 .. count - 1]]

bitmapOf :: [Bool] -> B.ByteString
bitmapOf flags =
  B.pack
    [ foldl (\acc (j, f) -> if f then acc .|. (0x80 `shiftR` j) else acc) 0 (zip [0 ..] grp)
    | grp <- chunks8 flags
    ]
  where
    chunks8 [] = []
    chunks8 xs = take 8 xs : chunks8 (drop 8 xs)

jsonbBody :: Json -> BB.Builder
jsonbBody = \case
  JNull -> BB.word8 0
  JBool b -> BB.word8 (if b then 2 else 1)
  JNumber d -> BB.word8 3 <> decimalBody d
  JString s -> let t = encode s in BB.word8 4 <> varint (B.length t) <> BB.byteString t
  JArray xs -> BB.word8 6 <> varint (length xs) <> mconcat (map jsonbBody xs)
  JObject ms -> BB.word8 7 <> varint (length ms) <> mconcat [jsonbBody (JString k) <> jsonbBody x | (k, x) <- ms]
  where
    varint n
      | n >= 128 = BB.word8 (fromIntegral ((n .&. 127) .|. 128)) <> varint (n `shiftR` 7)
      | otherwise = BB.word8 (fromIntegral n)

-- Reader ---------------------------------------------------------------------------------------------

newtype Reader a = Reader {unReader :: B.ByteString -> Int -> Result (a, Int)}

instance Functor Reader where
  fmap f (Reader g) = Reader $ \b i -> fmap (\(a, j) -> (f a, j)) (g b i)

instance Applicative Reader where
  pure a = Reader $ \_ i -> Right (a, i)
  Reader f <*> Reader g = Reader $ \b i -> case f b i of
    Left e -> Left e
    Right (h, j) -> fmap (\(a, k) -> (h a, k)) (g b j)

instance Monad Reader where
  Reader g >>= k = Reader $ \b i -> case g b i of
    Left e -> Left e
    Right (a, j) -> unReader (k a) b j

runReader :: Reader a -> B.ByteString -> Result a
runReader r b = fst <$> unReader r b 0

failR :: SqlError -> Reader a
failR e = Reader $ \_ _ -> Left e

need :: Int -> Reader ()
need n = Reader $ \b i -> if n < 0 || i + n > B.length b then Left (corrupt "truncated value bytes") else Right ((), i)

rU8 :: Reader Int
rU8 = need 1 >> Reader (\b i -> Right (fromIntegral (B.index b i), i + 1))

rU16 :: Reader Int
rU16 = fromInteger <$> rUnsigned 2

rUnsigned :: Int -> Reader Integer
rUnsigned w = need w >> Reader (\b i -> Right (beUnsigned (B.take w (B.drop i b)), i + w))

rSigned :: Int -> Reader Integer
rSigned w = (\u -> u - 2 ^ (8 * w - 1)) <$> rUnsigned w

rRaw :: Int -> Reader B.ByteString
rRaw n = need n >> Reader (\b i -> Right (B.take n (B.drop i b), i + n))

rRemaining :: Reader Int
rRemaining = Reader $ \b i -> Right (B.length b - i, i)

rEnd :: Reader ()
rEnd = do
  r <- rRemaining
  when (r /= 0) (failR (corrupt "trailing value bytes"))

decodeValue :: SqlType -> Reader Value
decodeValue t = do
  tag <- rU8
  case tag of
    1 -> pure (nullOf t)
    0 -> decodeBody t
    _ -> failR (corrupt "invalid single-value presence tag")

liftR :: Result a -> Reader a
liftR = either failR pure

decodeStoredPath :: SqlType -> B.ByteString -> Result Value
decodeStoredPath t bs
  | not (valid bs) = Left (corrupt "invalid UTF-8 in stored jsonpath")
  | otherwise = case parseStoredPath (decode bs) of
      Left _ -> Left (corrupt "invalid stored jsonpath")
      Right path -> Right (Value t (DJsonpath path))

decodeBody :: SqlType -> Reader Value
decodeBody t = case tKind t of
  -- a host body by its class (host-types.md §8)
  KHost -> case maybe HcVarbytes id (hostUseClass t) of
    HcVarbytes -> Value t . DBytes <$> (rU16 >>= rRaw)
    HcBytes n -> Value t . DBytes <$> rRaw n
    HcBool -> do
      b <- rU8
      when (b > 1) (failR (corrupt "invalid boolean"))
      pure (Value t (DBool (b /= 0)))
    c -> do
      n <- rSigned (hostClassWidth c)
      when (maybe False (\h -> not (hiStoredInteger h n)) (hostInfo t)) (failR (corrupt "invalid host lane"))
      pure (Value t (DInt (fromInteger n)))
  k | k `elem` [KI16, KI32, KI64] -> do
    n <- rSigned (fixedWidth t)
    pure (Value t (DInt (fromInteger n)))
  KBool -> do
    b <- rU8
    when (b > 1) (failR (corrupt "invalid boolean"))
    pure (Value t (DBool (b /= 0)))
  k | k == KText || k == KBpchar -> do
    bs <- rU16 >>= rRaw
    unless (valid bs) (failR (corrupt "invalid UTF-8 text"))
    pure (Value t (DText (decode bs)))
  KBytea -> Value t . DBytes <$> (rU16 >>= rRaw)
  KUuid -> do
    h <- rUnsigned 8
    l <- rUnsigned 8
    pure (Value t (DUuid (fromInteger h) (fromInteger l)))
  KEnum -> do
    k <- rU8 >>= rRaw
    let key = map (toEnum . fromIntegral) (B.unpack k)
    case [l | (l, sk) <- tLabels t, sk == key] of
      (l : _) -> pure (Value t (DEnum l key))
      [] -> failR (corrupt "enum value names no label of its type")
  KDate -> Value t . DDate . fromInteger <$> rSigned 4
  KTimestamp -> Value t . DTs . fromInteger <$> rSigned 8
  KTimestamptz -> Value t . DTs . fromInteger <$> rSigned 8
  KTime -> do
    u <- rSigned 8
    if u < 0 || u > 86400000000 then failR (corrupt "time value out of range") else pure (Value t (DTs (fromInteger u)))
  KInterval -> do
    m <- rUnsigned 4
    d <- rUnsigned 4
    u <- rUnsigned 8
    pure (Value t (DInterval (Interval (fromInteger (s32 m)) (fromInteger (s32 d)) (fromInteger (s64 u)))))
  KF32 -> Value t . DFloat . float2Double . castWord32ToFloat . fromInteger <$> rUnsigned 4
  KF64 -> Value t . DFloat . castWord64ToDouble . fromInteger <$> rUnsigned 8
  KJson -> do
    bs <- rU16 >>= rRaw
    pure (Value t (DJson (decode bs)))
  KJsonpath -> rU16 >>= rRaw >>= either failR pure . decodeStoredPath t
  KJsonb -> Value t . DJsonb <$> decodeJsonbBody 0
  KDecimal -> do
    flags <- rU8
    scale <- rU16
    count <- rU16
    rem' <- rRemaining
    when (flags > 1 || scale > maxScale || count > rem' `div` 2) (failR (corrupt "invalid decimal header"))
    groups <- replicateM count rU16
    when (any (> 9999) groups || (count > 0 && head groups == 0)) (failR (corrupt "noncanonical decimal group"))
    when (count == 0 && flags /= 0) (failR (corrupt "negative decimal zero"))
    let coef = foldl (\a g -> a * 10000 + toInteger g) 0 groups
        signed = if flags == 1 then negate coef else coef
    pure (Value t (DDec (Decimal signed scale)))
  KRange -> do
    flags <- rU8
    when (flags > 31 || ((flags .&. 1) /= 0 && flags /= 1) || (flags .&. 10) == 10 || (flags .&. 20) == 20) (failR (corrupt "invalid range flags"))
    let et = maybe tUnknown id (tElement t)
    if flags == 1
      then pure (Value t (DRange (SqlRange True Nothing Nothing False False)))
      else do
        lo <- if flags .&. 2 == 0 then Just <$> decodeBody et else pure Nothing
        hi <- if flags .&. 4 == 0 then Just <$> decodeBody et else pure Nothing
        r <- liftR (rangeCreate et lo hi (flags .&. 8 /= 0) (flags .&. 16 /= 0))
        pure (Value t (DRange r))
  k | k == KComposite || k == KRecord -> do
    let n = length (tFields t)
    bm <- rRaw ((n + 7) `div` 8)
    fs <- forM (zip [0 ..] (tFields t)) $ \(i, f) ->
      if testBit (B.index bm (i `div` 8)) (7 - i `mod` 8) then pure (nullOf (fieldType f)) else decodeBody (fieldType f)
    pure (Value t (DRow fs))
  KArray -> do
    nd <- rU8
    flags <- rU8
    when (flags > 1 || (nd == 0 && flags /= 0)) (failR (corrupt "invalid array header"))
    dims <- replicateM nd $ do
      len <- rUnsigned 4
      lb <- rUnsigned 4
      pure (fromInteger len, fromInteger (s32 lb))
    let count = if nd == 0 then 0 else product (map fst dims)
        et = maybe tUnknown id (tElement t)
    bm <- if flags == 1 then Just <$> rRaw ((count + 7) `div` 8) else pure Nothing
    es <- forM [0 .. count - 1] $ \i -> case bm of
      Just b | testBit (B.index b (i `div` 8)) (7 - i `mod` 8) -> pure (nullOf et)
      _ -> decodeBody et
    pure (Value t (DArray (SqlArr (map fst dims) (map snd dims) es)))
  _ -> failR (featureNotSupported ("value decoder unavailable for " ++ typeName t))
  where
    s32 x = if x >= 2 ^ (31 :: Int) then x - 2 ^ (32 :: Int) else x
    s64 x = if x >= 2 ^ (63 :: Int) then x - 2 ^ (64 :: Int) else x

decodeJsonbBody :: Int -> Reader Json
decodeJsonbBody depth = do
  tag <- rU8
  when ((tag == 6 || tag == 7) && depth >= 256) (failR (corrupt "jsonb nesting depth exceeds the maximum of 256"))
  case tag of
    0 -> pure JNull
    1 -> pure (JBool False)
    2 -> pure (JBool True)
    3 -> do
      v <- decodeBody tDecimal
      pure (JNumber (decOf v))
    4 -> do
      n <- varint
      JString . decode <$> rRaw n
    6 -> do
      n <- varint
      JArray <$> replicateM n (decodeJsonbBody (depth + 1))
    7 -> do
      n <- varint
      ms <- replicateM n $ do
        k <- decodeJsonbBody (depth + 1)
        case k of
          JString s -> do
            x <- decodeJsonbBody (depth + 1)
            pure (s, x)
          _ -> failR (corrupt "invalid jsonb key")
      pure (JObject ms)
    _ -> failR (corrupt "reserved jsonb tag")
  where
    varint = go 0 0
      where
        go v shift = do
          b <- rU8
          let v' = v .|. ((b .&. 127) `shiftL` shift)
          if b .&. 128 == 0 then pure v' else if shift >= 28 then failR (corrupt "oversized jsonb varint") else go v' (shift + 7)

_unused :: (Word64, Int64, Int)
_unused = (0, 0, utf8Length "")
