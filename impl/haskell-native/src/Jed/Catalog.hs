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
  , TermStats (..)
  , Sequence (..)
  , View (..)
  , ViewColumn (..)
  , Snapshot (..)
  , emptySnapshot
  , tableTypes
  , tableColumnIndex
  , relationTaken
  , putTable
  , dropTable
  , lookupTable
  , tableBindings
  , DefaultValue (..)
  ) where

import qualified Data.ByteString as B
import Data.Int (Int64)
import qualified Data.Map.Strict as M
import Jed.Ast (Expr, Name, Statement)
import Jed.Expr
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
  , colGenerated :: Maybe (String, Expr) -- ^ stored generated column expression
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
  }

data Snapshot = Snapshot
  { snTables :: M.Map Name Table
  , snTypes :: M.Map Name SqlType
  , snViews :: M.Map Name View
  , snSequences :: M.Map Name Sequence
  }

emptySnapshot :: Snapshot
emptySnapshot = Snapshot M.empty M.empty M.empty M.empty

tableTypes :: Table -> [SqlType]
tableTypes = map colType . tblColumns

tableColumnIndex :: Table -> Name -> Maybe Int
tableColumnIndex t n = lookup n (zip (map colName (tblColumns t)) [0 ..])

relationTaken :: Snapshot -> Name -> Bool
relationTaken s n =
  M.member n (snTables s)
    || M.member n (snViews s)
    || M.member n (snSequences s)
    || any (\t -> any (\i -> ixName i == n) (tblIndexes t)) (M.elems (snTables s))

putTable :: Table -> Snapshot -> Snapshot
putTable t s = s {snTables = M.insert (tblName t) t (snTables s)}

dropTable :: Name -> Snapshot -> Snapshot
dropTable n s = s {snTables = M.delete n (snTables s)}

lookupTable :: Snapshot -> Name -> Maybe Table
lookupTable s n = M.lookup n (snTables s)

tableBindings :: Table -> Maybe Name -> [Binding]
tableBindings t alias =
  [ (binding [maybe (tblName t) id alias] (colName c) (colType c))
      { bColl = if collatable (colType c) then collImplicit (Just (colCollation c)) else collNone
      , bWholeName = colName c
      , bWholeNotNull = colNotNull c
      }
  | c <- tblColumns t
  ]
