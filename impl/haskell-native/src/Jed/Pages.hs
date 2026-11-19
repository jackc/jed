{-# LANGUAGE ExistentialQuantification #-}

-- | Committed storage of in-memory domains (memory.md §8, Q4): the page high-water a copy-on-write
-- commit would leave, and the `max_storage_bytes` admission (54P06).
--
-- This core keeps its trees in memory and writes no pages, so it models the commit planner by
-- counts. A commit writes every tree node that changed since the last commit (copy-on-write: the
-- path an edit rebuilt), a fresh overflow chain for each newly stored out-of-line value, the whole
-- R-tree of every GiST index, and the catalog chain. Its page ids come from the free list first,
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
import Data.List (sort)
import qualified Data.Map.Strict as M
import Jed.Ast (Name)
import Jed.Catalog
import Jed.Error
import Jed.Gist (buildGist, decodeGistLeaf, gistNodeCount, gistOpFor)
import Jed.Storage.Cell
import Jed.Storage.Leaf (Entry (..))
import Jed.Storage.Tree
import Jed.Types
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
  , dLastCat :: !Int -- ^ the catalog pages the last commit wrote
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

-- | An empty image: two meta slots and one catalog page.
freshDomain :: Domain
freshDomain = Domain 3 0 1 IM.empty 0 False 0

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
   in if null leaves then 0 else gistNodeCount (buildGist ops leaves)

-- | The trees of a domain in commit order: tables by name, each data tree then its ordered and GIN
-- index trees (a GiST index is counted whole, apart).
domainTrees :: M.Map Name Table -> [Tree]
domainTrees ts = concat [tblRows t : [ixTree ix | ix <- sortIx (tblIndexes t), ixKind ix /= 2] | t <- M.elems ts]
  where
    sortIx = id

domainGist :: M.Map Name Table -> Int
domainGist ts = sum [gistPages ix | t <- M.elems ts, ix <- tblIndexes t, ixKind ix == 2]

-- | The live pages of a committed domain: every tree, every GiST R-tree, the catalog chain.
livePages :: String -> Snapshot -> Int
livePages d s = let ts = domainTables d s in sum (map treePages (domainTrees ts)) + domainGist ts + catalogPages d s

-- Catalog ----------------------------------------------------------------------------------------

-- | The catalog chain's page count (format.md "Catalog"): entries packed into chain pages, an entry
-- larger than a page spanning several. Entry sizes follow the catalog record layout.
catalogPages :: String -> Snapshot -> Int
catalogPages d s =
  let ts = M.elems (domainTables d s)
      main = d == "main"
      entries =
        (if main then [1 + str n + 64 | n <- M.keys (snTypes s)] else [])
          ++ map tableEntry ts
          ++ (if main then [1 + str (vName' n) + str (show (length n)) + 64 | n <- M.keys (snViews s)] else [])
          ++ (if main then [1 + str n + 8 * 6 + 4 | n <- M.keys (snSequences s)] else [])
          ++ concat [[1 + str (tblName t) + 2 + 40 | _ <- M.elems (tblStats t)] | t <- ts]
      cap = fromIntegral (chainCapacity pageSize)
   in layout cap entries
  where
    str x = 2 + length x
    vName' = id
    tableEntry t =
      1 + str (baseName (tblName t)) + 2
        + sum [str (colName c) + 2 + 4 + maybe 0 (const 16) (colDefault c) + (if colCollation c /= "C" then str (colCollation c) else 0) | c <- tblColumns t]
        + 2 + 2 * length (tblPrimaryKey t)
        + 2 + sum [str (chkName c) + 64 + 1 | c <- tblChecks t]
        + 2 + sum [str (ixName ix) + 2 + 2 * length (ixKeys ix) + 1 + 1 + 4 | ix <- tblIndexes t]
        + 2 + sum [str (fkName f) + 2 + 2 * length (fkLocal f) + str (fkParent f) + 2 + 2 * length (fkReferenced f) + 1 | f <- tblForeignKeys t]
        + 2 + 4 + 8
    baseName n = maybe n snd (splitAttachKey n)
    layout cap es = go es (0 :: Int) (0 :: Int) (0 :: Int)
      where
        go [] pages _ items = pages + (if items > 0 || pages == 0 then 1 else 0)
        go (e : rest) pages cur items
          | e > cap = go rest (pages + (if items > 0 then 1 else 0) + (e + cap - 1) `div` cap) 0 0
          | items > 0 && cur + e > cap = go rest (pages + 1) e 1
          | otherwise = go rest pages (cur + e) (items + 1)

-- The commit --------------------------------------------------------------------------------------

data Plan = Plan
  { plDomain :: String
  , plState :: Domain -- ^ after any forced compaction
  , plHw :: Int
  , plFree :: Int
  , plCat :: Int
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
              st1 = st {dHw = plHw p, dFree = plFree p, dLastCat = plCat p, dCommitted = True, dSeen = seen1}
          st2 <- maybeCompact (plDomain p) new st1
          pure (plDomain p, st2)
        modifyIORef' ref (\m -> foldl (\acc (d, st) -> M.insert d st acc) m adopted)

planOne :: Snapshot -> Snapshot -> (M.Map String Domain, [Either String Plan]) -> String -> IO (M.Map String Domain, [Either String Plan])
planOne old new (model, acc)
  | any isLeft' acc = \_ -> pure (model, acc)
  | otherwise = \d -> do
      let st0 = M.findWithDefault freshDomain d model
          ts = domainTables d new
          cat = catalogPages d new
          stagesRows = sum [tblStaged t | t <- M.elems ts] /= 0
      counted <- mapM (dirtyTree (dSeen st0)) (domainTrees ts)
      let needed = sum (map fst counted) + domainGist ts + cat
          names = concatMap snd counted
          planWith st = let took = min (dFree st) needed in (dHw st + needed - took, dFree st - took)
          fits st hw = dLimit st <= 0 || hw <= dHw st || fromIntegral hw * fromIntegral pageSize <= dLimit st
          (hw1, free1) = planWith st0
      tracePages ("PAGES plan " ++ d ++ " hw " ++ show (dHw st0) ++ " free " ++ show (dFree st0) ++ " -> hw " ++ show hw1 ++ " freeRem " ++ show free1 ++ " written " ++ show needed ++ " cat " ++ show cat ++ " limit " ++ show (dLimit st0))
      if fits st0 hw1
        then pure (model, acc ++ [Right (Plan d st0 hw1 free1 cat names)])
        else do
          -- a forced compaction of the committed snapshot, then a re-plan
          let st1 =
                if dCommitted st0
                  then
                    let live = livePages d old
                        free = dHw st0 - firstBody - live
                     in if free > dFree st0 then st0 {dFree = free, dLiveAt = live} else st0
                  else st0
              (hw2, free2) = planWith st1
              model' = M.insert d st1 model
          tracePages ("PAGES forced reached " ++ show (livePages d old) ++ " free " ++ show (dFree st1) ++ " (had " ++ show (dFree st0) ++ ")")
          if fits st1 hw2 || (not stagesRows && cat <= dLastCat st1)
            then pure (model', acc ++ [Right (Plan d st1 hw2 free2 cat names)])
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
          live = livePages d s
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
