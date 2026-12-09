-- | Stored cells: a column value with its large-value disposition (format.md "Large values",
-- design/large-values.md). Dispositions are a deterministic byte contract — they set record sizes,
-- split points, and the value_compress / page_read costs.
module Jed.Storage.Cell
  ( Cell (..)
  , Row (..)
  , plainCell
  , fixedBytesOf
  , cellValue
  , cellWeight
  , cellPlainWeight
  , cellLeafBytes
  , cellFromLeafBytes
  , cellExternal
  , cellCompressed
  , planRow
  , recordStored
  , rowValues
  , shortText
  , slabsAt
  , ReadCost (..)
  , readCost
  , pageCapacity
  , chainCapacity
  ) where

import Control.Monad (foldM, when)
import qualified Data.ByteString as B
import qualified Data.ByteString.Builder as BB
import qualified Data.ByteString.Lazy as BL
import Data.Int (Int64)
import Data.List (sortBy)
import Jed.Encoding
import Jed.Error
import Jed.Gen.Costs
import Jed.JsonTypes
import Jed.Lz4
import Jed.Meter
import Jed.Types
import Jed.Utf8 (decode, encode)
import Jed.Value

-- | tag: 0 inline-plain, 2 external-plain, 3 inline-compressed, 4 external-compressed.
data Cell = Cell
  { cType :: SqlType
  , cValue :: Maybe Value -- ^ decoded value when known
  , cTag :: !Int
  , cStored :: B.ByteString -- ^ content payload (plain) or compressed block
  , cFirstPage :: !Int -- ^ external chain head (0 = not yet allocated / memory)
  , cStoredLen :: !Int
  , cRawLen :: !Int
  , cChainTag :: B.ByteString
  , cFixed :: Maybe B.ByteString -- ^ a fixed-width value's leaf bytes, memoized lazily
  }

newtype Row = Row {rowCells :: [Cell]}

-- | A non-NULL fixed-width value's body bytes (decimal is sized by its typmod in the leaf codec).
fixedBytesOf :: Value -> Maybe B.ByteString
fixedBytesOf v
  | isNull v || fixedWidth (vType v) <= 0 || tKind (vType v) == KDecimal = Nothing
  | otherwise = either (const Nothing) Just (encodeBody v)

shortText :: SqlType -> Bool
shortText t = tKind t `elem` [KText, KBpchar, KBytea, KJson, KJsonpath] || varbytesHost t

-- | A host type of the varbytes class stores as bytea does (layout-classes.md §10).
varbytesHost :: SqlType -> Bool
varbytesHost t = maybe False ((== HcVarbytes) . hiClass) (hostInfo t)

cellExternal, cellCompressed :: Cell -> Bool
cellExternal c = cTag c == 2 || cTag c == 4
cellCompressed c = cTag c == 3 || cTag c == 4

isNullCell :: Cell -> Bool
isNullCell c = maybe False isNull (cValue c) && cTag c == 0 && B.null (cStored c) && fixedWidth (cType c) == 0

plainCell :: Value -> Result Cell
plainCell v
  | isNull v || fixedWidth (vType v) /= 0 = Right (Cell (vType v) (Just v) 0 B.empty 0 0 0 B.empty (fixedBytesOf v))
  | otherwise = do
      content <- case vDatum v of
        DText s -> Right (encode s)
        DJson s -> Right (encode s)
        DJsonpath p -> Right (encode (jpCanonical p))
        DBytes b -> Right b
        _ -> encodeBody v
      Right (Cell (vType v) (Just v) 0 content 0 (B.length content) (B.length content) B.empty Nothing)

-- | The record weight of a cell in its current disposition.
cellWeight :: Cell -> Int64
cellWeight c
  | fixedWidth (cType c) /= 0 = fromIntegral (fixedWidth (cType c))
  | nullish c = 0
  | cTag c == 2 = 9 + fromIntegral (B.length (cChainTag c))
  | cTag c == 4 = 13 + fromIntegral (B.length (cChainTag c))
  | cTag c == 3 = 7 + fromIntegral (cStoredLen c)
  | otherwise = fromIntegral (cRawLen c) + 1

cellPlainWeight :: Cell -> Int64
cellPlainWeight c
  | fixedWidth (cType c) /= 0 = fromIntegral (fixedWidth (cType c))
  | nullish c = 0
  | otherwise = fromIntegral (cRawLen c) + 1

nullish :: Cell -> Bool
nullish c = case cValue c of
  Just v -> isNull v
  Nothing -> False

spillable :: Cell -> Bool
spillable c = fixedWidth (cType c) == 0 && not (nullish c)

-- | A variable-width cell's leaf bytes (Nothing for NULL — a zero-length span).
cellLeafBytes :: Cell -> Maybe B.ByteString
cellLeafBytes c
  | nullish c = Nothing
  | cellExternal c =
      Just . BL.toStrict . BB.toLazyByteString $
        BB.word8 (fromIntegral (cTag c)) <> BB.word32BE (fromIntegral (cFirstPage c)) <> BB.word32BE (fromIntegral (cStoredLen c))
          <> (if cellCompressed c then BB.word32BE (fromIntegral (cRawLen c)) else mempty)
          <> BB.byteString (cChainTag c)
  | cellCompressed c =
      Just . BL.toStrict . BB.toLazyByteString $
        BB.word8 3 <> BB.word32BE (fromIntegral (cRawLen c)) <> BB.word16BE (fromIntegral (B.length (cStored c))) <> BB.byteString (cStored c)
  | shortText (cType c) = Just (B.cons 5 (cStored c))
  | otherwise = Just (B.cons 0 (cStored c))

-- | Parse a variable-width cell's leaf span (format.md "Leaf node").
cellFromLeafBytes :: SqlType -> Int -> B.ByteString -> Result Cell
cellFromLeafBytes t tagBytes bs
  | B.null bs = Right (Cell t (Just (nullOf t)) 0 B.empty 0 0 0 B.empty Nothing)
  | otherwise = do
      let tag = fromIntegral (B.head bs) :: Int
      case tag of
        _ | tag == 2 || tag == 4 -> runReader (do
              _ <- rU8
              first <- rUnsigned 4
              len <- rUnsigned 4
              raw <- if tag == 4 then rUnsigned 4 else pure len
              ct <- rRaw tagBytes
              rEnd
              pure (Cell t Nothing tag B.empty (fromInteger first) (fromInteger len) (fromInteger raw) ct Nothing)) bs
        3 -> runReader (do
              _ <- rU8
              raw <- rUnsigned 4
              n <- rU16
              stored <- rRaw n
              rEnd
              pure (Cell t Nothing 3 stored 0 n (fromInteger raw) B.empty Nothing)) bs
        5 | shortText t -> let c = B.drop 1 bs in Right (Cell t Nothing 0 c 0 (B.length c) (B.length c) B.empty Nothing)
        0 | not (shortText t) -> let c = B.drop 1 bs in Right (Cell t Nothing 0 c 0 (B.length c) (B.length c) B.empty Nothing)
        _ -> Left (corrupt "invalid variable value tag")

-- | Decode a cell to its value. External cells in memory keep their stored bytes.
cellValue :: Cell -> Result Value
cellValue c = case cValue c of
  Just v -> Right v
  Nothing -> do
    content <-
      if cellCompressed c
        then either (Left . corrupt) Right (lz4Decompress (cStored c) (cRawLen c))
        else Right (cStored c)
    case tKind (cType c) of
      k | k == KText || k == KBpchar -> Right (Value (cType c) (DText (decode content)))
      KJson -> Right (Value (cType c) (DJson (decode content)))
      KBytea -> Right (Value (cType c) (DBytes content))
      KHost | varbytesHost (cType c) -> Right (Value (cType c) (DBytes content))
      KJsonpath -> Left (featureNotSupported "stored jsonpath decode requires the jsonpath compiler")
      _ -> runReader (decodeBody (cType c) <* rEnd) content

rowValues :: Row -> Result [Value]
rowValues = mapM cellValue . rowCells

slabsAt :: Int64 -> Int64 -> Int64
slabsAt len capacity = (len + capacity - 1) `div` capacity

pageCapacity :: Int -> Int64
pageCapacity pageSize = fromIntegral pageSize - 16

chainCapacity :: Int -> Int64
chainCapacity pageSize = fromIntegral pageSize - 16

-- | The disposition planner: compress then externalize, largest first, until the record reaches
-- RECORD_MAX (format.md "Large values"). Charges value_compress per attempted slab.
planRow :: Maybe Meter -> Int -> B.ByteString -> [Value] -> Maybe Row -> Maybe [Bool] -> [Int] -> IO Row
planRow meter pageSize key vals previous changed primaryKey = do
  cells0 <- mapM (\(c, v) -> case (previous, changed) of
                    (Just (Row old), Just ch) | not (ch !! c) -> pure (old !! c)
                    _ -> either ioErr pure (plainCell v)) (zip [0 ..] vals)
  let n = length cells0
      elided = elidedColumns (map cType cells0) primaryKey
      sizes0 = [if elided !! c then 0 else cellPlainWeight (cells0 !! c) | c <- [0 .. n - 1]]
      weight0 = fromIntegral (B.length key) + sum sizes0
      capacity = pageCapacity pageSize
      target = max 0 ((capacity - 12 - 16 * fromIntegral n) `div` 2)
  if weight0 <= target
    then pure (Row (map dispose0 cells0))
    else do
      let order cs = sortBy (\(a, sa) (b, sb) -> compare sb sa <> compare a b) cs
          compressCands = order [(c, sizes0 !! c) | c <- [0 .. n - 1], not (elided !! c), spillable (cells0 !! c), cRawLen (cells0 !! c) >= 32]
      (weight1, sizes1, forms1, comps) <-
        foldM
          ( \(w, ss, fs, cs) (c, _) ->
              if w <= target
                then pure (w, ss, fs, cs)
                else do
                  let cell = cells0 !! c
                  mapM_ (\m -> chargeN m (slabsAt (fromIntegral (cRawLen cell)) capacity * costValueCompress)) meter
                  let (block, clen)
                        | cellCompressed cell = (Just (cStored cell), cStoredLen cell)
                        | cellExternal cell = (Nothing, -1)
                        | otherwise = let b = lz4Compress (cStored cell) in (Just b, B.length b)
                  if clen >= 0 && 7 + fromIntegral clen < ss !! c
                    then pure (w + 7 + fromIntegral clen - ss !! c, setAt c (7 + fromIntegral clen) ss, setAt c 3 fs, setAt c block cs)
                    else pure (w, ss, fs, setAt c block cs)
          )
          (weight0, sizes0, replicate n (0 :: Int), replicate n Nothing)
          compressCands
      let extCands = order [(c, sizes1 !! c) | c <- [0 .. n - 1], not (elided !! c), spillable (cells0 !! c), sizes1 !! c > (if forms1 !! c == 3 then 13 else 9)]
          (_, _, forms2) =
            foldl
              ( \(w, ss, fs) (c, _) ->
                  if w <= target
                    then (w, ss, fs)
                    else
                      let ptr = if fs !! c == 3 then 13 else 9
                       in (w + ptr - ss !! c, setAt c ptr ss, setAt c (if fs !! c == 3 then 4 else 2) fs)
              )
              (weight1, sizes1, forms1)
              extCands
      pure . Row $
        [ let cell = cells0 !! c
              form = forms2 !! c
           in if cTag cell == form
                then cell
                else
                  let base = if cTag cell == 0 then cell else rePlain cell
                      withComp = if form == 3 || form == 4 then compress base (comps !! c) else base
                   in if form == 2 || form == 4 then withComp {cTag = if cellCompressed withComp then 4 else 2, cChainTag = B.empty, cFirstPage = 0} else withComp
        | c <- [0 .. n - 1]
        ]
  where
    ioErr e = ioError (userError (show e))
    dispose0 c = c
    setAt i x xs = take i xs ++ [x] ++ drop (i + 1) xs
    rePlain cell = case cValue cell of
      Just v -> either (const cell) id (plainCell v)
      Nothing -> case cellValue cell of
        Right v -> either (const cell) id (plainCell v)
        Left _ -> cell
    compress cell block =
      let b = maybe (lz4Compress (cStored cell)) id block
       in cell {cTag = 3, cStored = b, cStoredLen = B.length b}

-- | A record's stored bytes (memory.md §7.1): its on-disk record size (format.md "Record") plus
-- each out-of-line value's chain payload.
recordStored :: [Int] -> B.ByteString -> Row -> Int64
recordStored pk key (Row cells) =
  fromIntegral (B.length key)
    + sum [if el then 0 else cellWeight c | (c, el) <- zip cells (elidedColumns (map cType cells) pk)]
    + sum [fromIntegral (cStoredLen c) | c <- cells, cellExternal c]

-- | The leading run of key-derivable primary-key members (format.md "Elided key columns").
elidedColumns :: [SqlType] -> [Int] -> [Bool]
elidedColumns types pk = [c `elem` run | c <- [0 .. length types - 1]]
  where
    run = takeWhile (\c -> derivable (types !! c)) pk
    derivable t = layoutKind t `elem` [KI16, KI32, KI64, KBool, KUuid, KDate, KTimestamp, KTimestamptz, KTime] || isFixedBytesHost t

data ReadCost = ReadCost {rcPages :: Int64, rcDecompressions :: Int64}

-- | Pages and decompressions a read of the touched columns costs (cost.md §3).
readCost :: Row -> [Bool] -> Int -> ReadCost
readCost (Row cells) touched pageSize =
  foldl
    ( \(ReadCost p d) (c, t) ->
        if not t
          then ReadCost p d
          else
            ReadCost
              (p + (if cellExternal c then slabsAt (fromIntegral (cStoredLen c)) (chainCapacity pageSize) else 0))
              (d + (if cellCompressed c then slabsAt (fromIntegral (cRawLen c)) (pageCapacity pageSize) else 0))
    )
    (ReadCost 0 0)
    (zip cells touched)

_unused :: Bool
_unused = isNullCell (Cell tText Nothing 0 B.empty 0 0 0 B.empty Nothing) || when False (pure ()) == Just ()
