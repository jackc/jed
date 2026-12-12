-- | The catalog snapshot: tables, indexes, constraints, sequences, views and composite types
-- (spec/design/transactions.md §2: one committed immutable snapshot plus one writer's pending one).
module Jed.Catalog
  ( Column (..)
  , Check (..)
  , IndexKey (..)
  , Index (..)
  , ForeignKey (..)
  , Table (..)
  , ColumnStats (..)
  , columnStat
  , averageWidth
  , scaleCeil
  , TermStats (..)
  , Sequence (..)
  , View (..)
  , isMatview
  , ViewColumn (..)
  , Snapshot (..)
  , emptySnapshot
  , attachKey
  , splitAttachKey
  , isAttachedKey
  , displayName
  , projectDb
  , injectDb
  , implicitTables
  , unparsedOf
  , unparsedChecks
  , unparsedIndexes
  , unparsedDefault
  , tableTypes
  , tableColumnIndex
  , relationTaken
  , putTable
  , stageRecord
  , unstageRecord
  , snapshotPending
  , publishStaging
  , forgetStagedKeys
  , dropTable
  , lookupTable
  , tableBindings
  , DefaultValue (..)
  ) where

import qualified Data.ByteString as B
import Data.Int (Int64)
import qualified Data.Map.Strict as M
import Jed.Ast (Expr (..), Name, Statement)
import Jed.Expr
import Jed.Gist (GTree)
import Jed.Error (Result)
import Jed.Storage.Tree
import Jed.Types
import Jed.Value

-- | A column default: a pre-evaluated constant, or an expression evaluated per row.
data DefaultValue = DefConst Value | DefExpr String Expr

data Column = Column
  { colName :: Name
  , colType :: SqlType
  , colNotNull :: Bool
  , colDefault :: Maybe DefaultValue
  , colIdentity :: Int -- ^ 0 none, 1 by default, 2 always
  , colCollation :: String
  , colGenerated :: Maybe (String, Expr) -- ^ generated column expression
  , colVirtual :: Bool -- ^ a VIRTUAL generated column: its slot stays NULL, a reference reads the expression (generated-columns.md §5)
  }

data Check = Check {chkName :: Name, chkText :: String, chkExpr :: Expr}

data IndexKey = IndexKey
  { ikColumn :: Int -- ^ column ordinal, or -1 for an expression key
  , ikExpr :: Maybe (String, Expr)
  , ikType :: SqlType
  , ikDesc :: Bool
  , ikNullsFirst :: Bool
  , ikCollation :: String
  }

data Index = Index
  { ixName :: Name
  , ixKeys :: [IndexKey]
  , ixUnique :: Bool
  , ixConstraint :: Bool
  , ixPredicate :: Maybe (String, Expr)
  , ixKind :: Int -- ^ 0 btree, 1 gin, 2 gist
  , ixTree :: Tree
  , ixExclude :: [String] -- ^ an exclusion constraint's per-key operators (gist.md §7); [] otherwise
  , ixGistTree :: Maybe GTree -- ^ populated after a bulk build or the first fill
  , ixGistImage :: Maybe (Int, (B.ByteString -> Result Bool) -> Result ()) -- ^ root and lazy traversal of a fixture tree
  , ixKeyExprs :: [Maybe Expression] -- ^ planning only: each expression key resolved over the table's columns (resolveIndexPredicates); [] in the catalog
  }

data ForeignKey = ForeignKey
  { fkName :: Name
  , fkLocal :: [Int]
  , fkParent :: Name
  , fkReferenced :: [Int]
  , fkOnDelete :: Int
  , fkOnUpdate :: Int
  , fkMatchFull :: Bool
  }

data Table = Table
  { tblName :: Name
  , tblColumns :: [Column]
  , tblPrimaryKey :: [Int]
  , tblUnique :: [[Int]]
  , tblRows :: Tree
  , tblNextRowId :: Integer
  , tblChecks :: [Check]
  , tblIndexes :: [Index]
  , tblForeignKeys :: [ForeignKey]
  , tblStats :: M.Map Int ColumnStats -- ^ ANALYZE facts per column ordinal (statistics.md §2)
  , tblTemp :: Bool -- ^ a session-local temporary table (temp-tables.md)
  , tblOnCommit :: Int -- ^ 0 preserve rows, 1 delete rows, 2 drop (temp-tables.md §5.1)
  , tblStaged :: !Int64 -- ^ net stored bytes of the versions written since publication (memory.md §7.1)
  , tblStagedKeys :: M.Map (String, B.ByteString) Int64 -- ^ under a budget: each staged version's bytes, by tree ("" rows, else index name) and key
  }

-- | One column's ANALYZE facts (statistics.md §2).
data ColumnStats = ColumnStats
  { csAnalyzed :: Int64
  , csStale :: Bool
  , csNulls :: Int64
  , csWidth :: Int64
  , csDistinct :: Maybe Int64
  , csSampleRows :: Int
  , csSampleNonNull :: Int
  , csMcv :: [(Value, B.ByteString, Int)] -- ^ value, comparison key, sample frequency
  , csHistogram :: [(Value, B.ByteString)]
  , csTerms :: Maybe TermStats
  }

-- | A term-eligible column's GIN term facts (statistics.md §4.5).
data TermStats = TermStats {tsOccurrences :: Int64, tsUntracked :: Int64, tsEntries :: [(B.ByteString, Int64)]}

data Sequence = Sequence
  { seqName :: Name
  , seqIncrement :: Integer
  , seqMin :: Integer
  , seqMax :: Integer
  , seqStart :: Integer
  , seqCache :: Integer
  , seqLast :: Integer
  , seqCycle :: Bool
  , seqCalled :: Bool
  , seqOwner :: Maybe (Name, Int)
  , seqType :: SqlType
  }

data ViewColumn = ViewColumn {vcName :: Name, vcDefault :: Maybe String}

data View = View
  { viewName :: Name
  , viewColumns :: [ViewColumn]
  , viewDefinition :: String
  , viewQuery :: Statement
  , viewDeps :: [(Int, Name)] -- ^ (0 table, 1 view, 3 type)
  , viewCheckOption :: Int
  , viewFlags :: Int
  , viewMaterialized :: Bool -- ^ a materialized view: its rows are the table half of the same name (materialized-views.md)
  , viewPopulated :: Bool
  }

-- | A materialized view of this name (materialized-views.md §5).
isMatview :: Snapshot -> Name -> Bool
isMatview snap n = maybe False viewMaterialized (M.lookup n (snViews snap))

data Snapshot = Snapshot
  { snTables :: M.Map Name Table
  , snTypes :: M.Map Name SqlType
  , snViews :: M.Map Name View
  , snSequences :: M.Map Name Sequence
  , snAttached :: [Name] -- ^ host-attached in-memory databases (attached-databases.md §2), by name
  , snSkewed :: [Name] -- ^ tables whose collated keys were built under another collation version (collation.md §12)
  }

emptySnapshot :: Snapshot
emptySnapshot = Snapshot M.empty M.empty M.empty M.empty [] []

-- Attached databases (attached-databases.md) ------------------------------------------------------
--
-- An attachment's tables live in the one flat catalog under an internal key `db <US> name` (a byte
-- no identifier holds unquoted), so lookups, writes and transactions carry them unchanged. Anything
-- that works within one database's namespace runs on 'projectDb' (the attachment as an ordinary
-- bare-named snapshot) and stores the result back with 'injectDb'.

attachSep :: Char
attachSep = '\x1F'

attachKey :: Name -> Name -> Name
attachKey db n = db ++ [attachSep] ++ n

splitAttachKey :: Name -> Maybe (Name, Name)
splitAttachKey k = case break (== attachSep) k of
  (db, _ : n) -> Just (db, n)
  _ -> Nothing

isAttachedKey :: Name -> Bool
isAttachedKey = (attachSep `elem`)

-- | A table name as users see it (an attachment's table without its database).
displayName :: Name -> Name
displayName k = maybe k snd (splitAttachKey k)

-- | The implicit (main + temp) tables only.
implicitTables :: Snapshot -> M.Map Name Table
implicitTables s = M.filterWithKey (\k _ -> not (isAttachedKey k)) (snTables s)

-- | One attachment as a standalone snapshot with bare names.
projectDb :: Name -> Snapshot -> Snapshot
projectDb db s =
  s
    { snTables = M.fromList [(n, t {tblName = n}) | (k, t) <- M.toList (snTables s), Just (d, n) <- [splitAttachKey k], d == db]
    , snViews = M.empty
    , snSequences = M.empty
    , snTypes = M.empty
    }

-- | Store a projected attachment back: its tables replace the attachment's, keyed.
injectDb :: Name -> Snapshot -> Snapshot -> Snapshot
injectDb db sub s =
  let others = M.filterWithKey (\k _ -> maybe True ((/= db) . fst) (splitAttachKey k)) (snTables s)
      mine = M.fromList [(attachKey db n, t {tblName = attachKey db n}) | (n, t) <- M.toList (snTables sub), not (isAttachedKey n)]
   in s {snTables = M.union others mine}

tableTypes :: Table -> [SqlType]
tableTypes = map colType . tblColumns

tableColumnIndex :: Table -> Name -> Maybe Int
tableColumnIndex t n = lookup n (zip (map colName (tblColumns t)) [0 ..])

relationTaken :: Snapshot -> Name -> Bool
relationTaken s n =
  M.member n (snTables s)
    || M.member n (snViews s)
    || M.member n (snSequences s)
    || any (\t -> any (\i -> ixName i == n) (tblIndexes t)) (M.elems (implicitTables s))

putTable :: Table -> Snapshot -> Snapshot
putTable t s = s {snTables = M.insert (tblName t) t (snTables s)}

-- Pending writes (memory.md §7) ----------------------------------------------------------------

-- | A record version written into one of the table's trees: its stored bytes join the pending set;
-- under a budget ('net') they replace the staged version the key held.
stageRecord :: Bool -> String -> B.ByteString -> Int64 -> Table -> Table
stageRecord net tree key stored t
  | tblTemp t = t
  | not net = t {tblStaged = tblStaged t + stored}
  | otherwise =
      let old = M.findWithDefault 0 (tree, key) (tblStagedKeys t)
       in t {tblStaged = tblStaged t + stored - old, tblStagedKeys = M.insert (tree, key) stored (tblStagedKeys t)}

-- | A record removed: the staged version it held, if any, is returned.
unstageRecord :: String -> B.ByteString -> Table -> Table
unstageRecord tree key t = case M.lookup (tree, key) (tblStagedKeys t) of
  Just old -> t {tblStaged = tblStaged t - old, tblStagedKeys = M.delete (tree, key) (tblStagedKeys t)}
  Nothing -> t

-- | The transaction's pending bytes: every non-temporary store's staged balance, the main
-- database's and each attachment's.
snapshotPending :: Snapshot -> Int64
snapshotPending s = sum [tblStaged t | t <- M.elems (snTables s), not (tblTemp t)]

-- | A commit publishes the working state: nothing is staged any more.
publishStaging :: Snapshot -> Snapshot
publishStaging s = s {snTables = M.map clear (snTables s)}
  where
    clear t = if tblStaged t == 0 && M.null (tblStagedKeys t) then t else t {tblStaged = 0, tblStagedKeys = M.empty}

-- | A savepoint frame shares the staged versions: keep the balance, forget the per-key record.
forgetStagedKeys :: Snapshot -> Snapshot
forgetStagedKeys s = s {snTables = M.map (\t -> if M.null (tblStagedKeys t) then t else t {tblStagedKeys = M.empty}) (snTables s)}

dropTable :: Name -> Snapshot -> Snapshot
dropTable n s = s {snTables = M.delete n (snTables s)}

lookupTable :: Snapshot -> Name -> Maybe Table
lookupTable s n = M.lookup n (snTables s)

tableBindings :: Table -> Maybe Name -> [Binding]
tableBindings t alias =
  [ (binding [maybe (displayName (tblName t)) id alias] (colName c) (stripDomain (colType c)))
      { bColl = if collatable (colType c) then collImplicit (Just (colCollation c)) else collNone
      , bWholeName = colName c
      , bWholeNotNull = colNotNull c
      , bStats = if colVirtual c then Nothing else fmap (\st -> st {stRel = [maybe (displayName (tblName t)) id alias]}) (columnStat t i)
      , bGen = case colGenerated c of
          Just (_, ex) | colVirtual c ->
            Just
              GenInfo
                { giNames = map colName (tblColumns t)
                , giTable = displayName (tblName t)
                , giOrd = i
                , giType = colType c
                , giExpr = ex
                , giGuard = case [j | (j, cc) <- zip [0 ..] (tblColumns t), colNotNull cc, not (colVirtual cc)] of
                    (j : _) -> Just j
                    [] -> Nothing
                }
          _ -> Nothing
      }
  | (i, c) <- zip [0 ..] (tblColumns t)
  ]

-- | ceil(n × num / den), 0 when any factor is non-positive (statistics.md §5).
scaleCeil :: Int64 -> Int64 -> Int64 -> Int64
scaleCeil n num den
  | n <= 0 || num <= 0 || den <= 0 = 0
  | otherwise = fromInteger (min (toInteger (maxBound :: Int64)) ((toInteger n * toInteger num + toInteger den - 1) `div` toInteger den))

averageWidth :: ColumnStats -> Maybe Int64
averageWidth f =
  let nn = csAnalyzed f - csNulls f
   in if nn > 0 then Just ((csWidth f + nn - 1) `div` nn) else Nothing

-- | A column's facts scaled to the table's current exact row count (statistics.md §5).
columnStat :: Table -> Int -> Maybe ColStat
columnStat t i = do
  f <- M.lookup i (tblStats t)
  let rows = fromIntegral (treeSize (tblRows t)) :: Int64
      c = tblColumns t !! i
  if csAnalyzed f == 0 && rows /= 0
    then Nothing
    else do
      let nulls = if csAnalyzed f /= 0 then min rows (scaleCeil rows (csNulls f) (csAnalyzed f)) else 0
          nonnull = rows - nulls
          aNon = csAnalyzed f - csNulls f
          ndv = fmap (\d -> if aNon == 0 then 0 else min nonnull (if toInteger d * 10 > toInteger aNon then scaleCeil nonnull d aNon else d)) (csDistinct f)
          step (acc, remaining) (_, k, freq) = let sc = min remaining (scaleCeil rows (fromIntegral freq) (fromIntegral (csSampleRows f))) in ((k, sc) : acc, remaining - sc)
          (mcvRev, _) = foldl step ([], nonnull) (csMcv f)
          sampled = sum [fromIntegral fr | (_, _, fr) <- csMcv f] :: Int64
      Just
        ColStat
          { stRows = rows
          , stNulls = nulls
          , stNonNull = nonnull
          , stNdv = ndv
          , stWidth = averageWidth f
          , stMcv = reverse mcvRev
          , stHist = map snd (csHistogram f)
          , stHistVals = map fst (csHistogram f)
          , stComplete = not (csStale f) && fromIntegral (csSampleRows f) == csAnalyzed f && sampled == fromIntegral (csSampleNonNull f)
          , stType = colType c
          , stCollated = colCollation c /= "C" && collatable (colType c)
          , stCollation = colCollation c
          , stRel = [tblName t]
          , stTerms = fmap (\ts -> TermFacts (csAnalyzed f) (tsOccurrences ts) (tsUntracked ts) (tsEntries ts) (csStale f)) (csTerms f)
          }

-- Unparsed stored definitions (unparsable-definitions.md) -----------------------------------------

-- | The object an expression stands in for when its stored text did not parse.
unparsedOf :: Expr -> Maybe String
unparsedOf e = case e of
  Unparsed d -> Just d
  Stored _ x -> unparsedOf x
  _ -> Nothing

unparsedChecks :: Table -> [String]
unparsedChecks t = [d | c <- tblChecks t, Just d <- [unparsedOf (chkExpr c)]]

-- | Each unparsed index (an expression key or predicate that did not parse), with its detail.
unparsedIndexes :: Table -> [(Name, String)]
unparsedIndexes t =
  [ (ixName ix, d)
  | ix <- tblIndexes t
  , Just d <- [firstJust ([unparsedOf e | k <- ixKeys ix, Just (_, e) <- [ikExpr k]] ++ [unparsedOf e | Just (_, e) <- [ixPredicate ix]])]
  ]
  where
    firstJust xs = case [x | Just x <- xs] of
      (x : _) -> Just x
      [] -> Nothing

unparsedDefault :: Column -> Maybe String
unparsedDefault c = case colDefault c of
  Just (DefExpr _ e) -> unparsedOf e
  _ -> Nothing
