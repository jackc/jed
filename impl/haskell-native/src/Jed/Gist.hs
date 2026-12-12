-- | The GiST access method's opclass seam and resident R-tree (spec/design/gist.md).
--
-- The first fill builds from sorted leaves. Later statements retain the tree and copy the
-- paths they change. The flat leaf keys remain the index's pending-write identities.
module Jed.Gist
  ( GBound (..)
  , GStrategy (..)
  , GQuery (..)
  , GOp (..)
  , gistOpFor
  , gistLeafEntry
  , decodeGistLeaf
  , GTree
  , buildGist
  , insertGist
  , removeGist
  , coversGist
  , searchGist
  , encodeTuple
  , tupleUnion
  , descendComp
  , leafMatches
  , gistFanout
  , gistNodeCount
  ) where

import Control.Exception (bracket_, finally, throwIO)
import Control.Monad (when)
import qualified Data.ByteString as B
import qualified Data.ByteString.Builder as BB
import qualified Data.ByteString.Lazy as BL
import Data.Functor.Identity (runIdentity)
import Data.IORef
import Data.Int (Int64)
import Data.List (sortBy)
import Jed.Compare (rangeCompare, rangeContains, rangeOverlaps, rangeUnion)
import Jed.Encoding
import Jed.Error
import Jed.Gen.Costs
import Jed.Meter
import Jed.Types
import Jed.Value

-- | The (N+1)-th entry of a node triggers a median split (gist.md §4.1).
gistFanout :: Int
gistFanout = 4

-- | One column's bounding key: a range (range_ops) or [min, max] over the order-preserving key
-- encoding (the scalar `=` opclass).
-- A host bound carries its opclass's union (host-types.md §7).
data GBound = GRange SqlRange | GScalar B.ByteString B.ByteString | GHost (B.ByteString -> B.ByteString -> B.ByteString) B.ByteString

data GStrategy = GOverlaps | GContains | GEqual | GHostOp String
  deriving (Eq)

data GQuery = QRange SqlRange | QScalar B.ByteString | QHost (B.ByteString -> Bool) | QAll -- ^ QAll: an unconstrained component

-- | A column's opclass: range_ops over a range type, or scalar `=`.
data GOp = OpRange SqlType | OpScalar | OpHost GistRoutines

gistOpFor :: SqlType -> GOp
gistOpFor t
  | tKind t == KRange = OpRange t
  | Just g <- hostInfo t >>= hiGist = OpHost g
  | otherwise = OpScalar

encodeComp :: GOp -> GBound -> B.ByteString
encodeComp op b = case (op, b) of
  (OpRange rt, GRange r) -> either (const B.empty) id (encodeBody (Value rt (DRange r)))
  (_, GScalar lo hi) -> BL.toStrict (BB.toLazyByteString (u16 lo <> BB.byteString lo <> u16 hi <> BB.byteString hi))
  (_, GHost _ x) -> BL.toStrict (BB.toLazyByteString (u16 x <> BB.byteString x))
  _ -> B.empty
  where
    u16 x = BB.word16BE (fromIntegral (B.length x))

encodeTuple :: [GOp] -> [GBound] -> B.ByteString
encodeTuple ops bs = B.concat (zipWith encodeComp ops bs)

-- | A row's leaf entry key: the tuple bound's bytes, then the storage key.
gistLeafEntry :: [GOp] -> [GBound] -> B.ByteString -> B.ByteString
gistLeafEntry ops bs skey = encodeTuple ops bs `B.append` skey

-- | Decode a leaf entry key back to its bound tuple and storage key.
decodeGistLeaf :: [GOp] -> B.ByteString -> Result ([GBound], B.ByteString)
decodeGistLeaf ops key = runReader reader key
  where
    reader = do
      bs <- mapM comp ops
      rest <- rRemaining >>= rRaw
      pure (bs, rest)
    comp op = case op of
      OpRange rt -> do
        v <- decodeBody rt
        pure (case vDatum v of
          DRange r -> GRange r
          _ -> GRange (SqlRange True Nothing Nothing False False))
      OpScalar -> do
        a <- rU16 >>= rRaw
        b <- rU16 >>= rRaw
        pure (GScalar a b)
      OpHost g -> GHost (grUnion g) <$> (rU16 >>= rRaw)

compCmp :: GBound -> GBound -> Ordering
compCmp a b = case (a, b) of
  (GRange x, GRange y) -> rangeCompare x y
  (GScalar x1 x2, GScalar y1 y2) -> compare x1 y1 <> compare x2 y2
  (GHost _ x, GHost _ y) -> compare x y
  _ -> EQ

tupleCmp :: [GBound] -> [GBound] -> Ordering
tupleCmp xs ys = mconcat (zipWith compCmp xs ys)

compUnion :: GBound -> GBound -> GBound
compUnion a b = case (a, b) of
  (GRange x, GRange y) -> GRange (either (const x) id (rangeUnion False x y))
  (GScalar x1 x2, GScalar y1 y2) -> GScalar (min x1 y1) (max x2 y2)
  (GHost f x, GHost _ y) -> GHost f (f x y)
  _ -> a

tupleUnion :: [GBound] -> [GBound] -> [GBound]
tupleUnion = zipWith compUnion

-- Tree --------------------------------------------------------------------------------------------

data GNode = GLeaf [([GBound], B.ByteString)] | GInner [([GBound], GNode)]

newtype GTree = GTree GNode

nodeUnion :: GNode -> [GBound]
nodeUnion n = case n of
  GLeaf es -> foldl1 tupleUnion (map fst es)
  GInner cs -> foldl1 tupleUnion (map fst cs)

subtreeMinSkey :: GNode -> B.ByteString
subtreeMinSkey n = case n of
  GLeaf es -> minimum (map snd es)
  GInner cs -> minimum (map (subtreeMinSkey . snd) cs)

sortLeaf :: [([GBound], B.ByteString)] -> [([GBound], B.ByteString)]
sortLeaf = sortBy (\(a, k) (b, l) -> tupleCmp a b <> compare k l)

sortChildren :: [([GBound], GNode)] -> [([GBound], GNode)]
sortChildren = sortBy (\(a, x) (b, y) -> tupleCmp a b <> compare (subtreeMinSkey x) (subtreeMinSkey y))

-- | The child whose union merged with the entry has the smallest serialized bound (ties: the
-- lower slot).
chooseChild :: [GOp] -> [([GBound], GNode)] -> [GBound] -> Int
chooseChild ops cs b =
  snd (foldl1 (\x y -> if fst y < fst x then y else x) [(encodeTuple ops (tupleUnion u b), i) | (i, (u, _)) <- zip [0 ..] cs])

type Child = ([GBound], GNode)
type Split = (GNode, Maybe Child)

-- Only the bulk build uses subtree minima. An edit keeps the old slot order on ties.
sortSlots :: [Child] -> [Child]
sortSlots = sortBy (\(a, _) (b, _) -> tupleCmp a b)

insertTree :: Monad m => (GNode -> m Split -> m Split) -> ([Child] -> [Child]) -> [GOp] -> GTree -> ([GBound], B.ByteString) -> m GTree
insertTree visit order ops (GTree root) (b, skey) = do
  (left, sibling) <- descend root
  pure $ case sibling of
    Nothing -> GTree left
    Just right -> GTree (GInner (order [(nodeUnion left, left), right]))
  where
    descend node = visit node $ case node of
      GLeaf es -> pure $! splitIf (GLeaf (sortLeaf (es ++ [(b, skey)])))
      GInner cs -> do
        let i = chooseChild ops cs b
        (child', sib) <- descend (snd (cs !! i))
        let cs1 = [if j == i then (nodeUnion child', child') else c | (j, c) <- zip [0 ..] cs]
        pure $! splitIf (GInner (order (cs1 ++ maybe [] pure sib)))
    splitIf n = case n of
      GLeaf es | length es > gistFanout ->
        let mid = (length es + 1) `div` 2
            right = GLeaf (drop mid es)
         in (GLeaf (take mid es), Just (nodeUnion right, right))
      GInner cs | length cs > gistFanout ->
        let mid = (length cs + 1) `div` 2
            right = GInner (drop mid cs)
         in (GInner (take mid cs), Just (nodeUnion right, right))
      _ -> (n, Nothing)

-- | The canonical build: leaves sorted by (bound total order, storage key), inserted in turn.
buildGist :: [GOp] -> [([GBound], B.ByteString)] -> GTree
buildGist ops entries = foldl' add (GTree (GLeaf [])) (sortLeaf entries)
  where
    add tree e = runIdentity (insertTree (const id) sortChildren ops tree e)

-- Each active frame holds one payload. Visited identities survive until the
-- end of the search, even for a branch that did not contain the key.
data Visits = Visits Meter Int64 (IORef Int64)

withVisits :: Meter -> Int -> (Visits -> IO a) -> IO a
withVisits m capacity action = do
  held <- newIORef 0
  action (Visits m (fromIntegral capacity) held)
    `finally` (readIORef held >>= releaseBytes m "GiST visited")

visitNode :: Visits -> GNode -> IO a -> IO a
visitNode (Visits m cap held) node action = do
  chargeN m costPageRead
  bracket_ (admitBytes m "GiST frame" cap) (releaseBytes m "GiST frame" cap) $ do
    admitBytes m "GiST visited" (memoryEntry + 4)
    modifyIORef' held (+ (memoryEntry + 4))
    case node of
      GInner _ -> chargeN m costGistDescent
      GLeaf _ -> pure ()
    action

insertGist :: Meter -> Int -> [GOp] -> GTree -> ([GBound], B.ByteString) -> IO GTree
insertGist m cap ops tree e@(bounds, key) = withVisits m cap $ \visits -> do
  let visit node action = visitNode visits node $ do
        case node of
          GLeaf es -> when (any (\(bs, k) -> k == key && tupleCmp bounds bs == EQ) es) $
            throwIO (corrupt "duplicate GiST entry")
          GInner _ -> pure ()
        action
  insertTree visit sortSlots ops tree e

-- Native bounds can rule out a branch before any host union is called.
coversGist :: [GOp] -> [GBound] -> [GBound] -> Bool
coversGist ops parent old = all native triples && all host triples
  where
    triples = zip3 ops parent old
    native (OpHost _, _, _) = True
    native (_, p, b) = compCmp (compUnion p b) p == EQ
    host (OpHost g, GHost _ p, GHost _ b) = not (grCanonicalUnion g) || B.null p || grUnion g p b == p
    host _ = True

removeGist :: Meter -> Int -> [GOp] -> GTree -> ([GBound], B.ByteString) -> IO GTree
removeGist m cap ops (GTree root) (bounds, key) = do
  result <- withVisits m cap (\v -> descend v root)
  case result of
    Nothing -> throwIO (corrupt "missing GiST entry")
    Just edited -> withVisits m cap (\v -> GTree <$> collapse v edited)
  where
    descend v node = visitNode v node $ case node of
      GLeaf es -> case break (\(bs, k) -> k == key && tupleCmp bounds bs == EQ) es of
        (_, []) -> pure Nothing
        (before, _ : after) -> pure (Just (GLeaf (before ++ after)))
      GInner cs -> search v [] cs
    search _ _ [] = pure Nothing
    search v before (child@(cover, n) : rest) = do
      hit <- if coversGist ops cover bounds then descend v n else pure Nothing
      case hit of
        Nothing -> search v (child : before) rest
        Just edited -> do
          let keep = case edited of
                GLeaf [] -> []
                GInner [] -> []
                _ -> [(nodeUnion edited, edited)]
          pure (Just (GInner (sortSlots (reverse before ++ keep ++ rest))))
    collapse v (GInner [(_, child)]) = visitNode v child (pure ()) >> collapse v child
    collapse _ (GInner []) = pure (GLeaf [])
    collapse _ n = pure n

descendComp :: GBound -> GQuery -> GStrategy -> Bool
descendComp u q s = case (u, q, s) of
  (_, QAll, _) -> True
  (GRange r, QRange qr, _) | s /= GEqual -> rangeOverlaps r qr
  (GScalar lo hi, QScalar k, GEqual) -> lo <= k && k <= hi
  (GHost _ x, QHost f, _) -> f x
  _ -> False

matchComp :: GBound -> GQuery -> GStrategy -> Bool
matchComp b q s = case (b, q, s) of
  (_, QAll, _) -> True
  (GRange r, QRange qr, GOverlaps) -> rangeOverlaps r qr
  (GRange r, QRange qr, GContains) -> rangeContains r qr
  (GScalar lo _, QScalar k, GEqual) -> lo == k
  -- a host leaf is a candidate when consistent says so; every candidate is rechecked
  (GHost _ x, QHost f, _) -> f x
  _ -> False

-- | The exact per-column operators of a leaf (a conjunction).
leafMatches :: [GBound] -> [GQuery] -> [GStrategy] -> Bool
leafMatches bs qs ss = and (zipWith3 matchComp bs qs ss)

-- | Consistent descent: (matching storage keys, nodes visited, interior nodes visited).
searchGist :: GTree -> [GQuery] -> [GStrategy] -> ([B.ByteString], Int, Int)
searchGist (GTree root) qs ss = go root
  where
    go n = case n of
      GLeaf es -> ([k | (b, k) <- es, leafMatches b qs ss], 1, 0)
      GInner cs ->
        let parts = [go c | (u, c) <- cs, and (zipWith3 descendComp u qs ss)]
         in (concat [k | (k, _, _) <- parts], 1 + sum [a | (_, a, _) <- parts], 1 + sum [b | (_, _, b) <- parts])

-- | The R-tree's node count: the pages a commit writes for it (memory.md §8.2).
gistNodeCount :: GTree -> Int
gistNodeCount (GTree n) = go n
  where
    go (GLeaf _) = 1
    go (GInner cs) = 1 + sum (map (go . snd) cs)
