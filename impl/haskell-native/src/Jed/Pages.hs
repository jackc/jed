{-# LANGUAGE ExistentialQuantification #-}

-- | Committed storage of in-memory domains (memory.md §8, Q4): the page high-water a copy-on-write
-- commit would leave, and the `max_storage_bytes` admission (54P06).
--
-- This core keeps its trees in memory and writes no pages, so it models the commit planner by
-- counts. A commit writes every tree node that changed since the last commit (copy-on-write: the
-- path an edit rebuilt), a fresh overflow chain for each newly stored out-of-line value, the whole
-- R-tree of every GiST index, and the catalog tree's dirty nodes (format v56: the entries a commit
-- puts or deletes, catalog-tree.md). Its page ids come from the free list first,
-- then the high-water. The ids themselves are unobservable: the high-water, the free-list length and
-- the live-page count depend only on how many pages each commit takes. A node is "changed" when the
-- committed version does not share it — tracked by object identity, since an edit here rebuilds
-- exactly the nodes it touches and shares the rest.
module Jed.Pages
  ( PageModel
  , newPageModel
  , setStorageLimit
  , commitPages
  , storageBytes
  ) where

import Control.Exception (evaluate, throwIO)
import Control.Monad (foldM, forM, unless, when)
import qualified Data.ByteString as B
import Data.Int (Int64)
import Data.IORef
import qualified Data.IntMap.Strict as IM
import Data.List (sort, sortOn)
import qualified Data.Set as S
import qualified Data.Map.Strict as M
import Jed.Ast (Name)
import Jed.Catalog
import Jed.Error
import Jed.Encoding (corrupt)
import Jed.Gist (buildGist, decodeGistLeaf, gistNodeCount, gistOpFor)
import Jed.Storage.Cell
import Jed.Storage.Leaf (Entry (..))
import Jed.Storage.Tree
import Jed.Types
import Jed.Lz4 (lz4Compress)
import qualified Jed.Utf8 as U
import System.Mem.StableName
import System.Environment (lookupEnv)
import System.IO (hPutStrLn, stderr)
import System.IO.Unsafe (unsafePerformIO)

data SN = forall a. SN (StableName a)

type Seen = IM.IntMap [SN]

-- | One in-memory domain's page accounting (main or an attachment).
data Domain = Domain
  { dHw :: !Int -- ^ page_count: meta slots, live pages and free pages
  , dFree :: !Int -- ^ the free-list length
  , dLiveAt :: !Int -- ^ the reachable page count at the last compaction (the trigger basis)
  , dSeen :: Seen -- ^ every node and stored value a commit has given a page
  , dCommitted :: !Bool -- ^ a commit has run (before one, nothing is orphaned)
  , dLimit :: !Int64 -- ^ max_storage_bytes; <= 0 unlimited
  }

type PageModel = IORef (M.Map String Domain)

pageSize, firstBody :: Int
pageSize = 8192
firstBody = 2

compactMinPages, compactGrowth :: Int
compactMinPages = 16
compactGrowth = 2

-- | An empty image: two meta slots and the catalog tree's one leaf (the database entry).
freshDomain :: Domain
freshDomain = Domain 3 0 1 IM.empty False 0

newPageModel :: IO PageModel
newPageModel = newIORef M.empty

setStorageLimit :: PageModel -> String -> Int64 -> IO ()
setStorageLimit ref name n = modifyIORef' ref (\m -> M.insert name ((M.findWithDefault freshDomain name m) {dLimit = n}) m)

-- | The deterministic gauge (memory.md §8.6): page_count × page_size.
storageBytes :: PageModel -> String -> IO Int64
storageBytes ref name = (\m -> fromIntegral (dHw (M.findWithDefault freshDomain name m)) * fromIntegral pageSize) <$> readIORef ref

-- Domains of a snapshot -------------------------------------------------------------------------

domainOf :: Table -> Maybe String
domainOf t
  | tblTemp t = Nothing
  | otherwise = case splitAttachKey (tblName t) of
      Just (db, _) -> Just db
      Nothing -> Just "main"

domainTables :: String -> Snapshot -> M.Map Name Table
domainTables d s = M.filter (\t -> domainOf t == Just d) (snTables s)

-- | Whether a commit changes the domain: a table added, dropped or rewritten, or (main) a type,
-- view or sequence.
domainDirty :: String -> Snapshot -> Snapshot -> IO Bool
domainDirty d old new = do
  let ot = domainTables d old
      nt = domainTables d new
  tablesDiffer <- mapsDiffer ot nt
  if tablesDiffer || d /= "main"
    then pure tablesDiffer
    else do
      a <- mapsDiffer (snTypes old) (snTypes new)
      b <- mapsDiffer (snViews old) (snViews new)
      c <- mapsDiffer (snSequences old) (snSequences new)
      pure (a || b || c)

mapsDiffer :: M.Map Name a -> M.Map Name a -> IO Bool
mapsDiffer a b
  | M.keys a /= M.keys b = pure True
  | otherwise = or <$> mapM (\(x, y) -> not <$> same x y) (zip (M.elems a) (M.elems b))

same :: a -> a -> IO Bool
same x y = do
  x' <- evaluate x
  y' <- evaluate y
  (==) <$> makeStableName x' <*> makeStableName y'

-- Identity sets ----------------------------------------------------------------------------------

nameOf :: a -> IO SN
nameOf x = SN <$> (evaluate x >>= makeStableName)

member :: SN -> Seen -> Bool
member (SN s) seen = any (\(SN t) -> eqStableName s t) (IM.findWithDefault [] (hashStableName s) seen)

insertSN :: Seen -> SN -> Seen
insertSN seen sn@(SN s) = IM.insertWith (++) (hashStableName s) [sn] seen

-- Counting --------------------------------------------------------------------------------------

chainPages :: Cell -> Int
chainPages c
  | cellExternal c = let cap = fromIntegral (chainCapacity pageSize) in max 1 ((cStoredLen c + cap - 1) `div` cap)
  | otherwise = 0

-- | A tree's pages a commit writes (its nodes the last commit did not), with their identities.
dirtyTree :: Seen -> Tree -> IO (Int, [SN])
dirtyTree seen t = maybe (pure (0, [])) go (tRoot t)
  where
    go n0 = do
      n <- evaluate n0
      sn <- nameOf n
      if member sn seen
        then pure (0, [])
        else case n of
          Leaf _ es -> do
            cs <- forM es $ \e -> do
              cells <- evaluate (rowCells (eRow e))
              fmap concat . forM cells $ \c0 -> do
                c <- evaluate c0
                if cellExternal c
                  then do
                    csn <- nameOf c
                    pure [(if member csn seen then 0 else chainPages c, csn)]
                  else pure []
            let flat = concat cs
            pure (1 + sum (map fst flat), sn : map snd flat)
          Inner _ _ kids -> do
            rs <- mapM go kids
            pure (1 + sum (map fst rs), sn : concatMap snd rs)

-- | Every identity a tree holds (a compaction's rebuilt set).
treeNames :: Tree -> IO [SN]
treeNames t = snd <$> dirtyTree IM.empty t

-- | A tree's live pages: its nodes and its out-of-line values' chains.
treePages :: Tree -> Int
treePages t = case tRoot t of
  Nothing -> 0
  Just r -> nodeCount r + sum [chainPages c | e <- treeEntries t, c <- rowCells (eRow e)]

gistPages :: Index -> Int
gistPages ix =
  let ops = [gistOpFor (ikType k) | k <- ixKeys ix]
      leaves = [lf | e <- treeEntries (ixTree ix), Right lf <- [decodeGistLeaf ops (eKey e)]]
   in if tCount (ixTree ix) == 0 then 0 else gistNodeCount (maybe (buildGist ops leaves) id (ixGistTree ix))

-- | The trees of a domain in commit order: tables by name, each data tree then its ordered and GIN
-- index trees (a GiST index is counted whole, apart).
domainTrees :: M.Map Name Table -> [Tree]
domainTrees ts = concat [tblRows t : [ixTree ix | ix <- sortIx (tblIndexes t), ixKind ix /= 2] | t <- M.elems ts]
  where
    sortIx = id

domainGist :: M.Map Name Table -> Int
domainGist ts = sum [gistPages ix | t <- M.elems ts, ix <- tblIndexes t, ixKind ix == 2]

-- | The live pages of a committed domain: every tree, every GiST R-tree, the catalog tree.
livePages :: String -> Snapshot -> IO Int
livePages d s = do
  let ts = domainTables d s
  cat <- catalogPages d s
  pure (sum (map treePages (domainTrees ts)) + domainGist ts + cat)

-- Catalog ----------------------------------------------------------------------------------------

-- | A catalog entry's key (format.md "Catalog", v56): group, name, and the statistics suffix.
-- Ordered as the tree orders them (a name's code points order as its UTF-8 bytes do).
data CatKey = CatKey !Int Name [Int]
  deriving (Eq, Ord)

-- | One catalog entry as this model sees it: its key, its estimated record bytes (the key plus the
-- body), a textual fingerprint and the identities of the objects it records. An entry changed when
-- its fingerprint or any identity differs from the committed one.
data CatRec = CatRec {crKey :: CatKey, crBody :: Int, crText :: String, crIds :: [SN], crPayload :: Maybe B.ByteString}

-- | An entry whose body length is estimated (no payload to compress).
catRec :: CatKey -> Int -> String -> [SN] -> CatRec
catRec k b t i = CatRec k b t i Nothing

-- | An entry whose body is encoded exactly (format.md "Catalog"): the planner may compress it.
catRecExact :: CatKey -> B.ByteString -> String -> [SN] -> CatRec
catRecExact k b t i = CatRec k (B.length b) t i (Just b)

u8B :: Int -> B.ByteString
u8B n = B.singleton (fromIntegral n)

u16B :: Int -> B.ByteString
u16B n = B.pack [fromIntegral (n `div` 256 `mod` 256), fromIntegral (n `mod` 256)]

u32B :: Int -> B.ByteString
u32B n = B.pack [fromIntegral ((n `div` (256 ^ i)) `mod` 256) | i <- [3, 2, 1, 0 :: Int]]

strB :: String -> B.ByteString
strB x = let b = U.encode x in u16B (B.length b) <> b

str32B :: String -> B.ByteString
str32B x = let b = U.encode x in u32B (B.length b) <> b

-- | A type reference's bytes (format.md "Type reference", v74): code 26 then the directory index and
-- typmod; containers and user types by their codes. The directory index is not tracked (0).
typeRefB :: SqlType -> B.ByteString
typeRefB t = case tKind t of
  KArray -> u8B 15 <> maybe (u8B 26 <> u16B 0 <> u32B 0xFFFFFFFF) typeRefB (tElement t)
  KRange -> u8B 17 <> u8B 26 <> u16B 0 <> u32B 0xFFFFFFFF
  KComposite -> u8B 14 <> strB (maybe "" id (tName t))
  KEnum -> u8B 21 <> strB (maybe "" id (tName t))
  _ -> u8B 26 <> u16B 0 <> u32B (if tMaxLength t >= 0 then tMaxLength t else if tPrecision t >= 0 then tPrecision t else 0xFFFFFFFF)

-- | A table definition entry's body (group 4), as tableP reads it.
tableDefB :: Table -> B.ByteString
tableDefB t =
  B.concat
    ( [u16B (length (tblColumns t))]
        ++ [ strB (colName c) <> (\r -> B.take 1 r <> u8B (colFlags c) <> B.drop 1 r) (typeRefB (colType c))
               <> maybe B.empty (const (B.replicate 16 0)) (colDefault c)
               <> (if colCollation c /= "C" then strB (colCollation c) else B.empty)
           | c <- tblColumns t
           ]
        ++ [u16B (length (tblPrimaryKey t))] ++ map u16B (tblPrimaryKey t)
        ++ [u16B (length (tblChecks t))] ++ [strB (chkName c) <> strB (chkText c) <> u8B 0 | c <- tblChecks t]
        ++ [u16B (length (tblIndexes t))] ++ [strB (ixName ix) <> u16B (length (ixKeys ix)) <> B.concat [u16B (max 0 (ikColumn k)) | k <- ixKeys ix] <> u8B 0 <> u8B (ixKind ix) | ix <- tblIndexes t]
        ++ [u16B (length (tblForeignKeys t))] ++ [strB (fkName f) <> u16B (length (fkLocal f)) <> B.concat (map u16B (fkLocal f)) <> strB (fkParent f) <> u16B (length (fkReferenced f)) <> B.concat (map u16B (fkReferenced f)) <> u8B 0 | f <- tblForeignKeys t]
        ++ [u16B 0]
    )
  where
    colFlags c = (if maybe False (const True) (colDefault c) then 8 else 0) + (if colCollation c /= "C" then 0x40 else 0) + (if colNotNull c then 2 else 0)

-- | A view entry's body (group 7), as viewP reads it.
viewB :: View -> B.ByteString
viewB v =
  B.concat
    ( [u16B (length (viewColumns v))]
        ++ [strB (vcName c) <> u8B 0 | c <- viewColumns v]
        ++ [str32B (viewDefinition v), u16B (length (viewDeps v))]
        ++ [u8B k <> strB dn <> u16B 0 | (k, dn) <- viewDeps v]
        ++ [u8B (viewCheckOption v), u8B (viewFlags v)]
    )

-- | The catalog entries of a domain, in key order. Body sizes follow the entry layouts of
-- format.md (estimated where a field's length is not tracked, e.g. a CHECK's text).
catalogEntries :: String -> Snapshot -> IO [CatRec]
catalogEntries d s = do
  let ts = M.elems (domainTables d s)
      main = d == "main"
      base t = maybe (tblName t) snd (splitAttachKey (tblName t))
      str x = 2 + length x
  types <- if main then forM (M.toList (snTypes s)) (\(n, ty) -> catRec (CatKey 1 n []) 64 "" . pure <$> nameOf ty) else pure []
  seqs <- if main then forM (M.toList (snSequences s)) (\(n, q) -> catRec (CatKey 2 n []) (8 * 6 + 1 + 4) "" . pure <$> nameOf q) else pure []
  defs <- forM ts $ \t -> do
    let body =
          2
            + sum [str (colName c) + 2 + 4 + maybe 0 (const 16) (colDefault c) + (if colCollation c /= "C" then str (colCollation c) else 0) | c <- tblColumns t]
            + 2 + 2 * length (tblPrimaryKey t)
            + 2 + sum [str (chkName c) + length (chkText c) + 3 | c <- tblChecks t]
            + 2 + sum [str (ixName ix) + 2 + 2 * length (ixKeys ix) + 1 + 1 | ix <- tblIndexes t]
            + 2 + sum [str (fkName f) + 2 + 2 * length (fkLocal f) + str (fkParent f) + 2 + 2 * length (fkReferenced f) + 1 | f <- tblForeignKeys t]
            + 2
        text =
          show [(colName c, show (colType c), colCollation c, isJustDefault c) | c <- tblColumns t]
            ++ show (tblPrimaryKey t, map chkName (tblChecks t), [(ixName ix, length (ixKeys ix)) | ix <- tblIndexes t], map fkName (tblForeignKeys t))
    pure ((catRecExact (CatKey 4 (base t) []) (tableDefB t) text []) {crBody = max body (B.length (tableDefB t))})
  states <- forM ts $ \t -> do
    roots <- mapM treeId (tblRows t : map ixTree (tblIndexes t))
    pure (catRec (CatKey 5 (base t) []) (12 + 4 * length (tblIndexes t)) (show (tCount (tblRows t))) roots)
  stats <- fmap concat . forM ts $ \t -> do
    sid <- nameOf (tblStats t)
    pure
      [ catRec (CatKey 6 (base t) [o, kind, item]) size "" [sid]
      | (o, cs) <- M.toList (tblStats t)
      , (kind, item, size) <-
          (0, 0, 41 + maybe 0 (const 18) (csTerms cs))
            : [(1, i, 7 + B.length k) | (i, (_, k, _)) <- zip [0 ..] (csMcv cs)]
            ++ [(2, i, 3 + B.length k) | (i, (_, k)) <- zip [0 ..] (csHistogram cs)]
            ++ [(3, i, 10 + B.length term) | (i, (term, _)) <- zip [0 ..] (maybe [] tsEntries (csTerms cs))]
      ]
  views <- if main then forM (M.toList (snViews s)) (\(n, v) -> catRecExact (CatKey 7 n []) (viewB v) "" . pure <$> nameOf v) else pure []
  pure (catRec (CatKey 0 "" []) 0 "" [] : types ++ seqs ++ sortOn crKey (defs ++ states) ++ stats ++ views)
  where
    isJustDefault c = maybe False (const True) (colDefault c)
    treeId tr = case tRoot tr of
      Nothing -> nameOf ()
      Just n -> nameOf n

-- | The record bytes an entry stores in its leaf, and the overflow pages of a body past the record
-- target (format.md "Large values", K = 1).
catRecordSize :: CatRec -> (Int, Int)
catRecordSize r =
  let CatKey _ n sfx = crKey r
      key = 1 + (if null n && null sfx then 0 else length n + 2) + (if null sfx then 0 else 5)
      body = crBody r
      target = (pageSize - 16 - 12 - 16) `div` 2
      cap = fromIntegral (chainCapacity pageSize)
      -- the compress pass (format.md "Large values"): a payload of 32+ bytes adopts its LZ4 block
      -- when 7 + comp_len is smaller than its 3-byte-framed plain form
      compressed = case crPayload r of
        Just p | body > target && B.length p >= 32 -> let c = B.length (lz4Compress p) in if 7 + c < 3 + body then Just c else Nothing
        _ -> Nothing
   in case compressed of
        Just c | c + 4 <= target -> (key + 4 + c + 4, 0)
        Just c -> (key + 4 + 24, (c + cap - 1) `div` cap)
        Nothing -> if body > target then (key + 4 + 20, (body + cap - 1) `div` cap) else (key + 4 + body, 0)

-- | Pack the entries into leaves in key order: each entry's leaf index, and the leaf count.
catalogLeaves :: [CatRec] -> ([Int], Int)
catalogLeaves rs = go rs 0 0 []
  where
    cap = pageSize - 16 - 8
    go [] leaf _ acc = (reverse acc, leaf + 1)
    go (r : rest) leaf cur acc =
      let (sz, _) = catRecordSize r
       in if cur > 0 && cur + sz > cap then go rest (leaf + 1) sz (leaf + 1 : acc) else go rest leaf (cur + sz) (leaf : acc)

-- | The catalog tree's live pages: its leaves, one interior level per ~400 leaves above one leaf,
-- and the overflow pages of out-of-line bodies.
catalogPagesOf :: [CatRec] -> Int
catalogPagesOf rs =
  let (_, leaves) = catalogLeaves rs
   in leaves + interiorsOver leaves + sum (map (snd . catRecordSize) rs)

interiorsOver :: Int -> Int
interiorsOver leaves
  | leaves <= 1 = 0
  | otherwise = let up = (leaves + 399) `div` 400 in up + interiorsOver up

catalogPages :: String -> Snapshot -> IO Int
catalogPages d s = catalogPagesOf <$> catalogEntries d s

-- | A commit's catalog edit (format.md "Catalog", Commit): it puts every entry that is new or
-- changed and deletes every committed key the new catalog lacks, writing each catalog leaf one of
-- them lands in (a deleted key, the leaf its neighbour now holds) and the interiors above them,
-- plus a changed out-of-line body's chain. Returns the pages written and whether the edits add an
-- entry or lengthen a body (memory.md §8.3's repair-exemption clause, v56).
catalogWritten :: String -> Snapshot -> Snapshot -> IO (Int, Bool)
catalogWritten d old new = do
  olds <- catalogEntries d old
  news <- catalogEntries d new
  let oldMap = M.fromList [(crKey r, r) | r <- olds]
      newKeys = S.fromList (map crKey news)
      (leafOf, leaves) = catalogLeaves news
      changed r = case M.lookup (crKey r) oldMap of
        Nothing -> True
        Just o -> crText o /= crText r || crBody o /= crBody r || length (crIds o) /= length (crIds r) || not (and (zipWith eqSN (crIds o) (crIds r)))
      dirtyPut = [(l, r) | (l, r) <- zip leafOf news, changed r]
      -- a deleted key's leaf: the leaf of the last surviving key before it
      keyed = zip (map crKey news) leafOf
      deletedLeaves = [maybe 0 snd (lastBefore k keyed) | k <- M.keys oldMap, not (S.member k newKeys)]
      -- copy-on-write splits (format.md "Fan-out"): every new leaf holding a key of a dirty old leaf
      -- (one a put lands in or a delete leaves) is written, so a split writes both halves
      (oldLeafOf, _) = catalogLeaves olds
      oldStarts = [crKey r | (i, (l, r)) <- zip [0 :: Int ..] (zip oldLeafOf olds), i == 0 || oldLeafOf !! (i - 1) /= l]
      oldLeafIx k = max 0 (length (takeWhile (<= k) oldStarts) - 1)
      dirtyOld = S.fromList ([oldLeafIx (crKey r) | (_, r) <- dirtyPut] ++ [oldLeafIx k | k <- M.keys oldMap, not (S.member k newKeys)])
      splitLeaves = [l | (l, r) <- zip leafOf news, not (null olds), S.member (oldLeafIx (crKey r)) dirtyOld]
      dirtyLeaves = S.fromList (map fst dirtyPut ++ deletedLeaves ++ splitLeaves)
      chains = sum [snd (catRecordSize r) | (_, r) <- dirtyPut]
      written = if S.null dirtyLeaves then 0 else S.size dirtyLeaves + (if leaves > 1 then levels leaves else 0) + chains
      grows = or [maybe True (\o -> crBody r > crBody o) (M.lookup (crKey r) oldMap) | r <- news]
  pure (written, grows)
  where
    eqSN (SN a) (SN b) = eqStableName a b
    lastBefore k xs = case takeWhile ((< k) . fst) xs of
      [] -> Nothing
      ys -> Just (last ys)
    levels n = if n <= 1 then 0 else 1 + levels ((n + 399) `div` 400)

-- The commit --------------------------------------------------------------------------------------

data Plan = Plan
  { plDomain :: String
  , plState :: Domain -- ^ after any forced compaction
  , plHw :: Int
  , plFree :: Int
  , plNames :: [SN]
  }

-- | Admit a commit's page allocation in every dirty in-memory domain (memory.md §8.3), attachments
-- by name and then main, before anything is published; a rejection in any domain is 54P06 and
-- publishes none. On success each domain adopts its plan and runs its periodic compaction.
commitPages :: PageModel -> Snapshot -> Snapshot -> IO ()
commitPages ref old new = do
  model0 <- readIORef ref
  let order = sort (snAttached new) ++ ["main"]
  dirty <- fmap concat . forM order $ \d -> do
    x <- domainDirty d old new
    pure [d | x]
  unless (null dirty) $ do
    -- Retaining or retiring the same image root twice would free a live page.
    let roots = [root | t <- M.elems (snTables old), ix <- tblIndexes t, Just (root, _) <- [ixGistImage ix]]
    when (S.size (S.fromList roots) /= length roots) $ throwIO (corrupt "shared GiST root")
    (model1, plans) <- foldM (planOne old new) (model0, []) dirty
    writeIORef ref model1
    case [p | Left p <- plans] of
      (d : _) -> do
        let lim = dLimit (M.findWithDefault freshDomain d model1)
        throwIO (sqlError "54P06" ("storage of database \"" ++ d ++ "\" exceeded the limit of " ++ show lim ++ " bytes"))
      [] -> do
        adopted <- forM [p | Right p <- plans] $ \p -> do
          let st = plState p
              seen1 = foldl insertSN (dSeen st) (plNames p)
              st1 = st {dHw = plHw p, dFree = plFree p, dCommitted = True, dSeen = seen1}
          st2 <- maybeCompact (plDomain p) new st1
          pure (plDomain p, st2)
        modifyIORef' ref (\m -> foldl (\acc (d, st) -> M.insert d st acc) m adopted)

planOne :: Snapshot -> Snapshot -> (M.Map String Domain, [Either String Plan]) -> String -> IO (M.Map String Domain, [Either String Plan])
planOne old new (model, acc)
  | any isLeft' acc = \_ -> pure (model, acc)
  | otherwise = \d -> do
      let st0 = M.findWithDefault freshDomain d model
          ts = domainTables d new
          stagesRows = sum [tblStaged t | t <- M.elems ts] /= 0
      counted <- mapM (dirtyTree (dSeen st0)) (domainTrees ts)
      (cat, catGrows) <- catalogWritten d old new
      liveOld <- livePages d old
      let needed = sum (map fst counted) + domainGist ts + cat
          names = concatMap snd counted
          planWith st = let took = min (dFree st) needed in (dHw st + needed - took, dFree st - took)
          fits st hw = dLimit st <= 0 || hw <= dHw st || fromIntegral hw * fromIntegral pageSize <= dLimit st
          (hw1, free1) = planWith st0
      tracePages ("PAGES plan " ++ d ++ " hw " ++ show (dHw st0) ++ " free " ++ show (dFree st0) ++ " -> hw " ++ show hw1 ++ " freeRem " ++ show free1 ++ " written " ++ show needed ++ " cat " ++ show cat ++ " limit " ++ show (dLimit st0))
      if fits st0 hw1
        then pure (model, acc ++ [Right (Plan d st0 hw1 free1 names)])
        else do
          -- a forced compaction of the committed snapshot, then a re-plan
          let st1 =
                if dCommitted st0
                  then
                    let live = liveOld
                        free = dHw st0 - firstBody - live
                     in if free > dFree st0 then st0 {dFree = free, dLiveAt = live} else st0
                  else st0
              (hw2, free2) = planWith st1
              model' = M.insert d st1 model
          tracePages ("PAGES forced reached " ++ show liveOld ++ " free " ++ show (dFree st1) ++ " (had " ++ show (dFree st0) ++ ")")
          -- the repair exemption: no staged record version, and (v56) catalog edits that add no
          -- entry and lengthen no body
          if fits st1 hw2 || (not stagesRows && not catGrows)
            then pure (model', acc ++ [Right (Plan d st1 hw2 free2 names)])
            else pure (model', acc ++ [Left d])
  where
    isLeft' (Left _) = True
    isLeft' _ = False

-- | The periodic compaction (memory.md §8.4): once the pages off the free list pass the 16-page
-- floor and twice the live count at the last compaction, the free list is rebuilt from the new
-- committed state.
maybeCompact :: String -> Snapshot -> Domain -> IO Domain
maybeCompact d s st = do
  let unlisted = dHw st - dFree st
  if unlisted > compactMinPages && unlisted > compactGrowth * dLiveAt st
    then do
      let ts = domainTables d s
      live <- livePages d s
      names <- concat <$> mapM treeNames (domainTrees ts)
      tracePages ("PAGES compact reached " ++ show live ++ " free " ++ show (dHw st - firstBody - live) ++ " hw " ++ show (dHw st))
      pure st {dFree = dHw st - firstBody - live, dLiveAt = live, dSeen = foldl insertSN IM.empty names}
    else pure st

{-# NOINLINE traceOn #-}
traceOn :: Bool
traceOn = unsafePerformIO (maybe False (const True) <$> lookupEnv "JED_TRACE_PAGES")

tracePages :: String -> IO ()
tracePages msg = when traceOn (hPutStrLn stderr msg)

_unusedB :: B.ByteString
_unusedB = B.empty
