-- | Reading an on-disk database image (spec/fileformat/format.md, format_version 91): meta-slot
-- selection with commit-manifest and remap-list validation (design/validated-cow.md), the catalog
-- tree (design/catalog-tree.md), and the B+tree walk. Every structural failure is XX001. The engine materializes the
-- decoded catalog itself ('Jed.Engine.openImage').
module Jed.FileImage
  ( Image (..)
  , Meta (..)
  , CatEntry (..)
  , TypeDesc (..)
  , CatColumn (..)
  , CatCheck (..)
  , CatIndex (..)
  , CatFk (..)
  , CatExcl (..)
  , CatTable (..)
  , CatSeq (..)
  , CatCollation (..)
  , CatView (..)
  , readImage
  , treeLeaves
  , overflowBytes
  , checkGistPages
  , pageAt
  ) where

import Control.Monad (forM, forM_, unless, when)
import Data.Bits (shiftL, (.&.), (.|.))
import qualified Data.ByteString as B
import Data.List (intercalate, sortOn)
import qualified Data.Map.Strict as M
import Data.Maybe (isJust)
import qualified Data.Set as S
import Data.Word (Word32)
import Jed.Crc32
import Jed.Encoding (corrupt)
import Jed.Error
import Jed.Lexer (operatorSymbol)
import Jed.Storage.Cell (Cell (..), Row (..), cellValue)
import Jed.Storage.Leaf (Entry (..), LeafCodec (..), decodeLeaf)
import Jed.Types (tBytea)
import Jed.Utf8 (decode, valid)
import Jed.Value (Datum (..), Value (..))

data Meta = Meta
  { mtSlot :: !Int
  , mtTxid :: !Integer
  , mtRoot :: !Int
  , mtPageCount :: !Int
  , mtFreeHead :: !Int
  , mtEntries :: !Int
  , mtMHead :: !Int
  , mtMPages :: !Int
  , mtMCrc :: !Integer
  , mtLive :: !Int
  , mtInline :: [(Int, Word32)]
  , mtRemap :: [(Int, Int, Int)]
  }

data Image = Image
  { imBytes :: B.ByteString
  , imPageSize :: !Int
  , imMeta :: Meta
  , imRemap :: M.Map (Int, Int) Int
  , imEntries :: [CatEntry]
  }

-- | A column / field type as stored: a scalar code with its typmods, a composite by name, an array
-- of an element descriptor, or a range of a scalar element code.
data TypeDesc
  = TScalar Int Int Int Int Int Int -- ^ code, precision, scale, varchar max, ts precision (or interval fields), interval precision
  | THost String Int String Int Bool
  | TComposite String
  | TArray TypeDesc
  | TRange Int
  | TEnum String
  | TDomain String
  deriving (Eq, Show)

data CatColumn = CatColumn
  { ccName :: String
  , ccType :: TypeDesc
  , ccFlags :: Int
  , ccDefaultValue :: Maybe B.ByteString -- ^ value-codec bytes of a constant default
  , ccDefaultExpr :: Maybe String -- ^ an expression default, or the generation expression (bit7)
  , ccCollation :: Maybe String
  }

data CatCheck = CatCheck {chName :: String, chText :: String}

data CatIndex = CatIndex
  { ciName :: String
  , ciKeys :: [Either String Int] -- ^ an expression text or a column ordinal
  , ciFlags :: Int
  , ciKind :: Int
  , ciRoot :: Int
  , ciPredicate :: Maybe String
  , ciKeyOptions :: [Int]
  }

data CatFk = CatFk {fkcName :: String, fkcLocal :: [Int], fkcParent :: String, fkcRef :: [Int], fkcActions :: Int}

data CatExcl = CatExcl {exName :: String, exIndex :: String, exElems :: [(Int, Int)]}

data CatTable = CatTable
  { ctbName :: String
  , ctbColumns :: [CatColumn]
  , ctbPk :: [Int]
  , ctbChecks :: [CatCheck]
  , ctbIndexes :: [CatIndex]
  , ctbFks :: [CatFk]
  , ctbExcls :: [CatExcl]
  , ctbRoot :: Int
  , ctbRowCount :: Integer
  }

data CatSeq = CatSeq
  { csName :: String
  , csIncrement, csMin, csMax, csStart, csCache, csLast :: Integer
  , csFlags :: Int
  , csOwner :: Maybe (String, Int)
  }

data CatCollation = CatCollation {ccoName :: String, ccoDefault :: Bool, ccoUnicode :: String, ccoCldr :: String}

data CatView = CatView
  { cvwName :: String
  , cvwColumns :: [(String, Maybe String)]
  , cvwDef :: String
  , cvwDeps :: [(Int, String, [String])]
  , cvwCheckOption :: Int
  , cvwFlags :: Int
  }

data CatEntry
  = ETable CatTable
  | EType String [(String, TypeDesc, Bool)]
  | ESeq CatSeq
  | ECollation CatCollation
  | EView CatView
  | EDefinition Int String B.ByteString

-- Bytes ------------------------------------------------------------------------------------------

u16At, u32At :: B.ByteString -> Int -> Int
u16At b i = fromIntegral (B.index b i) `shiftL` 8 .|. fromIntegral (B.index b (i + 1))
u32At b i = u16At b i `shiftL` 16 .|. u16At b (i + 2)

u64At :: B.ByteString -> Int -> Integer
u64At b i = toInteger (u32At b i) * 4294967296 + toInteger (u32At b (i + 4))

slice :: Int -> Int -> B.ByteString -> B.ByteString
slice off n = B.take n . B.drop off

allZero :: B.ByteString -> Bool
allZero = B.all (== 0)

bad :: String -> Result a
bad = Left . corrupt

-- | Page `i` of the image, its body-page CRC checked.
pageAt :: Image -> Int -> Result B.ByteString
pageAt im i = rawPage (imBytes im) (imPageSize im) (mtPageCount (imMeta im)) i

rawPage :: B.ByteString -> Int -> Int -> Int -> Result B.ByteString
rawPage bytes ps count i
  | i < 2 || i >= count = bad "page index out of range"
  | B.length bytes < (i + 1) * ps = bad "page beyond end of file"
  | otherwise = do
      let p = slice (i * ps) ps bytes
      unless (pageCrcOk p) $ bad "page checksum mismatch"
      -- v56: a set page_flags bit is XX001 on every page type
      unless (B.index p 1 == 0) $ bad "page flags"
      Right p

pageCrcOk :: B.ByteString -> Bool
pageCrcOk p = crc32Update (crc32 (B.take 12 p)) (B.drop 16 p) == fromIntegral (u32At p 12)

-- Meta -------------------------------------------------------------------------------------------

validSize :: Int -> Bool
validSize s = s `elem` [2 ^ k | k <- [8 .. 16 :: Int]]

-- | The structural checks of one meta slot (no page beyond the meta is read).
metaSlot :: B.ByteString -> Int -> Int -> Result Meta
metaSlot bytes ps slot = do
  when (B.length bytes < (slot + 1) * ps) $ bad "short meta"
  let m = slice (slot * ps) ps bytes
  unless (B.take 4 m == B.pack [0x4A, 0x45, 0x44, 0x42]) $ bad "bad magic"
  unless (u16At m 4 == 91) $ bad "unsupported format version"
  unless (u16At m 6 == 0) $ bad "reserved meta field"
  unless (u32At m 8 == ps) $ bad "page size mismatch"
  unless (crc32Update (crc32 (B.take 32 m)) (B.drop 36 m) == fromIntegral (u32At m 32)) $ bad "meta checksum mismatch"
  let txid = u64At m 12
      root = u32At m 20
      count = u32At m 24
      free = u32At m 28
      mhead = u32At m 36
      entries = u32At m 40
      mpages = u32At m 44
      mcrc = u64At m 48
      live = u32At m 56
      nremap = u32At m 60
      lo = 64
      hi = ps
      cap = ((hi - lo) `div` 3) `div` 10
      regionStart = hi - 10 * cap
      inlineCap = (hi - lo - 10 * cap) `div` 8
      nInline = min entries inlineCap
  when (count < 3 || toInteger count * toInteger ps > toInteger (B.length bytes)) $ bad "page count out of range"
  when (root < 2 || root >= count) $ bad "root out of range"
  when (free /= 0 && (free < 2 || free >= count)) $ bad "free-list head out of range"
  when (live > count - 2) $ bad "live page count out of range"
  when (nremap > cap) $ bad "remap list too long"
  -- the manifest descriptor
  when (entries == 0 && (mhead /= 0 || mpages /= 0 || mcrc /= 0)) $ bad "bootstrap manifest fields"
  when (entries > 0 && entries <= inlineCap && (mhead /= 0 || mpages /= 0 || mcrc /= 0)) $ bad "inline manifest fields"
  when (entries > inlineCap && (mhead == 0 || mpages == 0)) $ bad "manifest overflow fields"
  when (mcrc >= 4294967296) $ bad "manifest digest high bytes"
  let inl = [(u32At m (lo + 8 * k), fromIntegral (u32At m (lo + 8 * k + 4))) | k <- [0 .. nInline - 1]]
  unless (allZero (slice (lo + 8 * nInline) (regionStart - lo - 8 * nInline) m)) $ bad "inline manifest padding"
  let remaps = [(u32At m (regionStart + 10 * k), u16At m (regionStart + 10 * k + 4), u32At m (regionStart + 10 * k + 6)) | k <- [0 .. nremap - 1]]
  unless (allZero (B.drop (regionStart + 10 * nremap) m)) $ bad "remap padding"
  forM_ (zip remaps (drop 1 remaps)) $ \((p1, s1, _), (p2, s2, _)) -> unless ((p1, s1) < (p2, s2)) $ bad "remap order"
  forM_ remaps $ \(p, _, q) -> when (p < 2 || p >= count || q < 2 || q >= count || p == q) $ bad "remap bounds"
  when (S.size (S.fromList [q | (_, _, q) <- remaps]) /= length remaps) $ bad "remap duplicate"
  Right (Meta slot txid root count free entries mhead mpages mcrc live inl remaps)

-- | Manifest validation (format.md "Commit manifest"): every listed page reached storage intact.
manifestOk :: B.ByteString -> Int -> Meta -> Maybe Integer -> Result ()
manifestOk bytes ps mt floorTx = do
  let count = mtPageCount mt
      page i = rawPage bytes ps count i
  chain <-
    if mtEntries mt <= length (mtInline mt)
      then Right []
      else do
        let perPage = (ps - 32) `div` 8
            go i ord seen acc
              | i == 0 = Right (reverse acc)
              | S.member i seen || ord >= mtMPages mt = bad "manifest chain cycle"
              | otherwise = do
                  p <- page i
                  unless (B.index p 0 == 8 && B.index p 1 == 0) $ bad "manifest page type"
                  unless (toInteger (u16At p 2) == mtTxid mt `mod` 65536) $ bad "manifest page stamp"
                  unless (u64At p 16 == mtTxid mt && u32At p 24 == ord && u32At p 28 == 0) $ bad "manifest page header"
                  let n = u32At p 4
                  when (n > perPage) $ bad "manifest page entries"
                  unless (allZero (B.drop (32 + 8 * n) p)) $ bad "manifest page padding"
                  go (u32At p 8) (ord + 1) (S.insert i seen) ((i, p, [(u32At p (32 + 8 * k), fromIntegral (u32At p (36 + 8 * k))) | k <- [0 .. n - 1]]) : acc)
        c <- go (mtMHead mt) 0 S.empty []
        unless (length c == mtMPages mt) $ bad "manifest page count"
        let digest = foldl (\acc (i, p, _) -> crc32Update (crc32Update acc (B.pack [fromIntegral (i `div` 16777216), fromIntegral (i `div` 65536 `mod` 256), fromIntegral (i `div` 256 `mod` 256), fromIntegral (i `mod` 256)])) p) 0 c
        unless (toInteger digest == mtMCrc mt) $ bad "manifest digest"
        Right c
  let entries = mtInline mt ++ concat [es | (_, _, es) <- chain]
      chainIds = S.fromList [i | (i, _, _) <- chain]
  -- the root is the catalog tree's root node (a leaf or an interior), never one of this commit's
  -- manifest pages
  when (S.member (mtRoot mt) chainIds || (mtFreeHead mt /= 0 && S.member (mtFreeHead mt) chainIds)) $ bad "root is a manifest page"
  rootPage <- page (mtRoot mt)
  unless (B.index rootPage 0 `elem` [2, 3]) $ bad "root is not a catalog tree node"
  unless (length entries == mtEntries mt) $ bad "manifest entry count"
  forM_ (zip entries (drop 1 entries)) $ \((a, _), (b, _)) -> unless (a < b) $ bad "manifest order"
  when (mtFreeHead mt /= 0 && mtEntries mt > 0 && mtFreeHead mt `notElem` map fst entries) $ bad "manifest omits the free-list head"
  forM_ entries $ \(i, c) -> do
    when (S.member i chainIds) $ bad "manifest lists its own page"
    p <- page i
    let ty = B.index p 0
    unless (ty >= 2 && ty <= 7) $ bad "manifest page type"
    unless (fromIntegral (u32At p 12) == c) $ bad "manifest page checksum"
    forM_ floorTx $ \fl -> do
      let window = mtTxid mt - fl
          stamp = toInteger (u16At p 2)
          d = (stamp - fl) `mod` 65536
      when (window < 65536 && (d < 1 || d > window)) $ bad "manifest page stamp"
  Right ()

-- | Open an image: the newest fully validated meta slot (ties prefer slot 0), then its catalog.
readImage :: B.ByteString -> Result Image
readImage bytes = do
  when (B.length bytes < 512) $ bad "file too small"
  let sizeOf off = if B.length bytes >= off + 12 then u32At bytes (off + 8) else 0
      ps0 = sizeOf 0
      candidatesPs = [s | s <- [ps0 | validSize ps0] ++ [s | s <- [2 ^ k | k <- [8 .. 16 :: Int]], s /= ps0], sizeOf s == s]
  ps <- case candidatesPs of
    (s : _) -> Right s
    [] -> bad "no valid page size"
  let structural = [(s, metaSlot bytes ps s) | s <- [0, 1]]
      txOf s = case lookup s structural of
        Just (Right m) -> Just (mtTxid m)
        _ -> Nothing
      full (s, Right m) = do
        let other = 1 - s
            floorTx = case txOf other of
              Just t | t < mtTxid m -> Just t
              _ -> Nothing
        manifestOk bytes ps m floorTx
        Right m
      full (_, Left e) = Left e
      valid = [m | Right m <- map full structural]
  mt <- case sortOn (\m -> (negate (mtTxid m), mtSlot m)) valid of
    (m : _) -> Right m
    [] -> case map full structural of
      (Left e : _) -> Left e
      _ -> bad "no valid meta slot"
  let im0 = Image bytes ps mt (M.fromList [((p, s), q) | (p, s, q) <- mtRemap mt]) []
  es <- catalog im0
  Right im0 {imEntries = es}

-- A tiny cursor over an entry's bytes.
newtype P a = P {runP :: B.ByteString -> Int -> Result (a, Int)}

instance Functor P where
  fmap f (P g) = P (\b i -> (\(a, j) -> (f a, j)) <$> g b i)

instance Applicative P where
  pure a = P (\_ i -> Right (a, i))
  P f <*> P g = P (\b i -> do
    (h, j) <- f b i
    (a, k) <- g b j
    Right (h a, k))

instance Monad P where
  P g >>= k = P (\b i -> do
    (a, j) <- g b i
    runP (k a) b j)

need :: Int -> P ()
need n = P (\b i -> if i + n > B.length b then bad "truncated catalog entry" else Right ((), i))

p8, p16, p32 :: P Int
p8 = need 1 >> P (\b i -> Right (fromIntegral (B.index b i), i + 1))
p16 = need 2 >> P (\b i -> Right (u16At b i, i + 2))
p32 = need 4 >> P (\b i -> Right (u32At b i, i + 4))

p64 :: P Integer
p64 = need 8 >> P (\b i -> Right (u64At b i, i + 8))

pI64 :: P Integer
pI64 = (\u -> if u >= 2 ^ (63 :: Int) then u - 2 ^ (64 :: Int) else u) <$> p64

pBytes :: Int -> P B.ByteString
pBytes n = need n >> P (\b i -> Right (slice i n b, i + n))

pStr :: P String
pStr = p16 >>= fmap decode . pBytes

pStr32 :: P String
pStr32 = p32 >>= fmap decode . pBytes

pFail :: String -> P a
pFail s = P (\_ _ -> bad s)

pPos :: P Int
pPos = P (\_ i -> Right (i, i))

-- Catalog ----------------------------------------------------------------------------------------

-- | The catalog tree's leaf layout (format.md "Catalog"): the entry key used as the storage key as
-- it is, never fixed-width, and one bytea value column, the body.
catalogCodec :: LeafCodec
catalogCodec = LeafCodec [tBytea] [-1] 0

-- | An entry key split into its group, its name and its suffix (format.md "Keys").
splitKey :: B.ByteString -> Result (Int, String, B.ByteString)
splitKey k = case B.uncons k of
  Nothing -> bad "empty catalog key"
  Just (g0, rest) -> do
    let g = fromIntegral g0 :: Int
    when (g > 14) $ bad "catalog key group"
    if g == 0
      then do
        unless (B.null rest) $ bad "database entry key"
        Right (0, "", B.empty)
      else do
        (nameBytes, suffix) <- unescape rest []
        unless (valid nameBytes) $ bad "catalog entry name is not UTF-8"
        if g == 6
          then unless (B.length suffix == 5) $ bad "statistics key suffix"
          else unless (B.null suffix) $ bad "bytes after a catalog key's name"
        Right (g, decode nameBytes, suffix)
  where
    -- text-terminated-escape (encoding.md §2.4): 00 FF is a 00 byte, 00 01 ends the name
    unescape b acc = case B.elemIndex 0 b of
      Nothing -> bad "unterminated catalog key name"
      Just i
        | i + 1 >= B.length b -> bad "unterminated catalog key name"
        | B.index b (i + 1) == 0x01 -> Right (B.concat (reverse (B.take i b : acc)), B.drop (i + 2) b)
        | B.index b (i + 1) == 0xFF -> unescape (B.drop (i + 2) b) (B.singleton 0 : B.take i b : acc)
        | otherwise -> bad "malformed catalog key name"

-- | The catalog tree's entries in key order, each (key, body); a body is read whole (inline,
-- decompressed, or from its overflow chain).
catalogRecords :: Image -> Result [(B.ByteString, B.ByteString)]
catalogRecords im = do
  leaves <- treeLeaves im (mtRoot (imMeta im))
  recs <- fmap concat . forM leaves $ \(_, payload, n, _) -> do
    es <- decodeLeaf catalogCodec 0 payload n
    forM es $ \e -> case rowCells (eRow e) of
      [c0] -> do
        c <-
          if cFirstPage c0 /= 0 && B.null (cStored c0)
            then (\b -> c0 {cStored = b}) <$> overflowBytes im (cFirstPage c0) (cStoredLen c0)
            else Right c0
        v <- cellValue c
        case vDatum v of
          DBytes b -> Right (eKey e, b)
          _ -> bad "catalog entry body is not bytea"
      _ -> bad "catalog record arity"
  forM_ (zip recs (drop 1 recs)) $ \((a, _), (b, _)) -> unless (a < b) $ bad "catalog keys out of order"
  Right recs

-- | The catalog (format.md "Catalog", v56): every entry decoded by its key's group, each table's
-- definition joined with its state entry.
catalog :: Image -> Result [CatEntry]
catalog im = do
  recs <- catalogRecords im
  keyed <- forM recs $ \(k, body) -> (\(g, n, sfx) -> (g, n, sfx, body)) <$> splitKey k
  case [b | (0, _, _, b) <- keyed] of
    [b] -> unless (B.null b) $ bad "database entry has a body"
    _ -> bad "catalog has no database entry"
  let whole p b = do
        (x, n) <- runP p b 0
        unless (n == B.length b) $ bad "catalog entry length"
        Right x
  dir <- forM [(n, b) | (10, n, _, b) <- keyed] $ \(n, b) -> whole (directoryP n) b
  types <- forM [(n, b) | (1, n, _, b) <- keyed] $ \(n, b) -> whole (typeP dir n) b
  seqs <- forM [(n, b) | (2, n, _, b) <- keyed] $ \(n, b) -> whole (seqP n) b
  colls <- forM [(n, b) | (3, n, _, b) <- keyed] $ \(n, b) -> whole (collationP n) b
  defs <- forM [(n, b) | (4, n, _, b) <- keyed] $ \(n, b) -> whole (tableP dir n) b
  let states = M.fromList [(n, b) | (5, n, _, b) <- keyed]
      defNames = S.fromList (map ctbName defs)
  forM_ (M.keys states) $ \n -> unless (S.member n defNames) $ bad "table state entry without a definition"
  tables <- forM defs $ \t -> case M.lookup (ctbName t) states of
    Nothing -> bad "table definition without a state entry"
    Just b -> whole (stateP t) b
  let colCount = M.fromList [(ctbName t, length (ctbColumns t)) | t <- tables]
  forM_ [(n, sfx, b) | (6, n, sfx, b) <- keyed] $ \(n, sfx, b) -> do
    let ordinal = u16At sfx 0
        kind = fromIntegral (B.index sfx 2) :: Int
        item = u16At sfx 3
    case M.lookup n colCount of
      Nothing -> bad "statistics for a missing table"
      Just c -> when (ordinal >= c) $ bad "statistics column ordinal"
    when (kind > 3) $ bad "statistics kind"
    when (kind == 0 && item /= 0) $ bad "statistics summary item ordinal"
    whole (statsP kind) b
  views <- forM [(n, b) | (7, n, _, b) <- keyed] $ \(n, b) -> whole (viewP n) b
  definitions <- forM [(g, n, b) | (g, n, _, b) <- keyed, g >= 11] $ \(g, n, b) -> do
    whole (definitionP g n) b
    pure (EDefinition g n b)
  Right (definitions ++ map (uncurry EType) types ++ map ESeq seqs ++ map ECollation colls ++ map ETable tables ++ map EView views)

-- SQL definition groups have self-describing signatures. Keep their bytes even
-- when this environment lacks a kernel to execute the definition.
definitionP :: Int -> String -> P ()
definitionP group key = do
  name <- required
  let signature args = name ++ "(" ++ intercalate "," args ++ ")"
  actual <- case group of
    11 -> do
      n <- p16
      args <- forM [1 .. n] $ \_ -> do
        f <- p8
        when (f > 7) $ pFail "parameter flags"
        when (f .&. 2 /= 0) (() <$ required)
        ty <- required
        when (f .&. 4 /= 0) (() <$ required)
        pure ty
      result <- pStr
      ret <- p8
      when (ret > 3 || null result /= (ret == 2)) $ pFail "function result"
      when (ret == 2) $ do
        count <- p16
        when (count == 0) $ pFail "empty table result"
        forM_ [1 .. count] (const (required >> required))
      _ <- required
      _ <- p32
      pure (signature args)
    12 -> do
      l <- pStr
      r <- required
      _ <- required
      _ <- pStr
      _ <- pStr
      tag <- p8
      when (tag > 2 || not (operatorSymbol name)) $ pFail "operator definition"
      pure (signature [l, r])
    13 -> do
      n <- p16
      args <- forM [1 .. n] (const required)
      step <- pStr
      st <- pStr
      final <- pStr
      f <- p8
      let has bit = f .&. bit /= 0
      if has 128 then do
        unless (f == 128 && all null [step, st, final]) $ pFail "kernel aggregate flags"
        () <$ required
      else do
        when (null step || null st || (has 4 && not (has 2)) || (has 32 && not (has 16)) ||
              (has 2 && has 16)) $ pFail "aggregate flags"
        when (has 1) (() <$ pStr32)
        when (has 2) (() <$ (required >> required >> required >> pStr))
        when (has 4) (() <$ pStr32)
        when (has 8) (() <$ required)
        when (has 16) $ do
          direct <- p16
          when (direct >= n) $ pFail "ordered-set aggregate argument count"
      pure (signature args)
    _ -> do
      target <- required
      _ <- required
      tag <- p8
      when (tag > 2) $ pFail "cast context"
      pure (name ++ "," ++ target)
  unless (actual == key) $ pFail "definition key mismatch"
  where
    required = do
      str <- pStr
      when (null str) $ pFail "empty definition field"
      pure str

-- | Follow only a probe's selected children. A bad sibling must not make
-- opening the image or reading an independent branch fail (gist.md §5).
checkGistPages :: Image -> Int -> (B.ByteString -> Result Bool) -> Result ()
checkGistPages im root descend = walk S.empty [root]
  where
    walk _ [] = Right ()
    walk seen (i : pending) = do
      when (i == 0 || S.member i seen) $ bad "invalid or shared GiST page"
      pg <- pageAt im i
      let n = u32At pg 4
          kind = B.index pg 0
      when (n < 1 || n > 4 || kind `notElem` [5, 6]) $ bad "GiST page kind or fanout"
      let entries = forM [1 .. n] $ \_ -> do
            bound <- p16 >>= pBytes
            child <- if kind == 5 then Nothing <$ (p16 >>= pBytes) else Just <$> p32
            pure (bound, child)
      (items, _) <- runP entries pg 16
      children <- forM items $ \(bound, child) -> do
        visit <- descend bound
        pure [c | visit, Just c <- [child]]
      walk (S.insert i seen) (concat children ++ pending)

-- | A table state entry's body (format.md "Table state entry"): the data root, the row count, and
-- one root per index of the definition, in its index order.
stateP :: CatTable -> P CatTable
stateP t = do
  root <- p32
  rows <- pI64
  when (rows < 0) $ pFail "negative row count"
  when ((root == 0) /= (rows == 0)) $ pFail "row count without a tree"
  roots <- forM (ctbIndexes t) (const p32)
  pure t {ctbRoot = root, ctbRowCount = rows, ctbIndexes = [ix {ciRoot = r} | (ix, r) <- zip (ctbIndexes t) roots]}

-- | A composite-type entry's body (group 1): per field its name, its type reference, then its flags
-- (format.md "Composite-type entry", v74).
typeP :: Dir -> String -> P (String, [(String, TypeDesc, Bool)])
typeP dir name = do
  n <- p16
  when (n < 1) $ pFail "empty composite type"
  fs <- forM [1 .. n] $ \_ -> do
    fname <- pStr
    code <- p8
    td <- typeRef dir code
    fl <- p8
    when (fl .&. 0xFE /= 0) $ pFail "composite field flags"
    pure (fname, td, fl .&. 1 /= 0)
  pure (name, fs)

-- | A sequence entry's body (group 2).
seqP :: String -> P CatSeq
seqP name = do
  inc <- pI64
  mn <- pI64
  mx <- pI64
  st <- pI64
  ca <- pI64
  lst <- pI64
  fl <- p8
  when (fl .&. 0xF8 /= 0) $ pFail "sequence flags"
  owner <- if fl .&. 4 /= 0 then (\t o -> Just (t, o)) <$> pStr <*> p16 else pure Nothing
  pure (CatSeq name inc mn mx st ca lst fl owner)

-- | A collation reference entry's body (group 3).
collationP :: String -> P CatCollation
collationP name = do
  fl <- p8
  when (fl .&. 0xFE /= 0) $ pFail "collation flags"
  uv <- pStr
  cv <- pStr
  _ <- pStr
  pure (CatCollation name (fl .&. 1 /= 0) uv cv)

-- | The type directory (group 10, format.md "Type directory entry", v74): each entry's name and
-- layout class, in key order, so a reference's index is its rank.
data DirEntry = DirEntry {dirName :: String, dirClass :: Int, dirOwnGist :: Bool, dirComponent :: String, dirVersion :: Int}
type Dir = [DirEntry]

directoryP :: String -> P DirEntry
directoryP name = do
  comp <- pStr
  version <- p32
  cls <- p8
  when (cls > 10) $ pFail "unknown layout class"
  when (cls == 7) $ do
    w <- p8
    when (w == 0) $ pFail "bytes(0) class"
  fl <- p8
  when (fl .&. 0x80 /= 0 && (cls /= 9 || null comp)) $ pFail "type directory flags"
  let kind = fl .&. 0x1F
  unless (kind `elem` [0, 0x07, 0x18]) $ pFail "type directory kind"
  when (kind /= 0 && cls /= 0) $ pFail "custom kind on a fixed class"
  when (fl .&. 0x20 /= 0) $ do
    n <- p16
    when (n == 0) $ pFail "empty pair list"
    forM_ [1 .. n] $ \_ -> do
      _ <- p32
      c <- p8
      when (c == 7) (() <$ p8)
  when (null comp && lookup name preloadedCodes == Nothing) $ pFail ("unknown preloaded type " ++ name)
  pure (DirEntry name cls (fl .&. 0x40 /= 0) comp version)

-- | The pre-v74 stable code this core's descriptors use for a preloaded type's directory name.
preloadedCodes :: [(String, Int)]
preloadedCodes =
  [ ("i16", 1), ("i32", 2), ("i64", 3), ("text", 4), ("boolean", 5), ("decimal", 6), ("bytea", 7), ("uuid", 8)
  , ("timestamp", 9), ("timestamptz", 10), ("interval", 11), ("f64", 12), ("f32", 13), ("date", 16)
  , ("json", 18), ("jsonb", 19), ("jsonpath", 20), ("bpchar", 23), ("time", 24)
  ]

pI32 :: P Int
pI32 = (\u -> if u >= 2147483648 then u - 4294967296 else u) <$> p32

-- | A type reference after its code (format.md "Type reference", v74).
typeRef :: Dir -> Int -> P TypeDesc
typeRef dir code = case code of
  26 -> scalarRef dir
  14 -> TComposite <$> pStr
  21 -> TEnum <$> pStr
  22 -> TDomain <$> pStr
  15 -> do
    ec <- p8
    unless (ec `elem` [26, 14, 21, 22]) $ pFail "array element type"
    TArray <$> typeRef dir ec
  17 -> do
    ec <- p8
    unless (ec == 26) $ pFail "range element type"
    ix <- p16
    tm <- pI32
    when (ix >= length dir || tm /= -1) $ pFail "range element type"
    case lookup (dirName (dir !! ix)) preloadedCodes of
      Just c | c `elem` [2, 3, 6, 9, 10, 16] -> pure (TRange c)
      _ -> pFail "range element type"
  _ -> pFail "unknown type code"

-- | A code-26 reference: the directory entry and its typmod, unpacked into this core's descriptor.
scalarRef :: Dir -> P TypeDesc
scalarRef dir = do
  ix <- p16
  tm <- pI32
  when (ix >= length dir) $ pFail "type index past the directory"
  when (tm < -1) $ pFail "typmod below -1"
  let name = dirName (dir !! ix)
      none = tm == -1
  case lookup name preloadedCodes of
    Nothing -> do
      let entry = dir !! ix
      unless (none && dirClass entry `elem` [1, 2, 3, 4]) $ pFail "unsupported host column layout"
      pure (THost name (dirClass entry) (dirComponent entry) (dirVersion entry) (dirOwnGist entry))
    Just c -> case c of
      6
        | none -> pure (TScalar 6 0 0 0 0 0)
        | otherwise -> do
            let p = tm `div` 65536
                s0 = tm `mod` 65536
                s = if s0 >= 32768 then s0 - 65536 else s0
            when (p < 1 || p > 1000 || s < -1000 || s > 1000) $ pFail "decimal typmod"
            pure (TScalar 6 p s 0 0 0)
      _ | c `elem` [4, 23] -> do
            when (not none && (tm < 1 || tm > 10485760)) $ pFail "length typmod"
            pure (TScalar c 0 0 (if none then 0 else tm) 0 0)
        | c `elem` [9, 10, 24] -> do
            when (not none && tm > 6) $ pFail "precision typmod"
            pure (TScalar c 0 0 0 (if none then 0xFF else tm) 0)
        | c == 11 ->
            if none then pure (TScalar 11 0 0 0 0 0xFF) else do
              let f = tm `div` 65536
                  pr = tm `mod` 65536
              when (f > 13 || (pr /= 0xFFFF && pr > 6) || (f == 0 && pr == 0xFFFF)) $ pFail "interval typmod"
              pure (TScalar 11 0 0 0 f (if pr == 0xFFFF then 0xFF else pr))
        | otherwise -> do
            unless none $ pFail "typmod on a type without one"
            pure (TScalar c 0 0 0 0 0)

-- | A table definition entry's body (group 4); the roots and row count come from its state entry.
tableP :: Dir -> String -> P CatTable
tableP dir name = do
  ncol <- p16
  cols <- forM [1 .. ncol] $ \_ -> do
    cname <- pStr
    code <- p8
    fl <- p8
    -- bit0 generated_virtual (v62) only with bit7 is_generated
    when (fl .&. 1 /= 0 && fl .&. 0x80 == 0) $ pFail "virtual without generated"
    when (fl .&. 4 /= 0 && fl .&. 8 /= 0) $ pFail "constant and expression default"
    when (fl .&. 0x20 /= 0 && fl .&. 0x10 == 0) $ pFail "identity_always without identity"
    when (fl .&. 0x10 /= 0 && (fl .&. 0x0A /= 0x0A)) $ pFail "identity flags"
    when (fl .&. 0x80 /= 0 && (fl .&. 0x08 == 0 || fl .&. 0x14 /= 0)) $ pFail "generated column flags"
    td <- typeRef dir code
    case td of
      TComposite _ -> when (fl .&. complementBits [1, 3, 7] /= 0) $ pFail "composite column flags"
      TArray _ -> when (fl .&. 0x34 /= 0) $ pFail "array column flags"
      TRange _ -> when (fl .&. 0x74 /= 0) $ pFail "range column flags"
      TEnum _ -> when (fl .&. 1 /= 0) $ pFail "virtual enum column"
      TDomain _ -> when (fl .&. 1 /= 0) $ pFail "virtual domain column"
      _ -> pure ()
    when (fl .&. 0x40 /= 0 && not (collatableDesc td)) $ pFail "collation on a non-text column"
    dv <- if fl .&. 4 /= 0 then Just <$> valueBytes td else pure Nothing
    de <- if fl .&. 8 /= 0 then Just <$> pStr else pure Nothing
    when (fl .&. 0x80 /= 0) $ do
      gf <- p8
      when (gf > 1 || (gf == 1 && fl .&. 1 /= 0)) $ pFail "generated flags"
      when (gf == 1) hostDeps
    coll <- if fl .&. 0x40 /= 0 then Just <$> pStr else pure Nothing
    pure (CatColumn cname td fl dv de coll)
  npk <- p16
  pk <- forM [1 .. npk] (const p16)
  when (any (>= ncol) pk || length pk /= S.size (S.fromList pk)) $ pFail "primary key ordinal"
  nch <- p16
  checks <- forM [1 .. nch] $ \_ -> do
    n <- pStr
    t <- pStr
    fl <- p8
    when (fl .&. 0xFE /= 0) $ pFail "check flags"
    when (fl .&. 1 /= 0) hostDeps
    pure (CatCheck n t)
  nix <- p16
  ixs <- forM [1 .. nix] $ \_ -> do
    n <- pStr
    nk <- p16
    when (nk < 1) $ pFail "index without keys"
    keys <- forM [1 .. nk] $ \_ -> do
      k <- p16
      if k == 0xFFFF then Left <$> pStr else do
        when (k >= ncol) $ pFail "index key ordinal"
        pure (Right k)
    fl <- p8
    when (fl .&. 0x80 /= 0) $ pFail "index flags"
    kind <- p8
    when (kind > 2 || (kind == 2 && fl .&. 1 /= 0)) $ pFail "index kind"
    classes <- forM keys $ \key -> case key of
      Right ordinal -> case ccType (cols !! ordinal) of
        THost ty _ _ _ own | kind == 1 || (kind == 2 && own) -> pure [ty]
        _ -> pure []
      Left _ -> do
        when (kind == 1) $ pFail "expression in a GIN key"
        if kind /= 2 then pure [] else do
          code <- p8
          unless (code == 26 || code == 17) $ pFail "GiST expression descriptor"
          if code == 17 then [] <$ typeRef dir code else do
            entry <- signatureEntry
            when (not (dirOwnGist entry) && dirClass entry `elem` [0, 9, 10]) $
              pFail "unsupported GiST expression type"
            pure [dirName entry | dirOwnGist entry]
    pr <- if fl .&. 2 /= 0 then Just <$> pStr else pure Nothing
    when (fl .&. 4 /= 0) hostDeps
    when (fl .&. 8 /= 0) $ do
      _ <- p8
      nz <- p16
      forM_ [1 .. nz] $ \_ -> pStr >> pStr >> p32
    opts <- if fl .&. 16 /= 0 then forM [1 .. nk] (const p8) else pure []
    -- Consume host opclass dependencies in key order, including expression results.
    let expected = concat classes
    when ((fl .&. 64 /= 0) /= not (null expected)) $ pFail "opclass flags"
    unless (null expected) $ do
      count <- p16
      when (count /= length expected) $ pFail "opclass count"
      forM_ expected $ \ty -> do
        code <- p8
        actual <- signatureType
        op <- pStr
        component <- pStr
        _ <- p32
        when (code /= 26 || actual /= ty || null op || null component) $ pFail "opclass binding"
    pure (CatIndex n keys fl kind 0 pr opts)
  nfk <- p16
  fks <- forM [1 .. nfk] $ \_ -> do
    n <- pStr
    nl <- p16
    when (nl < 1) $ pFail "foreign key without columns"
    loc <- forM [1 .. nl] (const p16)
    when (any (>= ncol) loc) $ pFail "foreign key ordinal"
    parent <- pStr
    nr <- p16
    when (nr /= nl) $ pFail "foreign key arity"
    ref <- forM [1 .. nr] (const p16)
    acts <- p8
    when (acts .&. 0x80 /= 0 || acts .&. 7 > 4 || (acts `div` 8) .&. 7 > 4) $ pFail "foreign key actions"
    pure (CatFk n loc parent ref acts)
  nex <- p16
  exs <- forM [1 .. nex] $ \_ -> do
    n <- pStr
    ix <- pStr
    ne <- p16
    when (ne < 1) $ pFail "exclusion without elements"
    els <- forM [1 .. ne] $ \_ -> do
      o <- p16
      op <- p8
      when (o >= ncol || op > 1) $ pFail "exclusion element"
      pure (o, op)
    pure (CatExcl n ix els)
  pure (CatTable name cols pk checks ixs fks exs 0 0)
  where
    complementBits bs = 0xFF - sum [2 ^ b | b <- bs :: [Int]]
    signatureType = dirName <$> signatureEntry
    signatureEntry = do
      ix <- p16
      tm <- pI32
      when (ix >= length dir || tm /= -1) $ pFail "invalid signature type"
      pure (dir !! ix)
    hostDeps = do
      n <- p16
      when (n == 0) $ pFail "empty host dependency list"
      deps <- forM [1 .. n] $ \_ -> do
        fn <- pStr
        na <- p16
        refs <- forM [0 .. na] $ \_ -> do
          c <- p8
          t <- case c of
            26 -> signatureType
            27 -> pStr
            _ -> pFail "host dependency type"
          when (null t) $ pFail "empty slot"
          pure (c, t)
        _ <- pStr
        _ <- p32
        origin <- p8
        when (origin > 1 || (origin == 1 && any ((/= 27) . fst) refs)) $ pFail "invalid dependency origin"
        nr <- p16
        roles <- forM [1 .. nr] (const pStr)
        let valid role = null role || role == "::" || operatorSymbol role
        unless (nr > 0 && all valid roles && ordered roles) $ pFail "invalid dependency roles"
        pure (fn, map snd (take na refs), origin)
      unless (ordered deps) $ pFail "unordered dependencies"
    ordered xs = and (zipWith (<) xs (drop 1 xs))

collatableDesc :: TypeDesc -> Bool
collatableDesc td = case td of
  TScalar c _ _ _ _ _ -> c `elem` [4, 23]
  TArray (TScalar c _ _ _ _ _) -> c `elem` [4, 23]
  _ -> False

-- | The value-codec bytes of a constant default: a presence tag, then the type's body. Only the
-- length is needed here; the engine decodes it under the column's resolved type.
valueBytes :: TypeDesc -> P B.ByteString
valueBytes td = do
  start <- pPos
  tag <- p8
  case tag of
    1 -> pure ()
    0 -> bodyLen td
    _ -> pFail "default presence tag"
  end <- pPos
  P (\b i -> Right (slice start (end - start) b, i))
  where
    bodyLen d = case d of
      TScalar c _ _ _ _ _
        | c `elem` [1] -> () <$ pBytes 2
        | c `elem` [2, 13, 16] -> () <$ pBytes 4
        | c `elem` [3, 9, 10, 12, 24] -> () <$ pBytes 8
        | c == 5 -> () <$ pBytes 1
        | c `elem` [8, 11] -> () <$ pBytes 16
        | c `elem` [4, 7, 18, 20, 23] -> p16 >>= \n -> () <$ pBytes n
        | c == 6 -> do
            _ <- p8
            _ <- p16
            n <- p16
            () <$ pBytes (2 * n)
      _ -> pFail "a constant default of this type is not supported"

-- | A column-statistics entry's body (group 6), by the stats kind its key carries.
statsP :: Int -> P ()
statsP k =
  case k of
    0 -> do
      fl <- p8
      forM_ [1 .. 4 :: Int] (const p64)
      _ <- p32
      _ <- p32
      _ <- p16
      _ <- p16
      when (fl .&. 4 /= 0) (p64 >> p64 >> () <$ p16)
    1 -> p32 >> p16 >>= \n -> () <$ pBytes n
    2 -> p16 >>= \n -> () <$ pBytes n
    3 -> p64 >> p16 >>= \n -> () <$ pBytes n
    _ -> pFail "statistics kind"

-- | A view entry's body (group 7).
viewP :: String -> P CatView
viewP name = do
  n <- p16
  cols <- forM [1 .. n] $ \_ -> do
    c <- pStr
    fl <- p8
    when (fl .&. 0xFE /= 0) $ pFail "view column flags"
    d <- if fl .&. 1 /= 0 then Just <$> pStr32 else pure Nothing
    pure (c, d)
  def <- pStr32
  nd <- p16
  deps <- forM [1 .. nd] $ \_ -> do
    k <- p8
    when (k > 3) $ pFail "view dependency kind"
    dn <- pStr
    nc <- p16
    cs <- forM [1 .. nc] (const pStr)
    pure (k, dn, cs)
  co <- p8
  when (co > 2) $ pFail "view check option"
  vf <- p8
  when (vf .&. 0xFC /= 0) $ pFail "view flags"
  pure (CatView name cols def deps co vf)

-- B+trees ----------------------------------------------------------------------------------------

-- | Every leaf page of the tree rooted at `root`, in key order: (page, payload, item count, the
-- separator key that bounds it below). An interior's pointers resolve through the remap list; a page
-- reached twice is XX001.
treeLeaves :: Image -> Int -> Result [(Int, B.ByteString, Int, Maybe B.ByteString)]
treeLeaves im root = snd <$> go root Nothing S.empty
  where
    go i lower seen = do
      when (S.member i seen) $ bad "B-tree cycle"
      p <- pageAt im i
      let n = u32At p 4
          seen' = S.insert i seen
      case B.index p 0 of
        2 -> do
          when (n < 1) $ bad "empty leaf"
          Right (seen', [(i, B.drop 16 p, n, lower)])
        3 -> do
          let ptr k = M.findWithDefault (u32At p (16 + 4 * k)) (i, k) (imRemap im)
              dirAt = 16 + 4 * (n + 1)
              blobAt = dirAt + 4 * n
          when (blobAt > B.length p) $ bad "interior directory past page"
          let ends = [u32At p (dirAt + 4 * k) | k <- [0 .. n - 1]]
              starts = 0 : ends
          when (any (\e -> blobAt + e > B.length p) ends || or (zipWith (>) starts ends)) $ bad "interior separator directory"
          let sepAt k = slice (blobAt + starts !! k) (ends !! k - starts !! k) p
          when (any (\((pa, sl), _) -> pa == i && sl > n) (M.toList (imRemap im))) $ bad "remap slot past interior"
          foldl (\acc k -> do
              (s, ls) <- acc
              (s', ls') <- go (ptr k) (if k == 0 then lower else Just (sepAt (k - 1))) s
              Right (s', ls ++ ls')) (Right (seen', [])) [0 .. n]
        _ -> bad "B-tree page type"

-- | An overflow chain's stored bytes (format.md "Large values"); a page reached twice is XX001.
overflowBytes :: Image -> Int -> Int -> Result B.ByteString
overflowBytes im first len = go first len S.empty []
  where
    go _ 0 _ acc = Right (B.concat (reverse acc))
    go 0 _ _ _ = bad "overflow chain ends early"
    go i remaining seen acc = do
      when (S.member i seen) $ bad "overflow chain cycle"
      p <- pageAt im i
      unless (B.index p 0 == 4) $ bad "overflow page type"
      let n = u32At p 4
          take' = min n remaining
      when (n > imPageSize im - 16 || n == 0) $ bad "overflow page count"
      go (u32At p 8) (remaining - take') (S.insert i seen) (B.take take' (B.drop 16 p) : acc)

_unused :: Bool
_unused = isJust (Nothing :: Maybe ())
