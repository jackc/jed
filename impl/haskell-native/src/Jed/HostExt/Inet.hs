-- | The inet extension (host-types.md §11): PostgreSQL's `inet` and `cidr`, written only against the
-- host registry. Behavior tracks PostgreSQL 18's network.c, inet_net_pton.c and inet_cidr_ntop.c.
--
-- Body: family (0x04 / 0x06) ‖ network (the address masked to bits) ‖ bits ‖ address, so the bytes
-- sort in network_cmp order.
module Jed.HostExt.Inet
  ( inetRegistry
  ) where

import Data.Bits (complement, shiftL, shiftR, xor, (.&.), (.|.))
import qualified Data.ByteString as B
import Data.Char (isDigit, isHexDigit, digitToInt)
import Data.List (intercalate)
import Data.Word (Word8)
import Jed.Host
import Jed.Types
import Jed.Value
import Numeric (showHex)

-- An address: family (4 or 6), address bytes, mask bits.
data Addr = Addr {aFamily :: Int, aBytes :: [Word8], aBits :: Int}

maxBits :: Int -> Int
maxBits f = if f == 4 then 32 else 128

masked :: [Word8] -> Int -> [Word8]
masked bs bits = [b .&. maskByte i | (i, b) <- zip [0 ..] bs]
  where
    maskByte i
      | (i + 1) * 8 <= bits = 0xFF
      | i * 8 >= bits = 0
      | otherwise = complement (0xFF `shiftR` (bits - i * 8))

toBody :: Addr -> B.ByteString
toBody a = B.pack ([fromIntegral (aFamily a)] ++ masked (aBytes a) (aBits a) ++ [fromIntegral (aBits a)] ++ aBytes a)

fromBody :: B.ByteString -> Addr
fromBody b =
  let f = fromIntegral (B.head b)
      n = if f == 4 then 4 else 16
   in Addr f (B.unpack (B.take n (B.drop (2 + n) b))) (fromIntegral (B.index b (1 + n)))

-- Input -------------------------------------------------------------------------------------------

-- | inet_net_pton_ipv4 (inet): dotted decimal octets, an optional /bits; no /bits needs four octets.
pinetV4 :: String -> Maybe ([Word8], Int)
pinetV4 src = octets src []
  where
    octets s acc = case span isDigit s of
      ([], _) -> if null acc then Nothing else Nothing
      (ds, rest) -> do
        v <- num ds
        let acc' = acc ++ [fromIntegral v]
        if length acc' > 4 then Nothing else case rest of
          "" -> finish acc' (-1)
          ('/' : bs@(c : _)) | isDigit c -> do
            let (bd, more) = span isDigit bs
            if not (null more) then Nothing else do
              let bits = read bd :: Int
              if bits > 32 then Nothing else finish acc' bits
          ('.' : more) -> octets more acc'
          _ -> Nothing
    num ds = let v = foldl (\a c -> a * 10 + digitToInt c) 0 ds in if any (> 255) (scanl (\a c -> a * 10 + digitToInt c) 0 ds) then Nothing else Just v
    finish acc bits0 = do
      bits <- if bits0 == -1 then (if length acc == 4 then Just 32 else Nothing) else Just bits0
      if bits `div` 8 > length acc then Nothing else Just (take 4 (acc ++ repeat 0), bits)

-- | inet_cidr_pton_ipv4 (cidr): decimal octets or a 0x hex string, an optional /bits, the classful
-- default mask when none is given.
pcidrV4 :: String -> Maybe ([Word8], Int)
pcidrV4 src = case src of
  ('0' : x : h : _) | (x == 'x' || x == 'X') && isHexDigit h -> do
    let hs = drop 2 src
    if not (all isHexDigit hs) then Nothing else do
      let nyb = map digitToInt hs
          pairs (a : b : r) = fromIntegral (a * 16 + b) : pairs r
          pairs [a] = [fromIntegral (a * 16)]
          pairs [] = []
          bs = pairs nyb
      if length bs > 4 then Nothing else classful bs (-1)
  (c : _) | isDigit c -> dec src []
  _ -> Nothing
  where
    dec s acc = case span isDigit s of
      ([], _) -> Nothing
      (ds, rest) -> do
        if any (> 255) (scanl (\a c -> a * 10 + digitToInt c) 0 ds) then Nothing else do
          let acc' = acc ++ [fromIntegral (foldl (\a c -> a * 10 + digitToInt c) 0 ds)]
          if length acc' > 4 then Nothing else case rest of
            "" -> classful acc' (-1)
            ('/' : bs@(c : _)) | isDigit c -> do
              let (bd, more) = span isDigit bs
                  steps = scanl (\a ch -> a * 10 + digitToInt ch) 0 bd
              if any (> 32) steps || not (null more) then Nothing else classful acc' (last steps)
            ('.' : more@(c : _)) | isDigit c -> dec more acc'
            _ -> Nothing
    classful acc bits0 = do
      let first = head acc
          n = length acc
          bits1
            | bits0 /= -1 = bits0
            | otherwise =
                let b0
                      | first >= 240 = 32
                      | first >= 224 = 8
                      | first >= 192 = 24
                      | first >= 128 = 16
                      | otherwise = 8
                    b1 = max b0 (n * 8)
                 in if b1 == 8 && first == 224 then 4 else b1
      Just (take 4 (acc ++ repeat 0), bits1)

-- | inet_cidr_pton_ipv6: RFC 4291 text with :: and an embedded IPv4 tail, an optional /bits.
pv6 :: String -> Maybe ([Word8], Int)
pv6 src0 = do
  src <- case src0 of
    (':' : ':' : _) -> Just (drop 1 src0)
    (':' : _) -> Nothing
    _ -> Just src0
  go src src [] Nothing 0 0 False
  where
    -- go rest curtok words colonPos val digits sawHex
    go s curtok ws colonp val digits saw = case s of
      [] -> finish (if saw then ws ++ [val] else ws) colonp 128
      (ch : rest)
        | isHexDigit ch -> if digits + 1 > 4 then Nothing else go rest curtok ws colonp (val * 16 + digitToInt ch) (digits + 1) True
        | ch == ':' ->
            if not saw
              then if colonp /= Nothing then Nothing else go rest rest ws (Just (length ws)) 0 0 False
              else if null rest then Nothing else if length ws >= 8 then Nothing else go rest rest (ws ++ [val]) colonp 0 0 False
        | ch == '.' && length ws + 2 <= 8 -> do
            (v4, bits) <- getv4 curtok
            let w1 = fromIntegral (v4 !! 0) * 256 + fromIntegral (v4 !! 1)
                w2 = fromIntegral (v4 !! 2) * 256 + fromIntegral (v4 !! 3)
            finish (ws ++ [w1, w2]) colonp bits
        | ch == '/' -> do
            bits <- getbits rest
            finish (if saw then ws ++ [val] else ws) colonp bits
        | otherwise -> Nothing
    finish ws colonp bits = do
      full <- case colonp of
        Nothing -> if length ws == 8 then Just ws else Nothing
        Just p -> if length ws >= 8 then Nothing else Just (take p ws ++ replicate (8 - length ws) 0 ++ drop p ws)
      Just (concatMap (\w -> [fromIntegral (w `div` 256), fromIntegral (w `mod` 256)]) full, bits)
    getbits s
      | null s || not (all isDigit s) = Nothing
      | length s > 1 && head s == '0' = Nothing
      | otherwise = let v = read s :: Int in if v > 128 then Nothing else Just v
    getv4 s = loop s [] 0 0
      where
        loop str acc v n = case str of
          [] -> if n == 0 || length acc > 3 then Nothing else let o = acc ++ [v] in Just (take 4 (o ++ repeat 0), 128)
          (c : r)
            | isDigit c -> if n /= 0 && v == 0 then Nothing else let v' = v * 10 + digitToInt c in if v' > 255 then Nothing else loop r acc v' (n + 1)
            | c == '.' || c == '/' ->
                if length acc > 3 then Nothing
                else if c == '/' then do
                  b <- getbits r
                  Just (take 4 (acc ++ [v] ++ repeat 0), b)
                else loop r (acc ++ [v]) 0 0
            | otherwise -> Nothing

-- | network_in: the family by a colon, then the inet or cidr parse; a cidr may set no bit right of
-- its mask.
parseAddr :: Bool -> String -> Either (String, String) Addr
parseAddr isCidr src = do
  let v6 = ':' `elem` src
      tname = if isCidr then "cidr" else "inet"
      bad = Left ("22P02", "invalid input syntax for type " ++ tname ++ ": \"" ++ src ++ "\"")
  (bs, bits) <- maybe bad Right (if v6 then pv6 src else if isCidr then pcidrV4 src else pinetV4 src)
  let a = Addr (if v6 then 6 else 4) bs bits
  if isCidr && masked bs bits /= bs
    then Left ("22P02", "invalid cidr value: \"" ++ src ++ "\"")
    else Right a

-- Output ------------------------------------------------------------------------------------------

-- | inet_net_ntop: every octet (IPv4) or the compressed words (IPv6), then /bits unless the mask is
-- full.
ntop :: Addr -> String
ntop a = addrText a ++ (if aBits a /= maxBits (aFamily a) then "/" ++ show (aBits a) else "")

addrText :: Addr -> String
addrText a
  | aFamily a == 4 = intercalate "." (map show (aBytes a))
  | otherwise =
      let ws = words16 (aBytes a)
          runs = zeroRuns ws
          best = case runs of
            [] -> Nothing
            _ -> let (b, l) = foldl (\acc r -> if snd r > snd acc then r else acc) (head runs) (tail runs) in if l < 2 then Nothing else Just (b, l)
          v4tail = case best of
            Just (0, l) -> l == 6 || (l == 7 && ws !! 7 /= 1) || (l == 5 && ws !! 5 == 0xffff)
            _ -> False
          piece i
            | Just (b, l) <- best, i >= b, i < b + l = if i == b then ":" else ""
            | otherwise = (if i /= 0 then ":" else "") ++ (if i == 6 && v4tail then intercalate "." (map show (drop 12 (aBytes a))) else showHex (ws !! i) "")
          upto = if v4tail then 7 else 8
          body = concatMap piece [0 .. upto - 1]
          trailing = case best of
            Just (b, l) | b + l == 8 -> ":"
            _ -> ""
       in body ++ trailing

words16 :: [Word8] -> [Int]
words16 (a : b : r) = (fromIntegral a * 256 + fromIntegral b) : words16 r
words16 _ = []

-- | The zero runs (start, length) in order.
zeroRuns :: [Int] -> [(Int, Int)]
zeroRuns ws = go 0 Nothing
  where
    go i cur
      | i >= length ws = maybe [] pure cur
      | ws !! i == 0 = go (i + 1) (Just (maybe (i, 1) (\(b, l) -> (b, l + 1)) cur))
      | otherwise = maybe [] pure cur ++ go (i + 1) Nothing

-- | network_show / text(inet): always with the mask.
showText :: Addr -> String
showText a = addrText a ++ "/" ++ show (aBits a)

-- | inet_cidr_ntop: a cidr's abbreviated form.
cidrNtop :: Addr -> String
cidrNtop a
  | aFamily a == 4 =
      let bits = aBits a
          bs = aBytes a
          whole = map show (take (bits `div` 8) bs)
          b = bits `mod` 8
          part = if b > 0 then [show (bs !! (bits `div` 8) .&. (0xFF `shiftL` (8 - b) .&. 0xFF))] else []
          txt = if bits == 0 then "0" else intercalate "." (whole ++ part)
       in txt ++ "/" ++ show bits
  | otherwise =
      let bits = aBits a
          p = (bits + 7) `div` 8
          b = bits `mod` 8
          inb0 = take p (aBytes a) ++ replicate (16 - p) 0
          s = if b /= 0 then [if i == p - 1 then x .&. (0xFF `shiftL` (8 - b) .&. 0xFF) else x | (i, x) <- zip [0 :: Int ..] inb0] else inb0
          words0 = (bits + 15) `div` 16
          nw = if words0 == 1 then 2 else words0
          ws = words16 s
          -- the longest zero run, PostgreSQL's scan (a shorter run is not reset)
          scan i (zs, zl, ts, tl)
            | i >= nw = (zs, zl, ts, tl)
            | ws !! i == 0 = scan (i + 1) (zs, zl, if tl == 0 then i else ts, tl + 1)
            | tl /= 0 && zl < tl = scan (i + 1) (ts, tl, ts, 0)
            | otherwise = scan (i + 1) (zs, zl, ts, tl)
          (zs1, zl1, ts1, tl1) = scan 0 (0, 0, 0, 0)
          (zeroS, zeroL) = if tl1 /= 0 && zl1 < tl1 then (ts1, tl1) else (zs1, zl1)
          isV4 = zeroL /= nw && zeroS == 0 && (zeroL == 6 || (zeroL == 5 && s !! 10 == 0xff && s !! 11 == 0xff) || (zeroL == 7 && s !! 14 /= 0 && s !! 15 /= 1))
          go pIx out
            | pIx >= nw = out
            | zeroL /= 0 && pIx >= zeroS && pIx < zeroS + zeroL =
                go (pIx + 1) (out ++ (if pIx == zeroS then ":" else "") ++ (if pIx == nw - 1 then ":" else ""))
            | isV4 && pIx > 5 =
                let o1 = show (s !! (pIx * 2))
                    o2 = if pIx /= 7 || bits > 120 then "." ++ show (s !! (pIx * 2 + 1)) else ""
                 in go (pIx + 1) (out ++ (if pIx == 6 then ":" else ".") ++ o1 ++ o2)
            | otherwise = go (pIx + 1) (out ++ (if null out then "" else ":") ++ showHex (ws !! pIx) "")
          txt = if bits == 0 then "::" else go 0 ""
       in txt ++ "/" ++ show bits

-- Functions ---------------------------------------------------------------------------------------

inetInfo, cidrInfo :: HostInfo
inetInfo = HostInfo HcVarbytes 'I' True 0 "jed.example/inet" 0 (fmap (LBytes . toBody) . parseAddr False) (ntop . fromBody . laneBytes) Nothing [] (Just inetGistRoutines) (const True) Nothing
cidrInfo = HostInfo HcVarbytes 'I' False 0 "jed.example/inet" 0 (fmap (LBytes . toBody) . parseAddr True) (\l -> let a = fromBody (laneBytes l) in addrText a ++ "/" ++ show (aBits a)) Nothing [("inet", id)] (Just inetGistRoutines) (const True) Nothing -- the bodies share one form

-- | inet_ops as the tree reads it (host-types.md §7, §11).
inetGistRoutines :: GistRoutines
inetGistRoutines = GistRoutines "inet_ops" [("network_" ++ nm ++ "_" ++ l ++ "_" ++ r, sym) | (sym, nm) <- [("<<", "sub"), ("<<=", "subeq"), (">>", "sup"), (">>=", "supeq"), ("&&", "overlap")], l <- ["inet", "cidr"], r <- ["inet", "cidr"]] leafKey unionBound True (\b sym q -> consistent b sym (Value tInet (DBytes q)))

tInet, tCidr :: SqlType
tInet = tHostType "inet" inetInfo
tCidr = tHostType "cidr" cidrInfo

hv :: SqlType -> Addr -> Value
hv t a = Value t (DBytes (toBody a))

addrOf :: Value -> Addr
addrOf v = case vDatum v of
  DBytes b -> fromBody b
  _ -> Addr 4 [0, 0, 0, 0] 0

fn :: String -> [SqlType] -> SqlType -> ([Value] -> Either (String, String) Value) -> HostFunc
fn n as r k = HostFunc n as r 1 True k

-- | bitncmp: the first n bits of two byte strings compared.
bitsEqual :: [Word8] -> [Word8] -> Int -> Bool
bitsEqual a b n = masked a n == masked b n

sub, subEq, overlap :: Addr -> Addr -> Bool
sub a b = aFamily a == aFamily b && aBits a > aBits b && bitsEqual (aBytes a) (aBytes b) (aBits b)
subEq a b = aFamily a == aFamily b && aBits a >= aBits b && bitsEqual (aBytes a) (aBytes b) (aBits b)
overlap a b = aFamily a == aFamily b && bitsEqual (aBytes a) (aBytes b) (min (aBits a) (aBits b))

bytesToInteger :: [Word8] -> Integer
bytesToInteger = foldl (\acc b -> acc * 256 + toInteger b) 0

integerToBytes :: Int -> Integer -> [Word8]
integerToBytes n v = [fromIntegral ((v `shiftR` (8 * i)) .&. 255) | i <- [n - 1, n - 2 .. 0]]

-- | internal_inetpl: the address plus an addend, the mask kept; out of the family's range is 22003.
inetPlus :: Addr -> Integer -> Either (String, String) Addr
inetPlus a d =
  let n = length (aBytes a)
      v = bytesToInteger (aBytes a) + d
   in if v < 0 || v >= 2 ^ (8 * n) then Left ("22003", "result is out of range") else Right a {aBytes = integerToBytes n v}

intArg :: Value -> Integer
intArg v = case vDatum v of
  DInt n -> toInteger n
  _ -> 0

withMask :: Addr -> Int -> Addr
withMask a bits = a {aBits = bits}

maskBytes :: Int -> Int -> [Word8]
maskBytes f bits = masked (replicate (if f == 4 then 4 else 16) 0xFF) bits

inetRegistry :: HostRegistry
inetRegistry =
  HostRegistry
    { hrTypes = [tInet, tCidr]
    , hrFuncs = funcs
    , hrCasts =
        [ HostCast tCidr tInet (pick "inet" [tCidr]) CcImplicit
        , HostCast tInet tCidr (pick "cidr" [tInet]) CcAssignment
        , HostCast tInet tText (pick "text" [tInet]) CcExplicit
        , HostCast tCidr tText (pick "text" [tCidr]) CcExplicit
        ]
    , hrOps = ops
    , hrPrefixes = []
    , hrGist = [gist "inet", gist "cidr"]
    , hrAggs = []
    }
  where
    pick n as = head [f | f <- funcs, hfName f == n, hfArgs f == as]
    one f [v] = f v
    one _ _ = Left ("XX000", "arity")
    two f [a, b] = f a b
    two _ _ = Left ("XX000", "arity")
    txt s = Value tText (DText s)
    i32 n = Value tI32 (DInt (fromIntegral n))
    funcs =
      [ fn "abbrev" [tInet] tText (one (\v -> Right (txt (ntop (addrOf v)))))
      , fn "abbrev" [tCidr] tText (one (\v -> Right (txt (cidrNtop (addrOf v)))))
      , fn "broadcast" [tInet] tInet (one (\v -> let a = addrOf v in Right (hv tInet a {aBytes = [b .|. (m `xor` 0xFF) | (b, m) <- zip (aBytes a) (maskBytes (aFamily a) (aBits a))]})))
      , fn "family" [tInet] tI32 (one (\v -> Right (i32 (aFamily (addrOf v)))))
      , fn "host" [tInet] tText (one (\v -> Right (txt (addrText (addrOf v)))))
      , fn "hostmask" [tInet] tInet (one (\v -> let a = addrOf v in Right (hv tInet (Addr (aFamily a) (map (`xor` 0xFF) (maskBytes (aFamily a) (aBits a))) (maxBits (aFamily a))))))
      , fn "inet_merge" [tInet, tInet] tCidr (two (\x y -> let a = addrOf x; b = addrOf y in if aFamily a /= aFamily b then Left ("22023", "cannot merge addresses from different families") else let common = length (takeWhile id [bitsEqual (aBytes a) (aBytes b) k | k <- [1 .. min (aBits a) (aBits b)]]); bits = minimum [aBits a, aBits b, common] in Right (hv tCidr (Addr (aFamily a) (masked (aBytes a) bits) bits))))
      , fn "inet_same_family" [tInet, tInet] tBool (two (\x y -> Right (Value tBool (DBool (aFamily (addrOf x) == aFamily (addrOf y))))))
      , fn "masklen" [tInet] tI32 (one (\v -> Right (i32 (aBits (addrOf v)))))
      , fn "netmask" [tInet] tInet (one (\v -> let a = addrOf v in Right (hv tInet (Addr (aFamily a) (maskBytes (aFamily a) (aBits a)) (maxBits (aFamily a))))))
      , fn "network" [tInet] tCidr (one (\v -> let a = addrOf v in Right (hv tCidr a {aBytes = masked (aBytes a) (aBits a)})))
      , fn "set_masklen" [tInet, tI32] tInet (two (\v n -> setMask False (addrOf v) (intArg n)))
      , fn "set_masklen" [tCidr, tI32] tCidr (two (\v n -> setMask True (addrOf v) (intArg n)))
      , fn "text" [tInet] tText (one (\v -> Right (txt (showText (addrOf v)))))
      , fn "text" [tCidr] tText (one (\v -> Right (txt (showText (addrOf v)))))
      , fn "cidr" [tInet] tCidr (one (\v -> let a = addrOf v in Right (hv tCidr a {aBytes = masked (aBytes a) (aBits a)})))
      , fn "inet" [tCidr] tInet (one (\v -> Right (hv tInet (addrOf v))))
      , fn "inetpl" [tInet, tI64] tInet (two (\v n -> hv tInet <$> inetPlus (addrOf v) (intArg n)))
      , fn "int8pl_inet" [tI64, tInet] tInet (two (\n v -> hv tInet <$> inetPlus (addrOf v) (intArg n)))
      , fn "inetmi_int8" [tInet, tI64] tInet (two (\v n -> hv tInet <$> inetPlus (addrOf v) (negate (intArg n))))
      , fn "inetmi" [tInet, tInet] tI64 (two (\x y -> let a = addrOf x; b = addrOf y in if aFamily a /= aFamily b then Left ("22023", "cannot subtract inet values of different sizes") else let d = bytesToInteger (aBytes a) - bytesToInteger (aBytes b) in if d < -(2 ^ (63 :: Int)) || d >= 2 ^ (63 :: Int) then Left ("22003", "result is out of range") else Right (Value tI64 (DInt (fromIntegral d)))))
      ]
        ++ [fn (opFn sym l r) [l, r] tBool (two (\x y -> Right (Value tBool (DBool (rel sym (addrOf x) (addrOf y)))))) | sym <- relSyms, (l, r) <- relPairs]
    relSyms = ["<<", "<<=", ">>", ">>=", "&&"]
    relPairs = [(tInet, tInet), (tCidr, tInet), (tInet, tCidr), (tCidr, tCidr)]
    rel sym a b = case sym of
      "<<" -> sub a b
      "<<=" -> subEq a b
      ">>" -> sub b a
      ">>=" -> subEq b a
      _ -> overlap a b
    opFn sym l r = "network_" ++ symName sym ++ "_" ++ maybe "" id (tName l) ++ "_" ++ maybe "" id (tName r)
    symName sym = case sym of
      "<<" -> "sub"
      "<<=" -> "subeq"
      ">>" -> "sup"
      ">>=" -> "supeq"
      _ -> "overlap"
    ops =
      [HostOp sym l r (pick (opFn sym l r) [l, r]) | sym <- relSyms, (l, r) <- relPairs]
        ++ [ HostOp "+" tInet tI64 (pick "inetpl" [tInet, tI64])
           , HostOp "+" tI64 tInet (pick "int8pl_inet" [tI64, tInet])
           , HostOp "-" tInet tI64 (pick "inetmi_int8" [tInet, tI64])
           , HostOp "-" tInet tInet (pick "inetmi" [tInet, tInet])
           ]
    setMask isCidr a n
      | n == -1 = setMask isCidr a (toInteger (maxBits (aFamily a)))
      | n < 0 || n > toInteger (maxBits (aFamily a)) = Left ("22023", "invalid mask length: " ++ show n)
      | otherwise =
          let bits = fromIntegral n
              a' = withMask a bits
           in Right (if isCidr then hv tCidr a' {aBytes = masked (aBytes a) bits} else hv tInet a')
    gist n =
      HostGist
        { hgType = n
        , hgName = "inet_ops"
        , hgOperators = [(sym, r) | sym <- relSyms, r <- [tInet, tCidr]]
        , hgLeafKey = leafKey
        , hgUnion = unionBound
        , hgConsistent = consistent
        }

-- GiST inet_ops ------------------------------------------------------------------------------------

-- | A bound: family ‖ bits ‖ prefix (the common prefix of every network under it; family 0 covers
-- both families).
leafKey :: B.ByteString -> B.ByteString
leafKey body = let a = fromBody body in bound (aFamily a) (aBits a) (aBytes a)

bound :: Int -> Int -> [Word8] -> B.ByteString
bound f bits bs = B.pack ([fromIntegral f, fromIntegral bits] ++ take ((bits + 7) `div` 8) (masked bs bits))

unbound :: B.ByteString -> (Int, Int, [Word8])
unbound b = (fromIntegral (B.index b 0), fromIntegral (B.index b 1), B.unpack (B.drop 2 b))

unionBound :: B.ByteString -> B.ByteString -> B.ByteString
unionBound x y =
  let (fa, ba, pa) = unbound x
      (fb, bb, pb) = unbound y
   in if fa /= fb || fa == 0 || fb == 0
        then B.pack [0, 0]
        else
          let lim = min ba bb
              pa' = pa ++ repeat 0
              pb' = pb ++ repeat 0
              common = length (takeWhile id [bitsEqual (take 16 pa') (take 16 pb') k | k <- [1 .. lim]])
           in bound fa common pa'

consistent :: B.ByteString -> String -> Value -> Bool
consistent b _ q =
  let (f, bits, p) = unbound b
      a = addrOf q
      n = min bits (aBits a)
   in f == 0 || (f == aFamily a && bitsEqual (take (length (aBytes a)) (p ++ repeat 0)) (aBytes a) n)

laneBytes :: HostLane -> B.ByteString
laneBytes l = case l of
  LBytes b -> b
  _ -> B.empty
