-- | The v55 PAX leaf payload (format.md "Leaf node", "Fan-out"): sizing for the split rules and the
-- byte encoding. Region choice (kinds 0/1/2/4/6) is part of the byte contract.
module Jed.Storage.Leaf
  ( LeafCodec (..)
  , tableCodec
  , indexCodec
  , Entry (..)
  , leafPayloadSize
  , encodeLeaf
  , decodeLeaf
  , leafKeys
  ) where

import Control.Exception (throw)
import Control.Monad (forM, forM_, unless, when)
import Data.Bits (shiftL, shiftR, testBit, (.&.), (.|.))
import Data.Array (Array, listArray, (!))
import qualified Data.ByteString as B
import qualified Data.Map.Strict as M
import qualified Data.ByteString.Builder as BB
import qualified Data.ByteString.Lazy as BL
import Data.List (sort)
import Data.Maybe (fromMaybe, isNothing)
import Jed.Decimal (Decimal (..))
import Jed.Encoding
import Jed.Error
import Jed.Storage.Cell
import Jed.Types
import Jed.Value

data Entry = Entry {eKey :: !B.ByteString, eRow :: Row}

data LeafCodec = LeafCodec
  { lcTypes :: [SqlType]
  , lcKeyOffsets :: [Int] -- ^ per column: key offset when elided, else -1
  , lcFixedKey :: !Int -- ^ fixed key width, 0 when variable
  }

indexCodec :: LeafCodec
indexCodec = LeafCodec [] [] 0

tableCodec :: [SqlType] -> [Int] -> LeafCodec
tableCodec types pk =
  let go [] _ _ offs fixed width = (offs, fixed, width)
      go (o : os) eliding _ offs fixed width =
        let t = types !! o
            derivable = useLayoutKind t `elem` [KI16, KI32, KI64, KBool, KUuid, KDate, KTimestamp, KTimestamptz, KTime] || isFixedBytesUse t
            w = if tKind t == KDecimal then 0 else keyWidth t
            offs' = if eliding && derivable then setAt o width offs else offs
         in go os (eliding && derivable) () offs' (fixed && w /= 0) (width + w)
      (offsets, fixed, width) = go pk True () (replicate (length types) (-1)) True (if null pk then 8 else 0)
   in LeafCodec types offsets (if fixed && width <= 65535 then width else 0)
  where
    setAt i x xs = take i xs ++ [x] ++ drop (i + 1) xs
    keyWidth t = case useLayoutKind t of
      KHost -> fixedWidth t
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
      _ -> 0

build :: BB.Builder -> B.ByteString
build = BL.toStrict . BB.toLazyByteString

commonPrefix :: B.ByteString -> B.ByteString -> Int
commonPrefix a b = length (takeWhile id (B.zipWith (==) a b))

-- | The leaf payload size (Σ record_size + leafOverhead − saving), as the split rules measure it.
leafPayloadSize :: LeafCodec -> [Entry] -> Result Int
leafPayloadSize lc entries = do
  (size, _) <- layout lc entries True
  pure size

encodeLeaf :: LeafCodec -> [Entry] -> Result B.ByteString
encodeLeaf lc entries = do
  (_, bytes) <- layout lc entries False
  if B.length bytes > 65535 then Left (featureNotSupported "leaf payload exceeds maximum page") else Right bytes

layout :: LeafCodec -> [Entry] -> Bool -> Result (Int, B.ByteString)
layout lc entries sizing = do
  let n = length entries
      keys = map eKey entries
      fixed = lcFixedKey lc
  when (n == 0) $ Left (sqlError "XX000" "empty committed leaf")
  let first = head keys
      lastK = last keys
      p0 = min 65535 (commonPrefix first lastK)
      prefix = if n < 2 || n * p0 <= p0 + 2 then 0 else p0
      headSize = 1 + (if fixed == 0 then 2 * n else 2) + (if prefix == 0 then 0 else prefix + 2) + sum [B.length k - prefix | k <- keys]
      ncols = length (lcTypes lc)
  regions <- forM [0 .. ncols - 1] $ \c ->
    if lcKeyOffsets lc !! c >= 0
      then pure (0, B.empty)
      else do
        cells <- columnCellsFixed c
        let t = lcTypes lc !! c
            w = fixedWidth t
        pure
          ( if useLayoutKind t == KBool && n >= 2
              then bitsRegion cells sizing
              else if w > 0 then fixedRegion t cells w sizing else variableRegion t cells sizing
          )
  let dirStart = headSize + 2 * (ncols + 1)
      offsets = scanl (+) dirStart (map fst regions)
      total = last offsets
  if sizing
    then pure (total, B.empty)
    else do
      let headB =
            BB.word8 (fromIntegral ((if fixed == 0 then 0 else 1) .|. (if prefix == 0 then 0 else 2 :: Int)))
              <> (if fixed /= 0 then BB.word16BE (fromIntegral fixed) else mempty)
              <> (if prefix /= 0 then BB.word16BE (fromIntegral prefix) <> BB.byteString (B.take prefix first) else mempty)
              <> (if fixed == 0 then mconcat [BB.word16BE (fromIntegral o) | o <- drop 1 (scanl (+) 0 [B.length k - prefix | k <- keys])] else mempty)
              <> mconcat [BB.byteString (B.drop prefix k) | k <- keys]
              <> mconcat [BB.word16BE (fromIntegral o) | o <- offsets]
              <> mconcat [BB.byteString b | (_, b) <- regions]
      pure (total, build headB)
  where
    columnCellsFixed c = do
      let t = lcTypes lc !! c
          w = fixedWidth t
      forM entries $ \e -> do
        let cell = rowCells (eRow e) !! c
        if w == 0
          then Right (cellLeafBytes cell)
          else case cFixed cell of
           Just bytes -> Right (Just bytes)
           Nothing -> do
            v <- cellValue cell
            if isNull v
              then Right Nothing
              else case (tKind t, vDatum v) of
                (KDecimal, DDec d) -> do
                  let s = tScale t
                      unscaled = if s >= dScale d then dCoef d * 10 ^ (s - dScale d) else dCoef d `quot` 10 ^ (dScale d - s)
                  Right (Just (build (putSigned unscaled w)))
                _ -> Just <$> encodeBody v

-- | Kinds 1 and 6 take an integer-bodied slot of at most 8 bytes; a 16-byte decimal slot is always
-- kind 0 (format.md "Fixed-width column slot", v61).
offsettable :: SqlType -> Bool
offsettable t = useLayoutKind t `elem` [KI16, KI32, KI64, KDate, KTime, KTimestamp, KTimestamptz, KDecimal] && fixedWidth t <= 8

-- | Kind 7 (v72): a bool-class column of a leaf of two or more records, a null bitmap then a value
-- bitmap, both MSB-first.
bitsRegion :: [Maybe B.ByteString] -> Bool -> (Int, B.ByteString)
bitsRegion cells sizing =
  let n = length cells
      len = (n + 7) `div` 8
      arr = listArray (0, n - 1) cells :: Array Int (Maybe B.ByteString)
      bitmap f = B.pack [foldl (\a j -> if f (arr ! (i * 8 + j)) then a .|. (0x80 `shiftR` j) else a) 0 [0 .. min 7 (n - i * 8 - 1)] | i <- [0 .. len - 1]]
      nulls = bitmap isNothing
      values = bitmap (maybe False (\b -> B.length b == 1 && B.head b /= 0))
   in (1 + 2 * len, if sizing then B.empty else build (BB.word8 7 <> BB.byteString nulls <> BB.byteString values))

-- | An array whose element has an integer layout class packs as kind 4 (format.md "Leaf node", v68).
packableElement :: SqlType -> Bool
packableElement e = useLayoutKind e `elem` [KI16, KI32, KI64, KDate, KTime, KTimestamp, KTimestamptz]

-- | Narrowest of 0, 1, 2, 4 holding the span (or 8 when none does).
forWidth :: Integer -> Int
forWidth delta
  | delta == 0 = 0
  | delta <= 255 = 1
  | delta <= 65535 = 2
  | delta <= 4294967295 = 4
  | otherwise = 8

fixedRegion :: SqlType -> [Maybe B.ByteString] -> Int -> Bool -> (Int, B.ByteString)
fixedRegion t cells w sizing =
  let n = length cells
      present = [beUnsigned b | Just b <- cells]
      bitmapLen = (n + 7) `div` 8
      plainSize = 1 + bitmapLen + n * w
      (smallest, largest) = if null present then (0, 0) else (minimum present, maximum present)
      bw1 = forWidth (largest - smallest)
      saving1 = if offsettable t && bw1 < w then n * (w - bw1) - (w + 1) else 0
      -- kind 6 (v54): the admissible layout of least size, narrower width then lower base first
      sorted = sort present
      np = length sorted
      sortedArr = listArray (0, np - 1) sorted :: Array Int Integer
      -- the count of sorted values <= top, by binary search
      upperIndex top = goU 0 np
        where
          goU lo hi
            | lo >= hi = lo
            | otherwise = let mid = (lo + hi) `div` 2 in if sortedArr ! mid <= top then goU (mid + 1) hi else goU lo mid
      k6 =
        if not (offsettable t) || null present
          then Nothing
          else
            let cands =
                  [ (size, bw, base, e)
                  | bw <- [0, 1, 2, 4]
                  , bw < bw1
                  , bw < w
                  , (j, base) <- distinctWithIndex (take 17 sorted)
                  , let top = base + (if bw == 0 then 0 else 2 ^ (8 * bw) - 1)
                  , let above = np - upperIndex top
                  , let e = j + above
                  , e >= 1
                  , e <= 16
                  , let size = (e + 1) * (w + 2) + n * bw
                  ]
             in case cands of
                  [] -> Nothing
                  _ -> Just (foldl1 (\a b -> if fst4 b < fst4 a then b else a) cands)
      saving6 = case k6 of
        Just (size, _, _, _) -> max 0 (n * w - size)
        Nothing -> 0
      kind
        | saving1 > 0 && saving1 >= saving6 = 1
        | saving6 > 0 = 6
        | otherwise = 0 :: Int
      size = case kind of
        1 -> plainSize - saving1
        6 -> plainSize - saving6
        _ -> plainSize
      cellArr = listArray (0, n - 1) cells :: Array Int (Maybe B.ByteString)
      bitmap = B.pack [foldl (\a j -> if isNothing (cellArr ! (i * 8 + j)) then a .|. (0x80 `shiftR` j) else a) 0 [0 .. min 7 (n - i * 8 - 1)] | i <- [0 .. bitmapLen - 1]]
      bytes = case kind of
        0 -> build (BB.word8 0 <> BB.byteString bitmap <> mconcat [BB.byteString (fromMaybe (B.replicate w 0) c) | c <- cells])
        1 ->
          build $
            BB.word8 1 <> BB.byteString bitmap <> putUnsigned smallest w <> BB.word8 (fromIntegral bw1)
              <> mconcat [putUnsigned (maybe 0 (\b -> beUnsigned b - smallest) c) bw1 | c <- cells]
        _ ->
          let Just (_, bw, base, _) = k6
              top = base + (if bw == 0 then 0 else 2 ^ (8 * bw) - 1)
              excRows = [i | (i, Just b) <- zip [0 :: Int ..] cells, let v = beUnsigned b, v < base || v > top]
              excSet = excRows
           in build $
                BB.word8 6 <> BB.byteString bitmap <> putUnsigned base w <> BB.word8 (fromIntegral bw) <> BB.word8 (fromIntegral (length excRows))
                  <> mconcat [BB.word16BE (fromIntegral i) | i <- excRows]
                  <> mconcat [BB.byteString b | (i, Just b) <- zip [0 ..] cells, i `elem` excRows]
                  <> mconcat [if i `elem` excRows then putUnsigned 0 bw else putUnsigned (maybe 0 (\b -> beUnsigned b - base) c) bw | (i, c) <- zip [0 ..] cells]
   in (size, if sizing then B.empty else bytes)
  where
    fst4 (a, _, _, _) = a
    distinctWithIndex xs = [(j, x) | (j, x, prev) <- zip3 [0 ..] xs (Nothing : map Just xs), maybe True (/= x) prev]


variableRegion :: SqlType -> [Maybe B.ByteString] -> Bool -> (Int, B.ByteString)
variableRegion t cells sizing =
  let n = length cells
      plainSize = 1 + 2 * n + sum [B.length c | Just c <- cells]
      plain = (plainSize, if sizing then B.empty else plainBytes)
      plainBytes = build (BB.word8 0 <> mconcat [BB.word16BE (fromIntegral o) | o <- drop 1 (scanl (+) 0 [maybe 0 B.length c | c <- cells])] <> mconcat [BB.byteString c | Just c <- cells])
   in if tKind t == KArray && maybe False packableElement (tElement t)
        then case packedArrays (fromMaybe tI64 (tElement t)) cells sizing of
          Just (s, b) | s < plainSize -> (s, b)
          _ -> plain
        else
          if not (shortText t)
            then plain
            else case dictionary cells of
              Nothing -> plain
              Just (dict, codes) ->
                let packedSize = 3 + 2 * length dict + n + sum (map B.length dict)
                 in if packedSize >= plainSize
                      then plain
                      else
                        ( packedSize
                        , if sizing
                            then B.empty
                            else
                              build
                                ( BB.word8 2 <> BB.word16BE (fromIntegral (length dict))
                                    <> mconcat [BB.word16BE (fromIntegral o) | o <- drop 1 (scanl (+) 0 (map B.length dict))]
                                    <> mconcat (map BB.byteString dict)
                                    <> mconcat [BB.word8 (fromIntegral cd) | cd <- codes]
                                )
                        )

-- | Kind 2 entries in first-use order; only NULLs and inline-plain (0x05) spans share.
dictionary :: [Maybe B.ByteString] -> Maybe ([B.ByteString], [Int])
dictionary cells = go cells M.empty [] 0 []
  where
    -- seen: shareable entries by bytes; dict / codes accumulate reversed; n = entries so far
    go [] _ dict _ codes = Just (reverse dict, reverse codes)
    go (c : cs) seen dict n codes =
      let cell = fromMaybe B.empty c
          shareable = B.null cell || B.head cell == 5
       in case (if shareable then M.lookup cell seen else Nothing) of
            Just i -> go cs seen dict n (i : codes)
            Nothing
              | n == 256 -> Nothing
              | otherwise -> go cs (if shareable then M.insert cell n seen else seen) (cell : dict) (n + 1) (n : codes)

packedArrays :: SqlType -> [Maybe B.ByteString] -> Bool -> Maybe (Int, B.ByteString)
packedArrays element cells sizing = do
  let w = fixedWidth element
  parsed <- mapM parseCell cells
  let elems = concat [es | Just es <- parsed]
      total = length elems
      (base, largest) = if null elems then (0, 0) else (minimum elems, maximum elems)
      bits = bitLength (largest - base)
      packedSize = (total * bits + 7) `div` 8
      size = 2 + length cells + w + packedSize
      counts = [case p of Nothing -> 255; Just es -> length es | p <- parsed]
      packedBits = concat [[testBit (e - base) b | b <- [bits - 1, bits - 2 .. 0]] | e <- elems]
      packedBytes = B.pack [foldl (\a (j, bit) -> if bit then a .|. (0x80 `shiftR` j) else a) 0 (zip [0 ..] grp) | grp <- chunks8 packedBits]
  pure (size, if sizing then B.empty else build (BB.word8 4 <> mconcat [BB.word8 (fromIntegral c) | c <- counts] <> putUnsigned base w <> BB.word8 (fromIntegral bits) <> BB.byteString packedBytes))
  where
    chunks8 [] = []
    chunks8 xs = take 8 xs : chunks8 (drop 8 xs)
    bitLength x = length (takeWhile (> 0) (iterate (`shiftR` 1) x))
    parseCell :: Maybe B.ByteString -> Maybe (Maybe [Integer])
    parseCell Nothing = Just Nothing
    parseCell (Just c)
      | B.length c < 3 || B.index c 0 /= 0 || B.index c 2 /= 0 = Nothing
      | B.index c 1 == 0 = if B.length c == 3 then Just (Just []) else Nothing
      | B.index c 1 /= 1 || B.length c < 11 = Nothing
      | otherwise =
          let count = fromInteger (beUnsigned (B.take 4 (B.drop 3 c)))
              lower = beUnsigned (B.take 4 (B.drop 7 c))
              body = B.drop 11 c
              w = fixedWidth element
           in if count < 1 || count > 254 || lower /= 1 || B.length body /= count * w
                then Nothing
                else Just (Just [beUnsigned (B.take w (B.drop (i * w) body)) | i <- [0 .. count - 1]])

-- Decoding ----------------------------------------------------------------------------------------

-- | The keys of a leaf and where its column directory starts, from the structural head alone.
leafKeys :: LeafCodec -> B.ByteString -> Int -> Result ([B.ByteString], Int)
leafKeys lc payload count = do
  when (count <= 0 || count > B.length payload) $ Left (corrupt "invalid leaf count")
  let at i = fromIntegral (B.index payload i) :: Int
      u16 i = at i * 256 + at (i + 1)
  let flags = at 0
  when (flags .&. 0xFC /= 0) $ Left (corrupt "reserved leaf flags")
  let p0 = 1
      (width, p1) = if flags .&. 1 /= 0 then (u16 p0, p0 + 2) else (0, p0)
  when (width /= lcFixedKey lc) $ Left (corrupt "leaf key width disagrees with schema")
  let (prefix, p2) = if flags .&. 2 /= 0 then let l = u16 p1 in (B.take l (B.drop (p1 + 2) payload), p1 + 2 + l) else (B.empty, p1)
  when (flags .&. 2 /= 0 && B.null prefix) $ Left (corrupt "invalid key prefix")
  when (p2 + (if width > 0 then 0 else 2 * count) > B.length payload) $ Left (corrupt "invalid key directory")
  let (ends, p3) =
        if width > 0
          then ([(i + 1) * (width - B.length prefix) | i <- [0 .. count - 1]], p2)
          else ([u16 (p2 + 2 * i) | i <- [0 .. count - 1]], p2 + 2 * count)
  unless (and (zipWith (<) (0 : ends) ends)) $ Left (corrupt "invalid key directory")
  when (p3 + last ends > B.length payload) $ Left (corrupt "invalid key directory")
  let blob = B.drop p3 payload
      keys = [B.append prefix (B.take (e - s) (B.drop s blob)) | (s, e) <- zip (0 : ends) ends]
  Right (keys, p3 + last ends)

decodeLeaf :: LeafCodec -> Int -> B.ByteString -> Int -> Result [Entry]
decodeLeaf lc tagBytes payload count = do
  (keys, p4) <- leafKeys lc payload count
  let at i = fromIntegral (B.index payload i) :: Int
      u16 i = at i * 256 + at (i + 1)
      ncols = length (lcTypes lc)
      colDir = [u16 (p4 + 2 * c) | c <- [0 .. ncols]]
  when (p4 + 2 * (ncols + 1) > B.length payload) $ Left (corrupt "invalid column directory")
  when (head colDir /= p4 + 2 * (ncols + 1)) $ Left (corrupt "invalid first column offset")
  columns <- forM [0 .. ncols - 1] $ \c -> do
    let s = colDir !! c
        e = colDir !! (c + 1)
        t = lcTypes lc !! c
    when (e < s || e > B.length payload) $ Left (corrupt "invalid column directory")
    let region = B.take (e - s) (B.drop s payload)
    if lcKeyOffsets lc !! c >= 0
      then do
        unless (B.null region) $ Left (corrupt "stored elided column")
        forM keys $ \k -> do
          let off = lcKeyOffsets lc !! c
              w = fixedWidth t
          v <- runReader (decodeBody t) (B.take w (B.drop off k))
          Right (Cell t (Just v) 0 B.empty 0 0 0 B.empty (fixedBytesOf v))
      else decodeRegion t tagBytes region count
  pure [Entry k (Row [columns !! c !! i | c <- [0 .. ncols - 1]]) | (i, k) <- zip [0 ..] keys]

decodeRegion :: SqlType -> Int -> B.ByteString -> Int -> Result [Cell]
decodeRegion t tagBytes region n = do
  when (B.null region) $ Left (corrupt "empty region")
  let kind = fromIntegral (B.head region) :: Int
      w = fixedWidth t
      body = B.drop 1 region
      bitmapLen = (n + 7) `div` 8
      isNullAt bm i = testBit (B.index bm (i `div` 8)) (7 - i `mod` 8)
      mk bytes =
        if tKind t == KDecimal
          then do
            let u = beSigned bytes
                s = tScale t
                v = Value t (DDec (if s >= 0 then Decimal u s else Decimal (u * 10 ^ negate s) 0))
            Right (Cell t (Just v) 0 B.empty 0 0 0 B.empty (fixedBytesOf v))
          else case runReader (decodeBody t) bytes of
            Right v -> Right (Cell t (Just v) 0 B.empty 0 0 0 B.empty (fixedBytesOf v))
            -- a fixed slot that does not decode (a forged time past 24:00) faults when touched
            Left err -> Right (Cell t (Just (Value t (throw err))) 0 B.empty 0 0 0 B.empty (Just bytes))
      nullCell = Cell t (Just (nullOf t)) 0 B.empty 0 0 0 B.empty Nothing
  if w /= 0
    then do
      let bm = B.take bitmapLen body
          rest = B.drop bitmapLen body
      case kind of
        7 | useLayoutKind t == KBool -> do
          unless (B.length body == 2 * bitmapLen) $ Left (corrupt "bits region extent")
          let valueBit i = isNullAt rest i
              pad = [i | i <- [n .. bitmapLen * 8 - 1], valueBit i]
          unless (null pad) $ Left (corrupt "bits region padding")
          forM [0 .. n - 1] $ \i ->
            if isNullAt bm i
              then if valueBit i then Left (corrupt "value bit set on a NULL") else Right nullCell
              else mk (B.singleton (if valueBit i then 1 else 0))
        7 -> Left (corrupt "bits region on a non-bool column")
        _ | kind == 1 || kind == 6, not (offsettable t) -> Left (corrupt "offset region on a column without one")
        0 -> forM [0 .. n - 1] $ \i -> if isNullAt bm i then Right nullCell else mk (B.take w (B.drop (i * w) rest))
        1 -> do
          let base = beUnsigned (B.take w rest)
              bw = fromIntegral (B.index rest w)
              offs = B.drop (w + 1) rest
          forM [0 .. n - 1] $ \i -> if isNullAt bm i then Right nullCell else mk (build (putUnsigned (base + beUnsigned (B.take bw (B.drop (i * bw) offs))) w))
        6 -> do
          let base = beUnsigned (B.take w rest)
              bw = fromIntegral (B.index rest w)
              e = fromIntegral (B.index rest (w + 1))
              rowsB = B.drop (w + 2) rest
              excRows = [fromIntegral (B.index rowsB (2 * k)) * 256 + fromIntegral (B.index rowsB (2 * k + 1)) | k <- [0 .. e - 1]] :: [Int]
              bodies = B.drop (2 * e) rowsB
              offs = B.drop (e * w) bodies
          forM [0 .. n - 1] $ \i ->
            if isNullAt bm i
              then Right nullCell
              else case lookup i (zip excRows [0 ..]) of
                Just k -> mk (B.take w (B.drop (k * w) bodies))
                Nothing -> mk (build (putUnsigned (base + beUnsigned (B.take bw (B.drop (i * bw) offs))) w))
        _ -> Left (corrupt "invalid fixed region kind")
    else case kind of
      0 -> do
        let ends = [fromIntegral (B.index body (2 * i)) * 256 + fromIntegral (B.index body (2 * i + 1)) | i <- [0 .. n - 1]] :: [Int]
            blob = B.drop (2 * n) body
        forM (zip (0 : ends) ends) $ \(s, e) -> cellFromLeafBytes t tagBytes (B.take (e - s) (B.drop s blob))
      2 -> do
        let d = fromIntegral (B.index body 0) * 256 + fromIntegral (B.index body 1) :: Int
            ends = [fromIntegral (B.index body (2 + 2 * i)) * 256 + fromIntegral (B.index body (3 + 2 * i)) | i <- [0 .. d - 1]] :: [Int]
            blob = B.drop (2 + 2 * d) body
            entries = [B.take (e - s) (B.drop s blob) | (s, e) <- zip (0 : ends) ends]
            codes = B.drop (last ends) blob
        forM [0 .. n - 1] $ \i -> cellFromLeafBytes t tagBytes (entries !! fromIntegral (B.index codes i))
      4 -> do
        let et = fromMaybe tI64 (tElement t)
            ew = fixedWidth et
            counts = map fromIntegral (B.unpack (B.take n body)) :: [Int]
            base = beUnsigned (B.take ew (B.drop n body))
            bits = fromIntegral (B.index body (n + ew)) :: Int
            packed = B.drop (n + ew + 1) body
            bitAt k = testBit (B.index packed (k `div` 8)) (7 - k `mod` 8)
            readElem k = foldl (\a j -> a * 2 + (if bitAt (k * bits + j) then 1 else 0)) 0 [0 .. bits - 1]
            starts = scanl (+) 0 [if c == 255 then 0 else c | c <- counts]
        forM (zip counts starts) $ \(c, s) ->
          if c == 255
            then Right nullCell
            else do
              let es = [base + readElem (s + j) | j <- [0 .. c - 1]]
                  bytes = build (BB.word8 0 <> BB.word8 (if c == 0 then 0 else 1) <> BB.word8 0 <> (if c /= 0 then putUnsigned (toInteger c) 4 <> putUnsigned 1 4 else mempty) <> mconcat [putUnsigned e ew | e <- es])
              cellFromLeafBytes t tagBytes bytes
      _ -> Left (corrupt "invalid variable region kind")

_unused :: Int
_unused = shiftL 1 1
