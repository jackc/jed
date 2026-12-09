-- | Resolved expressions and the resolver context. An 'Expression' is a typed evaluation kernel
-- over the current row frame. Function families plug in through 'Hooks' so this module stays at
-- the bottom of the dependency graph.
module Jed.Expr
  ( Expression (..)
  , ColStat (..)
  , TermFacts (..)
  , Node (..)
  , Coll (..)
  , collNone
  , collImplicit
  , collExplicit
  , collMerge
  , collComparison
  , collRequire
  , collAsColumn
  , collatable
  , Binding (..)
  , GenInfo (..)
  , binding
  , Frame
  , newFrame
  , setFrame
  , readSlot
  , Resolver (..)
  , Hooks (..)
  , noHooks
  , constExpr
  , constantValue
  , runExpr
  , mkExpr
  , mkConst
  ) where

import Control.Exception (throwIO)
import Data.Array
import qualified Data.ByteString as B
import Data.IORef
import Data.Int (Int64)
import qualified Data.IntSet as IS
import qualified Data.IntMap.Strict as IM
import Jed.Ast
import Jed.Error
import Jed.Meter
import Jed.Types
import Jed.Value

-- | SQL collation derivation strength: 0 none, 1 implicit, 2 explicit.
data Coll = Coll {cName :: Maybe String, cStrength :: !Int, cConflict :: !Bool, cInheritedMissing :: !Bool}
  deriving (Eq, Show)

collNone :: Coll
collNone = Coll Nothing 0 False False

collImplicit :: Maybe String -> Coll
collImplicit Nothing = collNone
collImplicit (Just n) = Coll (Just n) 1 False False

collExplicit :: String -> Coll
collExplicit n = Coll (Just n) 2 False False

collAsColumn :: Coll -> Coll
collAsColumn c
  | cConflict c = Coll Nothing 0 True True
  | cStrength c == 0 = c
  | otherwise = collImplicit (cName c)

collatable :: SqlType -> Bool
collatable t = tKind t `elem` [KText, KBpchar] || (tKind t == KArray && fmap tKind (tElement t) `elem` [Just KText, Just KBpchar])

collMerge :: Coll -> Coll -> Result Coll
collMerge a b
  | cStrength a == 2 && cStrength b == 2 && cName a /= cName b = Left (sqlError "42P21" "collation mismatch between explicit collations")
  | cStrength a == 2 = Right a
  | cStrength b == 2 = Right b
  | cConflict a && cStrength b /= 0 = Right b
  | cConflict b && cStrength a /= 0 = Right a
  | cConflict a || cConflict b || (cStrength a /= 0 && cStrength b /= 0 && cName a /= cName b) = Right (Coll Nothing 0 True False)
  | cStrength a == 0 = Right b
  | otherwise = Right a

collComparison :: Coll -> Coll -> Result Coll
collComparison a b = collMerge (if cInheritedMissing a then collNone else a) (if cInheritedMissing b then collNone else b)

collRequire :: Coll -> Result String
collRequire c
  | cConflict c = Left (sqlError "42P22" "could not determine which collation to use for string comparison")
  | otherwise = Right (maybe "C" id (cName c))

data Expression = Expression
  { exType :: SqlType
  , exRun :: Meter -> IO Value
  , exConstant :: Bool
  , exColl :: Coll
  , exFolded :: Maybe Value -- ^ a plan-time folded constant (planner.md §3.7)
  , exNode :: Node -- ^ the resolved node kind, for folding and plan inspection
  , exSyntax :: Maybe Expr -- ^ the source syntax of a filter conjunct (node counts)
  , exStats :: Maybe ColStat -- ^ a base column's ANALYZE facts, scaled to the current rows (statistics.md §5)
  , exSpell :: Maybe String -- ^ EXPLAIN VERBOSE spelling where the node kind does not carry it (explain.md §5)
  }

-- | One column's facts scaled to its table's current exact row count (statistics.md §5).
data ColStat = ColStat
  { stRows :: Int64
  , stNulls :: Int64
  , stNonNull :: Int64
  , stNdv :: Maybe Int64
  , stWidth :: Maybe Int64
  , stMcv :: [(B.ByteString, Int64)]
  , stHist :: [B.ByteString]
  , stHistVals :: [Value] -- ^ the bounds' typed values, which statistics.md §6.2 interpolates between
  , stComplete :: Bool
  , stType :: SqlType
  , stCollated :: Bool
  , stCollation :: String -- ^ the column's effective collation (its comparison keys are its sort keys)
  , stRel :: [Name] -- ^ the owning relation's label (equality joins need two different relations)
  , stTerms :: Maybe TermFacts -- ^ a term-eligible column's GIN term facts (statistics.md §4.5)
  }
  deriving (Show)

data TermFacts = TermFacts
  { tfAnalyzed :: Int64
  , tfOccurrences :: Int64
  , tfUntracked :: Int64
  , tfEntries :: [(B.ByteString, Int64)]
  , tfStale :: Bool
  }
  deriving (Show)

-- | Resolved node kinds the folding pass and planner inspect (planner.md §3.7).
data Node
  = NLeaf -- ^ column, parameter, or any non-admitted kind
  | NConst
  | NColumn Int
  | NAdmitted String [Expression] -- ^ cast/neg/not/arith/compare/isnull/distinct/case/coalesce/greatest/array
  | NAnd Expression Expression
  | NOr Expression Expression
  | NSub Bool Int64 [Expression] -- ^ an expression subquery: correlated?, its estimated plan cost, operands
  | NNotInSub Int64 Expression Expression -- ^ an uncorrelated `x NOT IN (SELECT …)`: plan cost, subject, element-type marker
  | NInSub Int64 Expression Expression -- ^ an uncorrelated `x IN (SELECT …)`: plan cost, subject, its folded values as an array
  | NCall String [Expression] -- ^ a function call over its resolved arguments (never folded)
  | NParam Int Value -- ^ a bound parameter (a plan-time literal of the custom plan, estimator.md §6.1)
  | NOuter Expression -- ^ a correlated reference to an enclosing scope's column
  | NCompare String Expression Expression -- ^ = <> < <= > >= over coerced operands
  | NIn Expression [Expression] -- ^ an IN list's subject and per-value comparisons
  | NChain [Expression] -- ^ a filter context's AND chain in evaluation (cost) order

mkExpr :: SqlType -> (Meter -> IO Value) -> Expression
mkExpr t f = Expression t f False collNone Nothing NLeaf Nothing Nothing Nothing

mkConst :: SqlType -> (Meter -> IO Value) -> Expression
mkConst t f = Expression t f True collNone Nothing NLeaf Nothing Nothing Nothing

constExpr :: Value -> Expression
constExpr v = Expression (vType v) (\_ -> pure v) True collNone (Just v) NConst Nothing Nothing Nothing

constantValue :: Expression -> Maybe Value
constantValue = exFolded

runExpr :: Expression -> Meter -> IO Value
runExpr = exRun

-- | One visible column (or whole-row field) in a scope.
data Binding = Binding
  { bQualifier :: [Name]
  , bName :: Name
  , bType :: SqlType
  , bQualifiedOnly :: Bool
  , bScalarFunction :: Bool
  , bColl :: Coll
  , bWholeName :: Name
  , bWholeNotNull :: Bool
  , bWholeNullable :: Bool
  , bWholeAllowed :: Bool
  , bStats :: Maybe ColStat
  , bStarHidden :: Bool -- ^ skipped by `*` / `rel.*` (a recursive CTE's SEARCH / CYCLE columns in its own term)
  , bGen :: Maybe GenInfo -- ^ a virtual generated column: a reference reads its expression (generated-columns.md §5)
  }
  deriving (Show)

-- | A virtual generated column's expansion: its table's catalog column names (the relation's columns
-- are contiguous in the frame, in catalog order), its ordinal, type, expression and the first
-- NOT NULL stored column (the NULL-extension guard, §5.3).
data GenInfo = GenInfo
  { giNames :: [Name]
  , giTable :: Name
  , giOrd :: Int
  , giType :: SqlType
  , giExpr :: Expr
  , giGuard :: Maybe Int
  }
  deriving (Show)

binding :: [Name] -> Name -> SqlType -> Binding
binding q n t = Binding q n t False False collNone n False False True Nothing False Nothing

type Frame = IORef (Array Int Value)

newFrame :: IO Frame
newFrame = newIORef (listArray (0, -1) [])

setFrame :: Frame -> [Value] -> IO ()
setFrame f vs = writeIORef f $! listArray (0, length vs - 1) vs

readSlot :: Frame -> Int -> IO Value
readSlot f i = do
  a <- readIORef f
  let (_, hi) = bounds a
  if i > hi then throwIO (sqlError "XX000" ("internal: frame slot " ++ show i ++ " unavailable")) else pure (a ! i)

-- | Extension points resolved by the engine (subqueries, functions, sequences, …).
data Hooks = Hooks
  { hkCall :: Resolver -> FuncCall -> IO (Maybe Expression)
  , hkSubquery :: Resolver -> Expr -> Statement -> Bool -> IO Expression -- ^ scalar (False) / EXISTS (True)
  , hkMembership :: Resolver -> Expr -> Statement -> Bool -> IO Expression -- ^ IN (subquery)
  , hkQuantified :: Resolver -> String -> Expr -> String -> Statement -> IO Expression
  , hkRowComparison :: Resolver -> String -> Expr -> Expr -> IO Expression
  , hkNamedType :: String -> IO (Maybe SqlType)
  , hkDomainPlan :: SqlType -> IO (Maybe (Meter -> Value -> IO ())) -- ^ a declaration-site type's domain check plan (domain.md §3)
  , hkBinary :: Resolver -> String -> Expr -> Expr -> IO (Maybe Expression) -- ^ family operators (json, range, array, regex, like…)
  , hkUnary :: Resolver -> String -> Expr -> IO (Maybe Expression)
  , hkJsonSql :: Resolver -> JsonSqlCall -> IO Expression
  , hkArrayCtor :: Resolver -> [Expr] -> Maybe Statement -> Maybe SqlType -> IO Expression
  , hkAccess :: Resolver -> Expr -> [Subscript] -> IO Expression
  , hkQuantArray :: Resolver -> String -> Expr -> String -> Expr -> IO Expression
  , hkRowCtor :: Resolver -> [Expr] -> Maybe SqlType -> Bool -> IO Expression -- ^ explicit cast context
  , hkField :: Resolver -> Expr -> Maybe Name -> IO Expression
  , hkTemporal :: String -> Expression -> Expression -> IO (Maybe Expression)
  , hkNegInterval :: Expression -> IO Expression
  , hkConcat :: Expression -> Expression -> Bool -> Bool -> IO (Maybe Expression) -- ^ array `||` over resolved operands
  , hkJsonOp :: String -> Expression -> Expression -> IO (Maybe Expression) -- ^ jsonb `-` / `||` over resolved operands
  , hkInitMark :: IO (IO ()) -- ^ a mark whose action drops the initplans registered since (planner.md §3.7)
  }

noHooks :: Hooks
noHooks =
  Hooks
    { hkCall = \_ _ -> pure Nothing
    , hkSubquery = \_ _ _ _ -> throwIO (featureNotSupported "subqueries are not implemented yet")
    , hkMembership = \_ _ _ _ -> throwIO (featureNotSupported "IN subqueries are not implemented yet")
    , hkQuantified = \_ _ _ _ _ -> throwIO (featureNotSupported "quantified subqueries are not implemented yet")
    , hkRowComparison = \_ _ _ _ -> throwIO (featureNotSupported "row comparison is not implemented yet")
    , hkNamedType = \_ -> pure Nothing
    , hkDomainPlan = \_ -> pure Nothing
    , hkBinary = \_ _ _ _ -> pure Nothing
    , hkUnary = \_ _ _ -> pure Nothing
    , hkJsonSql = \_ _ -> throwIO (featureNotSupported "SQL/JSON functions are not implemented yet")
    , hkArrayCtor = \_ _ _ _ -> throwIO (featureNotSupported "arrays are not implemented yet")
    , hkAccess = \_ _ _ -> throwIO (featureNotSupported "array subscripts are not implemented yet")
    , hkQuantArray = \_ _ _ _ _ -> throwIO (featureNotSupported "ANY/ALL is not implemented yet")
    , hkRowCtor = \_ _ _ _ -> throwIO (featureNotSupported "row constructors are not implemented yet")
    , hkField = \_ _ _ -> throwIO (featureNotSupported "field selection is not implemented yet")
    , hkTemporal = \_ _ _ -> pure Nothing
    , hkNegInterval = \_ -> throwIO (featureNotSupported "interval negation is not implemented yet")
    , hkConcat = \_ _ _ _ -> pure Nothing
    , hkJsonOp = \_ _ _ -> pure Nothing
    , hkInitMark = pure (pure ())
    }

data Resolver = Resolver
  { rArgs :: [Value]
  , rBindings :: [Binding]
  , rFrame :: Frame
  , rOuter :: Maybe Resolver
  , rHooks :: Hooks
  , rMeter :: Maybe Meter -- ^ the statement meter (plan-time literal input, zones)
  , rTouched :: IORef IS.IntSet
  , rForbidden :: IS.IntSet
  , rLocalReads :: IORef Int
  , rOuterReads :: IORef Int
  , rOuterReference :: IORef Bool
  , rGrouped :: [Binding]
  , rPersisted :: Bool
  , rExcludedNames :: [Name]
  , rExcludedAlias :: Maybe Name
  , rOnCorrelated :: IO ()
  , rTouchObserver :: Int -> IO ()
  , rExplainProbe :: Bool
  , rFold :: IORef Bool -- ^ plan-time constant folding enabled for this resolution context
  , rCollFrames :: IORef [[(Expr, Coll)]] -- ^ collations of the children resolved under each open resolve
  , rVirtual :: IM.IntMap (IO Expression) -- ^ bindings that resolve to an expression (a write through a view, views.md §15.2)
  , rFromLeft :: Bool -- ^ the FROM items to a LATERAL item's left (one FROM namespace with a group's own relations)
  , rSameLevelOuter :: Bool -- ^ the outer resolver is the same FROM namespace: a bare name in both is ambiguous
  , rSubst :: IORef [(Expr, Expression)] -- ^ arguments a built-in call converts through a host implicit cast (host-types.md §5.2), scoped to the call
  , rArgMemo :: IORef (Maybe (Expr, Expression)) -- ^ a call argument a family hook already resolved, reused once
  , rHostCalls :: IORef Int -- ^ host function calls resolved (domain.md §7, generated-columns.md §2.3)
  }
